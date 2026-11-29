package grimm

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

type spyPush struct {
	mu   sync.Mutex
	sent []sentPush
}

type sentPush struct {
	accountID int64
	subID     string
	msg       webpush.Message
}

func (p *spyPush) SendSubscription(_ context.Context, accountID int64, subID string, msg webpush.Message) (bool, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, sentPush{accountID: accountID, subID: subID, msg: msg})
	return true, false, nil
}

func (p *spyPush) all() []sentPush {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]sentPush, len(p.sent))
	copy(out, p.sent)
	return out
}

func (p *spyPush) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = nil
}

// addTestSub inserts a dummy push_subscriptions row for r.acct and returns its UUID.
func (r *rig) addTestSub(name string) string {
	r.t.Helper()
	var id string
	err := r.d.Owner.QueryRow(r.t.Context(), `INSERT INTO push_subscriptions
		(account_id, endpoint_hash, endpoint_host, user_agent, subscription_sealed)
		VALUES ($1, $2, 'push.example.test', $3, '\x01'::bytea) RETURNING id::text`,
		r.acct, webpush.EndpointHash("https://push.example.test/"+name), name).Scan(&id)
	if err != nil {
		r.t.Fatalf("insert push_subscriptions: %v", err)
	}
	return id
}

func (r *rig) succeedCmd(kind string, result hostclient.CommandResult) {
	r.t.Helper()
	b, _ := json.Marshal(result)
	r.succeed(r.take(kind), string(b))
}

