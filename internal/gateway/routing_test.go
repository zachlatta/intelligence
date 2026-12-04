package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

// routeFixture is the gateway with a Router over two Claude logins, a and b, in front of a fake
// upstream that knows which login each request came on by its access token.
type routeFixture struct {
	dbFixture
	router   *Router
	proxy    *Proxy
	gw       *httptest.Server
	rec      *memRecorder
	logs     *lockedBuffer
	verifier *fakeVerifier
	login    map[string]subbroker.Login // "a", "b"
	sse      []byte

	mu     sync.Mutex
	tokens map[string]string           // access token → login name
	behave map[string]http.HandlerFunc // login name → its answer; nil: the SSE fixture
	hits   map[string]int
}

// newRouteFixture starts the gateway; configure, if any, sets up the Router first.
func newRouteFixture(t *testing.T, configure ...func(*Router)) *routeFixture {
	t.Helper()
	f := &routeFixture{dbFixture: newDBFixture(t), rec: &memRecorder{}, logs: &lockedBuffer{},
		login: map[string]subbroker.Login{}, tokens: map[string]string{}, behave: map[string]http.HandlerFunc{}, hits: map[string]int{},
		sse: fixture(t, "anthropic/messages-text.sse")}
	now := f.clk.now()
	for _, name := range []string{"a", "b"} {
		access := newAccessToken(t)
		f.login[name] = f.enrollClaude(t, name+"@example.com", access, now.Add(8*time.Hour))
		f.tokens[access] = name
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		name, ok := f.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		f.hits[name]++
		h := f.behave[name]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid token"}}`)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if h != nil {
			h(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(f.sse)
	}))
	t.Cleanup(upstream.Close)
	u, _ := url.Parse(upstream.URL)
	f.verifier = &fakeVerifier{grants: map[string]gatewayauth.Grant{}}
	f.router = &Router{DB: f.pool(t), Box: f.box, Now: f.clk.now, Logf: f.logs.logf}
	for _, c := range configure {
		c(f.router)
	}
	f.proxy = &Proxy{Providers: []*Provider{Anthropic(u)}, Verifier: f.verifier, WhoIs: &fakeWhoIs{host: "host-a"},
		Router: f.router, Recorder: f.rec, Logf: f.logs.logf, Now: f.clk.now}
	f.gw = httptest.NewServer(f.proxy)
	t.Cleanup(f.gw.Close)
	return f
}

func (f *routeFixture) setBehaviour(name string, h http.HandlerFunc) {
	f.mu.Lock()
	f.behave[name] = h
	f.mu.Unlock()
}

func (f *routeFixture) hitsOf(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[name]
}

// newRun makes a workflow run on host-a and a gateway token for it.
func (f *routeFixture) newRun(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	var wf, run string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES (1, 'routing ' || gen_random_uuid(), 1, now(), now()) RETURNING id::text`).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		VALUES ($1, 1, 1, '{"steps":[]}'::jsonb, now())`, wf); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		VALUES (1, $1, 1, 'host-a', 'Run', 'in', 'running', now(), now()) RETURNING id::text`, wf).Scan(&run); err != nil {
		t.Fatal(err)
	}
	tok := newGatewayToken(t)
	f.verifier.add(tok, gatewayauth.Grant{AccountID: 1, RunID: run, Host: "host-a", Providers: []string{"claude"},
		ExpiresAt: f.clk.now().Add(24 * time.Hour)})
	return tok
}

type routedResponse struct {
	status int
	header http.Header
	body   string
}

func (f *routeFixture) send(t *testing.T, tok, session string, hdr ...string) routedResponse {
	t.Helper()
	req, _ := http.NewRequest("POST", f.gw.URL+"/anthropic/v1/messages", strings.NewReader(`{"model":"m","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	if session != "" {
		req.Header.Set("X-Claude-Code-Session-Id", session)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return routedResponse{resp.StatusCode, resp.Header, string(b)}
}

