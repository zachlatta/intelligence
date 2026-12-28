// Package gatewayauth verifies igt_ gateway tokens for the gateway: verify(igt_) → who may call
// which providers and routes, from which host, within what budget.
//
// Grants are cached in memory, keyed by the token's SHA-256, so a busy run costs one lookup.
// The cache is trusted only while a LISTEN run_credential_revoked connection is up: every
// revocation, suspension or deletion of a run credential or a derived credential notifies it (the
// triggers in the run-credential migrations), and the matching grants are dropped at once, so a
// revocation reaches the gateway in well under a second rather than on a TTL. While not listening
// (before Run connects, or after the connection drops) every Verify reads the database.
package gatewayauth

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// Channel is the NOTIFY channel revocations arrive on.
const Channel = "run_credential_revoked"

// Refusals. None carries the token.
var (
	ErrInvalid   = errors.New("gateway token not recognised")
	ErrRevoked   = errors.New("gateway token revoked")
	ErrExpired   = errors.New("gateway token expired")
	ErrWrongHost = errors.New("gateway token used from another host")
)

// Grant is what a verified gateway token allows.
type Grant struct {
	CredentialID    string // the derived_credentials row
	RunCredentialID string // "": host-scoped or Paseo bot turn
	AccountID       int64
	RunID           string // "" for a host-scoped, bot-turn or train token
	TrainID         string // "" when not a container merge train
	BotID           string // "" when not a bot turn
	BotTurnID       string // "" when not a bot turn
	RoutineID       string // "" when not a routine bot turn
	Host            string
	Providers       []string
	Routes          []string
	BudgetUSD       *float64 // nil: no budget set
	// CapTokens is the most tokens the token's scope may use through the gateway: the whole run
	// for a run's token, the token itself otherwise (no run). Zero: no cap.
	CapTokens int64
	ExpiresAt time.Time
}

// AllowsProvider is exact: "claude" does not allow "claude-code".
func (g Grant) AllowsProvider(provider string) bool { return contains(g.Providers, provider) }

// AllowsRoute matches a route name exactly: "pdw" does not allow "pdw-admin" or a path under it.
func (g Grant) AllowsRoute(route string) bool { return contains(g.Routes, route) }

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

type entry struct {
	g     Grant
	until time.Time // the earliest of the cache TTL and the grant's own expiry
}

// Verifier checks gateway tokens against derived_credentials, as the database owner.
type Verifier struct {
	DB       *pgxpool.Pool
	CacheTTL time.Duration    // zero: 30 s; bounds how long a heartbeat-driven idle expiry can lag
	Now      func() time.Time // nil: time.Now
	// OnCut, if set, is called with a gateway token's id when a hard revoke asks for its streams
	// in flight to be cut (NOTIFY run_credential_revoked 'cut:<id>'). It must not block.
	OnCut func(credentialID string)
	Logf  func(format string, args ...any)

	mu                  sync.Mutex
	cache               map[[32]byte]entry
	epoch               uint64 // bumped by every eviction, so a lookup racing one is not cached
	listening           atomic.Bool
	lookups             atomic.Int64 // database reads, for tests
	legacyTrainLogged   atomic.Bool
	legacyBotTurnLogged atomic.Bool
}

