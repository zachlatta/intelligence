package gateway

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// LoginsChannel is the NOTIFY channel every broker login change arrives on.
const LoginsChannel = "broker_login_refreshed"

// loginMargin: a cached access token is not used this close to its end, so a request never starts
// on a token about to expire. The broker refreshes long before (at about 70% of a token's life).
const loginMargin = time.Minute

// Logins reads the access token of the broker login that serves an account's provider, from its
// sealed broker_provider_logins row. It never refreshes: the broker (in the server) is the only
// refresher. Opened tokens are cached in memory, but only while a LISTEN broker_login_refreshed
// connection is up; every change to a login notifies it and the cache is dropped, so a refreshed
// token is in use within moments. While not listening, every call reads the row.
//
// Its choice of login is simple: the account's enabled login for the provider, not waiting for
// re-enrollment, whose access token lasts longest. The gateway itself routes with a Router
// (quota-aware, with session affinity); Logins serves a Proxy without one.
type Logins struct {
	DB       *pgxpool.Pool
	Box      *secretbox.Box   // INTELLIGENCE_SECRETS_KEY, as the server's
	CacheTTL time.Duration    // zero: 5 minutes
	Now      func() time.Time // nil: time.Now

	mu        sync.Mutex
	cache     map[loginKey]cachedLogin
	epoch     uint64 // bumped by every drop, so a read racing a notification is not cached
	listening atomic.Bool
	lookups   atomic.Int64 // database reads, for tests
}

type loginKey struct {
	account  int64
	provider string
}

type cachedLogin struct {
	up    Upstream
	until time.Time
}

func (l *Logins) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l *Logins) ttl() time.Duration {
	if l.CacheTTL > 0 {
		return l.CacheTTL
	}
	return 5 * time.Minute
}

// Current returns the login that serves account's provider now, with its access token.
func (l *Logins) Current(ctx context.Context, account int64, provider string) (Upstream, error) {
	key := loginKey{account, provider}
	now := l.now()
	if l.listening.Load() {
		l.mu.Lock()
		c, hit := l.cache[key]
		l.mu.Unlock()
		if hit && now.Before(c.until) {
			return c.up, nil
		}
	}
	l.mu.Lock()
	epoch := l.epoch
	l.mu.Unlock()
	up, expires, err := l.read(ctx, account, provider, now)
	if err != nil {
		return Upstream{}, err
	}
	if l.listening.Load() {
		until := expires.Add(-loginMargin)
		if t := now.Add(l.ttl()); t.Before(until) {
			until = t
		}
		l.mu.Lock()
		if l.epoch == epoch {
			if l.cache == nil {
				l.cache = map[loginKey]cachedLogin{}
			}
			l.cache[key] = cachedLogin{up: up, until: until}
		}
		l.mu.Unlock()
	}
	return up, nil
}

func (l *Logins) read(ctx context.Context, account int64, provider string, now time.Time) (Upstream, time.Time, error) {
	l.lookups.Add(1)
	var id, login string
	var sealed []byte
	var expires time.Time
	err := l.DB.QueryRow(ctx, `SELECT id::text, login, sealed, access_expires_at FROM broker_provider_logins
		WHERE account_id = $1 AND provider = $2 AND enabled AND status <> 'needs_enroll' AND access_expires_at > $3
		ORDER BY access_expires_at DESC, login LIMIT 1`, account, provider, now.Add(loginMargin)).Scan(&id, &login, &sealed, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return Upstream{}, time.Time{}, ErrNoLogin
	}
	if err != nil {
		return Upstream{}, time.Time{}, err
	}
	c, err := subbroker.Open(l.Box, sealed, id, account, provider, login)
	if err != nil {
		return Upstream{}, time.Time{}, fmt.Errorf("broker login %s: %w", id, err)
	}
	if c.AccessToken == "" {
		return Upstream{}, time.Time{}, fmt.Errorf("broker login %s holds no access token", id)
	}
	return Upstream{LoginID: id, AccessToken: c.AccessToken, AccountID: c.AccountID}, expires, nil
}

// Listening reports whether login changes are arriving, so cached tokens are in use.
func (l *Logins) Listening() bool { return l.listening.Load() }

// Run listens for login changes until ctx ends, reconnecting after a dropped connection.
func (l *Logins) Run(ctx context.Context) error {
	return listenLoop(ctx, l.DB, LoginsChannel, &l.listening, l.drop, func(string) { l.drop() })
}

// drop empties the cache. Refreshes are hours apart, so dropping every login on any change costs
// one read per account and provider.
func (l *Logins) drop() {
	l.mu.Lock()
	l.epoch++
	l.cache = nil
	l.mu.Unlock()
}

// listenLoop holds a LISTEN on channel until ctx ends, reconnecting a second after a drop. It sets
// listening while the connection is up, and calls reset whenever it is not (anything cached may
// have missed a notification) and notify with each payload.
func listenLoop(ctx context.Context, db *pgxpool.Pool, channel string, listening *atomic.Bool, reset func(), notify func(string)) error {
	for {
		_ = listenOnce(ctx, db, channel, listening, reset, notify)
		listening.Store(false)
		reset()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func listenOnce(ctx context.Context, db *pgxpool.Pool, channel string, listening *atomic.Bool, reset func(), notify func(string)) error {
	pc, err := db.Acquire(ctx)
	if err != nil {
		return err
	}
	// The connection keeps its LISTEN: it never goes back to the pool.
	conn := pc.Hijack()
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
		return err
	}
	reset()
	listening.Store(true)
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		notify(n.Payload)
	}
}