// setHeaders stores a login's newest quota headers, as the recorder does.
func (f *routeFixture) setHeaders(t *testing.T, name string, h map[string]string) {
	t.Helper()
	b, _ := json.Marshal(h)
	if _, err := f.d.Owner.Exec(context.Background(), `INSERT INTO gateway_login_state (login_id, account_id, last_headers, last_seen_at)
		VALUES ($1, 1, $2, now()) ON CONFLICT (login_id) DO UPDATE SET last_headers = EXCLUDED.last_headers`, f.login[name].ID, b); err != nil {
		t.Fatal(err)
	}
}

func (f *routeFixture) boundTo(t *testing.T, session string) string {
	t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT login_id::text FROM gateway_affinity WHERE session_key = $1`, session).Scan(&id); err != nil {
		t.Fatalf("binding of %s: %v", session, err)
	}
	for name, l := range f.login {
		if l.ID == id {
			return name
		}
	}
	return id
}

func (f *routeFixture) coolingUntil(t *testing.T, name string) time.Time {
	t.Helper()
	var until *time.Time
	err := f.d.Owner.QueryRow(context.Background(), `SELECT cooling_until FROM gateway_login_state WHERE login_id = $1`, f.login[name].ID).Scan(&until)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("cooling of %s: %v", name, err)
	}
	if until == nil {
		return time.Time{}
	}
	return *until
}

func TestRoutingKeepsASessionOnItsLoginOver100Requests(t *testing.T) {
	t.Parallel()
	// The clock stands still, so the bucket never refills: make it big enough for the test.
	f := newRouteFixture(t, func(r *Router) { r.BucketBurst = 1000 })
	tok := f.newRun(t)
	if r := f.send(t, tok, "s1"); r.status != 200 || r.body != string(f.sse) {
		t.Fatalf("first request: %d %q", r.status, r.body)
	}
	first := f.boundTo(t, "s1")
	other := map[string]string{"a": "b", "b": "a"}[first]
	// The other login now has far more headroom: the session stays where its cache is.
	f.setHeaders(t, first, map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.9"})
	f.setHeaders(t, other, map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.1"})
	for i := range 99 {
		if r := f.send(t, tok, "s1"); r.status != 200 {
			t.Fatalf("request %d: %d %s", i+2, r.status, r.body)
		}
	}
	if f.hitsOf(first) != 100 || f.hitsOf(other) != 0 {
		t.Fatalf("hits: %s %d, %s %d: want all 100 on %s", first, f.hitsOf(first), other, f.hitsOf(other), first)
	}
	for _, rec := range f.rec.wait(t, 100) {
		if rec.LoginID != f.login[first].ID || rec.Status != 200 {
			t.Fatalf("record on login %s status %d", rec.LoginID, rec.Status)
		}
	}
	// A new session in the same run picks by headroom.
	if r := f.send(t, tok, "s2"); r.status != 200 || f.boundTo(t, "s2") != other {
		t.Fatalf("new session: %d on %s, want %s", r.status, f.boundTo(t, "s2"), other)
	}
	// Bindings are per run: the same session id in another run is its own.
	tok2 := f.newRun(t)
	f.send(t, tok2, "s1")
	var n int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM gateway_affinity WHERE session_key = 's1'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("%d bindings of s1 (%v), want one per run", n, err)
	}
}

func TestRoutingPicksTheMostHeadroom(t *testing.T) {
	t.Parallel()
	f := newRouteFixture(t)
	tok := f.newRun(t)
	now := f.clk.now()
	// a: 5h nearly spent. b: 5h fresh, but 7d at 85%: min(5h, 7d) is what counts.
	f.setHeaders(t, "a", map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.7", "anthropic-ratelimit-unified-7d-utilization": "0.2"})
	f.setHeaders(t, "b", map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.0", "anthropic-ratelimit-unified-7d-utilization": "0.85"})
	if f.send(t, tok, "h1"); f.boundTo(t, "h1") != "a" {
		t.Fatalf("h1 on %s: want a (30%% left beats 15%%)", f.boundTo(t, "h1"))
	}
	// A window whose reset has passed is full again.
	f.setHeaders(t, "b", map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.0", "anthropic-ratelimit-unified-7d-utilization": "0.85",
		"anthropic-ratelimit-unified-7d-reset": strconv.FormatInt(now.Add(-time.Minute).Unix(), 10)})
	if f.send(t, tok, "h2"); f.boundTo(t, "h2") != "b" {
		t.Fatalf("h2 on %s: want b (its 7d window reset)", f.boundTo(t, "h2"))
	}
	// Without headers, usage_pace: a's 7d reading shows 5% left, b has none (taken as unused).
	if _, err := f.d.Owner.Exec(context.Background(), `DELETE FROM gateway_login_state`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(context.Background(), `INSERT INTO usage_accounts (provider, account, label, plan, first_seen, last_seen)
		VALUES ('claude', 'a@example.com', 'a', 'max', now(), now()) ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(context.Background(), `INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at,
		first_observed, last_observed, source) VALUES ('claude', 'a@example.com', '7d', 604800, 95, now() + interval '2 days', now(), now(), 'gateway')`); err != nil {
		t.Fatal(err)
	}
	var pace float64
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT remaining_pct FROM usage_pace WHERE account = 'a@example.com' AND window_id = '7d'`).Scan(&pace); err != nil || pace != 5 {
		t.Fatalf("usage_pace for a: %v %v", pace, err)
	}
	if f.send(t, tok, "h3"); f.boundTo(t, "h3") != "b" {
		t.Fatalf("h3 on %s: want b (a has 5%% left by usage_pace)", f.boundTo(t, "h3"))
	}
}

func TestRoutingSkipsCoolingAndNeedsEnrollLogins(t *testing.T) {
	t.Parallel()
	f := newRouteFixture(t)
	ctx := context.Background()
	tok := f.newRun(t)
	if err := f.router.Cool(ctx, 1, f.login["a"].ID, f.clk.now().Add(time.Hour), "test"); err != nil {
		t.Fatal(err)
	}
	if f.send(t, tok, "c1"); f.boundTo(t, "c1") != "b" {
		t.Fatalf("c1 on %s: a is cooling", f.boundTo(t, "c1"))
	}
	// A shorter cooling does not end a longer one early.
	if err := f.router.Cool(ctx, 1, f.login["a"].ID, f.clk.now().Add(time.Minute), "test"); err != nil {
		t.Fatal(err)
	}
	if got := f.coolingUntil(t, "a"); !got.Equal(f.clk.now().Add(time.Hour)) {
		t.Fatalf("cooling until %v", got)
	}
	// b needs a new sign-in: the session bound to it moves to a once a's cooling is over.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE broker_provider_logins SET status = 'needs_enroll' WHERE id = $1`, f.login["b"].ID); err != nil {
		t.Fatal(err)
	}
	f.clk.add(time.Hour + time.Second)
	if r := f.send(t, tok, "c1"); r.status != 200 || f.boundTo(t, "c1") != "a" {
		t.Fatalf("c1 after b needs_enroll: %d on %s", r.status, f.boundTo(t, "c1"))
	}
	// A disabled login is not picked either.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE broker_provider_logins SET enabled = false WHERE id = $1`, f.login["a"].ID); err != nil {
		t.Fatal(err)
	}
	if r := f.send(t, tok, "c1"); r.status != 503 || !strings.Contains(r.body, errNoLogin) {
		t.Fatalf("no login at all: %d %s", r.status, r.body)
	}
}

