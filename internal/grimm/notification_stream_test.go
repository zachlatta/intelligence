package grimm

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestGrimmReplyEmitsNotificationEventWithoutWebPushSub(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	sid, mgr := r.startLiveSession("Android bubbles")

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
	if convTitle != "Android bubbles" {
		t.Fatalf("conversation_title=%q, want Android bubbles", convTitle)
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

	// Re-enable grimm_phone_notifications and confirm subsequent replies emit bubble events.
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
