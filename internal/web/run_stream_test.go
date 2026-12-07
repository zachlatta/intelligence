package web

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// openRunStream opens the run page's stream for runID as cookie's account (none: signed out),
// resuming after lastID when it is set.
func openRunStream(t *testing.T, srv *httptest.Server, cookie *http.Cookie, runID, lastID string) (*http.Response, *bufio.Reader) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/workflow-runs/"+runID+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, bufio.NewReader(resp.Body)
}

// runStreamLog is what a run page stream sent, in order.
type runStreamLog struct {
	frames []sseFrame
	lastID string
}

func (l *runStreamLog) read(t *testing.T, r *bufio.Reader, until func(sseFrame) bool) sseFrame {
	t.Helper()
	for {
		f := readSSEEvent(t, r, 10*time.Second)
		l.frames = append(l.frames, f)
		if f.ID != "" {
			l.lastID = f.ID
		}
		if until(f) {
			return f
		}
	}
}

func (l *runStreamLog) of(event string) []sseFrame {
	var out []sseFrame
	for _, f := range l.frames {
		if f.Event == event {
			out = append(out, f)
		}
	}
	return out
}

func decodeFrame[T any](t *testing.T, f sseFrame) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(f.Data), &v); err != nil {
		t.Fatalf("decode %s %q: %v", f.Event, f.Data, err)
	}
	return v
}

// blocksFor is the agent's blocks events in l, joined.
func (l *runStreamLog) blocksFor(t *testing.T, agent string) []runStreamBlocks {
	t.Helper()
	var out []runStreamBlocks
	for _, f := range l.of("blocks") {
		if b := decodeFrame[runStreamBlocks](t, f); b.AgentID == agent {
			out = append(out, b)
		}
	}
	return out
}

func streamedHTML(bs []runStreamBlocks) string {
	var b strings.Builder
	for _, x := range bs {
		for _, blk := range x.Blocks {
			b.WriteString(blk.HTML)
		}
	}
	return b.String()
}

