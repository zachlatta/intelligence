package subbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// lockLogin serializes refreshes for one broker login across server instances
// (pg_advisory_xact_lock), sharded per login_id so unrelated logins refresh concurrently.
func lockLogin(ctx context.Context, tx pgx.Tx, loginID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('subbrkr:' || $1::text, 0))`, strings.ToLower(strings.TrimSpace(loginID)))
	return err
}

// Broker holds the broker logins and the devboxes' leases of them.
type Broker struct {
	DB        *pgxpool.Pool
	Box       *secretbox.Box // INTELLIGENCE_SECRETS_KEY; nil: the broker is off
	Endpoints Endpoints
	HTTP      *http.Client // for the token endpoints; default one that never follows a redirect
	Now       func() time.Time
	Logf      func(format string, args ...any)
	// QuotaWait is the longest an Issue waits for usage_pace; zero: DefaultQuotaWait.
	QuotaWait time.Duration
}

// ErrNotConfigured: no INTELLIGENCE_SECRETS_KEY, so nothing can be sealed or opened.
var ErrNotConfigured = errors.New("the subscription broker needs INTELLIGENCE_SECRETS_KEY")

// ErrNotYours: the host is not one of the account's.
var ErrNotYours = errors.New("no such host in this account")

// InvalidError is a request the broker refuses as given (a bad credential file, login or reason).
type InvalidError struct{ Err error }

func (e *InvalidError) Error() string { return e.Err.Error() }
func (e *InvalidError) Unwrap() error { return e.Err }

func invalid(err error) error { return &InvalidError{Err: err} }

// Login is a broker login as stored, without its grant.
type Login struct {
	ID              string    `json:"id"`
	Provider        string    `json:"provider"`
	Login           string    `json:"login"`
	Plan            string    `json:"plan,omitempty"`
	Status          string    `json:"status"`
	AccessExpiresAt time.Time `json:"accessExpiresAt"`
	LoginExpiresAt  time.Time `json:"loginExpiresAt,omitzero"`
	NextRefreshAt   time.Time `json:"nextRefreshAt"`
	Enabled         bool      `json:"enabled"`
	LastRefreshedAt time.Time `json:"lastRefreshedAt,omitzero"`
	LastError       string    `json:"lastError,omitempty"` // never a token
}

func (b *Broker) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Broker) logf(format string, args ...any) {
	if b.Logf != nil {
		b.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// aad binds a sealed grant to its row.
func aad(id string, account int64, provider, login string) string {
	return fmt.Sprintf("broker_provider_logins:%s:%d:%s:%s", id, account, provider, login)
}

// nextRefresh is when a grant whose access token ends at exp is refreshed next: on its provider's
// cadence, and never later than 15 minutes before the token ends.
func nextRefresh(provider string, now, exp time.Time) time.Time {
	next := now.Add(RefreshEvery[provider])
	if limit := exp.Add(-15 * time.Minute); limit.Before(next) {
		next = limit
	}
	if next.Before(now) {
		next = now
	}
	return next
}

// NormalizeLogin is a login as usage names it: a lowercased email.
func NormalizeLogin(login string) string { return strings.ToLower(strings.TrimSpace(login)) }

// Enroll seals a provider's credential file (from a fresh, dedicated sign-in) as the account's
// broker login, replacing an earlier grant of the same login in place so its leases carry on. A file that
// names its email (Codex's, and Antigravity's when agy wrote it) is enrolled only as that login.
func (b *Broker) Enroll(ctx context.Context, account int64, host, provider, login string, file []byte) (Login, error) {
	if b.Box == nil {
		return Login{}, ErrNotConfigured
	}
	login = NormalizeLogin(login)
	if login == "" {
		return Login{}, invalid(errors.New("name the login (its email)"))
	}
	// ParseFile includes the provider in its errors. Only pass known names.
	if !slices.Contains(Providers, provider) {
		return Login{}, invalid(errors.New("choose claude, codex or antigravity"))
	}
	c, err := ParseFile(provider, file)
	if err != nil {
		return Login{}, invalid(err)
	}
	if email := NormalizeLogin(c.Email); email != "" && email != login {
		return Login{}, enrollmentMismatch(email, login, c.AccessToken, c.RefreshToken, c.IDToken)
	}
	// a login the server cannot refresh would fail at its first refresh, within the hour
	if err := b.Endpoints.CanRefresh(provider); err != nil {
		return Login{}, invalid(err)
	}
	now := b.now().UTC()
	if c.ExpiresAt.IsZero() {
		c.ExpiresAt = now // unknown: refresh it at once
	}
	if provider == Claude && c.LoginExpiresAt.IsZero() {
		c.LoginExpiresAt = now.Add(claudeLoginLife)
	}
	if c.LastRefresh.IsZero() {
		c.LastRefresh = now
	}
	var l Login
	err = pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO broker_provider_logins (account_id, provider, login, sealed, access_expires_at, next_refresh_at, enrolled_at, updated_at)
			VALUES ($1, $2, $3, '\x00', $4, $4, $5, $5)
			ON CONFLICT (account_id, provider, login) DO UPDATE SET updated_at = EXCLUDED.updated_at
			RETURNING id::text`, account, provider, login, c.ExpiresAt, now).Scan(&id)
		if err != nil {
			return err
		}
		sealed, err := b.seal(c, id, account, provider, login)
		if err != nil {
			return err
		}
		next := nextRefresh(provider, now, c.ExpiresAt)
		if err := tx.QueryRow(ctx, `UPDATE broker_provider_logins SET sealed = $2, plan = $3, status = 'active', access_expires_at = $4,
			login_expires_at = $5, next_refresh_at = $6, refresh_failures = 0, last_error = '', enrolled_at = $7, enrolled_from = $8, updated_at = $7
			WHERE id = $1
			RETURNING `+loginColumns+``,
			id, sealed, c.SubscriptionType, c.ExpiresAt, nullTime(c.LoginExpiresAt), next, now, host).Scan(scanLogin(&l)...); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "broker_login.enroll",
			ObjectType: "broker_login",
			ObjectID:   l.ID,
			Summary:    map[string]any{"provider": l.Provider, "login": l.Login, "from": host},
		})
	})
	return l, err
}

