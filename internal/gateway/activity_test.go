package gateway

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
)

// activityRun is a V2 run of account 1, with no container yet.
func activityRun(t *testing.T, d dbtest.DB) (run string) {
	t.Helper()
	if err := d.Owner.QueryRow(t.Context(), `WITH w AS (INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'activity', 1, now(), now()) RETURNING id),
		v AS (INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) SELECT id, 1, 1, '{"steps":[]}', now() FROM w)
		INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime)
		SELECT 1, id, 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container' FROM w RETURNING id::text`).Scan(&run); err != nil {
		t.Fatal(err)
	}
	return run
}

// The tracker counts each run's requests in flight and when it last started or finished one, and
// a flush writes the runs that changed or still have requests open to the containers they have; a
// session's or host token's requests (no run) are not tracked.
func TestRunActivityTracksAndFlushes(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	run := activityRun(t, f.d)
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO containers (kind, current, run_id, account_id, host, container_id, generation, status) VALUES
		('run', false, $1, 1, 'host-a', 'c0', 0, 'ready'), ('run', true, $1, 1, 'host-a', 'c1', 1, 'ready')`, run); err != nil {
		t.Fatal(err)
	}
	a := &RunActivity{Now: f.clk.now}
	start := f.clk.now()
	end1 := a.Begin(1, run)
	end2 := a.Begin(1, run)
	a.Begin(1, "")() // no run: nothing
	db := f.pool(t)
	flush := func() {
		t.Helper()
		if err := a.Flush(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	wrote := func(what string, wantOpen, wantCalled time.Time) {
		t.Helper()
		var open, called time.Time
		if err := f.d.Owner.QueryRow(ctx, `SELECT gateway_open_at, gateway_called_at FROM containers WHERE run_id = $1 AND current`, run).Scan(&open, &called); err != nil {
			t.Fatal(err)
		}
		if !open.Equal(wantOpen) || !called.Equal(wantCalled) {
			t.Fatalf("%s: open %v and called %v, want %v and %v", what, open, called, wantOpen, wantCalled)
		}
	}
	flush()
	wrote("two open", start, start)
	// Open requests are written every flush, so the watchdog sees them go on.
	f.clk.add(30 * time.Second)
	flush()
	open := f.clk.now()
	wrote("refresh", open, start)
	f.clk.add(time.Minute)
	end1()
	end2()
	f.clk.add(time.Minute)
	// A tunnel's bytes are activity too (a tool polling GitHub through the CONNECT proxy).
	a.Touch(1, run)
	touched := f.clk.now()
	flush()
	wrote("closed and touched", open, touched)
	// Nothing changed and nothing open: the run is forgotten and its row left alone.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE containers SET gateway_called_at = $1 WHERE current`, start); err != nil {
		t.Fatal(err)
	}
	f.clk.add(30 * time.Second)
	flush()
	wrote("idle", open, start)
	if got := a.Len(); got != 0 {
		t.Fatalf("tracker kept %d idle runs", got)
	}
	var others int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM containers WHERE NOT current AND (gateway_open_at IS NOT NULL OR gateway_called_at IS NOT NULL)`).Scan(&others); err != nil || others != 0 {
		t.Fatalf("%d containers the run had before were written (%v)", others, err)
	}
}

// A flush waits for no other transaction. What it has to say of a run whose container one holds goes with the next
// flush, and is let go after a few when the run has no container at all.
func TestRunActivityLeavesATakenContainerForTheNextFlush(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	run := activityRun(t, f.d)
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO containers (kind, current, run_id, account_id, host, container_id, status) VALUES ('run', true, $1, 1, 'host-a', 'c0', 'ready')`, run); err != nil {
		t.Fatal(err)
	}
	a := &RunActivity{Now: f.clk.now}
	a.Begin(1, run)()
	a.Begin(1, "00000000-0000-4000-8000-000000000000")() // a run the database does not have
	called := f.clk.now()
	db := f.pool(t)
	flush := func(left int) {
		t.Helper()
		f.clk.add(30 * time.Second)
		if err := a.Flush(ctx, db); err != nil {
			t.Fatal(err)
		}
		if got := a.Len(); got != left {
			t.Fatalf("%d runs are left for the next flush, want %d", got, left)
		}
	}
	tx, err := f.d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM containers FOR NO KEY UPDATE`); err != nil {
		t.Fatal(err)
	}
	flush(2)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	flush(1)
	var got time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT gateway_called_at FROM containers`).Scan(&got); err != nil || !got.Equal(called) {
		t.Fatalf("called at %v (%v), want %v", got, err, called)
	}
	flush(1)
	flush(0)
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
