package grimm

import (
	"strings"
	"testing"
)

func TestFailedSendMessageRetriesHumanDeliveryAndNoticesOnExhaustion(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	ctx := t.Context()

	id, err := r.s.CreateSession(ctx, r.acct, NewSession{Host: "host-1", Repo: "/w/app"})
	if err != nil {
		t.Fatal(err)
	}
	r.succeed(r.take("create_workspace"), `{"workspaceId":"ws-1"}`)
	r.reconcile(id)
	r.succeed(r.take("create_agent"), `{"agentId":"mgr-1"}`)
	r.reconcile(id)
	r.setAgent("mgr-1", "idle")

	failCmd := func(c cmd, msg string) {
		r.exec(`UPDATE commands SET status = 'failed', error = $2, finished_at = now() WHERE id = $1`, c.ID, msg)
	}

	// Human posts a message; initial send_message is enqueued and fails ("not connected to the Paseo daemon").
	msgID, err := r.s.Post(ctx, r.acct, id, "Please check the logs")
	if err != nil {
		t.Fatal(err)
	}
	cmd1 := r.take("send_message")
	failCmd(cmd1, "not connected to the Paseo daemon")

	// Supervisor reconcile must clear delivered_at and re-enqueue send_message.
	r.reconcile(id)
	cmd2 := r.take("send_message")
	if cmd2.ID == cmd1.ID {
		t.Fatalf("expected a new send_message command after failure, got same id %s", cmd2.ID)
	}
	if cmd2.Args["text"] != "Please check the logs" {
		t.Fatalf("retried send_message text = %v, want original message", cmd2.Args["text"])
	}
	// If the retry succeeds, no error notice is posted.
	r.succeed(cmd2, `{}`)
	r.reconcile(id)
	if got := r.one(`SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND kind = 'notice'`, id); got != int64(0) {
		t.Fatalf("unexpected notice after successful retry: %v", got)
	}
	if got := r.one(`SELECT delivered_at IS NOT NULL FROM grimm_messages WHERE id = $1`, msgID); got != true {
		t.Fatalf("delivered_at should remain set after successful retry")
	}

	// Now post a second message that fails all retry attempts -> must post a "did not reach Grimm" notice.
	msgID2, err := r.s.Post(ctx, r.acct, id, "Will fail permanently")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt <= 3; attempt++ {
		c := r.take("send_message")
		failCmd(c, "agent closed")
		r.reconcile(id)
	}
	var notice string
	if err := r.d.Owner.QueryRow(ctx, `SELECT body FROM grimm_messages WHERE session_id = $1 AND kind = 'notice' ORDER BY id DESC LIMIT 1`, id).Scan(&notice); err != nil {
		t.Fatalf("expected failure notice after exhausted retries: %v", err)
	}
	if !strings.Contains(notice, "did not reach Grimm") {
		t.Fatalf("notice = %q, want 'did not reach Grimm'", notice)
	}
	if got := r.one(`SELECT coalesce((data->>'undelivered')::boolean, false) FROM grimm_messages WHERE id = $1`, msgID2); got != true {
		t.Fatalf("exhausted message should be marked undelivered=true")
	}
}