// TestRunPageStreamSendsTheRunItsMovesAndEveryAgentsTranscript: the run page's stream opens with
// the run, its agents, its moves rendered as the page shows them, and each agent's transcript as
// rendered blocks with collapsible tool calls; then it sends what changes as it happens: a tool
// call that finishes replaces its block, a new move arrives as one event.
func TestRunPageStreamSendsTheRunItsMovesAndEveryAgentsTranscript(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	demo := seedRunPageDemo(t, d, h)
	srv := serve(t, h)

	resp, r := openRunStream(t, srv, h.cookie, demo.Live, "")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var log runStreamLog
	first := log.read(t, r, func(sseFrame) bool { return true })
	if first.Event != "run" {
		t.Fatalf("first event = %+v, want run", first)
	}
	state := decodeFrame[runStreamRun](t, first)
	if state.Status != workflow.Running || state.Step != 1 || state.Terminal || state.CurrentActivity != "Running the payment worker tests" {
		t.Fatalf("run = %+v", state)
	}
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })

	agents := decodeFrame[runStreamAgents](t, log.of("agents")[0])
	roles := map[string]string{}
	for _, a := range agents.Agents {
		roles[a.ID] = a.Role
		if a.URL != "/hosts/host-1/agents/"+a.ID {
			t.Errorf("agent %s url = %q", a.ID, a.URL)
		}
	}
	if roles["orch-live"] != "orchestrator" || roles["plan-live"] != "sub-agent" || roles["build-live"] != "sub-agent" {
		t.Fatalf("agents = %+v", agents.Agents)
	}
	if _, other := roles["orch-ask"]; other {
		t.Fatalf("another run's orchestrator is in this run's agents: %+v", agents.Agents)
	}

	events := log.of("run_event")
	if len(events) != 6 {
		t.Fatalf("run events = %d, want 6: %+v", len(events), events)
	}
	next := decodeFrame[runStreamEvent](t, events[3])
	if next.Kind != "next" || !next.Transition || next.StepTitle != "Plan the change" || next.ToStepTitle != "Build and test" ||
		!strings.Contains(next.HTML, "Done: Plan written") || next.ID == 0 {
		t.Fatalf("next event = %+v", next)
	}
	if st := decodeFrame[runStreamEvent](t, events[4]); st.Kind != "status" || st.Transition {
		t.Fatalf("status event = %+v", st)
	}

	orch := streamedHTML(log.blocksFor(t, "orch-live"))
	for _, want := range []string{"Moving to <strong>Build and test</strong>", `class="tool`, "<summary>", "Builder: Make the change test-first"} {
		if !strings.Contains(orch, want) {
			t.Errorf("orchestrator blocks lack %q:\n%s", want, orch)
		}
	}
	build := log.blocksFor(t, "build-live")
	if len(build) != 1 || build[0].From != 0 || !build[0].Reset || build[0].URL != "/hosts/host-1/agents/build-live" {
		t.Fatalf("builder blocks = %+v", build)
	}
	last := build[0].Blocks[len(build[0].Blocks)-1]
	if last.Kind != "tools" || !strings.Contains(last.HTML, "go test ./internal/payments/...") || !strings.Contains(last.HTML, `badge run`) || last.At == nil {
		t.Fatalf("builder's last block = %+v", last)
	}
	if strings.Contains(streamedHTML(build), "<script") {
		t.Fatal("blocks carry a script")
	}

	// The running test finishes: the builder's last block comes again, from its first entry.
	if err := demo.replace(t.Context(), "build-live", time.Now(), demoTool("Bash", "completed", map[string]any{"type": "shell", "command": "go test ./internal/payments/...", "output": "ok  \texample/shop/internal/payments\t0.4s", "exitCode": 0})); err != nil {
		t.Fatal(err)
	}
	f := log.read(t, r, func(f sseFrame) bool { return f.Event == "blocks" })
	upd := decodeFrame[runStreamBlocks](t, f)
	if upd.AgentID != "build-live" || upd.Reset || upd.From != last.Seq || len(upd.Blocks) != 1 ||
		strings.Contains(upd.Blocks[0].HTML, "badge run") || !strings.Contains(upd.Blocks[0].HTML, "example/shop/internal/payments") {
		t.Fatalf("update = %+v (last block seq %d)", upd, last.Seq)
	}
	if f.ID == "" {
		t.Fatal("blocks event has no id to resume from")
	}

	// A new move comes as one event, and the run's new state with it.
	var acct int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM workflow_runs WHERE id = $1`, demo.Live).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step, text) VALUES ($1, $2, now(), 'next', 1, 2, 'Built: payment tests pass')`, demo.Live, acct); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET step = 2 WHERE id = $1`, demo.Live); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), fleet.NotifySQL, fleet.WorkflowRunTopic(demo.Live)); err != nil {
		t.Fatal(err)
	}
	ev := decodeFrame[runStreamEvent](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "run_event" }))
	if ev.Kind != "next" || ev.ToStepTitle != "Independent review" || !strings.Contains(ev.HTML, "Built: payment tests pass") {
		t.Fatalf("live move = %+v", ev)
	}
	st := decodeFrame[runStreamRun](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "run" }))
	if st.Step != 2 {
		t.Fatalf("run after the move = %+v", st)
	}

	// Reconnecting with the last id sends what is new only: no move or block it already sent.
	_ = resp.Body.Close()
	_, r2 := openRunStream(t, srv, h.cookie, demo.Live, log.lastID)
	var log2 runStreamLog
	log2.read(t, r2, func(f sseFrame) bool { return f.Event == "ready" })
	if n := len(log2.of("run_event")); n != 0 {
		t.Fatalf("resumed stream resent %d moves", n)
	}
	if n := len(log2.of("blocks")); n != 0 {
		t.Fatalf("resumed stream resent %d blocks: %+v", n, log2.of("blocks"))
	}
}

// TestRunPageStreamIsTheAccountsOwn: signed out, the stream refuses; another account's run is not
// found; a malformed id is not found.
func TestRunPageStreamIsTheAccountsOwn(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	demo := seedRunPageDemo(t, d, h)
	srv := serve(t, h)
	if resp, _ := openRunStream(t, srv, nil, demo.Live, ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("signed out = %d", resp.StatusCode)
	}
	other := sessionFor(t, h.store, extraAccountFor(t, h, "someone-else"))
	if resp, _ := openRunStream(t, srv, other, demo.Live, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("another account = %d", resp.StatusCode)
	}
	if resp, _ := openRunStream(t, srv, h.cookie, "not-a-run", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bad id = %d", resp.StatusCode)
	}
}

// TestRunPageStreamEndsForAFinishedRun: a run that finished minutes ago is sent whole, then done,
// and the stream closes.
func TestRunPageStreamEndsForAFinishedRun(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	demo := seedRunPageDemo(t, d, h)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'succeeded', finished_at = now() - interval '2 minutes' WHERE id = $1`, demo.Ask); err != nil {
		t.Fatal(err)
	}
	srv := serve(t, h)
	_, r := openRunStream(t, srv, h.cookie, demo.Ask, "")
	var log runStreamLog
	done := log.read(t, r, func(f sseFrame) bool { return f.Event == "done" })
	if st := decodeFrame[runStreamRun](t, done); !st.Terminal || st.Status != workflow.Succeeded {
		t.Fatalf("done = %+v", st)
	}
	if !strings.Contains(streamedHTML(log.blocksFor(t, "review-ask")), "No blocking findings") {
		t.Fatal("finished run's reviewer transcript was not sent")
	}
	if _, err := r.ReadString('\n'); err != io.EOF {
		t.Fatalf("stream after done: %v, want EOF", err)
	}
}

// TestRunPageStreamSendsOnlyTheTailOfALongTranscript: a long transcript starts at its last
// runStreamTail entries, marked truncated, so the page links to the whole.
func TestRunPageStreamSendsOnlyTheTailOfALongTranscript(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	demo := seedRunPageDemo(t, d, h)
	ctx := context.Background()
	items := make([]string, runStreamTail+20)
	for i := range items {
		items[i] = demoText("assistant_message", "line "+strings.Repeat("x", i%7))
	}
	if err := demo.add(ctx, "plan-live", time.Now(), items...); err != nil {
		t.Fatal(err)
	}
	srv := serve(t, h)
	_, r := openRunStream(t, srv, h.cookie, demo.Live, "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	plan := log.blocksFor(t, "plan-live")
	if len(plan) != 1 || !plan[0].Truncated || len(plan[0].Blocks) != runStreamTail || plan[0].From != demo.seq["plan-live"]-runStreamTail+1 {
		t.Fatalf("plan blocks: %d events, truncated=%v, %d blocks, from %d", len(plan), plan[0].Truncated, len(plan[0].Blocks), plan[0].From)
	}
	if orch := log.blocksFor(t, "orch-live"); len(orch) != 1 || orch[0].Truncated {
		t.Fatalf("short transcript marked truncated: %+v", orch)
	}
}

// TestRunPageChatFollowsTheStream: the run page's chat lists what the stream sends in time order,
// replaces an agent's tail, follows the newest until the reader scrolls up, and filters by agent
// (ts/workflows_run_chat.test.ts).
func TestRunPageChatFollowsTheStream(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/workflows_run_chat.test.ts", "")
}