// rateLimit answers as Anthropic does when a login's quota is spent.
func rateLimit(retryAfter string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"limit reached"}}`)
	}
}

func TestRateLimitBeforeTheFirstByteFailsOverToTheOtherLogin(t *testing.T) {
	t.Parallel()
	f := newRouteFixture(t)
	tok := f.newRun(t)
	if f.send(t, tok, "f1"); f.boundTo(t, "f1") != "a" {
		t.Fatalf("f1 starts on %s", f.boundTo(t, "f1"))
	}
	f.setBehaviour("a", rateLimit("120"))
	r := f.send(t, tok, "f1")
	if r.status != 200 || r.body != string(f.sse) {
		t.Fatalf("the client saw %d %q: want b's answer, the 429 unseen", r.status, r.body)
	}
	if f.hitsOf("a") != 2 || f.hitsOf("b") != 1 {
		t.Fatalf("hits a %d b %d", f.hitsOf("a"), f.hitsOf("b"))
	}
	if got, want := f.coolingUntil(t, "a"), f.clk.now().Add(120*time.Second); !got.Equal(want) {
		t.Fatalf("a cooling until %v, want %v (retry-after)", got, want)
	}
	if f.boundTo(t, "f1") != "b" {
		t.Fatalf("f1 not rebound: %s", f.boundTo(t, "f1"))
	}
	// The session stays on b from now on.
	f.send(t, tok, "f1")
	if f.hitsOf("a") != 2 || f.hitsOf("b") != 2 {
		t.Fatalf("after failover: hits a %d b %d", f.hitsOf("a"), f.hitsOf("b"))
	}
	// The record names the attempt it failed over from, and both rows land, linked.
	recs := f.rec.wait(t, 3)
	failed := recs[1]
	if failed.FailoverFrom == nil || failed.FailoverFrom.LoginID != f.login["a"].ID || failed.FailoverFrom.Status != 429 ||
		failed.FailoverFrom.ErrorType != "rate_limited" || failed.LoginID != f.login["b"].ID || failed.Status != 200 {
		t.Fatalf("failover record %+v", failed)
	}
	if _, err := (&DBStore{DB: f.pool(t)}).Write(context.Background(), recs); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM gateway_requests g JOIN gateway_requests o ON o.id = g.failover_from
		WHERE g.login_id = $1 AND g.status = 200 AND o.login_id = $2 AND o.status = 429 AND o.error_type = 'rate_limited'`,
		f.login["b"].ID, f.login["a"].ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d linked failover rows (%v)", n, err)
	}
	var failovers int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT coalesce(sum(failovers), 0) FROM login_llm_usage_hourly`).Scan(&failovers); err != nil || failovers != 1 {
		t.Fatalf("login_llm_usage_hourly failovers %d (%v)", failovers, err)
	}

	// Both logins limited: the retry's 429 is the provider's own, passed through, and both cool.
	f.setBehaviour("b", rateLimit(""))
	tok2 := f.newRun(t)
	f.clk.add(121 * time.Second) // a is back
	r = f.send(t, tok2, "f2")
	if r.status != 429 || !strings.Contains(r.body, "rate_limit_error") {
		t.Fatalf("both limited: %d %s", r.status, r.body)
	}
	if got := f.coolingUntil(t, "b"); !got.Equal(f.clk.now().Add(defaultCooling429)) {
		t.Fatalf("b cooling until %v", got)
	}
}

func TestRateLimitAfterBytesPassesThroughAndRebindsTheNextRequest(t *testing.T) {
	t.Parallel()
	f := newRouteFixture(t)
	tok := f.newRun(t)
	f.send(t, tok, "p1")
	overloaded := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":3}}}\n\n" +
		"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"
	f.setBehaviour("a", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, overloaded)
	})
	r := f.send(t, tok, "p1")
	if r.status != 200 || r.body != overloaded {
		t.Fatalf("the stream's error must pass through as sent: %d %q", r.status, r.body)
	}
	if f.hitsOf("a") != 2 || f.hitsOf("b") != 0 {
		t.Fatalf("hits a %d b %d: an error after bytes is not retried", f.hitsOf("a"), f.hitsOf("b"))
	}
	// The stream reached the client before its error could cool the login.
	eventually(t, "a cooling", func() bool { return f.coolingUntil(t, "a").Equal(f.clk.now().Add(defaultCooling529)) })
	if rec := f.rec.wait(t, 2)[1]; rec.ErrorType != "rate_limited" || rec.FailoverFrom != nil {
		t.Fatalf("record %+v", rec)
	}
	// The CLI's own retry lands on the rebound login.
	if r := f.send(t, tok, "p1"); r.status != 200 || f.hitsOf("b") != 1 || f.boundTo(t, "p1") != "b" {
		t.Fatalf("retry: %d, b hits %d, bound to %s", r.status, f.hitsOf("b"), f.boundTo(t, "p1"))
	}
}

func TestUnauthorizedAsksTheBrokerToRefreshAndRetriesOnce(t *testing.T) {
	t.Parallel()
	fresh := newAccessToken(t)
	var mu sync.Mutex
	refreshes := 0
	oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		refreshes++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"refresh-next","expires_in":28800,"token_type":"Bearer"}`, fresh)
	}))
	defer oauth.Close()
	f := newRouteFixture(t, func(r *Router) {
		r.Refresher = &subbroker.Broker{DB: r.DB, Box: r.Box, Now: r.Now, Logf: t.Logf,
			Endpoints: subbroker.Endpoints{ClaudeTokenURL: oauth.URL, ClaudeClientID: "c"}}
	})
	tok := f.newRun(t)
	count := func() int { mu.Lock(); defer mu.Unlock(); return refreshes }

	f.send(t, tok, "u1") // bound to a
	// The provider stops taking a's token; the refreshed one works.
	f.mu.Lock()
	for k, v := range f.tokens {
		if v == "a" {
			delete(f.tokens, k)
		}
	}
	f.tokens[fresh] = "a"
	f.mu.Unlock()
	if r := f.send(t, tok, "u1"); r.status != 200 || r.body != string(f.sse) {
		t.Fatalf("after refresh: %d %q", r.status, r.body)
	}
	if count() != 1 || f.boundTo(t, "u1") != "a" || f.hitsOf("b") != 0 {
		t.Fatalf("%d refreshes, bound to %s, b hits %d", count(), f.boundTo(t, "u1"), f.hitsOf("b"))
	}
	if recs := f.rec.wait(t, 3); recs[1].Status != 401 || recs[1].ErrorType != "upstream_unauthorized" || recs[2].Status != 200 {
		t.Fatalf("records %+v", recs[1:])
	}
	// Refused again after the refresh: the second 401 passes through, with one refresh only.
	f.mu.Lock()
	delete(f.tokens, fresh)
	f.mu.Unlock()
	if r := f.send(t, tok, "u1"); r.status != 401 || !strings.Contains(r.body, "authentication_error") {
		t.Fatalf("refused twice: %d %s", r.status, r.body)
	}
	if count() != 2 {
		t.Fatalf("%d refreshes, want 2 (one per request)", count())
	}
}