// startLiveSession creates a session, completes its worktree + manager startup, and leaves manager idle.
func (r *rig) startLiveSession(title string) (sessionID, managerAgentID string) {
	r.t.Helper()
	ctx := r.t.Context()
	sid, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app", Title: title})
	if err != nil {
		r.t.Fatal(err)
	}
	r.succeedCmd(hostclient.CreateWorkspaceKind, hostclient.CommandResult{WorkspaceID: "ws-1"})
	if err := r.s.Reconcile(ctx, sid); err != nil {
		r.t.Fatal(err)
	}
	r.succeedCmd(hostclient.CreateAgentKind, hostclient.CommandResult{AgentID: "mgr-1"})
	if err := r.s.Reconcile(ctx, sid); err != nil {
		r.t.Fatal(err)
	}
	r.agents = []hostclient.Agent{{ID: "mgr-1", WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	return sid, "mgr-1"
}

func (r *rig) addManagerReply(agentID string, seq int, text string) {
	r.t.Helper()
	item, _ := json.Marshal(map[string]any{"type": "assistant_message", "text": text})
	r.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', $1, 'e1', $2) ON CONFLICT (host, agent_id) DO NOTHING`, agentID, r.s.now())
	r.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, at, item)
		VALUES ('host-1', $1, $2, $2, $3, $4)
		ON CONFLICT (host, agent_id, seq_start) DO UPDATE SET item = EXCLUDED.item, at = EXCLUDED.at`,
		agentID, seq, r.s.now(), item)
}

func TestPushPhoneVsDesktopAndSingleSubscriptionRouting(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	spy := &spyPush{}
	r.s.Push = spy
	ctx := t.Context()

	phoneA := r.addTestSub("iPhone-A")
	phoneB := r.addTestSub("iPhone-B")
	desktop := r.addTestSub("Desktop-Chrome")

	sid, mgr := r.startLiveSession("Billing fix")

	// 1. Desktop message -> manager replies -> NEVER pushes.
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "check billing", MessageOrigin{
		DeviceID: "dev-desktop", SubscriptionID: desktop, IsPhone: false,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "running"}}
	r.report()
	r.addManagerReply(mgr, 1, "Looking at billing now.")
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if got := spy.all(); len(got) != 0 {
		t.Fatalf("desktop message triggered %d pushes, want 0: %+v", len(got), got)
	}

	// 2. Phone A message -> streaming chunks while running must NOT push -> finished reply pushes ONLY to Phone A.
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "fix it from phone", MessageOrigin{
		DeviceID: "dev-phone-a", SubscriptionID: phoneA, IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "running"}}
	r.report()
	// Streamed chunk 1
	r.addManagerReply(mgr, 2, "Working on **chunk 1**...")
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if got := spy.all(); len(got) != 0 {
		t.Fatalf("streamed chunk while running triggered push: %+v", got)
	}

	// Manager finishes with markdown reply
	r.addManagerReply(mgr, 2, "## Done!\n\nFixed the **billing** bug in [invoice.go](file:///w/app/invoice.go) and ran `go test ./...`. All tests pass cleanly now with zero regressions.")
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	// Before debounce elapses, nothing sent yet
	if got := spy.all(); len(got) != 0 {
		t.Fatalf("pushed before debounce elapsed: %+v", got)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	got := spy.all()
	if len(got) != 1 {
		t.Fatalf("got %d pushes, want 1: %+v", len(got), got)
	}
	if got[0].subID != phoneA {
		t.Fatalf("pushed to %q, want phoneA %q (not phoneB %q or desktop %q)", got[0].subID, phoneA, phoneB, desktop)
	}
	if got[0].msg.Title != "Grimm · Billing fix" {
		t.Fatalf("title = %q, want %q", got[0].msg.Title, "Grimm · Billing fix")
	}
	if strings.Contains(got[0].msg.Body, "**") || strings.Contains(got[0].msg.Body, "##") || strings.Contains(got[0].msg.Body, "file://") {
		t.Fatalf("body still has markdown: %q", got[0].msg.Body)
	}
	if len([]rune(got[0].msg.Body)) > 125 {
		t.Fatalf("body too long (%d runes): %q", len([]rune(got[0].msg.Body)), got[0].msg.Body)
	}
	if wantURL := "/grimm/" + sid + "#item-t1.2"; got[0].msg.URL != wantURL {
		t.Fatalf("url = %q, want %q", got[0].msg.URL, wantURL)
	}
	if got[0].msg.Tag != "grimm-"+sid {
		t.Fatalf("tag = %q, want %q", got[0].msg.Tag, "grimm-"+sid)
	}

	// Reconciling again must not duplicate the push.
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if len(spy.all()) != 1 {
		t.Fatalf("duplicate push sent: %+v", spy.all())
	}
}

func TestPushSuppressedWhileVisibleOnPhone(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	spy := &spyPush{}
	r.s.Push = spy
	ctx := t.Context()

	phone := r.addTestSub("iPhone")
	sid, mgr := r.startLiveSession("Visible test")

	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "hi", MessageOrigin{
		DeviceID: "dev-1", SubscriptionID: phone, IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})

	// Phone has the session open and visible
	if err := r.s.UpdatePresence(ctx, r.acct, sid, phone, true, true); err != nil {
		t.Fatal(err)
	}
	r.addManagerReply(mgr, 1, "Hello from Grimm!")
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	// Keep presence fresh past debounce
	r.later(PushDebounce + time.Second)
	if err := r.s.UpdatePresence(ctx, r.acct, sid, phone, true, true); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if len(spy.all()) != 0 {
		t.Fatalf("expected push suppressed while visible, got %+v", spy.all())
	}

	// Now phone goes hidden and a new phone message + reply arrives -> SHOULD push.
	if err := r.s.UpdatePresence(ctx, r.acct, sid, phone, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "still there?", MessageOrigin{
		DeviceID: "dev-1", SubscriptionID: phone, IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.addManagerReply(mgr, 2, "Second reply while hidden")
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if len(spy.all()) != 1 {
		t.Fatalf("expected 1 push while hidden, got %+v", spy.all())
	}
}

func TestPushDebounceCollapsesBurst(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	spy := &spyPush{}
	r.s.Push = spy
	ctx := t.Context()

	phone := r.addTestSub("iPhone")
	sid, mgr := r.startLiveSession("Burst test")
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "do two things", MessageOrigin{
		DeviceID: "dev-1", SubscriptionID: phone, IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})

	// First reply finishes at t=0
	r.addManagerReply(mgr, 1, "First reply")
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}

	// 5 seconds later, second phone message and reply finish -> collapses into the same debounce window
	r.later(5 * time.Second)
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "and summarize", MessageOrigin{
		DeviceID: "dev-1", SubscriptionID: phone, IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.addManagerReply(mgr, 2, "Second reply with final summary")
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if len(spy.all()) != 0 {
		t.Fatalf("pushed too early during burst: %+v", spy.all())
	}

	// Advance past debounce -> exactly 1 push with the latest reply
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	got := spy.all()
	if len(got) != 1 {
		t.Fatalf("burst produced %d pushes, want 1: %+v", len(got), got)
	}
	if !strings.Contains(got[0].msg.Body, "Second reply") {
		t.Fatalf("expected latest body in collapsed push, got %q", got[0].msg.Body)
	}
}

func TestPushNeedsYouEventsAndNoiseFiltering(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	spy := &spyPush{}
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	r.s.Workflows = wf
	r.s.Push = spy
	ctx := t.Context()

	phone := r.addTestSub("iPhone")
	sid, _ := r.startLiveSession("Workflow push test")

	// Register a workflow so Grimm can propose a run.
	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "claude"
	def.Orchestrator.Model = "claude-opus-5-5"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "s1", Kind: workflow.KindStep, Title: "Build", Instructions: "build it"},
		{ID: "s2", Kind: workflow.KindSignoff, Title: "Review", Instructions: "review", RequireHumanSignoff: true},
	}
	if _, err := wf.CreateWorkflow(ctx, r.acct, "Factory Task", "Factory task", def); err != nil {
		t.Fatal(err)
	}

	// Send a phone-origin human message.
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "run factory task", MessageOrigin{
		DeviceID: "dev-1", SubscriptionID: phone, IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})

	// 1. Noise: worker chatter on bus -> NO push.
	r.exec(`INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body)
		VALUES ($1, $2, 'bus', 'atlas', 'grimm', 'chat', 'just checking in')`, sid, r.acct)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if len(spy.all()) != 0 {
		t.Fatalf("worker bus chatter triggered push: %+v", spy.all())
	}

	// 2. New proposal awaiting Approve -> SHOULD push.
	out, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-1", Call{
		Verb:     "workflow",
		Args:     []string{"request"},
		Workflow: "Factory Task",
		Summary:  "Add CSV export",
		Text:     "Build CSV export",
	})
	if err != nil {
		t.Fatalf("workflow_request: %v (%s)", err, out)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if got := spy.all(); len(got) != 1 {
		t.Fatalf("proposal awaiting Approve: got %d pushes, want 1: %+v", len(got), got)
	}
	spy.reset()

	// Find the proposal ID and approve it to create a linked run.
	var propID string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, sid).Scan(&propID); err != nil {
		t.Fatal(err)
	}
	if err := wf.Decide(ctx, r.acct, propID, "approve"); err != nil {
		t.Fatal(err)
	}
	var runID string
	if err := r.d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, propID).Scan(&runID); err != nil {
		t.Fatal(err)
	}

	// 3. Noise: queued notice & routine step change -> NO push.
	r.exec(`UPDATE workflow_runs SET status = 'queued', queue_reason = 'host busy' WHERE id = $1`, runID)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0, queue_reason = '' WHERE id = $1`, runID)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 1 WHERE id = $1`, runID)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if got := spy.all(); len(got) != 0 {
		t.Fatalf("queue/step noise triggered push: %+v", got)
	}

	// 4. Linked run ask (sign-off) -> SHOULD push.
	r.exec(`INSERT INTO workflow_run_events (run_id, account_id, kind, step, text, at)
		VALUES ($1, $2, 'ask', 1, 'Ready for your sign-off on CSV export', $3)`, runID, r.acct, r.s.now())
	r.exec(`UPDATE workflow_runs SET status = 'waiting', step = 1, note = 'Ready for your sign-off on CSV export' WHERE id = $1`, runID)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if got := spy.all(); len(got) != 1 {
		t.Fatalf("linked run ask: got %d pushes, want 1: %+v", len(got), got)
	}
	spy.reset()

	// 5. Linked run failing -> SHOULD push.
	r.exec(`UPDATE workflow_runs SET status = 'failed', error = 'build failed on test' WHERE id = $1`, runID)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if got := spy.all(); len(got) != 1 {
		t.Fatalf("linked run failed: got %d pushes, want 1: %+v", len(got), got)
	}
}

func TestPushAccountToggleDisablesNotifications(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	spy := &spyPush{}
	r.s.Push = spy
	ctx := t.Context()

	phone := r.addTestSub("iPhone")
	sid, mgr := r.startLiveSession("Toggle test")

	// Disable per-account toggle.
	r.exec(`UPDATE accounts SET grimm_phone_notifications = false WHERE id = $1`, r.acct)

	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "ping", MessageOrigin{
		DeviceID: "dev-1", SubscriptionID: phone, IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.addManagerReply(mgr, 1, "Pong!")
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if len(spy.all()) != 0 {
		t.Fatalf("expected 0 pushes when account toggle is off, got %+v", spy.all())
	}
}

// TestPushDoesNotFireOnWorkerWakeupManagerReply verifies that in a phone-originated session,
// a manager turn triggered by a worker bus post -> grimm_wakeups -> flushUpdates ("[Grimm update]")
// does NOT trigger a push notification, while a subsequent reply to a new human phone message does.
func TestPushDoesNotFireOnWorkerWakeupManagerReply(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	spy := &spyPush{}
	r.s.Push = spy
	ctx := t.Context()

	phone := r.addTestSub("iPhone")
	sid, mgr := r.startLiveSession("Worker wakeup test")

	// 1. Human sends a phone message -> manager finishes its reply -> pushed once.
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "kick off atlas", MessageOrigin{
		DeviceID: "dev-1", SubscriptionID: phone, IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.addManagerReply(mgr, 1, "Hired atlas to investigate.")
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if got := spy.all(); len(got) != 1 {
		t.Fatalf("initial phone reply: got %d pushes, want 1: %+v", len(got), got)
	}
	spy.reset()

	// 2. Hire a worker and have it post on the bus to grimm -> queues a grimm_wakeups row.
	w, err := r.s.HireWorker(ctx, r.acct, sid, Hire{Role: "builder", Name: "atlas", Task: "check logs"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.CreateAgentKind, hostclient.CommandResult{AgentID: "wrk-atlas"})
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "wrk-atlas", Call{
		Verb: "bus-post", To: ManagerName, Kind: "chat", Text: "Still scanning logs, halfway done.",
	}); err != nil {
		t.Fatalf("worker bus post (%s): %v", w.Name, err)
	}

	// Let updateDebounce elapse so flushUpdates sends "[Grimm update]" to the manager.
	r.later(2 * time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	// Manager receives the "[Grimm update]" send_message and produces a new assistant_message.
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "running"}}
	r.report()
	r.addManagerReply(mgr, 2, "Got atlas's status update, waiting for it to finish.")
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if got := spy.all(); len(got) != 0 {
		t.Fatalf("worker wakeup -> flushUpdates -> manager reply triggered %d pushes, want 0: %+v", len(got), got)
	}

	// 3. A subsequent phone human message -> manager finishes its reply -> SHOULD push once.
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "any update?", MessageOrigin{
		DeviceID: "dev-1", SubscriptionID: phone, IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.addManagerReply(mgr, 3, "Atlas found the root cause and is wrapping up.")
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	got := spy.all()
	if len(got) != 1 {
		t.Fatalf("follow-up phone reply: got %d pushes, want 1: %+v", len(got), got)
	}
	if !strings.Contains(got[0].msg.Body, "root cause") {
		t.Fatalf("unexpected follow-up body: %q", got[0].msg.Body)
	}
}

// TestPushLinkedRunAskAndFailureNoDuplicateWithWorkflowEngine wires the same real webpush.Store
// into both workflow.Engine.Push and grimm.Service.Push and verifies that a linked run's ask
// and failure each deliver exactly ONE push to the originating phone (via Grimm, not duplicated
// by the workflow engine), while a non-Grimm run still delivers via the workflow engine.
func TestPushLinkedRunAskAndFailureNoDuplicateWithWorkflowEngine(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	pubB64, privB64, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	vapid, err := webpush.ParseVAPID(pubB64, privB64, "mailto:alerts@example.com")
	if err != nil {
		t.Fatal(err)
	}

	// Track every HTTP push by endpoint path ("/phone" vs "/desktop") and decrypt payloads.
	phonePriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	phoneAuth := make([]byte, 16)
	_, _ = io.ReadFull(rand.Reader, phoneAuth)

	deskPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	deskAuth := make([]byte, 16)
	_, _ = io.ReadFull(rand.Reader, deskAuth)

	var mu sync.Mutex
	var phoneMsgs, deskMsgs []webpush.Message
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var plain []byte
		switch req.URL.Path {
		case "/phone":
			plain = decryptRFC8291(t, body, phonePriv, phoneAuth)
		case "/desktop":
			plain = decryptRFC8291(t, body, deskPriv, deskAuth)
		default:
			t.Errorf("unexpected push path: %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var msg webpush.Message
		if err := json.Unmarshal(plain, &msg); err != nil {
			t.Errorf("unmarshal push: %v", err)
		}
		mu.Lock()
		if req.URL.Path == "/phone" {
			phoneMsgs = append(phoneMsgs, msg)
		} else {
			deskMsgs = append(deskMsgs, msg)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()

	store := &webpush.Store{
		DB:     r.d.Owner,
		Client: &webpush.Client{VAPID: vapid, HTTP: pushSrv.Client(), Now: r.s.now},
		Now:    r.s.now,
	}
	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	wf.Push = store
	r.s.Workflows = wf
	r.s.Push = store

	phoneSubID, err := store.Upsert(ctx, r.acct, webpush.Subscription{
		Endpoint: pushSrv.URL + "/phone",
		P256dh:   base64.RawURLEncoding.EncodeToString(phonePriv.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(phoneAuth),
	}, "iPhone")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Upsert(ctx, r.acct, webpush.Subscription{
		Endpoint: pushSrv.URL + "/desktop",
		P256dh:   base64.RawURLEncoding.EncodeToString(deskPriv.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(deskAuth),
	}, "Desktop"); err != nil {
		t.Fatal(err)
	}

	// Create a workflow and a phone-started Grimm session.
	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "claude"
	def.Orchestrator.Model = "claude-opus-5-5"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "s1", Kind: workflow.KindStep, Title: "Build", Instructions: "build it"},
	}
	wfID, err := wf.CreateWorkflow(ctx, r.acct, "Deploy App", "Deploy", def)
	if err != nil {
		t.Fatal(err)
	}
	sid, _ := r.startLiveSession("Deploy chat")
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "deploy it", MessageOrigin{
		DeviceID: "iphone-1", SubscriptionID: phoneSubID, IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})

	// Propose and approve a linked workflow run; drain the proposal push first.
	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-1", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Deploy App", Summary: "Deploy v2", Text: "Deploy v2",
	}); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	var propID string
	if err := r.d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, sid).Scan(&propID); err != nil {
		t.Fatal(err)
	}
	if err := wf.Decide(ctx, r.acct, propID, "approve"); err != nil {
		t.Fatal(err)
	}
	var runID string
	if err := r.d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, propID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0 WHERE id = $1`, runID)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	phoneMsgs, deskMsgs = nil, nil
	mu.Unlock()

	// 1. Linked run asks via workflow.Engine.MoveRun -> phone must receive EXACTLY 1 push (from Grimm, not 2).
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "ask", Note: "Confirm target env?"}); err != nil {
		t.Fatalf("wf.MoveRun ask: %v", err)
	}
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotAskPhone := append([]webpush.Message(nil), phoneMsgs...)
	phoneMsgs, deskMsgs = nil, nil
	mu.Unlock()
	if len(gotAskPhone) != 1 {
		t.Fatalf("linked run ask: phone received %d pushes, want 1: %+v", len(gotAskPhone), gotAskPhone)
	}
	if gotAskPhone[0].Tag != "grimm-"+sid {
		t.Fatalf("linked run ask: phone push tag = %q, want %q", gotAskPhone[0].Tag, "grimm-"+sid)
	}

	// 2. Linked run fails via workflow.Engine.MoveRun -> phone must receive EXACTLY 1 push (from Grimm, not 2).
	r.exec(`UPDATE workflow_runs SET status = 'running' WHERE id = $1`, runID)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "fail", Why: "deploy script exited 1"}); err != nil {
		t.Fatalf("wf.MoveRun fail: %v", err)
	}
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotFailPhone := append([]webpush.Message(nil), phoneMsgs...)
	phoneMsgs, deskMsgs = nil, nil
	mu.Unlock()
	if len(gotFailPhone) != 1 {
		t.Fatalf("linked run fail: phone received %d pushes, want 1: %+v", len(gotFailPhone), gotFailPhone)
	}
	if gotFailPhone[0].Tag != "grimm-"+sid {
		t.Fatalf("linked run fail: phone push tag = %q, want %q", gotFailPhone[0].Tag, "grimm-"+sid)
	}

	// 3. Non-Grimm standalone workflow run ask -> phone still receives workflow engine push as before.
	standaloneRunID, err := wf.StartRun(ctx, r.acct, wfID, "standalone task", "")
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0 WHERE id = $1`, standaloneRunID)
	if _, err := wf.MoveRun(ctx, "host-1", standaloneRunID, workflow.Move{Move: "ask", Note: "Standalone question?"}); err != nil {
		t.Fatalf("standalone ask: %v", err)
	}
	mu.Lock()
	gotStandalonePhone := append([]webpush.Message(nil), phoneMsgs...)
	mu.Unlock()
	if len(gotStandalonePhone) != 1 || gotStandalonePhone[0].Tag != "run-ask-"+standaloneRunID {
		t.Fatalf("standalone run ask: phone got %+v, want 1 push with tag run-ask-%s", gotStandalonePhone, standaloneRunID)
	}
}

// TestPushRealWebPushRoundTrip verifies a real end-to-end Web Push delivery from Grimm:
// real VAPID ES256 JWT signing + real RFC 8291 aes128gcm encryption over HTTPS to a local
// test push receiver, verifying the VAPID signature and decrypting the exact JSON payload.
func TestPushRealWebPushRoundTrip(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	pubB64, privB64, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	vapid, err := webpush.ParseVAPID(pubB64, privB64, "mailto:alerts@example.com")
	if err != nil {
		t.Fatal(err)
	}

	// Generate real subscriber P-256 ECDH key pair + 16-byte auth secret.
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, authSecret); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var gotAuth, gotEncoding string
	var gotCiphertext []byte
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		gotAuth = req.Header.Get("Authorization")
		gotEncoding = req.Header.Get("Content-Encoding")
		gotCiphertext = body
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()

	store := &webpush.Store{
		DB:     r.d.Owner,
		Client: &webpush.Client{VAPID: vapid, HTTP: pushSrv.Client(), Now: r.s.now},
		Now:    r.s.now,
	}
	r.s.Push = store

	subID, err := store.Upsert(ctx, r.acct, webpush.Subscription{
		Endpoint: pushSrv.URL + "/push/phone-1",
		P256dh:   base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(authSecret),
	}, "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X)")
	if err != nil {
		t.Fatal(err)
	}

	sid, mgr := r.startLiveSession("Real push test")
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "ship it", MessageOrigin{
		DeviceID: "iphone-1", SubscriptionID: subID, IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.addManagerReply(mgr, 1, "Shipped **v2** to staging!")
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.later(PushDebounce + time.Second)
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	auth, enc, ct := gotAuth, gotEncoding, gotCiphertext
	mu.Unlock()
	if len(ct) == 0 {
		t.Fatal("local push receiver got no request")
	}
	if enc != "aes128gcm" {
		t.Fatalf("Content-Encoding = %q, want aes128gcm", enc)
	}
	// Verify VAPID ES256 signature.
	verifyVAPIDAuth(t, auth, pubB64, pushSrv.URL)

	// Decrypt RFC 8291 aes128gcm ciphertext.
	plain := decryptRFC8291(t, ct, uaPriv, authSecret)
	var msg webpush.Message
	if err := json.Unmarshal(plain, &msg); err != nil {
		t.Fatalf("unmarshal decrypted push payload %q: %v", string(plain), err)
	}
	if msg.Title != "Grimm · Real push test" {
		t.Fatalf("decrypted title = %q, want %q", msg.Title, "Grimm · Real push test")
	}
	if msg.Body != "Shipped v2 to staging!" {
		t.Fatalf("decrypted body = %q, want %q", msg.Body, "Shipped v2 to staging!")
	}
	if msg.URL != "/grimm/"+sid+"#item-t1.1" {
		t.Fatalf("decrypted url = %q, want %q", msg.URL, "/grimm/"+sid+"#item-t1.1")
	}
	if msg.Tag != "grimm-"+sid {
		t.Fatalf("decrypted tag = %q, want %q", msg.Tag, "grimm-"+sid)
	}
}

func verifyVAPIDAuth(t *testing.T, header, wantPubB64, wantOrigin string) {
	t.Helper()
	if !strings.HasPrefix(header, "vapid t=") {
		t.Fatalf("unexpected Authorization header: %q", header)
	}
	rest := strings.TrimPrefix(header, "vapid t=")
	jwtPart, keyPart, ok := strings.Cut(rest, ", k=")
	if !ok {
		t.Fatalf("missing k= in Authorization: %q", header)
	}
	if keyPart != wantPubB64 {
		t.Fatalf("VAPID k = %q, want %q", keyPart, wantPubB64)
	}
	parts := strings.Split(jwtPart, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT has %d parts", len(parts))
	}
	pubBytes, err := base64.RawURLEncoding.DecodeString(wantPubB64)
	if err != nil {
		t.Fatal(err)
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), pubBytes)
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		t.Fatalf("bad sig: %v len=%d", err, len(sig))
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("VAPID ES256 signature verification failed")
	}
	claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Aud string `json:"aud"`
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Aud != wantOrigin {
		t.Fatalf("VAPID aud = %q, want %q", claims.Aud, wantOrigin)
	}
	if claims.Sub != "mailto:alerts@example.com" {
		t.Fatalf("VAPID sub = %q", claims.Sub)
	}
}

func decryptRFC8291(t *testing.T, body []byte, uaPriv *ecdh.PrivateKey, authSecret []byte) []byte {
	t.Helper()
	if len(body) < 86 {
		t.Fatalf("ciphertext too short: %d", len(body))
	}
	salt := body[:16]
	_ = binary.BigEndian.Uint32(body[16:20])
	idLen := int(body[20])
	if idLen != 65 {
		t.Fatalf("unexpected key id len %d", idLen)
	}
	asPublic := body[21 : 21+idLen]
	ciphertext := body[21+idLen:]

	asPub, err := ecdh.P256().NewPublicKey(asPublic)
	if err != nil {
		t.Fatal(err)
	}
	ecdhSecret, err := uaPriv.ECDH(asPub)
	if err != nil {
		t.Fatal(err)
	}
	prkKey, err := hkdf.Extract(sha256.New, ecdhSecret, authSecret)
	if err != nil {
		t.Fatal(err)
	}
	uaPublic := uaPriv.PublicKey().Bytes()
	info := append(append([]byte("WebPush: info\x00"), uaPublic...), asPublic...)
	ikm, err := hkdf.Expand(sha256.New, prkKey, string(info), 32)
	if err != nil {
		t.Fatal(err)
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		t.Fatal(err)
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	padded, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		t.Fatalf("aes128gcm decrypt failed: %v", err)
	}
	// Strip trailing 0x00 padding and 0x02 delimiter (RFC 8188).
	for len(padded) > 0 && padded[len(padded)-1] == 0 {
		padded = padded[:len(padded)-1]
	}
	if len(padded) == 0 || padded[len(padded)-1] != 0x02 {
		t.Fatalf("missing 0x02 delimiter in decrypted record")
	}
	return padded[:len(padded)-1]
}
