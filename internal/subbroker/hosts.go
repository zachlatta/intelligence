package subbroker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/pdwtokens"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// ErrNoLogin: no such broker login in the account.
var ErrNoLogin = errors.New("no such broker login in this account")

// ErrNoLease: no such live lease in the account.
var ErrNoLease = errors.New("no such live lease in this account")

// Host kinds the broker leases to on its own.
const (
	KindHost   = "host"   // a long-lived host, added by hand from the Plans page
	KindDevbox = "devbox" // an ephemeral devbox, added when it turns ready
)

// DefaultHostProviders are what a long-lived host takes by default: not Antigravity, whose Google
// refresh token does not rotate, so a trusted host keeps its own grant. A running agy does not
// reload a leased file: once the token it read runs out (an hour) it tries to renew it with the
// lease's empty refresh token and fails the turn ("[System Error] Antigravity authentication
// failed", every 12 to 24 minutes after a broker refresh on 2026-12-04); its next turn works.
// internal/interrupt and login recovery resume it. A devbox takes every provider.
var DefaultHostProviders = []string{Claude, Codex}

// LeaseHost is a host the broker leases to on its own (broker_lease_hosts), renewing each lease
// before it ends.
type LeaseHost struct {
	Host       string   `json:"host"`
	Kind       string   `json:"kind"`
	Providers  []string `json:"providers"`
	LeaseHours int      `json:"leaseHours"`
	Enabled    bool     `json:"enabled"`
	// PDW: the host also gets read-only PDW access (internal/pdwtokens). Always on for a
	// devbox; off by default for a long-lived host, which keeps its own pdw login. Nil in a
	// request keeps the host's current setting; an answer always sets it.
	PDW       *bool     `json:"pdw"`
	UpdatedAt time.Time `json:"updatedAt,omitzero"`
}

func (b *Broker) loginByID(ctx context.Context, q querier, account int64, id string) (Login, error) {
	var l Login
	err := q.QueryRow(ctx, `SELECT `+loginColumns+` FROM broker_provider_logins WHERE account_id = $1 AND id::text = $2`, account, id).
		Scan(scanLogin(&l)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return l, ErrNoLogin
	}
	return l, err
}