func TestNoEligibleLoginIs429WithTheSoonestReset(t *testing.T) {
	t.Parallel()
	f := newRouteFixture(t)
	ctx := context.Background()
	tok := f.newRun(t)
	now := f.clk.now()
	if err := f.router.Cool(ctx, 1, f.login["a"].ID, now.Add(3*time.Hour), "test"); err != nil {
		t.Fatal(err)
	}
	if err := f.router.Cool(ctx, 1, f.login["b"].ID, now.Add(90*time.Second), "test"); err != nil {
		t.Fatal(err)
	}
	r := f.send(t, tok, "n1")
	if r.status != 429 || r.header.Get("Retry-After") != "90" {
		t.Fatalf("got %d retry-after %q", r.status, r.header.Get("Retry-After"))
	}
	var body struct {
		Type  string `json:"type"`
		Error struct{ Type, Message string }
	}
	if err := json.Unmarshal([]byte(r.body), &body); err != nil || body.Type != "error" || body.Error.Type != errNoLogin {
		t.Fatalf("body %s: want Anthropic's error shape with %s", r.body, errNoLogin)
	}
	if f.hitsOf("a")+f.hitsOf("b") != 0 {
		t.Fatal("a request reached the provider")
	}
	if rec := f.rec.wait(t, 1)[0]; rec.Status != 429 || rec.ErrorType != errNoLogin {
		t.Fatalf("record %+v", rec)
	}
	f.clk.add(91 * time.Second)
	if r := f.send(t, tok, "n1"); r.status != 200 || f.boundTo(t, "n1") != "b" {
		t.Fatalf("after b's reset: %d on %s", r.status, f.boundTo(t, "n1"))
	}
}

