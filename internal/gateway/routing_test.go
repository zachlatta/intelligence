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
	"github.com/jackc/pgx/v5/pgxpool"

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
	f.router = &Router{DB: f.pool(t), Box: f.box, Now: f.clk.now, Logf: f.logs.logf, QuotaWait: slowHost}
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
	// The other login now has far more left: the session stays where its cache is.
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
	// A new session in the same run picks by what is left.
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

func TestRoutingWithoutResetsPicksTheMostLeft(t *testing.T) {
	t.Parallel()
	f := newRouteFixture(t)
	tok := f.newRun(t)
	now := f.clk.now()
	// a: 5h nearly spent. b: 5h fresh, but 7d at 85%: min(5h, 7d) is what counts.
	f.setHeaders(t, "a", map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.7", "anthropic-ratelimit-unified-7d-utilization": "0.2"})
	f.setHeaders(t, "b", map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.0", "anthropic-ratelimit-unified-7d-utilization": "0.85"})
	// No reset is reported, so neither has a pace: the most left breaks the tie.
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

// paceFixture is a Router over two logins of one provider, a and b, picked from directly.
type paceFixture struct {
	dbFixture
	provider string
	router   *Router
	id       map[string]string // "a", "b" → login id
}

// newPaceFixture is a paceFixture on a database of its own.
func newPaceFixture(t *testing.T, provider string) *paceFixture {
	t.Helper()
	return newDBFixture(t).pace(t, provider)
}

// pace makes a paceFixture on f's database, for one case of several that share it: with an account,
// a host, a clock and the two logins of its own. The account's id is in the host's and the logins'
// names, as a usage reading is kept by login name and a session's binding by host, not by account.
// at, if given, is what the clock stands at.
func (f dbFixture) pace(t *testing.T, provider string, at ...time.Time) *paceFixture {
	t.Helper()
	if err := f.d.Owner.QueryRow(t.Context(), `INSERT INTO accounts (id, username, password_hash, role_name)
		SELECT max(id) + 1, 'case-' || max(id) + 1, 'x', 'role_' || max(id) + 1 FROM accounts RETURNING id`).Scan(&f.acct); err != nil {
		t.Fatal(err)
	}
	f.clk = &clock{t: time.Now().UTC().Truncate(time.Second)}
	for _, now := range at {
		f.clk.add(now.Sub(f.clk.now()))
	}
	f.broker = &subbroker.Broker{DB: f.d.Owner, Box: f.box, Now: f.clk.now, Logf: t.Logf, Endpoints: f.broker.Endpoints}
	p := &paceFixture{dbFixture: f, provider: provider, id: map[string]string{}}
	for _, name := range []string{"a", "b"} {
		login, exp := p.login(name), f.clk.now().Add(30*24*time.Hour)
		if provider == subbroker.Codex {
			l, _ := f.enrollCodex(t, login, codexAccountID, exp)
			p.id[name] = l.ID
		} else {
			p.id[name] = f.enrollClaude(t, login, newAccessToken(t), exp).ID
		}
	}
	p.router = &Router{DB: f.pool(t), Box: f.box, Now: f.clk.now, Logf: t.Logf, QuotaWait: slowHost}
	return p
}

// login is the email of the case's login name, "a" or "b": a's sorts first.
func (f *paceFixture) login(name string) string {
	return fmt.Sprintf("%s-%d@example.com", name, f.acct)
}

// window is one quota window as a provider reports it: its id, percent used, and time to its reset.
type window struct {
	id   string
	used float64
	left time.Duration
}

// headers stores name's newest quota headers, read at the fixture's clock, in its provider's form.
func (f *paceFixture) headers(t *testing.T, name string, ws ...window) {
	t.Helper()
	h := map[string]string{}
	for i, w := range ws {
		reset := strconv.FormatInt(f.clk.now().Add(w.left).Unix(), 10)
		if f.provider == subbroker.Codex {
			pre := "x-codex-" + []string{"primary", "secondary"}[i] + "-"
			h[pre+"used-percent"] = strconv.FormatFloat(w.used, 'f', -1, 64)
			h[pre+"window-minutes"] = map[string]string{"5h": "300", "7d": "10080"}[w.id]
			h[pre+"reset-at"] = reset
			continue
		}
		pre := "anthropic-ratelimit-unified-" + w.id + "-"
		h[pre+"utilization"] = strconv.FormatFloat(w.used/100, 'f', -1, 64)
		h[pre+"reset"] = reset
	}
	b, _ := json.Marshal(h)
	if _, err := f.d.Owner.Exec(t.Context(), upsertLoginState, f.id[name], f.acct, 200, b, f.clk.now(), f.clk.now(), "{}"); err != nil {
		t.Fatal(err)
	}
}

// reading stores a usage_readings row of name's window, observed at at.
func (f *paceFixture) reading(t *testing.T, name string, w window, at time.Time) {
	t.Helper()
	seconds := map[string]int{"5h": 5 * 3600, "7d": 7 * 86400}[w.id]
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO usage_accounts (provider, account, label, first_seen, last_seen)
		VALUES ($1, $2, $2, $3, $3) ON CONFLICT DO NOTHING`, f.provider, f.login(name), at); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO usage_readings (provider, account, window_id, window_seconds, used_pct, resets_at, first_observed, last_observed)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`, f.provider, f.login(name), w.id, seconds, w.used, f.clk.now().Add(w.left), at); err != nil {
		t.Fatal(err)
	}
}

func (f *paceFixture) key(session string) RouteKey {
	return RouteKey{AccountID: f.acct, Provider: f.provider, Host: fmt.Sprintf("host-%d", f.acct), Session: session, Expires: f.clk.now().Add(24 * time.Hour)}
}

// wantPick picks for session (not avoid) and checks which login serves it.
func (f *paceFixture) wantPick(t *testing.T, session, avoid, want, why string) {
	t.Helper()
	up, err := f.router.Pick(t.Context(), f.key(session), f.id[avoid])
	if err != nil {
		t.Fatalf("%s: %s: %v", session, why, err)
	}
	if up.LoginID != f.id[want] {
		t.Fatalf("%s: not on %s: %s", session, want, why)
	}
}

const day = 24 * time.Hour

// slowHost is the tests' limit on a usage_pace read: a loaded test host never meets it.
const slowHost = time.Minute

// A new session goes to the login furthest ahead of its pace, whose quota would expire unused
// first; a login at the reserve is passed over however soon it resets.
func TestRoutingRanksNewSessionsByPace(t *testing.T) {
	t.Parallel()
	db := newDBFixture(t)
	type windows []window
	for _, provider := range []string{subbroker.Claude, subbroker.Codex} {
		for _, c := range []struct {
			name string
			a, b windows
			want string
		}{
			{"equal left: the sooner reset", windows{{"5h", 20, 2 * time.Hour}, {"7d", 35, 3 * day}}, windows{{"5h", 20, 2 * time.Hour}, {"7d", 35, day}}, "b"},
			{"less left but expiring sooner", windows{{"7d", 20, 6 * day}}, windows{{"7d", 40, day}}, "b"},
			{"near reset at the reserve", windows{{"7d", 55, 6 * day}}, windows{{"7d", 95, time.Hour}}, "a"},
			{"near reset just over the reserve", windows{{"7d", 55, 6 * day}}, windows{{"7d", 94, time.Hour}}, "b"},
			{"5h at the reserve", windows{{"5h", 50, time.Hour}, {"7d", 55, 6 * day}}, windows{{"5h", 96, time.Minute}, {"7d", 35, day}}, "a"},
			{"5h spent too fast", windows{{"5h", 20, 2 * time.Hour}, {"7d", 40, 4 * day}}, windows{{"5h", 80, 4 * time.Hour}, {"7d", 35, day}}, "a"},
			{"a passed reset is full, not spent", windows{{"5h", 100, 2 * time.Hour}, {"7d", 35, day}}, windows{{"5h", 100, 0}, {"7d", 35, 2 * day}}, "b"},
			{"a passed 5h reset does not hide the week", windows{{"5h", 50, 2 * time.Hour}, {"7d", 35, 2 * day}}, windows{{"5h", 100, -time.Hour}, {"7d", 35, day}}, "b"},
			{"both at the reserve: the most left", windows{{"7d", 99, time.Hour}}, windows{{"7d", 96, 2 * day}}, "b"},
		} {
			t.Run(provider+"/"+c.name, func(t *testing.T) {
				f := db.pace(t, provider)
				f.headers(t, "a", c.a...)
				f.headers(t, "b", c.b...)
				f.wantPick(t, "s1", "", c.want, c.name)
			})
		}
	}
}

// A login nothing has read ranks as one exactly on pace: behind quota that would go unused, ahead
// of a login spending too fast, and never held back by the reserve.
func TestRoutingUnknownQuotaRanksOnPace(t *testing.T) {
	t.Parallel()
	db := newDBFixture(t)
	for _, provider := range []string{subbroker.Claude, subbroker.Codex} {
		t.Run(provider, func(t *testing.T) {
			f := db.pace(t, provider)
			f.wantPick(t, "u1", "", "a", "neither is known: the first by name")
			f.headers(t, "b", window{"7d", 40, day})
			f.wantPick(t, "u2", "", "b", "b is known to be ahead of its pace")
			f.headers(t, "b", window{"7d", 55, 6 * day})
			f.wantPick(t, "u3", "", "a", "b is spending too fast")
			f.headers(t, "a", window{"7d", 97, time.Hour})
			if _, err := f.d.Owner.Exec(t.Context(), `DELETE FROM gateway_login_state WHERE login_id = $1`, f.id["b"]); err != nil {
				t.Fatal(err)
			}
			f.wantPick(t, "u4", "", "b", "a is at the reserve")
		})
	}
}

// Without headers, or for a window they lack, usage_pace ranks; a usage reading newer than the
// headers replaces them, and an older one does not.
func TestRoutingFallsBackToUsagePace(t *testing.T) {
	t.Parallel()
	db := newDBFixture(t)
	for _, provider := range []string{subbroker.Claude, subbroker.Codex} {
		t.Run(provider, func(t *testing.T) {
			f := db.pace(t, provider)
			now := f.clk.now()
			f.reading(t, "a", window{"7d", 35, 3 * day}, now.Add(-10*time.Minute))
			f.reading(t, "b", window{"7d", 35, day}, now.Add(-10*time.Minute))
			f.wantPick(t, "p1", "", "b", "no headers: b's week ends sooner in usage_pace")
			// Headers with the 5h window only: the week still comes from usage_pace.
			f.headers(t, "a", window{"5h", 0, time.Hour})
			f.headers(t, "b", window{"5h", 0, time.Hour})
			f.wantPick(t, "p2", "", "b", "headers lack the week")
			// Headers newer than the readings win.
			f.headers(t, "a", window{"7d", 35, day})
			f.headers(t, "b", window{"7d", 80, day})
			f.wantPick(t, "p3", "", "a", "the headers are newer")
			// A reading newer than the headers wins: a was spent elsewhere.
			f.reading(t, "a", window{"7d", 96, day}, now.Add(time.Minute))
			f.wantPick(t, "p4", "", "b", "a's newer reading is at the reserve")
		})
	}
}

// Across a login's reset, on a fixed clock: until it passes, new sessions spend the quota that ends
// then; from that moment, headers read before it no longer count, neither what they said was left
// nor the pace it gave, so new sessions go to the other login. A session already bound stays.
func TestRoutingAcrossAReset(t *testing.T) {
	t.Parallel()
	db := newDBFixture(t)
	reset := time.Date(2031, 5, 20, 3, 30, 0, 0, time.UTC)
	for _, provider := range []string{subbroker.Claude, subbroker.Codex} {
		t.Run(provider, func(t *testing.T) {
			f := db.pace(t, provider, reset.Add(-2*time.Hour))
			f.headers(t, "a", window{"7d", 45, 2 * time.Hour})    // 55 left, 1% of the week to run: +54
			f.headers(t, "b", window{"7d", 30, 3 * 7 * day / 10}) // 70 left, 30% of the week to run: +40
			f.wantPick(t, "before", "", "a", "two hours before: a's quota expires first")
			f.clk.add(2*time.Hour - time.Second)
			f.wantPick(t, "just before", "", "a", "a second before: a's quota still expires first")
			f.clk.add(time.Second)
			// Trusted, a's old headers would still give it +55 and win.
			f.wantPick(t, "at", "", "b", "at the reset: a's headers are from before it")
			f.clk.add(40 * time.Minute)
			f.wantPick(t, "after", "", "b", "b is far ahead of its pace, a is not")
			f.wantPick(t, "before", "", "a", "a session bound before the reset stays")
			f.headers(t, "a", window{"7d", 3, 7*day - 40*time.Minute})
			f.wantPick(t, "read again", "", "b", "a's first headers of the new week put it at about 0")
		})
		t.Run(provider+"/spent before the reset", func(t *testing.T) {
			f := db.pace(t, provider, reset.Add(-2*time.Hour))
			f.headers(t, "a", window{"7d", 98, 2 * time.Hour})
			f.headers(t, "b", window{"7d", 55, 6 * day})
			f.wantPick(t, "before", "", "b", "a is at the reserve")
			f.clk.add(2 * time.Hour)
			f.wantPick(t, "after", "", "a", "what a had left is from before its reset: it is full, and b is spending too fast")
		})
	}
}

// Headers newer than the usage reading that lack the reset: what they say is left still counts,
// and usage_pace adds only how much of the window is still to run.
func TestRoutingKeepsWhatNewerHeadersSayIsLeft(t *testing.T) {
	t.Parallel()
	db := newDBFixture(t)
	for _, provider := range []string{subbroker.Claude, subbroker.Codex} {
		for _, c := range []struct {
			name string
			used float64       // a's, by headers with no reset
			at   time.Duration // when usage_pace read a at half left, from the headers
			want string
		}{
			{"at the reserve", 98, -10 * time.Minute, "b"},
			{"spent too fast since the reading", 90, -10 * time.Minute, "b"},
			{"a newer reading replaces them whole", 98, time.Minute, "a"},
		} {
			t.Run(provider+"/"+c.name, func(t *testing.T) {
				f := db.pace(t, provider)
				f.reading(t, "a", window{"7d", 50, day}, f.clk.now().Add(c.at))
				f.headers(t, "a", window{"7d", c.used, 0})
				if _, err := f.d.Owner.Exec(t.Context(), `UPDATE gateway_login_state SET last_headers = last_headers
					- 'anthropic-ratelimit-unified-7d-reset' - 'x-codex-primary-reset-at' WHERE login_id = $1`, f.id["a"]); err != nil {
					t.Fatal(err)
				}
				f.headers(t, "b", window{"7d", 70, 2 * day}) // about +1
				f.wantPick(t, "s", "", c.want, c.name)
			})
		}
	}
}

// failUsage makes every read of usage_pace fail: it waits on a lock past the router's own limit
// (stall), or Postgres ends it with an error first.
func (f *paceFixture) failUsage(t *testing.T, stall bool) {
	t.Helper()
	if stall {
		f.router.QuotaWait = 50 * time.Millisecond
	} else {
		cfg := f.router.DB.Config().Copy()
		cfg.ConnConfig.RuntimeParams["lock_timeout"] = "50"
		p, err := pgxpool.NewWithConfig(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		f.router.DB = p
	}
	tx, err := f.d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(t.Context(), `LOCK TABLE usage_readings IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
}

// A usage_pace read that stalls or fails never costs a request: new sessions rank by the headers
// alone, a login without any counting as on pace, and a bound session stays.
func TestRoutingServesWithoutUsagePace(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{subbroker.Claude, subbroker.Codex} {
		for name, stall := range map[string]bool{"stall": true, "error": false} {
			t.Run(provider+"/"+name, func(t *testing.T) {
				t.Parallel()
				f := newPaceFixture(t, provider)
				f.headers(t, "a", window{"7d", 35, day})
				f.wantPick(t, "bound", "", "a", "a is ahead of its pace")
				f.failUsage(t, stall)
				// The test's own end is what a stall without a limit would run into.
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				pick := func(session, want, why string) {
					t.Helper()
					up, err := f.router.Pick(ctx, f.key(session), "")
					if err != nil || up.LoginID != f.id[want] {
						t.Fatalf("%s: not on %s (%v): %s", session, want, err, why)
					}
				}
				pick("new", "a", "by headers a is ahead of its pace, and b is unknown")
				f.headers(t, "a", window{"7d", 55, 6 * day})
				pick("new 2", "b", "by headers a spends too fast, and b is unknown")
				f.headers(t, "a", window{"7d", 97, day})
				pick("bound", "a", "a is at the reserve, but can serve")
				// A client that left gets no login.
				gone, leave := context.WithCancel(t.Context())
				leave()
				if _, err := f.router.Pick(gone, f.key("gone"), ""); err == nil {
					t.Fatal("picked for a client that left")
				}
			})
		}
	}
}

// Turning a login off moves its sessions at their next request; turning it on again gives it new
// sessions, but none that moved away.
func TestRoutingLoginTurnedOffAndOn(t *testing.T) {
	t.Parallel()
	db := newDBFixture(t)
	for _, provider := range []string{subbroker.Claude, subbroker.Codex} {
		t.Run(provider, func(t *testing.T) {
			f := db.pace(t, provider)
			enable := func(on bool) {
				t.Helper()
				if _, err := f.broker.SetEnabled(t.Context(), f.acct, f.id["a"], on); err != nil {
					t.Fatal(err)
				}
			}
			f.headers(t, "a", window{"7d", 35, day})
			f.headers(t, "b", window{"7d", 35, 3 * day})
			f.wantPick(t, "moves", "", "a", "a's quota expires first")
			enable(false)
			f.wantPick(t, "moves", "", "b", "a is off")
			f.wantPick(t, "new while off", "", "b", "a is off")
			enable(true)
			f.wantPick(t, "moves", "", "b", "it moved, so its cache is on b now")
			f.wantPick(t, "new after", "", "a", "a is on again, and its quota expires first")
		})
	}
}

// A bound session keeps its login, and so its prompt cache, while the login is healthy, however
// much better another ranks. It moves when its login reaches the reserve and another has not, and
// then stays: with every login at the reserve nothing moves and every request is still served.
func TestRoutingBoundSessionMovesOnlyWhenItsLoginCannotServeWell(t *testing.T) {
	t.Parallel()
	db := newDBFixture(t)
	for _, provider := range []string{subbroker.Claude, subbroker.Codex} {
		t.Run(provider, func(t *testing.T) {
			f := db.pace(t, provider)
			f.headers(t, "a", window{"7d", 35, day})
			f.headers(t, "b", window{"7d", 35, 6 * day})
			f.wantPick(t, "s", "", "a", "a resets sooner")
			f.headers(t, "a", window{"7d", 90, 6 * day})
			f.headers(t, "b", window{"7d", 10, day})
			f.wantPick(t, "s", "", "a", "bound, and a is over the reserve")
			f.wantPick(t, "new", "", "b", "a new session ranks by pace")
			f.headers(t, "a", window{"7d", 95, 6 * day})
			f.wantPick(t, "s", "", "b", "a reached the reserve")
			f.headers(t, "b", window{"7d", 98, day})
			for range 3 {
				f.wantPick(t, "s", "", "b", "both are at the reserve: a bound session does not flap")
			}
			// Cooling and disabled logins are left at once, reserve or not.
			if err := f.router.Cool(t.Context(), f.acct, f.id["b"], f.clk.now().Add(time.Hour), "test"); err != nil {
				t.Fatal(err)
			}
			f.wantPick(t, "s", "", "a", "b is cooling, and a at the reserve still serves")
			f.headers(t, "b", window{"7d", 10, day})
			f.clk.add(time.Hour + time.Second)
			if _, err := f.d.Owner.Exec(t.Context(), `UPDATE broker_provider_logins SET enabled = false WHERE id = $1`, f.id["a"]); err != nil {
				t.Fatal(err)
			}
			f.wantPick(t, "s", "", "b", "a is disabled")
		})
	}
}

// A login at the reserve is still the failover when the other just failed the request, and still
// serves alone.
func TestRoutingReserveNeverRefusesARequest(t *testing.T) {
	t.Parallel()
	db := newDBFixture(t)
	for _, provider := range []string{subbroker.Claude, subbroker.Codex} {
		t.Run(provider, func(t *testing.T) {
			f := db.pace(t, provider)
			f.headers(t, "a", window{"7d", 35, day})
			f.headers(t, "b", window{"7d", 100, day})
			f.wantPick(t, "s", "", "a", "b is spent")
			f.wantPick(t, "s", "a", "b", "a just failed this request")
			if err := f.router.Cool(t.Context(), f.acct, f.id["a"], f.clk.now().Add(time.Hour), "test"); err != nil {
				t.Fatal(err)
			}
			f.wantPick(t, "s2", "", "b", "only b can serve")
		})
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
	if got := Anthropic(nil).sessionKey(h); got != "" {
		t.Errorf("no header: %q", got)
	}
	h.Set("X-Claude-Code-Session-Id", "claude-s")
	if got := Anthropic(nil).sessionKey(h); got != "claude-s" {
		t.Errorf("claude: %q", got)
	}
	for _, name := range []string{"session-id", "session_id"} {
		// as a server reads it off the wire
		r, err := http.ReadRequest(bufio.NewReader(strings.NewReader("POST / HTTP/1.1\r\nHost: x\r\n" + name + ": codex-s\r\n\r\n")))
		if err != nil {
			t.Fatal(err)
		}
		if got := OpenAI(nil).sessionKey(r.Header); got != "codex-s" {
			t.Errorf("codex %s: %q", name, got)
		}
	}
	if got := Anthropic(nil).sessionKey(http.Header{"X-Claude-Code-Session-Id": {strings.Repeat("x", 500)}}); len(got) != maxSessionKey {
		t.Errorf("long session id kept at %d", len(got))
	}
	// Postgres text takes only valid UTF-8: a cut never splits a character, and stray bytes go.
	if got := Anthropic(nil).sessionKey(http.Header{"X-Claude-Code-Session-Id": {"x" + strings.Repeat("é", 150)}}); !utf8.ValidString(got) || len(got) > maxSessionKey {
		t.Errorf("long non-ASCII session id: %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
	if got := Anthropic(nil).sessionKey(http.Header{"X-Claude-Code-Session-Id": {"a\xffb"}}); got != "ab" {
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

func TestPlanLimitRouting(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{subbroker.Claude, subbroker.Codex} {
		f := newPaceFixture(t, provider)
		set := func(name string, limit any) {
			t.Helper()
			if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct)
  VALUES ($1,$2,$3,'USD',$4) ON CONFLICT(account_id,provider,login) DO UPDATE SET limit_pct=excluded.limit_pct`, f.acct, provider, f.login(name), limit); err != nil {
				t.Fatal(err)
			}
		}
		f.headers(t, "a", window{"5h", 25, time.Hour})
		f.wantPick(t, "session", "", "a", "best pace")
		set("a", 25)
		f.wantPick(t, "session", "", "b", "bound session moves at equality")
		set("b", 0)
		if _, err := f.router.Pick(t.Context(), f.key("session"), ""); !errors.Is(err, ErrNoLogin) {
			t.Fatalf("all limited: %v", err)
		}
		set("a", 26)
		f.wantPick(t, "session", "", "a", "updated limit")
		f.reading(t, "a", window{"7d", 26, day}, f.clk.now())
		if _, err := f.router.Pick(t.Context(), f.key("session"), ""); !errors.Is(err, ErrNoLogin) {
			t.Fatalf("weekly meter overrides affinity: %v", err)
		}
		set("a", nil)
		f.wantPick(t, "session", "", "a", "reset")
	}
}

func TestPlanLimitHeaderAge(t *testing.T) {
	t.Parallel()
	f := newPaceFixture(t, "claude")
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES ($1,'claude',$2,'USD',30)`, f.acct, f.login("a")); err != nil {
		t.Fatal(err)
	}
	f.headers(t, "a", window{"7d", 20, time.Hour * 24})
	f.clk.add(time.Minute)
	f.reading(t, "a", window{"7d", 30, time.Hour * 24}, f.clk.now())
	f.wantPick(t, "one", "", "b", "newer meter")
	f.clk.add(time.Minute)
	if _, err := f.d.Owner.Exec(t.Context(), upsertLoginState, f.id["a"], f.acct, 200, "{}", f.clk.now(), f.clk.now(), "{}"); err != nil {
		t.Fatal(err)
	}
	f.wantPick(t, "two", "", "b", "response without quota headers should not undo 30% meter")
	f.clk.add(time.Minute)
	f.headers(t, "a", window{"7d", 20, time.Hour * 24})
	f.wantPick(t, "three", "", "a", "a newer header supersedes the meter")
}