// SetEnabled turns a broker login on or off. Off, it is leased to no host (its live leases end at
// once, so each host wipes its files on its next sync) but keeps refreshing, so turning it back on
// needs no new sign-in.
func (b *Broker) SetEnabled(ctx context.Context, account int64, id string, enabled bool) (Login, error) {
	var l Login
	err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		now := b.now().UTC()
		var before bool
		err := tx.QueryRow(ctx, `SELECT enabled FROM broker_provider_logins WHERE account_id = $1 AND id::text = $2 FOR UPDATE`, account, id).Scan(&before)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoLogin
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE broker_provider_logins SET enabled = $3, updated_at = $4 WHERE account_id = $1 AND id::text = $2`,
			account, id, enabled, now); err != nil {
			return err
		}
		var revokedLeases int64
		if !enabled {
			tag, err := tx.Exec(ctx, `UPDATE devbox_credential_leases SET revoked_at = $3, revoke_reason = 'disabled'
				WHERE account_id = $1 AND login_id::text = $2 AND revoked_at IS NULL`, account, id, now)
			if err != nil {
				return err
			}
			revokedLeases = tag.RowsAffected()
		}
		l, err = b.loginByID(ctx, tx, account, id)
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "broker_login.set_enabled",
			ObjectType: "broker_login",
			ObjectID:   l.ID,
			Summary: map[string]any{
				"provider":       l.Provider,
				"login":          l.Login,
				"before":         before,
				"after":          enabled,
				"revoked_leases": revokedLeases,
			},
		})
	})
	return l, err
}

// Remove deletes a broker login with its leases and refresh records. Each host that held it wipes
// its files on its next sync. The provider's grant is not revoked: sign it out at the provider.
func (b *Broker) Remove(ctx context.Context, account int64, id string) error {
	return pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		if err := workflow.LockModelGroups(ctx, tx, account); err != nil {
			return err
		}
		var provider, login string
		var leases, refreshes int64 // they go with it
		err := tx.QueryRow(ctx, `DELETE FROM broker_provider_logins l WHERE account_id = $1 AND id::text = $2 RETURNING provider, login,
			(SELECT count(*) FROM devbox_credential_leases d WHERE d.login_id = l.id), (SELECT count(*) FROM broker_refreshes r WHERE r.login_id = l.id)`, account, id).
			Scan(&provider, &login, &leases, &refreshes)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoLogin
		}
		if err != nil {
			return err
		}
		if err := workflow.RemoveBrokerModelMembers(ctx, tx, account, provider, login); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:     b.now().UTC(),
			AccountID:     audit.AccountID(account),
			Action:        "broker_login.remove",
			ObjectType:    "broker_login",
			ObjectID:      id,
			Summary:       map[string]any{"provider": provider, "login": login},
			DeletedCounts: map[string]int64{"broker_provider_logins": 1, "devbox_credential_leases": leases, "broker_refreshes": refreshes},
		})
	})
}

// RefreshNow refreshes a login at once, under the broker's lock like every refresh, and returns
// it as it stands after. A refresh the provider refuses or that fails is an error (and recorded).
func (b *Broker) RefreshNow(ctx context.Context, account int64, id string) (Login, error) {
	if b.Box == nil {
		return Login{}, ErrNotConfigured
	}
	l, err := b.loginByID(ctx, b.DB, account, id)
	if err != nil {
		return l, err
	}
	if l.Status == "needs_enroll" {
		return l, invalid(fmt.Errorf("%s %s needs a new sign-in: the provider refused its grant", l.Provider, l.Login))
	}
	if _, err := b.DB.Exec(ctx, `UPDATE broker_provider_logins SET next_refresh_at = $2 WHERE id::text = $1 AND status <> 'needs_enroll'`,
		id, b.now().UTC()); err != nil {
		return l, err
	}
	if _, err := b.refreshOne(ctx, l.ID); err != nil {
		return l, err
	}
	if l, err = b.loginByID(ctx, b.DB, account, id); err != nil {
		return l, err
	}
	if l.LastError != "" {
		return l, invalid(fmt.Errorf("%s %s: %s", l.Provider, l.Login, l.LastError))
	}
	return l, nil
}

// RefreshIfStale refreshes a login at once if held, an access token a caller was given, is still
// the login's current one: the gateway asks when a provider answers 401 to it. The check and the
// refresh run under the broker's advisory lock, as every refresh does, so callers racing on the same
// rejected token refresh it once, and a token already replaced is not refreshed again (false: read
// the login again). The broker stays the only refresher; the caller never sees a refresh token.
func (b *Broker) RefreshIfStale(ctx context.Context, account int64, id, held string) (bool, error) {
	if b.Box == nil {
		return false, ErrNotConfigured
	}
	stale := false
	err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		if err := lockLogin(ctx, tx, id); err != nil {
			return err
		}
		var provider, login, status string
		var sealed []byte
		err := tx.QueryRow(ctx, `SELECT provider, login, status, sealed FROM broker_provider_logins
			WHERE id::text = $1 AND account_id = $2 FOR UPDATE`, id, account).Scan(&provider, &login, &status, &sealed)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoLogin
		}
		if err != nil {
			return err
		}
		if status == "needs_enroll" {
			return invalid(fmt.Errorf("%s %s needs a new sign-in: the provider refused its grant", provider, login))
		}
		c, err := b.openSealed(sealed, id, account, provider, login)
		if err != nil {
			return fmt.Errorf("broker %s %s: %w", provider, login, err)
		}
		if c.AccessToken != held {
			return nil
		}
		stale = true
		_, err = tx.Exec(ctx, `UPDATE broker_provider_logins SET next_refresh_at = $2 WHERE id::text = $1`, id, b.now().UTC())
		return err
	})
	if err != nil || !stale {
		return false, err
	}
	// The lock is taken again: if another instance refreshed meanwhile, the login is no longer due.
	return b.refreshOne(ctx, id)
}

// RevokeLease ends one live lease by hand.
func (b *Broker) RevokeLease(ctx context.Context, account int64, id string) error {
	now := b.now().UTC()
	return pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		var host, provider, login string
		err := tx.QueryRow(ctx, `UPDATE devbox_credential_leases SET revoked_at = $3, revoke_reason = 'manual'
			WHERE account_id = $1 AND id::text = $2 AND revoked_at IS NULL
			RETURNING host, provider, login`, account, id, now).Scan(&host, &provider, &login)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoLease
		}
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "broker_lease.revoke",
			ObjectType: "broker_lease",
			ObjectID:   id,
			Summary:    map[string]any{"host": host, "provider": provider, "login": login, "reason": "manual"},
		})
	})
}

func validProviders(ps []string) error {
	for _, p := range ps {
		if !slices.Contains(Providers, p) {
			return invalid(fmt.Errorf("provider %q: want claude, codex or antigravity", p))
		}
	}
	return nil
}

// SetLeaseHost makes h.Host one the broker leases to on its own (or changes how), and leases to
// it at once. Defaults for a new host: kind host, DefaultHostProviders (every provider for a
// devbox), 24-hour leases, enabled, no PDW access (always on for a devbox). For a host already
// there, nil Providers and nil PDW keep what it has, so a caller that sets one (the Credentials
// page sends only providers) never resets the other. The host must be the account's; a host never adds itself (this is a signed-in
// write, or the devbox reconciler's).
func (b *Broker) SetLeaseHost(ctx context.Context, account int64, h LeaseHost) (LeaseHost, error) {
	if h.Kind == "" {
		h.Kind = KindHost
	}
	if h.Kind != KindHost && h.Kind != KindDevbox {
		return h, invalid(fmt.Errorf("kind %q: want host or devbox", h.Kind))
	}
	keepProviders := h.Providers == nil
	if keepProviders {
		h.Providers = DefaultHostProviders
		if h.Kind == KindDevbox {
			h.Providers = Providers
		}
	}
	if err := validProviders(h.Providers); err != nil {
		return h, err
	}
	if h.LeaseHours == 0 {
		h.LeaseHours = 24
	}
	if h.Kind == KindDevbox {
		on := true
		h.PDW = &on
	}
	if h.LeaseHours < 1 || h.LeaseHours > 24 {
		return h, invalid(errors.New("leaseHours: want 1 to 24"))
	}
	err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		var owned bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM host_keys WHERE host = $1 AND account_id = $2)`, h.Host, account).Scan(&owned); err != nil {
			return err
		}
		if !owned {
			return ErrNotYours
		}
		var (
			hadBefore bool
			prevProvs []string
			prevHours int
			prevPDW   bool
		)
		if err := tx.QueryRow(ctx, `SELECT providers, lease_hours, pdw FROM broker_lease_hosts WHERE account_id = $1 AND host = $2 FOR UPDATE`, account, h.Host).
			Scan(&prevProvs, &prevHours, &prevPDW); err == nil {
			hadBefore = true
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		now := b.now().UTC()
		h.UpdatedAt = now
		var pdw bool
		if err := tx.QueryRow(ctx, `INSERT INTO broker_lease_hosts (account_id, host, kind, providers, lease_hours, enabled, pdw, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, true, coalesce($7::boolean, false), $6, $6)
			ON CONFLICT (account_id, host) DO UPDATE SET kind = EXCLUDED.kind,
				providers = CASE WHEN $8::boolean THEN broker_lease_hosts.providers ELSE EXCLUDED.providers END,
				lease_hours = EXCLUDED.lease_hours, enabled = true,
				pdw = coalesce($7::boolean, broker_lease_hosts.pdw), updated_at = EXCLUDED.updated_at
			RETURNING providers, pdw`,
			account, h.Host, h.Kind, h.Providers, h.LeaseHours, now, h.PDW, keepProviders).Scan(&h.Providers, &pdw); err != nil {
			return err
		}
		h.PDW = &pdw
		h.Enabled = true
		if err := b.renewHostTx(ctx, tx, account, h.Host, now); err != nil {
			return err
		}
		summary := map[string]any{
			"host": h.Host,
			"kind": h.Kind,
			"after": map[string]any{
				"providers":   h.Providers,
				"lease_hours": h.LeaseHours,
				"pdw":         pdw,
			},
		}
		if hadBefore {
			summary["before"] = map[string]any{
				"providers":   prevProvs,
				"lease_hours": prevHours,
				"pdw":         prevPDW,
			}
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "broker_lease_host.set",
			ObjectType: "broker_lease_host",
			ObjectID:   h.Host,
			Summary:    summary,
		})
	})
	return h, err
}