func TestRunCapHoldsTheNinthStream(t *testing.T) {
	t.Parallel()
	f := newRouteFixture(t, func(r *Router) { r.RunCap, r.RunCapWait = 2, 50*time.Millisecond })
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	f.setBehaviour("a", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Hold") != "" {
			<-release
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(f.sse)
	})
	busy := f.newRun(t)
	var wg sync.WaitGroup
	held := make(chan int, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); held <- f.send(t, busy, "r1", "X-Test-Hold", "1").status }()
	}
	eventually(t, "two streams in flight", func() bool { return f.hitsOf("a") == 2 })
	r := f.send(t, busy, "r1")
	if r.status != 429 || !strings.Contains(r.body, errRunBusy) || r.header.Get("Retry-After") == "" {
		t.Fatalf("over the cap: %d %s", r.status, r.body)
	}
	// Another run is not held up by it.
	if r := f.send(t, f.newRun(t), "r1"); r.status != 200 {
		t.Fatalf("another run: %d %s", r.status, r.body)
	}
	once.Do(func() { close(release) })
	wg.Wait()
	close(held)
	for s := range held {
		if s != 200 {
			t.Fatalf("held stream ended %d", s)
		}
	}
	// The slots came back.
	if r := f.send(t, busy, "r1"); r.status != 200 {
		t.Fatalf("after the streams ended: %d %s", r.status, r.body)
	}
}

