package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// budgetRig is the gateway as deployed for caps and revocation, against Postgres: the verifier
// listening (OnCut wired to the proxy), the DB budgets, and the recorder writing rows.
type budgetRig struct {
	f       dbFixture
	store   *runcreds.Store
	budgets *Budgets
	act     *RunActivity
	gw      *httptest.Server
	release chan struct{} // a held stream (X-Test-Hold) finishes when this is closed or sent to
	entered chan struct{} // a held stream has sent its first event
}

func newBudgetRig(t *testing.T) *budgetRig {
	t.Helper()
	f := newDBFixture(t)
	access := newAccessToken(t)
	f.enrollClaude(t, "a@example.com", access, f.clk.now().Add(8*time.Hour))
	sse := fixture(t, "anthropic/messages-text.sse")
	rig := &budgetRig{f: f, store: &runcreds.Store{DB: f.d.Owner, Now: f.clk.now}, act: &RunActivity{Now: f.clk.now},
		release: make(chan struct{}), entered: make(chan struct{}, 4)}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		if r.Header.Get("X-Test-Hold") == "" {
			_, _ = w.Write(sse)
			return
		}
		_, _ = io.WriteString(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
		w.(http.Flusher).Flush()
		rig.entered <- struct{}{}
		select {
		case <-rig.release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(sse)
	}))
	t.Cleanup(upstream.Close)
	u, _ := url.Parse(upstream.URL)

	pool := f.pool(t)
	verifier := &gatewayauth.Verifier{DB: pool, Now: f.clk.now}
	logins := &Logins{DB: pool, Box: f.box, Now: f.clk.now}
	recorder := &Recorder{Store: &DBStore{DB: pool}, SpoolDir: t.TempDir(), FlushEvery: 20 * time.Millisecond, Logf: t.Logf}
	rig.budgets = &Budgets{DB: pool, Now: f.clk.now, Logf: t.Logf}
	proxy := &Proxy{Providers: []*Provider{Anthropic(u)}, Verifier: verifier, WhoIs: &fakeWhoIs{host: "host-a"},
		Logins: logins, Recorder: recorder, Budgets: rig.budgets, Activity: rig.act, Logf: t.Logf, Now: f.clk.now}
	verifier.OnCut = func(id string) { proxy.Cut(id) }
	runUntilCleanup(t, func(c context.Context) { _ = verifier.Run(c) })
	runUntilCleanup(t, func(c context.Context) { _ = logins.Run(c) })
	runUntilCleanup(t, func(c context.Context) { recorder.Run(c) })
	eventually(t, "listening", func() bool { return verifier.Listening() && logins.Listening() })
	rig.gw = httptest.NewServer(proxy)
	t.Cleanup(rig.gw.Close)
	return rig
}

// run makes a V2 (container) run of account 1 on host-a, and an igt_ for it with spec.
func (rig *budgetRig) run(t *testing.T, spec runcreds.GatewaySpec) (runID, tok, credID string) {
	t.Helper()
	ctx := context.Background()
	o := rig.f.d.Owner
	var wf string
	if err := o.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'task', 1, now(), now()) RETURNING id::text`).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, 1, '{"steps":[]}'::jsonb, now())`, wf); err != nil {
		t.Fatal(err)
	}
	if err := o.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES (1, $1, 1, 'host-a', 'Capped run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, wf).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	root, _, err := rig.store.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{RunID: runID}, ContainerID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	sec, g, err := rig.store.MintGateway(ctx, root.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: "c1"}, spec)
	if err != nil {
		t.Fatal(err)
	}
	return runID, sec.Reveal(), g.ID
}

