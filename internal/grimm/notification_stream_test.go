package grimm

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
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

func TestGrimmReplyEmitsNotificationEventWithoutWebPushSub(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	sid, mgr := r.startLiveSession("Android notifications")

	// Human message from Android WebView (no Web Push subscription ID).
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "status update?", MessageOrigin{
		DeviceID: "android-webview-1", SubscriptionID: "", IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "running"}}
	r.report()
	r.addManagerReply(mgr, 1, "All **checks** are green.")
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}

	var kind, convID, convTitle, title, body, url string
	err := r.d.Owner.QueryRow(ctx, `SELECT kind, conversation_id, conversation_title, title, body, url
		FROM notification_events WHERE account_id = $1 ORDER BY id DESC LIMIT 1`, r.acct).
		Scan(&kind, &convID, &convTitle, &title, &body, &url)
	if err != nil {
		t.Fatalf("query notification_events: %v", err)
	}
	if kind != "grimm_reply" {
		t.Fatalf("kind=%q, want grimm_reply", kind)
	}
	if convID != "grimm-"+sid {
		t.Fatalf("conversation_id=%q, want grimm-%s", convID, sid)
	}
	if convTitle != "Android notifications" {
		t.Fatalf("conversation_title=%q, want Android notifications", convTitle)
	}
	if body != "All checks are green." {
		t.Fatalf("body=%q, want plain stripped markdown", body)
	}
	if !strings.HasPrefix(url, "/grimm/"+sid+"#item-t") {
		t.Fatalf("url=%q, want /grimm/%s#item-t...", url, sid)
	}

	// Follow-up assistant reply WITHOUT a new human message (e.g. worker wakeup) must NOT emit another event.
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "running"}}
	r.report()
	r.addManagerReply(mgr, 2, "Routine background note.")
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM notification_events WHERE account_id = $1`, r.acct).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("notification_events count=%d after non-human turn, want 1", count)
	}
}

func TestGrimmNotificationEventRespectsAccountSetting(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	sid, mgr := r.startLiveSession("Muted session")

	// Disable grimm_phone_notifications for the account.
	r.exec(`UPDATE accounts SET grimm_phone_notifications = false WHERE id = $1`, r.acct)

	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "ping while muted", MessageOrigin{
		DeviceID: "android-webview-1", IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "running"}}
	r.report()
	r.addManagerReply(mgr, 1, "Reply while muted.")
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}

	var count int
	if err := r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM notification_events WHERE account_id = $1`, r.acct).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("notification_events count=%d with grimm_phone_notifications=false, want 0", count)
	}

	// Re-enable grimm_phone_notifications and confirm subsequent replies emit stream events.
	r.exec(`UPDATE accounts SET grimm_phone_notifications = true WHERE id = $1`, r.acct)
	if _, err := r.s.PostWithOrigin(ctx, r.acct, sid, "ping after re-enable", MessageOrigin{
		DeviceID: "android-webview-1", IsPhone: true,
	}); err != nil {
		t.Fatal(err)
	}
	r.succeedCmd(hostclient.SendMessageKind, hostclient.CommandResult{})
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "running"}}
	r.report()
	r.addManagerReply(mgr, 2, "Reply after re-enable.")
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}
	r.agents = []hostclient.Agent{{ID: mgr, WorkspaceID: "ws-1", Status: "idle"}}
	r.report()
	if err := r.s.Reconcile(ctx, sid); err != nil {
		t.Fatal(err)
	}

	if err := r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM notification_events WHERE account_id = $1`, r.acct).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("notification_events count=%d after re-enabling grimm_phone_notifications, want 1", count)
	}
}

func TestGrimmLinkedWorkflowAskAndFailDeliverAndroidWebPushWhenGrimmMuted(t *testing.T) {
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

	var mu sync.Mutex
	var androidHits int
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		androidHits++
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()

	store := &webpush.Store{
		DB:     r.d.Owner,
		Client: &webpush.Client{VAPID: vapid, HTTP: pushSrv.Client(), Now: r.s.now},
		Now:    r.s.now,
	}
	uaPriv, err := ecdh.P256().GenerateKey(bytes.NewReader(bytes.Repeat([]byte{9}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	androidSub := webpush.Subscription{
		Endpoint: pushSrv.URL + "/android-chrome",
		P256dh:   base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 16)),
	}
	if _, err := store.Upsert(ctx, r.acct, androidSub, "Mozilla/5.0 (Linux; Android 17; Pixel 11 Pro) Chrome/135.0 Mobile Safari/537.36"); err != nil {
		t.Fatal(err)
	}
	// Connect an active Android SSE client with suppress_phone_web_push=true.
	if err := webpush.UpsertStreamClient(ctx, r.d.Owner, r.acct, "pixel-1", "Pixel 11 Pro", "android", true, r.s.now()); err != nil {
		t.Fatal(err)
	}

	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	wf.Push = store
	r.s.Workflows = wf
	r.s.Push = store

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "claude"
	def.Orchestrator.Model = "claude-opus-5-5"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "s1", Kind: workflow.KindStep, Title: "Build", Instructions: "build it"},
	}
	if _, err := wf.CreateWorkflow(ctx, r.acct, "Deploy App", "Deploy", def); err != nil {
		t.Fatal(err)
	}
	sid, _ := r.startLiveSession("Muted Grimm linked run")

	// Mute Grimm phone notifications BEFORE requesting/running the linked workflow.
	r.exec(`UPDATE accounts SET grimm_phone_notifications = false WHERE id = $1`, r.acct)

	if _, err := r.s.AgentCall(ctx, nil, r.acct, "host-1", "mgr-1", Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Deploy App", Summary: "Deploy v3", Text: "Deploy v3",
	}); err != nil {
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

	// 1. Linked workflow asks while grimm_phone_notifications=false:
	// Neither workflow nor Grimm emits a stream event, so Android Chrome Web Push MUST NOT be suppressed.
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "ask", Note: "Confirm prod deploy?"}); err != nil {
		t.Fatalf("wf.MoveRun ask: %v", err)
	}
	mu.Lock()
	askHits := androidHits
	androidHits = 0
	mu.Unlock()
	if askHits != 1 {
		t.Fatalf("linked workflow ask with grimm_phone_notifications=false: android Web Push hits=%d, want 1", askHits)
	}

	// 2. Linked workflow fails while grimm_phone_notifications=false:
	// Neither workflow nor Grimm emits a stream event, so Android Chrome Web Push MUST NOT be suppressed.
	r.exec(`UPDATE workflow_runs SET status = 'running' WHERE id = $1`, runID)
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "fail", Why: "deploy failed"}); err != nil {
		t.Fatalf("wf.MoveRun fail: %v", err)
	}
	mu.Lock()
	failHits := androidHits
	androidHits = 0
	mu.Unlock()
	if failHits != 1 {
		t.Fatalf("linked workflow fail with grimm_phone_notifications=false: android Web Push hits=%d, want 1", failHits)
	}

	var evCount int
	if err := r.d.Owner.QueryRow(ctx, `SELECT count(*) FROM notification_events WHERE account_id = $1`, r.acct).Scan(&evCount); err != nil {
		t.Fatal(err)
	}
	if evCount != 0 {
		t.Fatalf("notification_events count=%d while grimm_phone_notifications=false, want 0", evCount)
	}

	// 3. Re-enable grimm_phone_notifications=true and verify linked workflow ask DOES suppress Android Chrome Web Push
	// (because Grimm now emits the stream event).
	r.exec(`UPDATE accounts SET grimm_phone_notifications = true WHERE id = $1`, r.acct)
	r.exec(`UPDATE workflow_runs SET status = 'running' WHERE id = $1`, runID)
	r.later(time.Second)
	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "ask", Note: "Confirm retry?"}); err != nil {
		t.Fatalf("wf.MoveRun ask (grimm enabled): %v", err)
	}
	mu.Lock()
	suppressedHits := androidHits
	mu.Unlock()
	if suppressedHits != 0 {
		t.Fatalf("linked workflow ask with grimm_phone_notifications=true: android Web Push hits=%d, want 0 (suppressed)", suppressedHits)
	}
}

func TestStandaloneWorkflowAskSurvivesNotificationEventFailure(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	wf := workflow.NewEngine(r.d.Owner, r.s.now)
	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "claude"
	def.Orchestrator.Model = "claude-opus-5-5"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{{ID: "s1", Kind: workflow.KindStep, Title: "Build", Instructions: "build it"}}
	wfID, err := wf.CreateWorkflow(ctx, r.acct, "Deploy App", "Deploy", def)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := wf.StartRun(ctx, r.acct, wfID, "standalone task", "")
	if err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE workflow_runs SET status = 'running', step = 0 WHERE id = $1`, runID)
	// Make every notification_events insert fail: a failed stream event must not abort the move.
	r.exec(`ALTER TABLE notification_events ADD CONSTRAINT refuse_all CHECK (false) NOT VALID`)

	if _, err := wf.MoveRun(ctx, "host-1", runID, workflow.Move{Move: "ask", Note: "Ship it?"}); err != nil {
		t.Fatalf("ask with failing notification event: %v", err)
	}
	if got := r.one(`SELECT status FROM workflow_runs WHERE id = $1`, runID); got != workflow.Waiting {
		t.Fatalf("run status = %v, want %s", got, workflow.Waiting)
	}
}