// RemoveLeaseHost stops leasing to host on its own and ends its live leases and PDW token
// ('policy').
func (b *Broker) RemoveLeaseHost(ctx context.Context, account int64, host string) error {
	return pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		hostTag, err := tx.Exec(ctx, `DELETE FROM broker_lease_hosts WHERE account_id = $1 AND host = $2`, account, host)
		if err != nil {
			return err
		}
		now := b.now().UTC()
		leaseTag, err := tx.Exec(ctx, `UPDATE devbox_credential_leases SET revoked_at = $3, revoke_reason = 'policy'
			WHERE account_id = $1 AND host = $2 AND revoked_at IS NULL`, account, host, now)
		if err != nil {
			return err
		}
		pdwTag, err := tx.Exec(ctx, `UPDATE credentials SET revoked_at = $3, revoke_reason = 'policy'
			WHERE account_id = $1 AND host = $2 AND kind = 'host_pdw' AND revoked_at IS NULL`, account, host, now)
		if err != nil {
			return err
		}
		if hostTag.RowsAffected() == 0 && leaseTag.RowsAffected() == 0 && pdwTag.RowsAffected() == 0 {
			return nil
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(account),
			Action:     "broker_lease_host.remove",
			ObjectType: "broker_lease_host",
			ObjectID:   host,
			Summary: map[string]any{
				"host":           host,
				"revoked_leases": leaseTag.RowsAffected(),
				"revoked_pdw":    pdwTag.RowsAffected(),
			},
			DeletedCounts: map[string]int64{"broker_lease_hosts": hostTag.RowsAffected()},
		})
	})
}

