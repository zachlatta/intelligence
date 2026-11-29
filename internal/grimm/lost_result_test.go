package grimm

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// hireSlow hires name and lets its agent take startedAfter to come up, as devbox-subscriptions
// did in session c2ae77fe (hired 18:56:21Z, worker_started 69 s later). The host has not listed
// the new agent yet when the server learns its id.
func (r *rig) hireSlow(id, name, agent string, startedAfter time.Duration) {
	r.t.Helper()
	if _, err := r.s.HireWorker(r.t.Context(), r.acct, id, Hire{Name: name, Task: "do " + name + "'s part"}); err != nil {
		r.t.Fatal(err)
	}
	c := r.take("create_agent")
	r.later(startedAfter)
	r.succeed(c, `{"agentId":"`+agent+`"}`)
	r.reconcile(id) // worker_started
}

// refreshFindsItGone answers the supervisor's refresh_agent, sent before it marks a missing worker
// gone, as a host that has no such agent does.
func (r *rig) refreshFindsItGone(id, agent string) {
	r.t.Helper()
	ref := r.take(hostclient.RefreshAgentKind)
	if ref.Args["agentId"] != agent {
		r.t.Fatalf("refresh_agent args = %+v, want agentId %s", ref.Args, agent)
	}
	r.exec(`UPDATE commands SET status = 'failed', result = '{"agentGone":true}', error = 'Agent not found: `+agent+`', finished_at = now() WHERE id = $1`, ref.ID)
	r.reconcile(id)
}

func (r *rig) events(kind string) int64 {
	r.t.Helper()
	return r.one(`SELECT count(*) FROM grimm_events WHERE event = $1`, kind).(int64)
}

func TestASlowStartingWorkerIsNotMarkedGone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.ready()
	r.hireSlow(id, "devbox", "w1", 69*time.Second)
	r.later(21 * time.Millisecond)
	r.reconcile(id) // the host has not listed w1 yet
	if got := r.one(`SELECT status FROM grimm_workers WHERE name = 'devbox'`); got != "running" {
		t.Fatalf("21 ms after a 69 s start, devbox is %v, want running", got)
	}
	if n := r.events("worker_gone"); n != 0 {
		t.Fatalf("worker_gone fired %d times right after a slow start", n)
	}
	// still within the grace, measured from when it started
	r.later(50 * time.Second)
	r.reconcile(id)
	if got := r.one(`SELECT status FROM grimm_workers WHERE name = 'devbox'`); got != "running" {
		t.Fatalf("50 s after it started, devbox is %v, want running", got)
	}
	if n := r.events("worker_resuming"); n != 0 {
		t.Fatalf("worker_resuming fired %d times within the grace from its start", n)
	}
	// a worker the host never lists is still found gone, once the grace from its start ends and
	// a refresh finds no such agent
	r.later(15 * time.Second)
	r.reconcile(id)
	r.refreshFindsItGone(id, "w1")
	if got := r.one(`SELECT status FROM grimm_workers WHERE name = 'devbox'`); got != "archived" {
		t.Fatalf("65 s after it started and never listed, devbox is %v, want archived", got)
	}
	if n := r.events("worker_gone"); n != 1 {
		t.Fatalf("worker_gone = %d, want 1", n)
	}
}

// gone is a worker that started and that the host never listed, so the supervisor marked it gone.
func (r *rig) gone(id, name, agent string) {
	r.t.Helper()
	r.hireSlow(id, name, agent, time.Second)
	r.later(61 * time.Second)
	r.reconcile(id)
	r.refreshFindsItGone(id, agent)
	if got := r.one(`SELECT status FROM grimm_workers WHERE name = $1`, name); got != "archived" {
		r.t.Fatalf("%s is %v, want archived (gone)", name, got)
	}
}

