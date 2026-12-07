package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// Routing defaults (doc 04 §1.6).
const (
	// DefaultRunCap is how many requests one run (or host-scoped token) may have in flight.
	DefaultRunCap = 8
	// DefaultRunCapWait is how long a request over the cap waits for a slot before a 429.
	DefaultRunCapWait = time.Minute
	// DefaultBucketRate and DefaultBucketBurst are each run's token bucket on each login: requests
	// per second, sustained, and the burst it may spend at once.
	DefaultBucketRate  = 2.0
	DefaultBucketBurst = 60
	// DefaultBucketWait is the longest a throttled request is held for its token; one that would
	// wait longer gets a 429 with retry-after.
	DefaultBucketWait = 30 * time.Second
	// defaultAffinityTTL binds a session whose token names no end.
	defaultAffinityTTL = 24 * time.Hour
	// maxSessionKey bounds the client-sent session id kept as an affinity key.
	maxSessionKey = 200
)

// Refresher refreshes a broker login whose access token a provider refused, if the token is still
// the login's current one (subbroker.Broker.RefreshIfStale, under the broker's advisory lock).
type Refresher interface {
	RefreshIfStale(ctx context.Context, account int64, loginID, heldToken string) (bool, error)
}

// RouteKey is the session a request belongs to, for affinity: a provider, the run (or, for a
// host-scoped token, the host) and the client's session id. Expires is when the binding ends: the
// token's end, which is the run's.
type RouteKey struct {
	AccountID int64
	Provider  string
	RunID     string
	Host      string
	Session   string
	Expires   time.Time
}

// scope is the run, or for a host-scoped token the host, that the concurrency cap and the token
// buckets count.
func (k RouteKey) scope() string {
	if k.RunID != "" {
		return "run:" + k.RunID
	}
	return "host:" + k.Host
}

// affinityHost is the host column of the key's gateway_affinity row: empty for a run's.
func (k RouteKey) affinityHost() string {
	if k.RunID != "" {
		return ""
	}
	return k.Host
}

// NoLoginError: no login can serve the provider now. RetryAt is the soonest a cooling login comes
// back; zero when none will by itself (none enrolled, all disabled or waiting for a sign-in).
type NoLoginError struct{ RetryAt time.Time }

func (e *NoLoginError) Error() string {
	if e.RetryAt.IsZero() {
		return ErrNoLogin.Error()
	}
	return ErrNoLogin.Error() + " until " + e.RetryAt.UTC().Format(time.RFC3339)
}

func (e *NoLoginError) Is(target error) bool { return target == ErrNoLogin }

// ErrRunBusy: the run had its cap of requests in flight for longer than the wait.
var ErrRunBusy = errors.New("run has too many requests in flight")

// ThrottledError: the run's bucket on the login is empty for longer than the wait.
type ThrottledError struct{ Wait time.Duration }

func (e *ThrottledError) Error() string { return "throttled for " + e.Wait.String() }

// Router picks the broker login that serves each request (doc 04 §1.6), reading Postgres on each
// pick, so every gateway process sees the same bindings and cooling:
//
//   - Affinity: a session (RouteKey) stays on the login it was first given, in gateway_affinity,
//     until its token ends, so its prompt cache and server-side state stay on one account.
//   - Choice: an unbound session gets the eligible login with the most headroom, min(5h, 7d
//     remaining) from the login's newest quota headers (gateway_login_state), else from usage_pace.
//     Eligible: enabled, not needs_enroll, a live access token, not cooling.
//   - Cooling: Cool marks a login rate-limited until the provider's reset; a session bound to it is
//     rebound to the next best login on its next pick.
//   - Fairness: Admit caps each run's requests in flight, and Throttle is each run's token bucket
//     on each login, so one runaway run cannot drain a shared login for everything else.
//
// The access token is opened from the sealed broker row on each pick; the broker (the server) stays
// the only refresher, and Refresh only asks it.
type Router struct {
	DB        *pgxpool.Pool
	Box       *secretbox.Box
	Refresher Refresher // nil: a 401 passes through without a refresh

	RunCap      int           // zero: DefaultRunCap
	RunCapWait  time.Duration // zero: DefaultRunCapWait
	BucketRate  float64       // zero: DefaultBucketRate
	BucketBurst int           // zero: DefaultBucketBurst
	BucketWait  time.Duration // zero: DefaultBucketWait
	// HostRunCap, HostBucketRate and HostBucketBurst are RunCap, BucketRate and BucketBurst for a
	// host-scoped token's host, which every agent on a V1 host shares (zero: the run's).
	HostRunCap      int
	HostBucketRate  float64
	HostBucketBurst int
	Now             func() time.Time
	Logf            func(format string, args ...any)

	mu      sync.Mutex
	runs    map[string]*runSlots
	buckets map[bucketKey]*bucket
}

