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
	// Model is what an Antigravity generation generates with, and Group the quota group it spends
	// (Provider.generationOf), so a pick skips the logins either is held on. Both are "" for any other
	// request, and Group for a model the gateway cannot place.
	Model, Group string
	Unclassified bool // generation whose model cannot be read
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
//
// The rest is for refusal's message. Scope is what keeps the request off the logins: "" they are
// cooling, holdModel its Model is held on each, holdGroup its Group is, holdMixed not the same on all.
// Known: the hold that ends at RetryAt ends when Google or the meter says, not after a default pause.
type NoLoginError struct {
	RetryAt             time.Time
	Scope, Model, Group string
	Known               bool
}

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
//     until its token ends, so its prompt cache and server-side state stay on one account. That
//     cache is worth more than a better pace, so a bound session does not move because another
//     login now ranks higher: only when its login is no longer eligible, or is down at the reserve
//     (subbroker.ReservePct) while another is not. When all are, it stays, so it cannot flap.
//   - Choice: an unbound session gets the eligible login whose quota would expire unused first: the
//     highest pace (subbroker.Quota, the rule of usage_pace), from the login's newest quota headers
//     (gateway_login_state) and usage_pace. A login at the reserve comes after every other, but
//     still serves when no other can.
//     Eligible: enabled, not needs_enroll, a live access token, not cooling.
//   - Cooling: Cool marks a login rate-limited until the provider's reset; a session bound to it is
//     rebound to the next best login on its next pick.
//   - Models and groups: Hold does so for one model, or one quota group, of an Antigravity login
//     alone. Only its generations skip the login, and a session bound to it keeps it for everything
//     else: each model that has to leave gets a binding of its own (RouteKey.modelSession).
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
	QuotaWait   time.Duration // the longest a pick waits for usage_pace; zero: subbroker.DefaultQuotaWait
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

	unreadLogged time.Time // when noteUnread last logged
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
	headers   subbroker.QuotaHeaders
	quota     subbroker.Quota // set by fillQuota
}

// Pick returns the login that serves key now, binding the session to it if it was not bound to an
// eligible login. avoid, if not empty, is a login that just failed this request: it is skipped even
// if marking it cooling failed. A *NoLoginError says when to come back.
func (r *Router) Pick(ctx context.Context, key RouteKey, avoid string) (Upstream, error) {
	now := r.now()
	session := key.Session // what the login is bound under
	bound, err := r.boundLogin(ctx, key, session, now)
	if err != nil {
		return Upstream{}, err
	}
	cands, err := r.candidates(ctx, key.AccountID, key.Provider, now)
	if err != nil {
		return Upstream{}, err
	}
	var holds map[string]loginHolds // on the request's model and its group, by login
	own := ""                       // the login the model is bound to apart from its session, if any
	if key.Model != "" {
		if own, err = r.boundLogin(ctx, key, key.modelSession(), now); err != nil {
			return Upstream{}, err
		}
		holds = r.holdsOn(ctx, key, now)
	}
	var eligible []*candidate
	none := &NoLoginError{}
	split := own != "" // the model is, or is to be, bound apart from its session
	for _, c := range cands {
		// The login serves the request once the latest of these is over.
		on, cooling, by := holds[c.id], c.cooling.After(now), hold{until: c.cooling}
		for _, h := range []hold{on.model, on.group} {
			if h.scope != "" && !h.until.Before(by.until) {
				by = h
			}
		}
		blocked := by.until.After(now)
		if key.Model != "" && c.id == bound && !cooling && (blocked || c.id == avoid) {
			split = true // the session's login goes on serving its other requests
		}
		if blocked {
			none.add(key, by)
			continue
		}
		if c.id == avoid {
			continue
		}
		c.headers.Group = key.Group
		c.headers.AllGroups = key.Model == unknownModel || key.Unclassified
		eligible = append(eligible, c)
	}
	if split {
		session, bound = key.modelSession(), own
	}
	var held *candidate // the login the session is bound to, if it is eligible
	for _, c := range eligible {
		if c.id == bound {
			held = c
		}
	}
	// The headers of a bound session's login are as new as its last response, so they alone say
	// whether it nears its end; only then are the logins compared.
	if held != nil && held.headers.LimitPct == nil && !subbroker.HeaderQuota(key.Provider, held.headers.Headers, now).Spent() {
		return r.open(key, held)
	}
	if len(eligible) == 0 {
		return Upstream{}, none
	}
	quotaErr := r.fillQuota(ctx, key.Provider, eligible, now)
	// An explicit limit applies even to an existing binding. A failed
	// meter read must not silently bypass it through the header fallback.
	eligible = slices.DeleteFunc(eligible, func(c *candidate) bool {
		if c.headers.LimitPct == nil {
			return false
		}
		if quotaErr != nil {
			return true
		}
		if !c.quota.Spent() {
			return false
		}
		by := hold{until: c.quota.RetryAt}
		if !by.until.After(now) {
			by.until = now.Add(time.Minute)
			by.source = holdByDefault
		}
		if key.Group != "" {
			by.scope = holdGroup
		}
		none.add(key, by)
		return true
	})
	if len(eligible) == 0 {
		return Upstream{}, none
	}
	if held != nil && !slices.Contains(eligible, held) {
		if key.Model != "" && !split {
			// Keep the session's original login for calls outside this pool.
			session, bound = key.modelSession(), own
		}
		held = nil
	}
	if err := quotaErr; err != nil {
		if ctx.Err() != nil {
			return Upstream{}, ctx.Err() // the client left
		}
		r.logf("gateway: %s read usage_pace, choosing by quota headers alone: %v", key.Provider, err)
		if held != nil {
			return r.open(key, held) // it can still serve: not worth its cache on half the picture
		}
	}
	best := slices.MaxFunc(eligible, func(a, b *candidate) int {
		if c := a.quota.Compare(b.quota); c != 0 {
			return c
		}
		// ties go to the login named first, so the choice is stable
		return cmp.Compare(b.login+b.id, a.login+a.id)
	})
	if held != nil && (!held.quota.Spent() || best.quota.Spent()) {
		return r.open(key, held)
	}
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
		key.AccountID, key.Provider, key.RunID, key.affinityHost(), session, best.id, now, r.expires(key, now), bound != "").Scan(&won)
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