// renewHostTx leases host its providers' logins if the broker leases to it on its own: a new
// lease for a login it lacks, and a lease past half its life extended to a full one. A host not
// in broker_lease_hosts (or whose key is gone) is left as it is. An archived host (hosts.archived_at)
// takes no new work, so its live leases end (policy) and none is renewed; its broker_lease_hosts
// row stays, so unarchiving it leases it again.
func (b *Broker) renewHostTx(ctx context.Context, tx pgx.Tx, account int64, host string, now time.Time) error {
	var archived bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hosts WHERE name = $1 AND archived_at IS NOT NULL)`, host).Scan(&archived); err != nil {
		return err
	}
	if archived {
		_, err := tx.Exec(ctx, `UPDATE devbox_credential_leases SET revoked_at = $3, revoke_reason = 'policy'
			WHERE account_id = $1 AND host = $2 AND revoked_at IS NULL`, account, host, now)
		return err
	}
	var providers []string
	var hours int
	err := tx.QueryRow(ctx, `SELECT h.providers, h.lease_hours FROM broker_lease_hosts h
		WHERE h.account_id = $1 AND h.host = $2 AND h.enabled
		  AND EXISTS (SELECT 1 FROM host_keys k WHERE k.host = h.host AND k.account_id = h.account_id)`, account, host).Scan(&providers, &hours)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if providers == nil {
		providers = []string{}
	}
	life := time.Duration(hours) * time.Hour
	var due bool
	if err := tx.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM broker_provider_logins l
				WHERE l.account_id = $1 AND l.enabled AND l.status <> 'needs_enroll' AND l.provider = ANY($3)
				  AND NOT EXISTS (SELECT 1 FROM devbox_credential_leases d WHERE d.login_id = l.id AND d.host = $2
				                  AND d.revoked_at IS NULL AND d.expires_at > $4::timestamptz + $5::float8 * interval '1 second'))
			OR EXISTS (SELECT 1 FROM devbox_credential_leases d JOIN broker_provider_logins l ON l.id = d.login_id
				WHERE d.account_id = $1 AND d.host = $2 AND d.revoked_at IS NULL
				  AND (NOT l.enabled OR NOT d.provider = ANY($3)))`,
		account, host, providers, now, (life / 2).Seconds()).Scan(&due); err != nil {
		return err
	}
	if !due {
		return nil
	}
	_, err = b.issueTx(ctx, tx, account, host, now.Add(life), providers)
	return err
}