func TestBucketThrottlesARunawayRunWithoutStarvingAnother(t *testing.T) {
	t.Parallel()
	f := newRouteFixture(t, func(r *Router) { r.BucketRate, r.BucketBurst, r.BucketWait = 0.001, 5, time.Millisecond })
	runaway, other := f.newRun(t), f.newRun(t)
	throttled := 0
	for range 20 {
		r := f.send(t, runaway, "")
		switch {
		case r.status == 429 && strings.Contains(r.body, errThrottled) && r.header.Get("Retry-After") != "":
			throttled++
		case r.status != 200:
			t.Fatalf("runaway: %d %s", r.status, r.body)
		}
	}
	if throttled != 15 {
		t.Fatalf("%d of 20 throttled, want 15 past the burst of 5", throttled)
	}
	// The other run, on the same login, still has its own share.
	for i := range 5 {
		if r := f.send(t, other, ""); r.status != 200 {
			t.Fatalf("other run's request %d: %d %s", i, r.status, r.body)
		}
	}
	if f.hitsOf("a") != 10 {
		t.Fatalf("a served %d, want 10 (5 each)", f.hitsOf("a"))
	}
}

func TestThrottleHoldsARequestWithinTheWait(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Unix(1_800_000_000, 0)}
	r := &Router{BucketRate: 10, BucketBurst: 1, BucketWait: time.Second, Now: clk.now}
	key := RouteKey{RunID: "run-1"}
	if err := r.Throttle(context.Background(), key, "login"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := r.Throttle(context.Background(), key, "login"); err != nil {
		t.Fatalf("within the wait: %v", err)
	}
	if waited := time.Since(start); waited < 90*time.Millisecond {
		t.Fatalf("held %v, want about 100ms (one token at 10/s)", waited)
	}
	// Past the wait: refused, saying how long.
	r.BucketWait = time.Millisecond
	var th *ThrottledError
	if err := r.Throttle(context.Background(), key, "login"); !errors.As(err, &th) || th.Wait < 150*time.Millisecond {
		t.Fatalf("past the wait: %v", err)
	}
	// Time refills it.
	clk.add(time.Second)
	if err := r.Throttle(context.Background(), key, "login"); err != nil {
		t.Fatalf("after a refill: %v", err)
	}
}

func TestHeadroomFromHeaders(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	future, past := strconv.FormatInt(now.Add(time.Hour).Unix(), 10), strconv.FormatInt(now.Add(-time.Hour).Unix(), 10)
	for _, c := range []struct {
		provider string
		h        map[string]string
		want     float64
		ok       bool
	}{
		{"claude", nil, 100, false},
		{"claude", map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.25"}, 75, true},
		{"claude", map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.25", "anthropic-ratelimit-unified-7d-utilization": "0.9",
			"anthropic-ratelimit-unified-7d-reset": future}, 10, true},
		{"claude", map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.25", "anthropic-ratelimit-unified-7d-utilization": "0.9",
			"anthropic-ratelimit-unified-7d-reset": past}, 75, true},
		{"claude", map[string]string{"anthropic-ratelimit-unified-5h-utilization": "1.2"}, 0, true},
		{"codex", map[string]string{"x-codex-primary-used-percent": "40", "x-codex-primary-window-minutes": "300",
			"x-codex-secondary-used-percent": "70", "x-codex-secondary-window-minutes": "10080", "x-codex-secondary-reset-at": future}, 30, true},
		{"codex", map[string]string{"x-codex-primary-used-percent": "40", "x-codex-primary-window-minutes": "300",
			"x-codex-secondary-used-percent": "70", "x-codex-secondary-window-minutes": "10080", "x-codex-secondary-reset-at": past}, 60, true},
		// Codex reports an unused secondary as 0 minutes: not a window.
		{"codex", map[string]string{"x-codex-secondary-used-percent": "0", "x-codex-secondary-window-minutes": "0"}, 100, false},
	} {
		got, ok := headroomFromHeaders(c.provider, c.h, now)
		if ok != c.ok || (got-c.want) > 1e-9 || (c.want-got) > 1e-9 {
			t.Errorf("%s %v: %v %v, want %v %v", c.provider, c.h, got, ok, c.want, c.ok)
		}
	}
}