func (r *Router) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Router) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// candidate is a login that could serve a pick.
type candidate struct {
	id, login string
	sealed    []byte
	cooling   time.Time // zero: not cooling
	headers   map[string]string
	headroom  float64
	known     bool // headroom read from headers or usage_pace
}

// Pick returns the login that serves key now, binding the session to it if it was not bound to an
// eligible login. avoid, if not empty, is a login that just failed this request: it is skipped even
// if marking it cooling failed. A *NoLoginError says when to come back.
func (r *Router) Pick(ctx context.Context, key RouteKey, avoid string) (Upstream, error) {
	now := r.now()
	var bound string
	err := r.DB.QueryRow(ctx, `SELECT login_id::text FROM gateway_affinity
		WHERE account_id = $1 AND provider = $2 AND run_id IS NOT DISTINCT FROM nullif($3, '')::uuid AND host = $4 AND session_key = $5
		AND expires_at > $6`, key.AccountID, key.Provider, key.RunID, key.affinityHost(), key.Session, now).Scan(&bound)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Upstream{}, err
	}
	cands, err := r.candidates(ctx, key.AccountID, key.Provider, now)
	if err != nil {
		return Upstream{}, err
	}
	var eligible []*candidate
	var retryAt time.Time
	for _, c := range cands {
		if c.cooling.After(now) {
			if retryAt.IsZero() || c.cooling.Before(retryAt) {
				retryAt = c.cooling
			}
			continue
		}
		if c.id == avoid {
			continue
		}
		eligible = append(eligible, c)
	}
	for _, c := range eligible {
		if c.id == bound {
			return r.open(key, c)
		}
	}
	if len(eligible) == 0 {
		return Upstream{}, &NoLoginError{RetryAt: retryAt}
	}
	if err := r.fillHeadroom(ctx, key.Provider, eligible, now); err != nil {
		return Upstream{}, err
	}
	best := slices.MaxFunc(eligible, func(a, b *candidate) int {
		if c := cmp.Compare(a.headroom, b.headroom); c != 0 {
			return c
		}
		// ties go to the login named first, so the choice is stable
		return cmp.Compare(b.login+b.id, a.login+a.id)
	})
	// Bind: replace a binding to a login that cannot serve, but keep one another pick made
	// meanwhile (two first requests of a session at once), so the session stays on one login.
	var won string
	err = r.DB.QueryRow(ctx, `INSERT INTO gateway_affinity (account_id, provider, run_id, host, session_key, login_id, bound_at, expires_at)
		VALUES ($1, $2, nullif($3, '')::uuid, $4, $5, $6::uuid, $7, $8)
		ON CONFLICT (provider, run_id, host, session_key) DO UPDATE SET
			login_id = CASE WHEN $9 OR gateway_affinity.expires_at <= $7 THEN EXCLUDED.login_id ELSE gateway_affinity.login_id END,
			bound_at = CASE WHEN $9 OR gateway_affinity.expires_at <= $7 THEN EXCLUDED.bound_at ELSE gateway_affinity.bound_at END,
			expires_at = greatest(gateway_affinity.expires_at, EXCLUDED.expires_at)
		RETURNING login_id::text`,
		key.AccountID, key.Provider, key.RunID, key.affinityHost(), key.Session, best.id, now, r.expires(key, now), bound != "").Scan(&won)
	if err != nil {
		return Upstream{}, fmt.Errorf("bind session: %w", err)
	}
	if won != best.id {
		for _, c := range eligible {
			if c.id == won {
				return r.open(key, c)
			}
		}
	}
	if bound != "" && bound != best.id {
		r.logf("gateway: %s session rebound from login %s to login %s", key.Provider, bound, best.id)
	}
	return r.open(key, best)
}

func (r *Router) expires(key RouteKey, now time.Time) time.Time {
	if key.Expires.After(now) {
		return key.Expires
	}
	return now.Add(defaultAffinityTTL)
}

func (r *Router) open(key RouteKey, c *candidate) (Upstream, error) {
	cred, err := subbroker.Open(r.Box, c.sealed, c.id, key.AccountID, key.Provider, c.login)
	if err != nil {
		return Upstream{}, fmt.Errorf("broker login %s: %w", c.id, err)
	}
	if cred.AccessToken == "" {
		return Upstream{}, fmt.Errorf("broker login %s holds no access token", c.id)
	}
	return Upstream{LoginID: c.id, AccessToken: cred.AccessToken, AccountID: cred.AccountID}, nil
}