func (rig *budgetRig) request(t *testing.T, tok string, hold bool) *http.Request {
	t.Helper()
	req, _ := http.NewRequest("POST", rig.gw.URL+"/anthropic/v1/messages", strings.NewReader(`{"stream":true}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	if hold {
		req.Header.Set("X-Test-Hold", "1")
	}
	return req
}

func (rig *budgetRig) send(t *testing.T, tok string) (int, gatewayError) {
	t.Helper()
	resp, err := rawClient.Do(rig.request(t, tok, false))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var e gatewayError
	_ = json.Unmarshal(b, &e)
	return resp.StatusCode, e
}

// A run over its cap is refused with intelligence_budget_exceeded once its use is recorded; the
// gateway moves the V2 run to waiting_budget and records one budget event. A host-scoped token over
// its own cap raises an alert instead.
func TestCapRefusalSignalsTheServer(t *testing.T) {
	t.Parallel()
	rig := newBudgetRig(t)
	ctx := context.Background()
	o := rig.f.d.Owner
	runID, tok, credID := rig.run(t, runcreds.GatewaySpec{Providers: []string{"claude"}, CapTokens: 10})
	if s, _ := rig.send(t, tok); s != 200 {
		t.Fatalf("first request, under the cap: %d", s)
	}
	// Once the first turn's tokens are recorded, the run is over its cap of 10.
	var e gatewayError
	eventually(t, "the cap refusal", func() bool {
		var s int
		s, e = rig.send(t, tok)
		return s == http.StatusForbidden
	})
	if e.Error.Type != "intelligence_budget_exceeded" {
		t.Fatalf("refusal %+v", e)
	}
	if s, _ := rig.send(t, tok); s != http.StatusForbidden {
		t.Fatalf("again: %d", s)
	}
	var status string
	var exceeded bool
	if err := o.QueryRow(ctx, `SELECT r.status, d.cap_exceeded_at IS NOT NULL FROM workflow_runs r, derived_credentials d
		WHERE r.id = $1 AND d.id = $2`, runID, credID).Scan(&status, &exceeded); err != nil {
		t.Fatal(err)
	}
	if status != "waiting_budget" || !exceeded {
		t.Errorf("after the refusal: run %s, cap_exceeded_at set %v", status, exceeded)
	}
	var events int
	var action string
	var used, capTokens int64
	if err := o.QueryRow(ctx, `SELECT count(*), min(action), min(used_tokens), min(cap_tokens) FROM gateway_budget_events WHERE run_id = $1`, runID).
		Scan(&events, &action, &used, &capTokens); err != nil {
		t.Fatal(err)
	}
	if events != 1 || action != "waiting_budget" || used <= 10 || capTokens != 10 {
		t.Errorf("budget events: %d %s used %d cap %d, want one waiting_budget", events, action, used, capTokens)
	}
	var over bool
	if err := o.QueryRow(ctx, `SELECT over_cap FROM run_gateway_budgets WHERE run_id = $1`, runID).Scan(&over); err != nil || !over {
		t.Errorf("run_gateway_budgets over_cap %v (%v)", over, err)
	}

	// A host-scoped (canary) token: an alert, not a run state.
	sec, hg, err := rig.store.MintHostGateway(ctx, 1, "host-a", runcreds.GatewaySpec{Providers: []string{"claude"}, CapTokens: 10})
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := rig.send(t, sec.Reveal()); s != 200 {
		t.Fatalf("host token, under the cap: %d", s)
	}
	eventually(t, "the host token's cap refusal", func() bool { s, _ := rig.send(t, sec.Reveal()); return s == http.StatusForbidden })
	if err := o.QueryRow(ctx, `SELECT count(*), min(action) FROM gateway_budget_events WHERE credential_id = $1 AND run_id IS NULL`, hg.ID).
		Scan(&events, &action); err != nil {
		t.Fatal(err)
	}
	if events != 1 || action != "alert" {
		t.Errorf("host token events: %d %s, want one alert", events, action)
	}
}

// use records tokens the run used through the gateway.
func (rig *budgetRig) use(t *testing.T, runID string, tokens int64) {
	t.Helper()
	if _, err := rig.f.d.Owner.Exec(t.Context(), `INSERT INTO gateway_requests (account_id, run_id, host, provider, status, started_at, input_tokens)
		VALUES (1, $1, 'host-a', 'claude', 200, $2, $3)`, runID, rig.f.clk.now(), tokens); err != nil {
		t.Fatal(err)
	}
}

func (rig *budgetRig) setStatus(t *testing.T, runID, status string) {
	t.Helper()
	if _, err := rig.f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = $2 WHERE id = $1`, runID, status); err != nil {
		t.Fatal(err)
	}
}

// signal is a run's status, its row's version (it changes with every write) and how many budget
// events it has.
func (rig *budgetRig) signal(t *testing.T, runID string) (status, version string, events int) {
	t.Helper()
	if err := rig.f.d.Owner.QueryRow(t.Context(), `SELECT status, xmin::text || '/' || updated_at::text,
		(SELECT count(*) FROM gateway_budget_events e WHERE e.run_id = r.id) FROM workflow_runs r WHERE id = $1`, runID).
		Scan(&status, &version, &events); err != nil {
		t.Fatal(err)
	}
	return
}

// refused sends one call and wants it refused over the cap.
func (rig *budgetRig) refused(t *testing.T, tok string) {
	t.Helper()
	if s, e := rig.send(t, tok); s != http.StatusForbidden || e.Error.Type != errBudgetExceeded {
		t.Fatalf("over the cap: %d %+v", s, e)
	}
}

// nextRoot gives the run the root its next container ("c2") gets.
func (rig *budgetRig) nextRoot(t *testing.T, runID string) runcreds.Secret {
	t.Helper()
	root, _, err := rig.store.Mint(t.Context(), runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{RunID: runID}, ContainerID: "c2", Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// mint derives a gateway token from a nextRoot.
func (rig *budgetRig) mint(t *testing.T, root runcreds.Secret, capTokens int64) string {
	t.Helper()
	sec, _, err := rig.store.MintGateway(t.Context(), root.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: "c2"},
		runcreds.GatewaySpec{Providers: []string{"claude"}, CapTokens: capTokens})
	if err != nil {
		t.Fatal(err)
	}
	return sec.Reveal()
}

// notified collects what is announced on a NOTIFY channel until the returned func reads it.
func (rig *budgetRig) notified(t *testing.T, channel string) func() []string {
	t.Helper()
	pc, err := rig.f.pool(t).Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	conn := pc.Hijack()
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(t.Context(), "LISTEN "+channel); err != nil {
		t.Fatal(err)
	}
	return func() []string {
		t.Helper()
		// Every notification sent before this one is delivered before it.
		if _, err := rig.f.d.Owner.Exec(t.Context(), `SELECT pg_notify($1, 'end')`, channel); err != nil {
			t.Fatal(err)
		}
		var got []string
		for {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			n, err := conn.WaitForNotification(ctx)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			if n.Payload == "end" {
				return got
			}
			got = append(got, n.Payload)
		}
	}
}

// A run that reaches its cap while it is parked for a sign-off keeps that status, and says it waits
// on its budget at its first refused call after the approval, also with the same cap on a new
// token. It is still one event and one notice, and a run that has the status is not written again.
func TestRunOverItsCapWaitsAlsoAfterASignoff(t *testing.T) {
	t.Parallel()
	rig := newBudgetRig(t)
	runID, tok, _ := rig.run(t, runcreds.GatewaySpec{Providers: []string{"claude"}, CapTokens: 10})
	notices := rig.notified(t, BudgetChannel)
	rig.use(t, runID, 10)
	rig.setStatus(t, runID, "parked_signoff")
	rig.refused(t, tok)
	rig.refused(t, tok)
	if status, _, events := rig.signal(t, runID); status != "parked_signoff" || events != 1 {
		t.Fatalf("over the cap while parked: %s, %d events", status, events)
	}

	check := func(what, tok string) {
		t.Helper()
		rig.f.clk.add(time.Minute)
		rig.refused(t, tok)
		status, version, events := rig.signal(t, runID)
		if status != "waiting_budget" || events != 1 {
			t.Fatalf("%s: %s, %d events; want waiting_budget and the one event", what, status, events)
		}
		rig.f.clk.add(time.Minute)
		for range 3 {
			rig.refused(t, tok)
		}
		if _, again, events := rig.signal(t, runID); again != version || events != 1 {
			t.Fatalf("%s: later refusals touched the run: %s, then %s (%d events)", what, version, again, events)
		}
	}
	rig.setStatus(t, runID, "running")
	check("approved", tok)
	// The next container's token has the same cap: the event of the run and cap is there already.
	rig.setStatus(t, runID, "starting")
	check("a new token with the same cap", rig.mint(t, rig.nextRoot(t, runID), 10))
	if got := notices(); len(got) != 1 {
		t.Errorf("notices %v, want one", got)
	}
}

// Refusals at the same time move the run once and announce it once; a run in any other status and
// a V1 run are left as they are.
func TestRepeatedCapRefusalsWriteOnce(t *testing.T) {
	t.Parallel()
	rig := newBudgetRig(t)
	runID, _, credID := rig.run(t, runcreds.GatewaySpec{Providers: []string{"claude"}, CapTokens: 10})
	g := gatewayauth.Grant{CredentialID: credID, AccountID: 1, RunID: runID, Host: "host-a", CapTokens: 10}
	notices, pages := rig.notified(t, BudgetChannel), rig.notified(t, "fleet")
	mine := func() (n int) {
		for _, p := range pages() {
			if strings.Contains(p, fleet.WorkflowRunTopic(runID)) {
				n++
			}
		}
		return n
	}
	// The transaction that last locked the run's row: a refusal with nothing to do takes no lock.
	locker := func() (xmax string) {
		t.Helper()
		if err := rig.f.d.Owner.QueryRow(t.Context(), `SELECT xmax::text FROM workflow_runs WHERE id = $1`, runID).Scan(&xmax); err != nil {
			t.Fatal(err)
		}
		return xmax
	}
	atOnce := func() {
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() { rig.budgets.Exceeded(context.Background(), g, "claude", 12) })
		}
		wg.Wait()
	}
	atOnce()
	if status, _, events := rig.signal(t, runID); status != "waiting_budget" || events != 1 {
		t.Fatalf("first refusals: %s, %d events", status, events)
	}
	if n, p := len(notices()), mine(); n != 1 || p != 1 {
		t.Fatalf("first refusals: %d notices, %d page updates, want one each", n, p)
	}
	rig.setStatus(t, runID, "running")
	mine()
	atOnce()
	if status, _, events := rig.signal(t, runID); status != "waiting_budget" || events != 1 {
		t.Fatalf("refused again: %s, %d events", status, events)
	}
	if n, p := len(notices()), mine(); n != 0 || p != 1 {
		t.Fatalf("refused again: %d notices, %d page updates, want only one page update", n, p)
	}
	for _, status := range []string{"parked_signoff", "waiting", "waiting_quota", "waiting_gateway", "waiting_budget", "stalled", "queued", "succeeded", "failed", "canceled"} {
		rig.setStatus(t, runID, status)
		_, before, _ := rig.signal(t, runID)
		lockedBefore := locker()
		atOnce()
		if locked := locker(); locked != lockedBefore {
			t.Errorf("a %s run was locked by a repeated refusal", status)
		}
		if got, after, events := rig.signal(t, runID); got != status || after != before || events != 1 {
			t.Errorf("a %s run became %s (%s, then %s), %d events", status, got, before, after, events)
		}
	}
	if _, err := rig.f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'running', runtime = 'paseo' WHERE id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	atOnce()
	if got, _, events := rig.signal(t, runID); got != "running" || events != 1 {
		t.Errorf("a V1 run became %s, %d events", got, events)
	}
}