// loginColumns must match scanLogin's targets one for one: every query that scans a Login selects them.
const loginColumns = `id::text, provider, login, plan, status, access_expires_at, login_expires_at, next_refresh_at, enabled, last_refreshed_at, last_error`

func scanLogin(l *Login) []any {
	return []any{&l.ID, &l.Provider, &l.Login, &l.Plan, &l.Status, &l.AccessExpiresAt, (*nullableTime)(&l.LoginExpiresAt),
		(*nullableTime)(&l.NextRefreshAt), &l.Enabled, (*nullableTime)(&l.LastRefreshedAt), &l.LastError}
}

func (b *Broker) seal(c Credential, id string, account int64, provider, login string) ([]byte, error) {
	plain, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return b.Box.Seal(plain, aad(id, account, provider, login))
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// open reads and opens one broker login's grant.
func (b *Broker) open(ctx context.Context, q querier, provider, login string, account int64) (Credential, error) {
	var id string
	var sealed []byte
	if err := q.QueryRow(ctx, `SELECT id::text, sealed FROM broker_provider_logins WHERE account_id = $1 AND provider = $2 AND login = $3`,
		account, provider, login).Scan(&id, &sealed); err != nil {
		return Credential{}, err
	}
	return b.openSealed(sealed, id, account, provider, login)
}

func (b *Broker) openSealed(sealed []byte, id string, account int64, provider, login string) (Credential, error) {
	return Open(b.Box, sealed, id, account, provider, login)
}

// Open opens a broker_provider_logins row's sealed grant (columns id, account_id, provider, login
// and sealed) without a Broker, for a reader such as the agent API gateway that uses access tokens
// and never refreshes them.
func Open(box *secretbox.Box, sealed []byte, id string, account int64, provider, login string) (Credential, error) {
	if box == nil {
		return Credential{}, ErrNotConfigured
	}
	plain, err := box.Open(sealed, aad(id, account, provider, login))
	if err != nil {
		return Credential{}, err
	}
	var c Credential
	if err := json.Unmarshal(plain, &c); err != nil {
		return Credential{}, secretbox.ErrOpen
	}
	return c, nil
}

// RefreshDue refreshes every broker login whose next refresh is due, one at a time and each under
// the broker's advisory lock, so no two server instances ever refresh at once: a rotating refresh
// token used twice ends the login. It returns how many it refreshed.
func (b *Broker) RefreshDue(ctx context.Context) (int, error) {
	if b.Box == nil {
		return 0, nil
	}
	rows, err := b.DB.Query(ctx, `SELECT id::text FROM broker_provider_logins WHERE next_refresh_at <= $1 AND status <> 'needs_enroll'
		ORDER BY next_refresh_at`, b.now())
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, id := range ids {
		ok, err := b.refreshOne(ctx, id)
		if err != nil {
			errs = append(errs, err)
		}
		if ok {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// refreshOne refreshes one login if it is still due once the lock is held (another instance may
// just have refreshed it). The provider's answer is stored in the same transaction.
func (b *Broker) refreshOne(ctx context.Context, id string) (bool, error) {
	refreshed := false
	err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		if err := lockLogin(ctx, tx, id); err != nil {
			return err
		}
		now := b.now().UTC()
		var account int64
		var provider, login string
		var sealed []byte
		var failures int
		// NO KEY: FOR UPDATE would block the gateway's rows that reference this login until the provider answers.
		err := tx.QueryRow(ctx, `SELECT account_id, provider, login, sealed, refresh_failures FROM broker_provider_logins
			WHERE id = $1 AND next_refresh_at <= $2 AND status <> 'needs_enroll' FOR NO KEY UPDATE`, id, now).
			Scan(&account, &provider, &login, &sealed, &failures)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		c, err := b.openSealed(sealed, id, account, provider, login)
		if err != nil {
			_, err2 := tx.Exec(ctx, `UPDATE broker_provider_logins SET status = 'needs_enroll', last_error = $2, next_refresh_at = NULL, updated_at = $3 WHERE id = $1`,
				id, err.Error(), now)
			return errors.Join(fmt.Errorf("broker %s %s: %w", provider, login, err), err2)
		}
		callCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		next, rerr := b.Endpoints.Refresh(callCtx, b.HTTP, provider, c, now)
		cancel()
		if rerr != nil {
			msg := rerr.Error()
			if errors.Is(rerr, ErrReenroll) {
				b.logf("broker: %s %s: %s", provider, login, msg)
				_, err := tx.Exec(ctx, `UPDATE broker_provider_logins SET status = 'needs_enroll', last_error = $2, refresh_failures = refresh_failures + 1,
					next_refresh_at = NULL, updated_at = $3 WHERE id = $1`, id, msg, now)
				if err == nil {
					err = recordRefresh(ctx, tx, id, account, now, msg, time.Time{})
				}
				return err
			}
			b.logf("broker: refresh %s %s: %s", provider, login, msg)
			_, err := tx.Exec(ctx, `UPDATE broker_provider_logins SET status = 'refresh_failing', last_error = $2, refresh_failures = $3,
				next_refresh_at = $4, updated_at = $5 WHERE id = $1`, id, msg, failures+1, now.Add(backoff(failures+1)), now)
			if err == nil {
				err = recordRefresh(ctx, tx, id, account, now, msg, time.Time{})
			}
			return err
		}
		sealedNext, err := b.seal(next, id, account, provider, login)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE broker_provider_logins SET sealed = $2, plan = coalesce(nullif($3, ''), plan), status = 'active',
			access_expires_at = $4, login_expires_at = coalesce($5, login_expires_at), next_refresh_at = $6, last_refreshed_at = $7,
			refresh_failures = 0, last_error = '', updated_at = $7 WHERE id = $1`,
			id, sealedNext, next.SubscriptionType, next.ExpiresAt, nullTime(next.LoginExpiresAt), nextRefresh(provider, now, next.ExpiresAt), now); err != nil {
			return err
		}
		refreshed = true
		return recordRefresh(ctx, tx, id, account, now, "", next.ExpiresAt)
	})
	if err != nil && refreshed {
		// The provider rotated the refresh token but the new one was not stored: this login must be
		// enrolled again. Say so loudly; there is no way to recover the token.
		b.logf("broker: refreshed login %s but could not store it: %v", id, err)
		refreshed = false
	}
	return refreshed, err
}

func recordRefresh(ctx context.Context, tx pgx.Tx, id string, account int64, at time.Time, errMsg string, exp time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO broker_refreshes (login_id, account_id, at, ok, error, access_expires_at) VALUES ($1, $2, $3, $4, $5, $6)`,
		id, account, at, errMsg == "", errMsg, nullTime(exp))
	return err
}

// backoff after the nth failed refresh in a row: 5 min, doubling, at most an hour.
func backoff(n int) time.Duration {
	d := 5 * time.Minute
	for i := 1; i < n && d < time.Hour; i++ {
		d *= 2
	}
	return min(d, time.Hour)
}

// Run joins metered logins to groups, refreshes due logins, expires leases and prunes refresh records every
// interval (default 1 minute), until ctx ends.
func (b *Broker) Run(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := workflow.JoinBrokerModelGroups(ctx, b.DB); err != nil && ctx.Err() == nil {
			b.logf("broker: join model groups: %v", err)
		}
		if _, err := b.RefreshDue(ctx); err != nil && ctx.Err() == nil {
			b.logf("broker: %v", err)
		}
		if _, err := b.RenewHosts(ctx); err != nil && ctx.Err() == nil {
			b.logf("broker: renew host leases: %v", err)
		}
		if _, err := b.ExpireLeases(ctx); err != nil && ctx.Err() == nil {
			b.logf("broker: expire leases: %v", err)
		}
		if err := b.pruneRefreshes(ctx); err != nil && ctx.Err() == nil {
			b.logf("broker: prune refreshes: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Lease is a devbox's lease of one broker login. File, from Sync, is the provider's credential
// file with the current access token and no refresh token.
type Lease struct {
	ID              string    `json:"id"`
	Provider        string    `json:"provider"`
	Login           string    `json:"login"`
	Plan            string    `json:"plan,omitempty"`
	Slot            int       `json:"slot,omitempty"`
	Active          bool      `json:"active,omitempty"`    // the login the devbox starts on
	NoDefault       bool      `json:"noDefault,omitempty"` // an explicit limit rules out the unscoped file
	ExpiresAt       time.Time `json:"expiresAt"`           // the lease's end
	AccessExpiresAt time.Time `json:"accessExpiresAt"`
	LoginExpiresAt  time.Time `json:"loginExpiresAt,omitzero"`
	File            []byte    `json:"file,omitempty"`
}

// Issue leases every usable broker login of the account to host until until (or extends its
// live leases to then). Claude logins get slots 1, 2, .... The Claude and the Codex login the
// devbox starts on are the ones the gateway would give a new session now (Quota): not cooling, with
// a live access token, and the highest pace over the reserve.
func (b *Broker) Issue(ctx context.Context, account int64, host string, until time.Time) ([]Lease, error) {
	var out []Lease
	err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		var err error
		out, err = b.issueTx(ctx, tx, account, host, until, nil)
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  b.now().UTC(),
			AccountID:  audit.AccountID(account),
			Action:     "broker_lease.issue",
			ObjectType: "broker_lease_host",
			ObjectID:   host,
			Summary:    map[string]any{"leases": len(out), "until": until.UTC()},
		})
	})
	return out, err
}

// issueTx is Issue in tx, for the providers given (nil: every provider). A live lease of a login
// that no longer qualifies (disabled, or its provider not taken) ends.
func (b *Broker) issueTx(ctx context.Context, tx pgx.Tx, account int64, host string, until time.Time, providers []string) ([]Lease, error) {
	var out []Lease
	err := func() error {
		var owned bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM host_keys WHERE host = $1 AND account_id = $2)`, host, account).Scan(&owned); err != nil {
			return err
		}
		if !owned {
			return ErrNotYours
		}
		now := b.now().UTC()
		if !until.After(now) {
			return invalid(errors.New("a lease must end in the future"))
		}
		rows, err := tx.Query(ctx, `SELECT l.id::text, l.provider, l.login,
				l.access_expires_at > $3 AND (st.cooling_until IS NULL OR st.cooling_until <= $3) AS ready,
				coalesce(st.last_headers, '{}'::jsonb), coalesce(st.headers_at, st.last_seen_at),f.limit_pct
			FROM broker_provider_logins l LEFT JOIN gateway_login_state st ON st.login_id = l.id
            LEFT JOIN plan_fees f ON f.account_id=l.account_id AND f.provider=l.provider AND f.login=l.login
			WHERE l.account_id = $1 AND l.status <> 'needs_enroll' AND l.enabled AND ($2::text[] IS NULL OR l.provider = ANY($2))
			ORDER BY array_position(ARRAY['claude','codex','antigravity'], l.provider), l.login`, account, providers, now)
		if err != nil {
			return err
		}
		type cand struct {
			id, provider, login string
			ready               bool // it could serve a request now
			headers             QuotaHeaders
		}
		cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
			var c cand
			var headers []byte
			var seen *time.Time
			if err := r.Scan(&c.id, &c.provider, &c.login, &c.ready, &headers, &seen, &c.headers.LimitPct); err != nil {
				return c, err
			}
			if seen != nil {
				c.headers.SeenAt = *seen
			}
			_ = json.Unmarshal(headers, &c.headers.Headers) // quota headers are strings; anything else is ignored
			return c, nil
		})
		if err != nil {
			return err
		}
		// A login already leased to the host keeps its slot; a new one takes the lowest free slot,
		// so a login that joins later never shares one. Only a host with no live lease of the
		// provider yet gets a starting pick: after that the devbox keeps its own active login.
		rows, err = tx.Query(ctx, `SELECT login_id::text, provider, coalesce(slot, 0) FROM devbox_credential_leases
			WHERE host = $1 AND revoked_at IS NULL AND (provider = 'codex' OR provider = 'claude' AND slot IS NOT NULL)`, host)
		if err != nil {
			return err
		}
		held := map[string]int{}
		used := map[int]bool{}
		started := map[string]bool{} // providers the host already holds
		for rows.Next() {
			var id, provider string
			var slot int
			if err := rows.Scan(&id, &provider, &slot); err != nil {
				rows.Close()
				return err
			}
			started[provider] = true
			if provider == Claude {
				held[id], used[slot] = slot, true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		best := map[string]int{} // the index in cands of the login to start on, for each provider new to the host
		for _, provider := range []string{Claude, Codex, Antigravity} {
			logins := map[string]QuotaHeaders{}
			limited := false
			for _, c := range cands {
				if c.provider == provider {
					h := c.headers
					limited = limited || h.LimitPct != nil
					h.AllGroups = true // the first file has no model yet
					logins[c.login] = h
				}
			}
			if len(logins) == 0 || started[provider] || (provider == Antigravity && !limited) {
				continue
			}
			// On the pool, not in tx: a failed statement would end the transaction, and the leases
			// must be issued whether or not usage_pace can be read.
			quotas, err := Quotas(ctx, b.DB, provider, logins, now, b.QuotaWait)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				b.logf("broker: read usage_pace, choosing %s's starting %s login by quota headers alone: %v", host, provider, err)
			}
			for i, c := range cands {
				if c.provider != provider || c.headers.LimitPct != nil && (err != nil || quotas[c.login].Spent()) {
					continue
				}
				j, ok := best[provider]
				if !ok || (c.ready && !cands[j].ready) || (c.ready == cands[j].ready && quotas[c.login].Compare(quotas[cands[j].login]) > 0) {
					best[provider] = i
				}
			}
		}
		for i, c := range cands {
			j, picked := best[c.provider]
			// Without an initial choice the devbox uses the first file.
			// Don't give it a capped fallback. Existing leases keep metering.
			if !started[c.provider] && !picked && c.headers.LimitPct != nil {
				continue
			}
			start := picked && i == j
			var s *int
			if c.provider == Claude {
				slot, ok := held[c.id]
				if !ok {
					for slot = 1; used[slot]; slot++ {
					}
					used[slot] = true
				}
				s = &slot
			}
			if _, err := tx.Exec(ctx, `INSERT INTO devbox_credential_leases (account_id, host, login_id, provider, login, slot, initially_active, issued_at, expires_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
				ON CONFLICT (host, login_id) WHERE revoked_at IS NULL DO UPDATE SET expires_at = EXCLUDED.expires_at`,
				account, host, c.id, c.provider, c.login, s, start, now, until); err != nil {
				return err
			}
		}
		// a login leased before but no longer qualifying (disabled, or a provider the host no longer
		// takes) ends now
		if _, err := tx.Exec(ctx, `UPDATE devbox_credential_leases d SET revoked_at = $3,
				revoke_reason = CASE WHEN l.enabled THEN 'policy' ELSE 'disabled' END
			FROM broker_provider_logins l
			WHERE l.id = d.login_id AND d.account_id = $1 AND d.host = $2 AND d.revoked_at IS NULL
			  AND (NOT l.enabled OR ($4::text[] IS NOT NULL AND NOT d.provider = ANY($4)))`, account, host, now, providers); err != nil {
			return err
		}
		out, err = b.leases(ctx, tx, account, host, now)
		return err
	}()
	return out, err
}

func (b *Broker) leases(ctx context.Context, tx pgx.Tx, account int64, host string, now time.Time) ([]Lease, error) {
	rows, err := tx.Query(ctx, `SELECT d.id::text, d.provider, d.login, l.plan, coalesce(d.slot, 0), d.initially_active, d.expires_at,
			l.access_expires_at, l.login_expires_at, f.limit_pct, st.last_headers, coalesce(st.headers_at,st.last_seen_at)
		FROM devbox_credential_leases d JOIN broker_provider_logins l ON l.id = d.login_id
        LEFT JOIN plan_fees f ON f.account_id=l.account_id AND f.provider=l.provider AND f.login=l.login
        LEFT JOIN gateway_login_state st ON st.login_id=l.id
		WHERE d.account_id = $1 AND d.host = $2 AND d.revoked_at IS NULL AND d.expires_at > $3 AND l.enabled
		ORDER BY array_position(ARRAY['claude','codex','antigravity'], d.provider), d.slot, d.initially_active DESC, d.login`, account, host, now)
	if err != nil {
		return nil, err
	}
	// Limits can change after issue. Keep the per-login leases for
	// metering, but never promote a capped one to the implicit default.
	limited := map[string]map[string]QuotaHeaders{}
	ls, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Lease, error) {
		var l Lease
		var raw []byte
		var seen *time.Time
		h := QuotaHeaders{AllGroups: true}
		err := r.Scan(&l.ID, &l.Provider, &l.Login, &l.Plan, &l.Slot, &l.Active, &l.ExpiresAt, &l.AccessExpiresAt, (*nullableTime)(&l.LoginExpiresAt), &h.LimitPct, &raw, &seen)
		if h.LimitPct != nil {
			if seen != nil {
				h.SeenAt = *seen
			}
			_ = json.Unmarshal(raw, &h.Headers)
			if limited[l.Provider] == nil {
				limited[l.Provider] = map[string]QuotaHeaders{}
			}
			limited[l.Provider][l.Login] = h
		}
		return l, err
	})
	if err != nil {
		return nil, err
	}
	for provider, logins := range limited {
		quotas, err := Quotas(ctx, b.DB, provider, logins, now, b.QuotaWait)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for i, l := range ls {
			if l.Provider == provider && logins[l.Login].LimitPct != nil && (err != nil || quotas[l.Login].Spent()) {
				ls[i].Active = false
				ls[i].NoDefault = true
			}
		}
	}
	// Older clients use the first file for Codex and Antigravity.
	slices.SortStableFunc(ls, func(a, b Lease) int {
		if a.NoDefault == b.NoDefault {
			return 0
		}
		if a.NoDefault {
			return 1
		}
		return -1
	})
	return ls, nil
}

// Sync is what host may hold now: each live lease with its access-token-only file. It never
// refreshes (only RefreshDue does); a revoked or expired lease is not in it, and the host wipes
// what it no longer gets.
func (b *Broker) Sync(ctx context.Context, account int64, host string) ([]Lease, error) {
	if b.Box == nil {
		return nil, ErrNotConfigured
	}
	var out []Lease
	err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		now := b.now().UTC()
		// a host the broker leases to on its own gets (or renews) its leases on its first sync
		if err := b.renewHostTx(ctx, tx, account, host, now); err != nil {
			return err
		}
		ls, err := b.leases(ctx, tx, account, host, now)
		if err != nil {
			return err
		}
		for _, l := range ls {
			var loginID string
			var sealed []byte
			if err := tx.QueryRow(ctx, `SELECT l.id::text, l.sealed FROM devbox_credential_leases d JOIN broker_provider_logins l ON l.id = d.login_id
				WHERE d.id = $1`, l.ID).Scan(&loginID, &sealed); err != nil {
				return err
			}
			c, err := b.openSealed(sealed, loginID, account, l.Provider, l.Login)
			if err != nil {
				return fmt.Errorf("broker %s %s: %w", l.Provider, l.Login, err)
			}
			if l.File, err = LeaseFile(l.Provider, c); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE devbox_credential_leases SET last_synced_at = $2, synced_access_expires_at = $3, syncs = syncs + 1 WHERE id = $1`,
				l.ID, now, c.ExpiresAt); err != nil {
				return err
			}
			out = append(out, l)
		}
		return nil
	})
	return out, err
}

