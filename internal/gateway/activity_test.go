package gateway

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// The tracker counts each run's requests in flight and when it last started or finished one, and
// a flush writes the runs that changed or still have requests open; a session's or host token's
// requests (no run) are not tracked.
func TestRunActivityTracksAndFlushes(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	var wf, run, gone string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES (1, 'activity', 1, now(), now()) RETURNING id::text`).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		VALUES ($1, 1, 1, '{"steps":[]}'::jsonb, now())`, wf); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		VALUES (1, $1, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container') RETURNING id::text`, wf).Scan(&run); err != nil {
		t.Fatal(err)
	}
	gone = "00000000-0000-4000-8000-000000000000" // a run the database does not have: skipped
	a := &RunActivity{Now: f.clk.now}
	start := f.clk.now()
	end1 := a.Begin(1, run)
	end2 := a.Begin(1, run)
	a.Begin(1, "")() // no run: nothing
	a.Begin(1, gone)()
	db := f.pool(t)
	row := func() (inFlight int, last, updated time.Time) {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, `SELECT in_flight, last_request_at, updated_at FROM gateway_run_activity WHERE run_id = $1 AND instance = 'gw-1'`, run).
			Scan(&inFlight, &last, &updated); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := a.Flush(ctx, db, "gw-1"); err != nil {
		t.Fatal(err)
	}
	if n, last, updated := row(); n != 2 || !last.Equal(start) || !updated.Equal(start) {
		t.Fatalf("two open: %d %v %v", n, last, updated)
	}
	// Open requests are written every flush, so their row stays fresh.
	f.clk.add(30 * time.Second)
	if err := a.Flush(ctx, db, "gw-1"); err != nil {
		t.Fatal(err)
	}
	if n, last, updated := row(); n != 2 || !last.Equal(start) || !updated.Equal(f.clk.now()) {
		t.Fatalf("refresh: %d %v %v", n, last, updated)
	}
	f.clk.add(time.Minute)
	end1()
	end2()
	ended := f.clk.now()
	f.clk.add(time.Minute)
	// A tunnel's bytes are activity too (a tool polling GitHub through the CONNECT proxy).
	a.Touch(1, run)
	touched := f.clk.now()
	if err := a.Flush(ctx, db, "gw-1"); err != nil {
		t.Fatal(err)
	}
	if n, last, _ := row(); n != 0 || !last.Equal(touched) {
		t.Fatalf("closed and touched (ended %v): %d %v", ended, n, last)
	}
	// Nothing changed and nothing open: the run is forgotten and its row left alone.
	f.clk.add(30 * time.Second)
	if err := a.Flush(ctx, db, "gw-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, updated := row(); !updated.Equal(touched) {
		t.Fatalf("idle run rewritten at %v", updated)
	}
	if got := a.Len(); got != 0 {
		t.Fatalf("tracker kept %d idle runs", got)
	}
	var others int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_run_activity WHERE run_id <> $1`, run).Scan(&others); err != nil || others != 0 {
		t.Fatalf("rows for other runs: %d %v", others, err)
	}
}

// A failed flush keeps what it could not write for the next one.
func TestRunActivityKeepsUnwrittenChanges(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)}
	a := &RunActivity{Now: clk.now}
	run := "11111111-1111-4111-8111-111111111111"
	a.Begin(7, run)()
	rows := a.take()
	if len(rows) != 1 || rows[0].RunID != run || rows[0].InFlight != 0 || !rows[0].Last.Equal(clk.now()) {
		t.Fatalf("take: %+v", rows)
	}
	a.restore(rows)
	if again := a.take(); len(again) != 1 || !again[0].Last.Equal(clk.now()) {
		t.Fatalf("after restore: %+v", again)
	}
	if empty := a.take(); len(empty) != 0 {
		t.Fatalf("taken twice: %+v", empty)
	}
}

// A nil tracker (no database) is safe to call.
func TestNilRunActivity(t *testing.T) {
	t.Parallel()
	var a *RunActivity
	a.Begin(1, "11111111-1111-4111-8111-111111111111")()
	a.Touch(1, "11111111-1111-4111-8111-111111111111")
}

// A run's stream through the proxy is in flight while it streams, and the run's last request is
// when it ended.
func TestProxyCountsARunsStreamInFlight(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	h := newHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: ping\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		entered <- struct{}{}
		<-release
		_, _ = io.WriteString(w, "event: message_stop\ndata: {}\n\n")
	}))
	h.proxy.Activity = &RunActivity{}
	const run = "22222222-2222-4222-8222-222222222222"
	tok := newGatewayToken(t)
	h.verifier.add(tok, gatewayauth.Grant{CredentialID: "00000000-0000-4000-8000-0000000000d1", AccountID: 1, RunID: run,
		Host: "host-a", Providers: []string{"claude"}})
	resp, err := rawClient.Do(h.request(t, "POST", "/anthropic/v1/messages", tok, strings.NewReader("{}")))
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	inFlight := func() (int, bool) {
		for _, r := range h.proxy.Activity.peek() {
			if r.RunID == run {
				return r.InFlight, true
			}
		}
		return 0, false
	}
	if n, ok := inFlight(); !ok || n != 1 {
		t.Fatalf("streaming: in flight %d (%v)", n, ok)
	}
	close(release)
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	h.rec.wait(t, 1)
	if n, ok := inFlight(); !ok || n != 0 {
		t.Fatalf("finished: in flight %d (%v)", n, ok)
	}
}