func (v *Verifier) logf(format string, args ...any) {
	if v.Logf != nil {
		v.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func (v *Verifier) ttl() time.Duration {
	if v.CacheTTL > 0 {
		return v.CacheTTL
	}
	return 30 * time.Second
}

// Verify checks tok, presented from host (the tailnet source the gateway resolved), and returns
// its grant.
func (v *Verifier) Verify(ctx context.Context, tok, host string) (Grant, error) {
	hash, ok := runcreds.HashGatewayToken(tok)
	if !ok {
		return Grant{}, ErrInvalid
	}
	var key [32]byte
	copy(key[:], hash)
	now := v.now()
	if v.listening.Load() {
		v.mu.Lock()
		e, hit := v.cache[key]
		if hit && now.After(e.until) {
			delete(v.cache, key)
			hit = false
		}
		v.mu.Unlock()
		if hit {
			return checkHost(e.g, host)
		}
	}
	v.mu.Lock()
	epoch := v.epoch
	v.mu.Unlock()
	g, until, err := v.lookup(ctx, hash, now)
	if err != nil {
		return Grant{}, err
	}
	if v.listening.Load() {
		v.mu.Lock()
		if v.epoch == epoch {
			if v.cache == nil {
				v.cache = map[[32]byte]entry{}
			}
			if t := now.Add(v.ttl()); t.Before(until) {
				until = t
			}
			v.cache[key] = entry{g: g, until: until}
		}
		v.mu.Unlock()
	}
	return checkHost(g, host)
}

func checkHost(g Grant, host string) (Grant, error) {
	if host == "" || host != g.Host {
		return Grant{}, ErrWrongHost
	}
	return g, nil
}

// lookup reads the token's grant, and until when it holds without another look: the token's
// expiry, its root's hard expiry and its root's idle deadline. When the gateway deploys before the
// server adds run_credentials.train_id or derived_credentials.bot_turn_id, it falls back to the
// pre-migration queries (logged once) so live tokens keep working until the server migrates.
func (v *Verifier) lookup(ctx context.Context, hash []byte, now time.Time) (Grant, time.Time, error) {
	v.lookups.Add(1)
	var (
		g                         Grant
		expires, rootHard, idleAt *time.Time
		revoked, rootDead         bool
	)
	err := v.DB.QueryRow(ctx, `SELECT d.id::text, coalesce(d.run_credential_id::text, ''), d.account_id,
			coalesce(r.run_id::text, ''), coalesce(r.train_id::text, ''),
			coalesce(bt.bot_id::text, ''), coalesce(bt.id::text, ''), coalesce(bt.routine_id::text, ''),
			d.host, d.providers, d.routes,
			d.budget_usd::float8, coalesce(d.cap_tokens, 0), d.expires_at, d.revoked_at IS NOT NULL,
			coalesce(r.revoked_at IS NOT NULL OR r.suspended_at IS NOT NULL, false),
			r.hard_expires_at, coalesce(r.last_used_at, r.created_at) + r.idle_timeout
		FROM derived_credentials d
		LEFT JOIN run_credentials r ON r.id = d.run_credential_id
		LEFT JOIN bot_turns bt ON bt.id = coalesce(r.bot_turn_id, d.bot_turn_id)
		WHERE d.token_hash = $1 AND d.kind = 'gateway'`, hash).
		Scan(&g.CredentialID, &g.RunCredentialID, &g.AccountID, &g.RunID, &g.TrainID,
			&g.BotID, &g.BotTurnID, &g.RoutineID,
			&g.Host, &g.Providers, &g.Routes,
			&g.BudgetUSD, &g.CapTokens, &expires, &revoked, &rootDead, &rootHard, &idleAt)
	if missingColumn(err, "train_id") {
		if v.legacyTrainLogged.CompareAndSwap(false, true) {
			v.logf("gatewayauth: run_credentials has no train_id column yet; verifying tokens without train attribution until the server migrates")
		}
		err = v.DB.QueryRow(ctx, `SELECT d.id::text, coalesce(d.run_credential_id::text, ''), d.account_id,
				coalesce(r.run_id::text, ''), coalesce(bt.bot_id::text, ''), coalesce(bt.id::text, ''), coalesce(bt.routine_id::text, ''),
				d.host, d.providers, d.routes,
				d.budget_usd::float8, coalesce(d.cap_tokens, 0), d.expires_at, d.revoked_at IS NOT NULL,
				coalesce(r.revoked_at IS NOT NULL OR r.suspended_at IS NOT NULL, false),
				r.hard_expires_at, coalesce(r.last_used_at, r.created_at) + r.idle_timeout
			FROM derived_credentials d
			LEFT JOIN run_credentials r ON r.id = d.run_credential_id
			LEFT JOIN bot_turns bt ON bt.id = coalesce(r.bot_turn_id, d.bot_turn_id)
			WHERE d.token_hash = $1 AND d.kind = 'gateway'`, hash).
			Scan(&g.CredentialID, &g.RunCredentialID, &g.AccountID, &g.RunID, &g.BotID, &g.BotTurnID, &g.RoutineID,
				&g.Host, &g.Providers, &g.Routes,
				&g.BudgetUSD, &g.CapTokens, &expires, &revoked, &rootDead, &rootHard, &idleAt)
	}
	if missingColumn(err, "bot_turn_id") {
		if v.legacyBotTurnLogged.CompareAndSwap(false, true) {
			v.logf("gatewayauth: derived_credentials has no bot_turn_id column yet; verifying tokens without bot attribution until the server migrates")
		}
		err = v.DB.QueryRow(ctx, `SELECT d.id::text, coalesce(d.run_credential_id::text, ''), d.account_id,
				coalesce(r.run_id::text, ''), d.host, d.providers, d.routes,
				d.budget_usd::float8, coalesce(d.cap_tokens, 0), d.expires_at, d.revoked_at IS NOT NULL,
				coalesce(r.revoked_at IS NOT NULL OR r.suspended_at IS NOT NULL, false),
				r.hard_expires_at, coalesce(r.last_used_at, r.created_at) + r.idle_timeout
			FROM derived_credentials d
			LEFT JOIN run_credentials r ON r.id = d.run_credential_id
			WHERE d.token_hash = $1 AND d.kind = 'gateway'`, hash).
			Scan(&g.CredentialID, &g.RunCredentialID, &g.AccountID, &g.RunID,
				&g.Host, &g.Providers, &g.Routes,
				&g.BudgetUSD, &g.CapTokens, &expires, &revoked, &rootDead, &rootHard, &idleAt)
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Grant{}, time.Time{}, ErrInvalid
	case err != nil:
		return Grant{}, time.Time{}, err
	case revoked, rootDead:
		return Grant{}, time.Time{}, ErrRevoked
	}
	until := time.Time{}
	for _, t := range []*time.Time{expires, rootHard, idleAt} {
		if t != nil && (until.IsZero() || t.Before(until)) {
			until = *t
		}
	}
	if until.IsZero() {
		// A gateway token always has an expiry or a root; anything else is refused.
		return Grant{}, time.Time{}, ErrInvalid
	}
	if !now.Before(until) {
		return Grant{}, time.Time{}, ErrExpired
	}
	if expires != nil {
		g.ExpiresAt = *expires
	} else if rootHard != nil {
		g.ExpiresAt = *rootHard
	}
	return g, until, nil
}

func missingColumn(err error, col string) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "42703" && strings.Contains(pg.Message, col)
}

// Run listens for revocations until ctx ends, reconnecting after a dropped connection. Until it
// is listening, and whenever the connection drops, the cache is emptied and bypassed.
func (v *Verifier) Run(ctx context.Context) error {
	for {
		err := v.listen(ctx)
		v.listening.Store(false)
		v.flush()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = err // the gateway logs its own health; keep trying
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// Listening reports whether revocations are arriving, so cached grants are in use.
func (v *Verifier) Listening() bool { return v.listening.Load() }

func (v *Verifier) listen(ctx context.Context) error {
	pc, err := v.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	// The connection keeps its LISTEN: it never goes back to the pool.
	conn := pc.Hijack()
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+Channel); err != nil {
		return err
	}
	// Anything cached before now may have missed a revocation.
	v.flush()
	v.listening.Store(true)
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		v.evict(n.Payload)
	}
}

// evict drops the grants a notification names: 'rc:<id>' a root (and so every token derived from
// it), 'dc:<id>' one token, 'cut:<id>' one token whose streams in flight are to be cut (OnCut).
// Anything else empties the cache.
func (v *Verifier) evict(payload string) {
	kind, id, ok := strings.Cut(payload, ":")
	v.mu.Lock()
	v.epoch++
	if !ok || id == "" || kind != "rc" && kind != "dc" && kind != "cut" {
		v.cache = nil
		v.mu.Unlock()
		return
	}
	for k, e := range v.cache {
		if kind == "rc" && e.g.RunCredentialID == id || kind != "rc" && e.g.CredentialID == id {
			delete(v.cache, k)
		}
	}
	v.mu.Unlock()
	if kind == "cut" && v.OnCut != nil {
		v.OnCut(id)
	}
}

func (v *Verifier) flush() {
	v.mu.Lock()
	v.epoch++
	v.cache = nil
	v.mu.Unlock()
}
