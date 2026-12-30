package web

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// A line on the steps of a request comes to an open page as one message, whose words then change in place. A
// title is shown as it is, whatever Markdown or HTML is in it, and nothing is unread.
func TestBotStreamHasTheStepsOfARequest(t *testing.T) {
	t.Parallel()
	c := newWaitingChat(t)
	c.row(`UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE bot_id = $1 AND status = 'running' RETURNING ''`, c.chief.ID)
	wf := c.row(`INSERT INTO workflows (account_id, name, description, version, created_at, updated_at) SELECT account_id, 'Example', '', 1, now(), now() FROM bots WHERE id = $1 RETURNING id::text`, c.chief.ID)
	c.row(`INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at) SELECT account_id, id, 1, '{"steps":[]}', now() FROM workflows WHERE id = $1 RETURNING ''`, wf)
	token := c.row(`INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at)
		SELECT account_id, 'host-1', 'agent-chief', 'all', '{launch}', 3600, 'steps', now() + interval '1 hour' FROM bots WHERE id = $1 RETURNING id::text`, c.chief.ID)
	start := func(title string) string {
		run := c.row(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, task_summary, input, status, created_at, updated_at)
			SELECT account_id, id, 1, 'host-1', 'private words', $2, 'private words', 'running', now(), now() FROM workflows WHERE id = $1 RETURNING id::text`, wf, title)
		return c.row(`INSERT INTO agent_approval_token_uses (token_id, account_id, run_id, action, agent_id, at, allowed, bot_turn_id)
			SELECT $1::uuid, account_id, id, 'launch', 'agent-chief', now(), true, $3::uuid FROM workflow_runs WHERE id = $2 RETURNING run_id::text`, token, run, c.first.TurnID)
	}
	runs := []string{start("Fix <b>the</b> **gate**"), start("Oil the hinge"), start("Paint the fence")}
	goesLive := func(run string) {
		t.Helper()
		c.row(`INSERT INTO workflow_run_live_checks (account_id, run_id, created_at, result, closed_at) SELECT account_id, id, now(), 'Seen', now() - interval '2 minutes' FROM workflow_runs WHERE id = $1 RETURNING ''`, run)
		if err := c.h.srv.botEngine.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// steps count from when the request was made
	c.row(`UPDATE bot_requests SET asked_at = now() - interval '1 hour' WHERE bot_id = $1 RETURNING ''`, c.chief.ID)
	unread := `SELECT count(*)::text FROM bot_unread_messages`
	before := c.row(unread)

	_, r := openBotStream(t, serve(t, c.h), c.h.cookie, c.page, "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	goesLive(runs[0])
	line := decodeFrame[botStreamMessage](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "message" && strings.Contains(string(f.Data), "parts done") }))
	if want := "Live: “Fix <b>the</b> **gate**”. 1 of 3 parts done, 2 still open."; line.Body != want || line.Role != "system" || line.TurnID != "" ||
		line.HTML != "<p>Live: “Fix &lt;b&gt;the&lt;/b&gt; **gate**”. 1 of 3 parts done, 2 still open.</p>" {
		t.Errorf("the line is %+v", line)
	}
	goesLive(runs[1])
	edited := decodeFrame[botStreamMessage](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "edited" }))
	if edited.ID != line.ID || !strings.HasSuffix(edited.Body, ", “Oil the hinge”. 2 of 3 parts done, 1 still open.") {
		t.Errorf("edited: %+v", edited)
	}
	if after := c.row(unread); after != before {
		t.Errorf("unread %s, %s before", after, before)
	}
	// the record is there to read
	code, res := sqlPost(t, c.h, q(fmt.Sprintf(`SELECT count(*), count(DISTINCT s.message_id) FROM bot_request_steps s JOIN bot_request_parts p USING (asked_message_id, run_id) WHERE s.told_at > '%s'`, time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))))
	if code != 200 || fmt.Sprint(res.Rows) != "[[2 1]]" {
		t.Errorf("SQL shows %d %v", code, res.Rows)
	}
}