func TestAGoneWorkerThatPostsAResultIsUnarchivedAndItsResultReachesTheManager(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.gone(id, "devbox", "w1")
	// it was alive all along: it posts its result on the bus
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: "result", Text: "Subscriptions: 4 found, table in desk."}); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT status FROM grimm_workers WHERE name = 'devbox'`); got != "running" {
		t.Fatalf("devbox = %v, want un-archived", got)
	}
	if n := r.one(`SELECT count(*) FROM grimm_events WHERE event = 'worker_unarchived' AND level = 'warn'`); n != int64(1) {
		t.Fatalf("worker_unarchived warn events = %v", n)
	}
	r.setAgent("w1", "running")
	r.setAgent("mgr", "idle")
	r.later(10 * time.Second)
	r.reconcile(id)
	up := r.take("send_message")
	if text, _ := up.Args["text"].(string); up.Args["agentId"] != "mgr" || !strings.Contains(text, "Subscriptions: 4 found") {
		t.Fatalf("update = %+v", up.Args)
	}
	if n := r.one(`SELECT count(*) FROM grimm_wakeups WHERE dropped`); n != int64(0) {
		t.Fatalf("dropped wakeups = %v", n)
	}
	// ctl result has it
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "result", Args: []string{"devbox"}})
	if err != nil || !strings.Contains(out, "Subscriptions: 4 found") {
		t.Fatalf("result = %q, %v", out, err)
	}
}

func TestAnArchivedWorkersResultQuestionAndBlockerAreNeverDropped(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "archive", Args: []string{"athena"}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct{ kind, text string }{
		{"chat", "Wrapping up now."},
		{"question", "Should the CSV keep its header?"},
		{"result", "csv2md done, 12 tests pass."},
	} {
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: p.kind, Text: p.text}); err != nil {
			t.Fatal(err)
		}
	}
	// a blocker wakeup (from a future kind) is kept the same way
	r.exec(`INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail, kind) VALUES ($1, $2, 'athena', 's', 'Blocked: no DB access.', 'blocker')`, id, r.acct)
	if got := r.one(`SELECT status FROM grimm_workers WHERE name = 'athena'`); got != "archived" {
		t.Fatalf("athena = %v, want archived", got)
	}
	if out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "result", Args: []string{"athena"}}); err != nil || !strings.Contains(out, "csv2md done, 12 tests pass.") {
		t.Fatalf("result = %q, %v", out, err)
	}
	if n := r.events("archived_worker_posted"); n != 3 {
		t.Fatalf("archived_worker_posted = %d, want 3", n)
	}
	r.exec(`DELETE FROM commands`)
	r.setAgent("mgr", "idle")
	r.later(10 * time.Second)
	r.reconcile(id)
	text, _ := r.take("send_message").Args["text"].(string)
	for _, want := range []string{"keep its header", "csv2md done", "no DB access"} {
		if !strings.Contains(text, want) {
			t.Errorf("update lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "Wrapping up") {
		t.Errorf("an archived worker's chat still reached the manager: %s", text)
	}
	if n := r.one(`SELECT count(*) FROM grimm_wakeups WHERE dropped`); n != int64(1) {
		t.Errorf("dropped wakeups = %v, want only the chat", n)
	}
}

func TestResultOfAnArchivedWorkerIsItsNewestBusResult(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready()
	r.started(id, "athena", "w1")
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "archive", Args: []string{"athena"}}); err != nil {
		t.Fatal(err)
	}
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "result", Args: []string{"athena"}})
	if err != nil || !strings.Contains(out, "no result or reply yet; it is archived") {
		t.Fatalf("result before any = %q, %v", out, err)
	}
	// still at work after it was archived: its results are what ctl result shows, newest first
	for _, text := range []string{"First draft.", "Final: csv2md done."} {
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: "result", Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: "chat", Text: "chatter"}); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT last_response FROM grimm_workers WHERE name = 'athena'`); got != "" {
		t.Fatalf("last_response = %q, want it left to the final reply", got)
	}
	out, err = r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "result", Args: []string{"athena"}})
	if err != nil || !strings.Contains(out, "Final: csv2md done.") || strings.Contains(out, "First draft") || !strings.Contains(out, "athena -> grimm [result]") {
		t.Fatalf("result = %q, %v", out, err)
	}
}

func TestArchivingAWorkerKeepsItsPendingResultQuestionAndBlocker(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()
	id := r.ready() // the manager is mid-turn: news waits
	r.started(id, "athena", "w1")
	for _, p := range []struct{ kind, text string }{
		{"chat", "Wrapping up now."},
		{"question", "Should the CSV keep its header?"},
		{"result", "csv2md done, 12 tests pass."},
	} {
		if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "w1", Call{Verb: "bus-post", To: "grimm", Kind: p.kind, Text: p.text}); err != nil {
			t.Fatal(err)
		}
	}
	r.exec(`INSERT INTO grimm_wakeups (session_id, account_id, worker, summary, detail, kind) VALUES ($1, $2, 'athena', 's', 'Blocked: no DB access.', 'blocker')`, id, r.acct)
	// the manager archives athena before flushUpdates runs
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr", Call{Verb: "archive", Args: []string{"athena"}}); err != nil {
		t.Fatal(err)
	}
	r.exec(`DELETE FROM commands`)
	r.setAgent("mgr", "idle")
	r.later(10 * time.Second)
	r.reconcile(id)
	text, _ := r.take("send_message").Args["text"].(string)
	for _, want := range []string{"keep its header", "csv2md done", "no DB access"} {
		if !strings.Contains(text, want) {
			t.Errorf("update lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "Wrapping up") {
		t.Errorf("an archived worker's chat still reached the manager: %s", text)
	}
	if n := r.one(`SELECT count(*) FROM grimm_wakeups WHERE dropped`); n != int64(1) {
		t.Errorf("dropped wakeups = %v, want only the chat", n)
	}
}