// A run with a newer token that has room goes on: a late call on the old one is refused, but
// neither parks the run nor says that it waits. Once that token is over its cap or gone, it does.
func TestRunWithANewerTokenWithRoomGoesOn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, then string }{
		{"over its cap too", ""},
		{"revoked", `UPDATE derived_credentials SET revoked_at = $2 WHERE cap_tokens = 1000000 AND run_credential_id IN (SELECT id FROM run_credentials WHERE run_id = $1)`},
		{"expired", `UPDATE derived_credentials SET expires_at = $2 WHERE cap_tokens = 1000000 AND run_credential_id IN (SELECT id FROM run_credentials WHERE run_id = $1)`},
		{"without a provider", `UPDATE derived_credentials SET providers = '{}' WHERE cap_tokens = 1000000 AND minted_at <= $2 AND run_credential_id IN (SELECT id FROM run_credentials WHERE run_id = $1)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newBudgetRig(t)
			runID, _, _ := rig.run(t, runcreds.GatewaySpec{Providers: []string{"claude"}, CapTokens: 5})
			root := rig.nextRoot(t, runID)
			old := rig.mint(t, root, 10)
			rig.use(t, runID, 10)
			rig.refused(t, old)
			rig.f.clk.add(time.Second)
			newer := rig.mint(t, root, 1_000_000)
			rig.setStatus(t, runID, "running")
			_, before, _ := rig.signal(t, runID)
			if s, _ := rig.send(t, newer); s != 200 {
				t.Fatalf("the newer token: %d", s)
			}
			rig.refused(t, old)
			if status, after, events := rig.signal(t, runID); status != "running" || after != before || events != 1 {
				t.Fatalf("a late call on the old token: %s (%s, then %s), %d events", status, before, after, events)
			}
			if tc.then == "" {
				rig.use(t, runID, 1_000_000)
				rig.refused(t, newer)
			} else {
				if _, err := rig.f.d.Owner.Exec(t.Context(), tc.then, runID, rig.f.clk.now()); err != nil {
					t.Fatal(err)
				}
				rig.refused(t, old)
			}
			if status, _, _ := rig.signal(t, runID); status != "waiting_budget" {
				t.Fatalf("no token with room left: %s", status)
			}
		})
	}
}

// The first call an old token is refused may come when a newer one has room already: the run is
// not over its budget, so nothing says so.
func TestFirstRefusalBesideANewerTokenWithRoomSaysNothing(t *testing.T) {
	t.Parallel()
	rig := newBudgetRig(t)
	runID, _, _ := rig.run(t, runcreds.GatewaySpec{Providers: []string{"claude"}, CapTokens: 5})
	root := rig.nextRoot(t, runID)
	old := rig.mint(t, root, 10)
	rig.f.clk.add(time.Second)
	rig.mint(t, root, 1_000_000)
	rig.use(t, runID, 10)
	rig.refused(t, old)
	if status, _, events := rig.signal(t, runID); status != "running" || events != 0 {
		t.Fatalf("%s, %d events", status, events)
	}
}

// The gateway keeps a token's cap for a while: a call it still refuses after the cap was raised in
// place does not park the run again.
func TestRefusalWithACapRaisedSinceDoesNotPark(t *testing.T) {
	t.Parallel()
	rig := newBudgetRig(t)
	runID, _, credID := rig.run(t, runcreds.GatewaySpec{Providers: []string{"claude"}, CapTokens: 10})
	g := gatewayauth.Grant{CredentialID: credID, AccountID: 1, RunID: runID, Host: "host-a", CapTokens: 10}
	rig.budgets.Exceeded(t.Context(), g, "claude", 12)
	if _, err := rig.f.d.Owner.Exec(t.Context(), `UPDATE derived_credentials SET cap_tokens = 1000 WHERE id = $1`, credID); err != nil {
		t.Fatal(err)
	}
	rig.setStatus(t, runID, "running")
	rig.budgets.Exceeded(t.Context(), g, "claude", 12)
	if status, _, events := rig.signal(t, runID); status != "running" || events != 1 {
		t.Fatalf("%s, %d events", status, events)
	}
}

// A call refused over the cap is not life: the run's last request stays the last one that was not
// refused for it. Any other refusal counts.
func TestCallsRefusedOverTheCapAreNotLife(t *testing.T) {
	t.Parallel()
	rig := newBudgetRig(t)
	o := rig.f.d.Owner
	runID, tok, _ := rig.run(t, runcreds.GatewaySpec{Providers: []string{"claude"}, CapTokens: 10})
	last := func() time.Time {
		t.Helper()
		if err := rig.act.Flush(t.Context(), o, "gw-1"); err != nil {
			t.Fatal(err)
		}
		var at time.Time
		if err := o.QueryRow(t.Context(), `SELECT last_request_at FROM run_liveness_at($1, $2)`, runID, rig.f.clk.now()).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	recorded := func(typ string) {
		t.Helper()
		eventually(t, "the "+typ+" record", func() bool {
			var n int
			_ = o.QueryRow(t.Context(), `SELECT count(*) FROM gateway_requests WHERE run_id = $1 AND error_type = $2`, runID, typ).Scan(&n)
			return n > 0
		})
	}
	rig.use(t, runID, 10)
	used := rig.f.clk.now()
	rig.f.clk.add(time.Minute)
	rig.refused(t, tok)
	recorded(errBudgetExceeded)
	if at := last(); !at.Equal(used) {
		t.Fatalf("a call refused over the cap is the run's last request: %v, want %v", at, used)
	}
	rig.f.clk.add(time.Minute)
	req, _ := http.NewRequest("POST", rig.gw.URL+"/anthropic/v1/nothing", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a path the gateway does not forward: %d", resp.StatusCode)
	}
	recorded(errForbidden)
	if at := last(); at.Before(rig.f.clk.now()) {
		t.Fatalf("another refusal is not the run's last request: %v, want %v", at, rig.f.clk.now())
	}
}

// A soft revoke refuses the run's new requests within 5 seconds and lets its stream in flight
// finish; a hard one cuts it.
func TestRunGatewayRevokeSoftAndHard(t *testing.T) {
	t.Parallel()
	rig := newBudgetRig(t)
	ctx := context.Background()

	open := func(tok string) <-chan string {
		t.Helper()
		resp, err := rawClient.Do(rig.request(t, tok, true))
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("held stream: %d", resp.StatusCode)
		}
		<-rig.entered
		done := make(chan string, 1)
		go func() { b, _ := io.ReadAll(resp.Body); _ = resp.Body.Close(); done <- string(b) }()
		return done
	}

	// Soft.
	softRun, softTok, _ := rig.run(t, runcreds.GatewaySpec{Providers: []string{"claude"}})
	stream := open(softTok)
	if _, err := rig.store.RevokeRunGateway(ctx, 1, softRun, false); err != nil {
		t.Fatal(err)
	}
	revokedAt := time.Now()
	for {
		s, _ := rig.send(t, softTok)
		if s == http.StatusUnauthorized {
			break
		}
		if time.Since(revokedAt) > 5*time.Second {
			t.Fatalf("a new request still got %d 5 s after a soft revoke", s)
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case b := <-stream:
		t.Fatalf("a soft revoke ended the stream in flight: %q", b)
	case <-time.After(200 * time.Millisecond):
	}
	rig.release <- struct{}{}
	select {
	case b := <-stream:
		if !strings.Contains(b, "message_stop") {
			t.Fatalf("the stream in flight did not finish: %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream in flight did not finish after a soft revoke")
	}

	// Hard.
	hardRun, hardTok, hardID := rig.run(t, runcreds.GatewaySpec{Providers: []string{"claude"}})
	stream = open(hardTok)
	if _, err := rig.store.RevokeRunGateway(ctx, 1, hardRun, true); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-stream:
		if strings.Contains(b, "message_stop") {
			t.Fatalf("a hard revoke let the stream finish: %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a hard revoke did not cut the stream in flight within 5 s")
	}
	if s, _ := rig.send(t, hardTok); s != http.StatusUnauthorized {
		t.Fatalf("a new request after a hard revoke: %d", s)
	}
	eventually(t, "the cut stream's record", func() bool {
		var n int
		_ = rig.f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_requests WHERE credential_id = $1 AND error_type = 'revoked'`, hardID).Scan(&n)
		return n == 1
	})
}