// candidates are the account's logins for provider that could serve: enabled, not waiting for a
// new sign-in, with an access token that does not end within loginMargin. Cooling ones are
// included, to say when the soonest comes back.
func (r *Router) candidates(ctx context.Context, account int64, provider string, now time.Time) ([]*candidate, error) {
	rows, err := r.DB.Query(ctx, `SELECT l.id::text, l.login, l.sealed, st.cooling_until, coalesce(st.last_headers, '{}'::jsonb)
		FROM broker_provider_logins l LEFT JOIN gateway_login_state st ON st.login_id = l.id
		WHERE l.account_id = $1 AND l.provider = $2 AND l.enabled AND l.status <> 'needs_enroll' AND l.access_expires_at > $3
		ORDER BY l.login, l.id`, account, provider, now.Add(loginMargin))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*candidate
	for rows.Next() {
		c := &candidate{}
		var cooling *time.Time
		var headers []byte
		if err := rows.Scan(&c.id, &c.login, &c.sealed, &cooling, &headers); err != nil {
			return nil, err
		}
		if cooling != nil {
			c.cooling = *cooling
		}
		_ = json.Unmarshal(headers, &c.headers) // quota headers are strings; anything else is ignored
		out = append(out, c)
	}
	return out, rows.Err()
}

// fillHeadroom sets each candidate's headroom: min(5h, 7d remaining %) from its newest quota
// headers, else from usage_pace (hosts' and the gateway's readings), else 100: a login nothing has
// read yet is taken to be unused.
func (r *Router) fillHeadroom(ctx context.Context, provider string, cands []*candidate, now time.Time) error {
	var unknown []string
	for _, c := range cands {
		c.headroom, c.known = headroomFromHeaders(provider, c.headers, now)
		if !c.known {
			unknown = append(unknown, c.login)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	rows, err := r.DB.Query(ctx, `SELECT account, min(remaining_pct)::double precision FROM usage_pace
		WHERE provider = $1 AND account = ANY($2) AND window_id IN ('5h', '7d') AND remaining_pct IS NOT NULL
		GROUP BY account`, provider, unknown)
	if err != nil {
		return err
	}
	pace := map[string]float64{}
	for rows.Next() {
		var login string
		var pct float64
		if err := rows.Scan(&login, &pct); err != nil {
			rows.Close()
			return err
		}
		pace[login] = pct
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range cands {
		if c.known {
			continue
		}
		if pct, ok := pace[c.login]; ok {
			c.headroom, c.known = pct, true
		} else {
			c.headroom = 100
		}
	}
	return nil
}

// headroomFromHeaders is min(5h, 7d remaining %) from a login's newest quota headers. A window
// whose reset has passed counts as full. ok is false when the headers report neither window.
//
// Claude: anthropic-ratelimit-unified-{5h,7d}-utilization (a fraction) and -reset (Unix seconds).
// Codex: x-codex-{primary,secondary}-used-percent, -window-minutes (300 and 10080) and -reset-at.
func headroomFromHeaders(provider string, h map[string]string, now time.Time) (float64, bool) {
	best, ok := 100.0, false
	take := func(remaining float64, reset string) {
		if sec, err := strconv.ParseInt(strings.TrimSpace(reset), 10, 64); err == nil && sec > 0 && !time.Unix(sec, 0).After(now) {
			remaining = 100
		}
		best, ok = math.Min(best, math.Max(remaining, 0)), true
	}
	switch provider {
	case subbroker.Claude:
		for _, w := range []string{"5h", "7d"} {
			pre := "anthropic-ratelimit-unified-" + w + "-"
			if u, err := strconv.ParseFloat(strings.TrimSpace(h[pre+"utilization"]), 64); err == nil {
				take(100*(1-u), h[pre+"reset"])
			}
		}
	case subbroker.Codex:
		for _, w := range []string{"primary", "secondary"} {
			pre := "x-codex-" + w + "-"
			used, err := strconv.ParseFloat(strings.TrimSpace(h[pre+"used-percent"]), 64)
			if err != nil {
				continue
			}
			if m, err := strconv.Atoi(strings.TrimSpace(h[pre+"window-minutes"])); err != nil || (m != 300 && m != 10080) {
				continue
			}
			take(100-used, h[pre+"reset-at"])
		}
	}
	return best, ok
}

// Cool marks a login rate-limited until until: picks skip it, and sessions bound to it move to the
// next best login. A later cooling never shortens an earlier one.
func (r *Router) Cool(ctx context.Context, account int64, loginID string, until time.Time, reason string) error {
	_, err := r.DB.Exec(ctx, `INSERT INTO gateway_login_state (login_id, account_id, cooling_until, cooling_reason, updated_at)
		VALUES ($1::uuid, $2, $3, $4, now())
		ON CONFLICT (login_id) DO UPDATE SET
			cooling_until = CASE WHEN gateway_login_state.cooling_until > EXCLUDED.cooling_until THEN gateway_login_state.cooling_until ELSE EXCLUDED.cooling_until END,
			cooling_reason = EXCLUDED.cooling_reason, updated_at = now()`, loginID, account, until, reason)
	return err
}

// ClearCooling ends a login's cooling at once, so picks take it again: after a Codex reset credit
// is redeemed (the hub's reset-quota). Its quota headers, read before the reset, go too, so its
// headroom is read afresh. cleared says whether it was cooling. ErrNoLogin: the account has no
// such login.
func (r *Router) ClearCooling(ctx context.Context, account int64, loginID string) (cleared bool, err error) {
	var exists bool
	err = r.DB.QueryRow(ctx, `SELECT true FROM broker_provider_logins WHERE id::text = $1 AND account_id = $2`, loginID, account).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNoLogin
	}
	if err != nil {
		return false, err
	}
	var was *time.Time
	err = r.DB.QueryRow(ctx, `UPDATE gateway_login_state st SET cooling_until = NULL, cooling_reason = '', last_headers = '{}'::jsonb, updated_at = now()
		FROM gateway_login_state old WHERE old.login_id = st.login_id AND st.login_id = $1::uuid AND st.account_id = $2
		RETURNING old.cooling_until`, loginID, account).Scan(&was)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // never cooled
	}
	if err != nil {
		return false, err
	}
	return was != nil && was.After(r.now()), nil
}

// Refresh asks the broker to refresh up's login if up's access token is still its current one.
func (r *Router) Refresh(ctx context.Context, account int64, up Upstream) error {
	if r.Refresher == nil {
		return nil
	}
	_, err := r.Refresher.RefreshIfStale(ctx, account, up.LoginID, up.AccessToken)
	return err
}

// Prune deletes ended bindings; a pick ignores them anyway, so this only keeps the table small.
func (r *Router) Prune(ctx context.Context) (int64, error) {
	tag, err := r.DB.Exec(ctx, `DELETE FROM gateway_affinity WHERE expires_at <= $1`, r.now())
	return tag.RowsAffected(), err
}

// Run prunes ended bindings every ten minutes until ctx ends.
func (r *Router) Run(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		if _, err := r.Prune(ctx); err != nil && ctx.Err() == nil {
			r.logf("gateway: prune session bindings: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// runSlots is one run's in-flight requests: a slot each, held until the response ends.
type runSlots struct {
	slots chan struct{}
	users int // holding or waiting: the entry is dropped at zero
}

// Admit takes one of the key's run's in-flight slots, waiting up to RunCapWait for one. release
// gives it back. ErrRunBusy: none came free in time.
func (r *Router) Admit(ctx context.Context, key RouteKey) (release func(), err error) {
	capacity := cmp.Or(r.RunCap, DefaultRunCap)
	if key.RunID == "" {
		capacity = cmp.Or(r.HostRunCap, capacity)
	}
	scope := key.scope()
	r.mu.Lock()
	if r.runs == nil {
		r.runs = map[string]*runSlots{}
	}
	s := r.runs[scope]
	if s == nil {
		s = &runSlots{slots: make(chan struct{}, capacity)}
		r.runs[scope] = s
	}
	s.users++
	r.mu.Unlock()
	leave := func() {
		r.mu.Lock()
		if s.users--; s.users == 0 {
			delete(r.runs, scope)
		}
		r.mu.Unlock()
	}
	select {
	case s.slots <- struct{}{}:
	default:
		wait := time.NewTimer(cmp.Or(r.RunCapWait, DefaultRunCapWait))
		defer wait.Stop()
		select {
		case s.slots <- struct{}{}:
		case <-ctx.Done():
			leave()
			return nil, ctx.Err()
		case <-wait.C:
			leave()
			return nil, ErrRunBusy
		}
	}
	var once sync.Once
	return func() { once.Do(func() { <-s.slots; leave() }) }, nil
}

type bucketKey struct{ login, scope string }

type bucket struct {
	tokens float64
	at     time.Time
}

// Throttle takes a token from the key's run's bucket on login, waiting for it if the bucket is
// empty, up to BucketWait. A *ThrottledError says how long it would have had to wait.
func (r *Router) Throttle(ctx context.Context, key RouteKey, login string) error {
	rate := r.BucketRate
	if rate <= 0 {
		rate = DefaultBucketRate
	}
	burst := float64(cmp.Or(r.BucketBurst, DefaultBucketBurst))
	if key.RunID == "" {
		if r.HostBucketRate > 0 {
			rate = r.HostBucketRate
		}
		burst = float64(cmp.Or(r.HostBucketBurst, int(burst)))
	}
	maxWait := cmp.Or(r.BucketWait, DefaultBucketWait)
	now := r.now()
	k := bucketKey{login, key.scope()}
	r.mu.Lock()
	if r.buckets == nil {
		r.buckets = map[bucketKey]*bucket{}
	}
	if len(r.buckets) > 4096 {
		// Forget full buckets: a run that has been quiet long enough to refill has nothing owed.
		for bk, b := range r.buckets {
			if b.tokens+now.Sub(b.at).Seconds()*rate >= burst {
				delete(r.buckets, bk)
			}
		}
	}
	b := r.buckets[k]
	if b == nil {
		b = &bucket{tokens: burst, at: now}
		r.buckets[k] = b
	}
	b.tokens = math.Min(burst, b.tokens+now.Sub(b.at).Seconds()*rate)
	b.at = now
	var wait time.Duration
	if b.tokens < 1 {
		wait = time.Duration((1 - b.tokens) / rate * float64(time.Second))
		if wait > maxWait {
			r.mu.Unlock()
			return &ThrottledError{Wait: wait}
		}
	}
	b.tokens-- // reserved: a waiting request owes the token it will spend
	r.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// rateLimited says whether a provider response is a rate-limit or overload refusal: 429, 529, or
// any error the provider marks as a rejected quota.
func rateLimited(status int, h http.Header) bool {
	if status == http.StatusTooManyRequests || status == 529 {
		return true
	}
	return status >= 400 && strings.EqualFold(h.Get("Anthropic-Ratelimit-Unified-Status"), "rejected")
}

// Cooling bounds: at least a short pause, at most a little over a weekly window.
const (
	minCooling        = 5 * time.Second
	maxCooling        = 8 * 24 * time.Hour
	defaultCooling429 = time.Minute
	defaultCooling529 = 30 * time.Second
)

// coolUntil is when a rate-limited login can serve again: the response's retry-after, else the
// provider's reset for the exhausted quota, else a short default.
func coolUntil(status int, h http.Header, now time.Time) time.Time {
	until := func() time.Time {
		if t, ok := retryAfter(h.Get("Retry-After"), now); ok {
			return t
		}
		if sec, err := strconv.ParseInt(strings.TrimSpace(h.Get("Anthropic-Ratelimit-Unified-Reset")), 10, 64); err == nil && sec > 0 {
			if t := time.Unix(sec, 0); t.After(now) {
				return t
			}
		}
		var soonest time.Time
		for _, w := range []string{"Primary", "Secondary"} {
			used, err := strconv.ParseFloat(strings.TrimSpace(h.Get("X-Codex-"+w+"-Used-Percent")), 64)
			if err != nil || used < 100 {
				continue
			}
			var t time.Time
			if sec, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-Codex-"+w+"-Reset-At")), 10, 64); err == nil && sec > 0 {
				t = time.Unix(sec, 0)
			} else if sec, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-Codex-"+w+"-Reset-After-Seconds")), 10, 64); err == nil && sec > 0 {
				t = now.Add(time.Duration(sec) * time.Second)
			}
			if t.After(now) && (soonest.IsZero() || t.Before(soonest)) {
				soonest = t
			}
		}
		if !soonest.IsZero() {
			return soonest
		}
		if status == 529 {
			return now.Add(defaultCooling529)
		}
		return now.Add(defaultCooling429)
	}()
	if until.Before(now.Add(minCooling)) {
		return now.Add(minCooling)
	}
	if until.After(now.Add(maxCooling)) {
		return now.Add(maxCooling)
	}
	return until
}

// retryAfter reads a Retry-After header: seconds, or an HTTP date.
func retryAfter(v string, now time.Time) (time.Time, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, false
	}
	if sec, err := strconv.ParseFloat(v, 64); err == nil && sec >= 0 {
		return now.Add(time.Duration(sec * float64(time.Second))), true
	}
	if t, err := http.ParseTime(v); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// retryAfterSeconds is a Retry-After value for waiting until t: whole seconds, at least 1.
func retryAfterSeconds(t, now time.Time) string {
	return strconv.FormatInt(max(int64(math.Ceil(t.Sub(now).Seconds())), 1), 10)
}