// boundLogin is the login key's session is bound to under session, or "".
func (r *Router) boundLogin(ctx context.Context, key RouteKey, session string, now time.Time) (string, error) {
	var bound string
	err := r.DB.QueryRow(ctx, `SELECT login_id::text FROM gateway_affinity
		WHERE account_id = $1 AND provider = $2 AND run_id IS NOT DISTINCT FROM nullif($3, '')::uuid AND host = $4 AND session_key = $5
		AND expires_at > $6`, key.AccountID, key.Provider, key.RunID, key.affinityHost(), session, now).Scan(&bound)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	return bound, nil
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
	rows, err := r.DB.Query(ctx, `SELECT l.id::text, l.login, l.sealed, st.cooling_until, coalesce(st.last_headers, '{}'::jsonb), coalesce(st.headers_at, st.last_seen_at),f.limit_pct
		FROM broker_provider_logins l LEFT JOIN gateway_login_state st ON st.login_id = l.id
        LEFT JOIN plan_fees f ON f.account_id=l.account_id AND f.provider=l.provider AND f.login=l.login
		WHERE l.account_id = $1 AND l.provider = $2 AND l.enabled AND l.status <> 'needs_enroll' AND l.access_expires_at > $3
		ORDER BY l.login, l.id`, account, provider, now.Add(loginMargin))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*candidate
	for rows.Next() {
		c := &candidate{}
		var cooling, seen *time.Time
		var headers []byte
		if err := rows.Scan(&c.id, &c.login, &c.sealed, &cooling, &headers, &seen, &c.headers.LimitPct); err != nil {
			return nil, err
		}
		if cooling != nil {
			c.cooling = *cooling
		}
		if seen != nil {
			c.headers.SeenAt = *seen
		}
		_ = json.Unmarshal(headers, &c.headers.Headers) // quota headers are strings; anything else is ignored
		out = append(out, c)
	}
	return out, rows.Err()
}

// fillQuota sets each candidate's quota. An error says usage_pace could not be read in time: the
// quotas are set all the same, by headers alone.
func (r *Router) fillQuota(ctx context.Context, provider string, cands []*candidate, now time.Time) error {
	logins := make(map[string]subbroker.QuotaHeaders, len(cands))
	for _, c := range cands {
		logins[c.login] = c.headers
	}
	quotas, err := subbroker.Quotas(ctx, r.DB, provider, logins, now, r.QuotaWait)
	for _, c := range cands {
		c.quota = quotas[c.login]
	}
	return err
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

// ClearCooling ends a login's cooling and its models' and groups' holds at once, so picks take it again:
// after a Codex reset credit is redeemed (the hub's reset-quota). Its quota headers, read before
// the reset, go too, so its quota is read afresh. cleared says whether it was cooling or anything on it was
// held. ErrNoLogin: the account has no such login.
func (r *Router) ClearCooling(ctx context.Context, account int64, loginID string) (cleared bool, err error) {
	var exists bool
	err = r.DB.QueryRow(ctx, `SELECT true FROM broker_provider_logins WHERE id::text = $1 AND account_id = $2`, loginID, account).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNoLogin
	}
	if err != nil {
		return false, err
	}
	if cleared, err = r.clearHolds(ctx, account, loginID); err != nil {
		return false, err
	}
	var was *time.Time
	err = r.DB.QueryRow(ctx, `UPDATE gateway_login_state st SET cooling_until = NULL, cooling_reason = '', last_headers = '{}'::jsonb, headers_at = NULL, updated_at = now()
		FROM gateway_login_state old WHERE old.login_id = st.login_id AND st.login_id = $1::uuid AND st.account_id = $2
		RETURNING old.cooling_until`, loginID, account).Scan(&was)
	if errors.Is(err, pgx.ErrNoRows) {
		return cleared, nil // never cooled
	}
	if err != nil {
		return false, err
	}
	return cleared || was != nil && was.After(r.now()), nil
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

// Run prunes ended bindings and holds every ten minutes until ctx ends.
func (r *Router) Run(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		if _, err := r.Prune(ctx); err != nil && ctx.Err() == nil {
			r.logf("gateway: prune session bindings: %v", err)
		}
		if err := r.PruneHolds(ctx); err != nil && ctx.Err() == nil {
			r.logf("gateway: prune model and group holds: %v", err)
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
