package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

// budgetRig is the gateway as deployed for caps and revocation, against Postgres: the verifier
// listening (OnCut wired to the proxy), the DB budgets, and the recorder writing rows.
type budgetRig struct {
	f       dbFixture
	store   *runcreds.Store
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
	rig := &budgetRig{f: f, store: &runcreds.Store{DB: f.d.Owner, Now: f.clk.now}, release: make(chan struct{}), entered: make(chan struct{}, 4)}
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
	proxy := &Proxy{Providers: []*Provider{Anthropic(u)}, Verifier: verifier, WhoIs: &fakeWhoIs{host: "host-a"},
		Logins: logins, Recorder: recorder, Budgets: &Budgets{DB: pool, Now: f.clk.now, Logf: t.Logf}, Logf: t.Logf}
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