// RenewHosts renews the leases of every host the broker leases to on its own; Run calls it every
// minute. It returns how many hosts it looked at.
func (b *Broker) RenewHosts(ctx context.Context) (int, error) {
	rows, err := b.DB.Query(ctx, `SELECT account_id, host FROM broker_lease_hosts WHERE enabled ORDER BY account_id, host`)
	if err != nil {
		return 0, err
	}
	type ah struct {
		account int64
		host    string
	}
	hs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ah, error) {
		var x ah
		return x, r.Scan(&x.account, &x.host)
	})
	if err != nil {
		return 0, err
	}
	var errs []error
	for _, h := range hs {
		errs = append(errs, pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
			return b.renewHostTx(ctx, tx, h.account, h.host, b.now().UTC())
		}))
	}
	return len(hs), errors.Join(errs...)
}

// EnableDevboxTx makes a devbox that just turned ready one the broker leases every provider to on
// its own, with read-only PDW access (internal/pdwtokens); its first lease sync (within a
// minute) gets them. In the reconciler's transaction.
func EnableDevboxTx(ctx context.Context, tx pgx.Tx, account int64, host string, now time.Time) error {
	return EnableDevboxProvidersTx(ctx, tx, account, host, Providers, now)
}

// EnableDevboxProvidersTx is EnableDevboxTx for a specific provider subset (possibly empty when
// every provider runs through Intelligence's gateway, keeping read-only PDW access enabled).
func EnableDevboxProvidersTx(ctx context.Context, tx pgx.Tx, account int64, host string, providers []string, now time.Time) error {
	if providers == nil {
		providers = []string{}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO broker_lease_hosts (account_id, host, kind, providers, lease_hours, enabled, pdw, created_at, updated_at)
		VALUES ($1, $2, 'devbox', $3, 24, true, true, $4, $4)
		ON CONFLICT (account_id, host) DO UPDATE SET kind = 'devbox', providers = EXCLUDED.providers, enabled = true, pdw = true, updated_at = EXCLUDED.updated_at`,
		account, host, providers, now); err != nil {
		return err
	}
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(account), Action: "broker_lease_host.set", ObjectType: "broker_lease_host", ObjectID: host,
		Summary: map[string]any{"kind": "devbox", "after": map[string]any{"providers": providers, "lease_hours": 24, "pdw": true}},
	})
}

// RevokeHostTx ends every live lease of host and its PDW token and stops leasing to it (a devbox's
// teardown), in the caller's transaction. The host's next sync (if it still has a key) wipes its
// files; the PDW token sweep (pdwtokens.Issuer) revokes the token in PDW. It returns how many
// leases it ended.
func RevokeHostTx(ctx context.Context, tx pgx.Tx, host, reason string, now time.Time) (int, error) {
	if !slices.Contains(RevokeReasons, reason) {
		return 0, invalid(fmt.Errorf("revoke reason %q: want teardown or manual", reason))
	}
	rows, err := tx.Query(ctx, `DELETE FROM broker_lease_hosts WHERE host = $1 RETURNING account_id`, host)
	if err != nil {
		return 0, err
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	for _, account := range accounts {
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt: now, AccountID: audit.AccountID(account), Action: "broker_lease_host.remove", ObjectType: "broker_lease_host", ObjectID: host,
			Summary:       map[string]any{"reason": reason},
			DeletedCounts: map[string]int64{"broker_lease_hosts": 1},
		}); err != nil {
			return 0, err
		}
	}
	tag, err := tx.Exec(ctx, `UPDATE devbox_credential_leases SET revoked_at = $3, revoke_reason = $2
		WHERE host = $1 AND revoked_at IS NULL`, host, reason, now)
	if err != nil {
		return 0, err
	}
	if _, err := pdwtokens.RevokeHostTx(ctx, tx, host, reason, now); err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}