func TestCoolUntil(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	hdr := func(kv ...string) http.Header {
		h := http.Header{}
		for i := 0; i+1 < len(kv); i += 2 {
			h.Set(kv[i], kv[i+1])
		}
		return h
	}
	for _, c := range []struct {
		name   string
		status int
		h      http.Header
		want   time.Time
	}{
		{"retry-after seconds", 429, hdr("Retry-After", "75"), now.Add(75 * time.Second)},
		{"retry-after date", 429, hdr("Retry-After", now.Add(time.Hour).UTC().Format(http.TimeFormat)), now.Add(time.Hour)},
		{"anthropic reset", 429, hdr("Anthropic-Ratelimit-Unified-Reset", strconv.FormatInt(now.Add(2*time.Hour).Unix(), 10)), now.Add(2 * time.Hour)},
		{"codex spent window", 429, hdr("X-Codex-Primary-Used-Percent", "100", "X-Codex-Primary-Reset-At", strconv.FormatInt(now.Add(3*time.Hour).Unix(), 10),
			"X-Codex-Secondary-Used-Percent", "50", "X-Codex-Secondary-Reset-At", strconv.FormatInt(now.Add(time.Hour).Unix(), 10)), now.Add(3 * time.Hour)},
		{"codex reset after", 429, hdr("X-Codex-Secondary-Used-Percent", "100", "X-Codex-Secondary-Reset-After-Seconds", "600"), now.Add(10 * time.Minute)},
		{"429 default", 429, hdr(), now.Add(defaultCooling429)},
		{"529 default", 529, hdr(), now.Add(defaultCooling529)},
		{"at least the minimum", 429, hdr("Retry-After", "0"), now.Add(minCooling)},
		{"at most the maximum", 429, hdr("Retry-After", "99999999"), now.Add(maxCooling)},
	} {
		if got := coolUntil(c.status, c.h, now); !got.Equal(c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if !rateLimited(400, hdr("Anthropic-Ratelimit-Unified-Status", "rejected")) || rateLimited(400, hdr()) || !rateLimited(529, hdr()) ||
		rateLimited(200, hdr("Anthropic-Ratelimit-Unified-Status", "rejected")) {
		t.Error("rateLimited")
	}
	for kind, want := range map[string]bool{"overloaded_error": true, "rate_limit_error": true, "usage_limit_reached": true,
		"rate_limit_exceeded": true, "insufficient_quota": true, "invalid_request_error": false, "": false} {
		if rateLimitedStream(kind) != want {
			t.Errorf("rateLimitedStream(%q) != %v", kind, want)
		}
	}
}

func TestSessionKeys(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	if got := Anthropic(nil).sessionKey(h, "tok-session"); got != "tok-session" {
		t.Errorf("no header: %q", got)
	}
	h.Set("X-Claude-Code-Session-Id", "claude-s")
	if got := Anthropic(nil).sessionKey(h, ""); got != "claude-s" {
		t.Errorf("claude: %q", got)
	}
	for _, name := range []string{"session-id", "session_id"} {
		// as a server reads it off the wire
		r, err := http.ReadRequest(bufio.NewReader(strings.NewReader("POST / HTTP/1.1\r\nHost: x\r\n" + name + ": codex-s\r\n\r\n")))
		if err != nil {
			t.Fatal(err)
		}
		if got := OpenAI(nil).sessionKey(r.Header, ""); got != "codex-s" {
			t.Errorf("codex %s: %q", name, got)
		}
	}
	if got := Anthropic(nil).sessionKey(http.Header{"X-Claude-Code-Session-Id": {strings.Repeat("x", 500)}}, ""); len(got) != maxSessionKey {
		t.Errorf("long session id kept at %d", len(got))
	}
	// Postgres text takes only valid UTF-8: a cut never splits a character, and stray bytes go.
	if got := Anthropic(nil).sessionKey(http.Header{"X-Claude-Code-Session-Id": {"x" + strings.Repeat("é", 150)}}, ""); !utf8.ValidString(got) || len(got) > maxSessionKey {
		t.Errorf("long non-ASCII session id: %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
	if got := Anthropic(nil).sessionKey(http.Header{"X-Claude-Code-Session-Id": {"a\xffb"}}, ""); got != "ab" {
		t.Errorf("invalid UTF-8 session id: %q", got)
	}
}

func TestStreamErrorsAreRead(t *testing.T) {
	t.Parallel()
	a := &anthropicParser{}
	a.event("error", []byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
	if a.usage().StreamError != "overloaded_error" {
		t.Errorf("anthropic: %q", a.usage().StreamError)
	}
	o := &openaiParser{}
	o.event("response.failed", []byte(`{"type":"response.failed","response":{"model":"m","error":{"code":"rate_limit_exceeded","message":"x"}}}`))
	if o.usage().StreamError != "rate_limit_exceeded" || !o.complete() {
		t.Errorf("openai failed: %q", o.usage().StreamError)
	}
	o = &openaiParser{}
	o.event("error", []byte(`{"type":"error","code":"usage_limit_reached","message":"x"}`))
	if o.usage().StreamError != "usage_limit_reached" {
		t.Errorf("openai error event: %q", o.usage().StreamError)
	}
}

// A host-scoped token is a whole V1 host's (every agent on it shares it), so its in-flight cap
// and token buckets are set apart from a run's.
func TestHostScopeHasItsOwnCapAndBucket(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := &Router{RunCap: 1, RunCapWait: time.Millisecond, HostRunCap: 3,
		BucketRate: 0.001, BucketBurst: 1, BucketWait: time.Millisecond, HostBucketRate: 0.001, HostBucketBurst: 4}
	host := RouteKey{AccountID: 1, Provider: "claude", Host: "canary-host"}
	run := RouteKey{AccountID: 1, Provider: "claude", RunID: "run-1"}
	var releases []func()
	for i := range 3 {
		rel, err := r.Admit(ctx, host)
		if err != nil {
			t.Fatalf("host request %d: %v, want a slot (HostRunCap 3)", i, err)
		}
		releases = append(releases, rel)
	}
	if _, err := r.Admit(ctx, host); !errors.Is(err, ErrRunBusy) {
		t.Fatalf("host's fourth request: %v, want ErrRunBusy", err)
	}
	rel, err := r.Admit(ctx, run)
	if err != nil {
		t.Fatalf("run's first: %v", err)
	}
	if _, err := r.Admit(ctx, run); !errors.Is(err, ErrRunBusy) {
		t.Fatalf("run's second: %v, want ErrRunBusy (RunCap 1)", err)
	}
	rel()
	for _, rel := range releases {
		rel()
	}
	for i := range 4 {
		if err := r.Throttle(ctx, host, "login"); err != nil {
			t.Fatalf("host token %d: %v, want the host burst of 4", i, err)
		}
	}
	if err := r.Throttle(ctx, host, "login"); err == nil {
		t.Fatal("past the host burst: no throttle")
	}
	if err := r.Throttle(ctx, run, "login"); err != nil {
		t.Fatalf("run's first token: %v", err)
	}
	if err := r.Throttle(ctx, run, "login"); err == nil {
		t.Fatal("past the run burst of 1: no throttle")
	}

	// Unset, a host scope gets the run defaults.
	r = &Router{RunCap: 1, RunCapWait: time.Millisecond}
	rel, err = r.Admit(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if _, err := r.Admit(ctx, host); !errors.Is(err, ErrRunBusy) {
		t.Fatalf("unset HostRunCap: %v, want RunCap's 1", err)
	}
}