// RevokeReasons are why a lease ends early by request (disabled and policy are the broker's own).
var RevokeReasons = []string{"teardown", "manual"}

// Revoke ends every live lease of host: at teardown, or by hand. The host's next sync gets
// nothing and wipes its credential files. It returns how many it ended.
func (b *Broker) Revoke(ctx context.Context, account int64, host, reason string) (int, error) {
	if !slices.Contains(RevokeReasons, reason) {
		return 0, invalid(fmt.Errorf("revoke reason %q: want teardown or manual", reason))
	}
	var n int
	now := b.now().UTC()
	err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE devbox_credential_leases SET revoked_at = $4, revoke_reason = $3
			WHERE account_id = $1 AND host = $2 AND revoked_at IS NULL`, account, host, reason, now)
		if err != nil {
			return err
		}
		n = int(tag.RowsAffected())
		if n == 0 {
			return nil
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "broker_lease.revoke_host",
			ObjectType: "broker_lease_host",
			ObjectID:   host,
			Summary:    map[string]any{"host": host, "reason": reason, "revoked_leases": n},
		})
	})
	return n, err
}

func (b *Broker) pruneRefreshes(ctx context.Context) error {
	before := b.now().UTC().Add(-90 * 24 * time.Hour)
	return pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		_, err := audit.PruneTx(ctx, tx, "server_cleanup.prune_broker_refreshes", map[string]any{"older_than": before},
			map[string]string{"broker_refreshes": `DELETE FROM broker_refreshes WHERE at < $1 RETURNING account_id`}, before)
		return err
	})
}

// ExpireLeases ends every lease past its end.
func (b *Broker) ExpireLeases(ctx context.Context) (int, error) {
	now := b.now().UTC()
	tag, err := b.DB.Exec(ctx, `UPDATE devbox_credential_leases SET revoked_at = $1, revoke_reason = 'expired'
		WHERE revoked_at IS NULL AND expires_at <= $1`, now)
	return int(tag.RowsAffected()), err
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// nullableTime scans a NULL timestamptz as the zero time.
type nullableTime time.Time

func (n *nullableTime) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*n = nullableTime(time.Time{})
	case time.Time:
		*n = nullableTime(v)
	default:
		return fmt.Errorf("cannot scan %T as a time", src)
	}
	return nil
}
