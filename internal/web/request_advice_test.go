package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestRequestAdviceAPIAndLifecycle(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)

	// Create primary bot ("Chief of Staff") and a specialist bot ("Gardener").
	chief, chiefTurn := startedBotTurn(t, h, "chief")
	needsExec(t, d, `UPDATE bots SET name = 'Chief of Staff', is_primary = true WHERE id = $1`, chief.ID)
	gardener, gardenerTurn := startedBotTurn(t, h, "gardener")
	needsExec(t, d, `UPDATE bots SET name = 'Gardener' WHERE id = $1`, gardener.ID)

	// 1. Gardener proposes a run; another agent requests a permission.
	propID := needsProposal(t, h, key, wf, "Water the north greenhouse", map[string]any{
		"proposedBy": "bot:gardener",
	}, nil)
	run := askedRun(t, h, host, key, wf, "greenhouse job", "agent-a")
	permID := requestAgentToken(t, h, key, `{"scope":"run","scopeValue":"`+run+`","actions":["input"],"ttl":"2h","reason":"Answer questions while the run works"}`).ID

	// Primary bot also proposes a run (its own request) and asks for a session (its own permission).
	ownPropID := needsProposal(t, h, key, wf, "Clean up old drafts", map[string]any{
		"proposedBy": "bot:chief",
	}, nil)
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+chiefTurn+"/agent-session",
		`{"op":"request","scope":"all","actions":["input"],"ttl":"1h","reason":"Help answer runs"}`, hostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("chief session request = %d %s", rec.Code, rec.Body)
	}
	var ownPerm struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &ownPerm)

	advise := func(turnID string, body map[string]any) *http.Response {
		b, _ := json.Marshal(body)
		r := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turnID+"/advise", string(b), hostJSON(key))
		return r.Result()
	}

	// Non-primary bot is refused (403).
	if res := advise(gardenerTurn, map[string]any{"id": propID, "revision": 1, "verdict": "approve", "reason": "Looks good."}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("non-primary advise = %d, want 403", res.StatusCode)
	}

	// Primary bot cannot advise on its own proposal or permission (403).
	if res := advise(chiefTurn, map[string]any{"id": ownPropID, "revision": 1, "verdict": "approve", "reason": "I made this."}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("own proposal advise = %d, want 403", res.StatusCode)
	}
	if res := advise(chiefTurn, map[string]any{"id": ownPerm.ID, "revision": 0, "verdict": "approve", "reason": "My own session."}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("own permission advise = %d, want 403", res.StatusCode)
	}

	// Validation: reason > 120 chars, empty reason, invalid verdict, wrong revision.
	if res := advise(chiefTurn, map[string]any{"id": propID, "revision": 1, "verdict": "approve", "reason": strings.Repeat("a", bot.MaxAdviceReason+1)}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("too-long reason = %d, want 400", res.StatusCode)
	}
	if res := advise(chiefTurn, map[string]any{"id": propID, "revision": 1, "verdict": "maybe", "reason": "Unsure."}); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad verdict = %d, want 400", res.StatusCode)
	}
	if res := advise(chiefTurn, map[string]any{"id": propID, "revision": 2, "verdict": "approve", "reason": "Stale rev."}); res.StatusCode != http.StatusConflict {
		t.Fatalf("wrong revision = %d, want 409", res.StatusCode)
	}

	// Primary bot advises on proposal (with "not now" normalized to "not_now") and permission ("look first" -> "look_first").
	if res := advise(chiefTurn, map[string]any{"id": propID, "revision": 1, "verdict": "not now", "reason": "Wait until the irrigation sensor is back online."}); res.StatusCode != http.StatusOK {
		t.Fatalf("proposal advise = %d, want 200", res.StatusCode)
	}
	if res := advise(chiefTurn, map[string]any{"id": permID, "revision": 0, "verdict": "look first", "reason": "Check whether this run still needs input."}); res.StatusCode != http.StatusOK {
		t.Fatalf("permission advise = %d, want 200", res.StatusCode)
	}

	// Verify read-only SQL contract on workflow_prefills (source = 'primary_bot') and needs_you.
	code, sqlRes := sqlPost(t, h, q(`SELECT target_kind, coalesce(proposal_id, token_id)::text, bot_name, recommendation, note, revision FROM workflow_prefills WHERE active AND source = 'primary_bot' ORDER BY target_kind`))
	if code != http.StatusOK || len(sqlRes.Rows) != 2 {
		t.Fatalf("workflow_prefills primary_bot = %d %+v", code, sqlRes.Rows)
	}
	if sqlRes.Rows[0][0] != "permission" || sqlRes.Rows[0][2] != "Chief of Staff" || sqlRes.Rows[0][3] != "look_first" {
		t.Fatalf("permission advice row = %+v", sqlRes.Rows[0])
	}
	if sqlRes.Rows[1][0] != "proposal" || sqlRes.Rows[1][2] != "Chief of Staff" || sqlRes.Rows[1][3] != "not_now" {
		t.Fatalf("proposal advice row = %+v", sqlRes.Rows[1])
	}

	// Verify needs_you marks primary bot's own requests with from_primary_bot = true and no advice.
	code, ownRes := sqlPost(t, h, q(`SELECT id::text, from_primary_bot, advice_verdict FROM needs_you WHERE id IN ('`+ownPropID+`'::uuid, '`+ownPerm.ID+`'::uuid) ORDER BY kind`))
	if code != http.StatusOK || len(ownRes.Rows) != 2 {
		t.Fatalf("own requests in needs_you = %d %+v", code, ownRes.Rows)
	}
	for _, r := range ownRes.Rows {
		if r[1] != true || r[2] != "" {
			t.Fatalf("own request row = %+v, want from_primary_bot=true and empty advice_verdict", r)
		}
	}

	// Editing the proposal to revision 2 invalidates and supersedes the revision-1 advice!
	needsExec(t, d, `UPDATE workflow_proposals SET revision = 2, summary = 'Water the south greenhouse' WHERE id = $1::uuid`, propID)
	if n := needsValue[int](t, d, `SELECT count(*) FROM workflow_prefills WHERE active AND source = 'primary_bot' AND target_kind = 'proposal' AND proposal_id = $1::uuid`, propID); n != 0 {
		t.Fatalf("active advice count after revision bump = %d, want 0", n)
	}
	// Advising on revision 1 is now refused (409), while revision 2 succeeds (200).
	if res := advise(chiefTurn, map[string]any{"id": propID, "revision": 1, "verdict": "approve", "reason": "Old rev."}); res.StatusCode != http.StatusConflict {
		t.Fatalf("stale rev advise after edit = %d, want 409", res.StatusCode)
	}
	if res := advise(chiefTurn, map[string]any{"id": propID, "revision": 2, "verdict": "approve", "reason": "South greenhouse is dry."}); res.StatusCode != http.StatusOK {
		t.Fatalf("rev 2 advise = %d, want 200", res.StatusCode)
	}

	// Deciding the proposal or permission supersedes its advice immediately.
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+propID+"/reject", `{"reason":"Not today"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("reject proposal = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+permID+"/deny", `{"note":"No need"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("deny permission = %d %s", rec.Code, rec.Body)
	}
	if n := needsValue[int](t, d, `SELECT count(*) FROM workflow_prefills WHERE active AND source = 'primary_bot'`); n != 0 {
		t.Fatalf("active primary_bot advice after decisions = %d, want 0", n)
	}
	// Advising on a decided proposal is refused (409).
	if res := advise(chiefTurn, map[string]any{"id": propID, "revision": 2, "verdict": "approve", "reason": "Already rejected."}); res.StatusCode != http.StatusConflict {
		t.Fatalf("decided proposal advise = %d, want 409", res.StatusCode)
	}
}

func TestWakePrimaryBotForAdviceCoalescesAndStaysQuiet(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)

	// Set up an active primary bot with 24/7 quiet hours (day or night wake still runs!).
	chief, _ := startedBotTurn(t, h, "chief")
	needsExec(t, d, `UPDATE bots SET name = 'Chief of Staff', is_primary = true, quiet_hours = '{"start":"00:00","end":"23:59","tz":"UTC"}'::jsonb WHERE id = $1`, chief.ID)
	// Finish the initial turn so we can cleanly count new turns.
	needsExec(t, d, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE bot_id = $1`, chief.ID)

	// Create 2 proposals + 1 permission from others, plus 1 proposal from chief itself.
	p1 := needsProposal(t, h, key, wf, "Refresh the nursery inventory", nil, nil)
	p2 := needsProposal(t, h, key, wf, "Order compost bags", nil, nil)
	ownP := needsProposal(t, h, key, wf, "Chief's own task", map[string]any{"proposedBy": "bot:chief"}, nil)
	run := askedRun(t, h, host, key, wf, "nursery job", "agent-a")
	perm := requestAgentToken(t, h, key, `{"scope":"run","scopeValue":"`+run+`","actions":["input"],"ttl":"2h","reason":"Answer questions"}`).ID

	notifsBefore := needsValue[int](t, d, `SELECT count(*) FROM notification_events`)
	ts := h.(*testServer)
	if err := ts.srv.wf.WakePrimaryBotForAdvice(t.Context()); err != nil {
		t.Fatalf("WakePrimaryBotForAdvice: %v", err)
	}

	// Exactly ONE wake message in Chief's "Request advice" thread containing p1, p2, and perm, and NOT ownP!
	var msgCount int
	var body, threadTitle string
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*), coalesce(min(m.body), ''), coalesce(min(th.title), '')
		FROM bot_messages m JOIN bot_threads th ON th.id = m.thread_id
		WHERE m.bot_id = $1 AND m.origin_class = 'system' AND th.title = 'Request advice'`, chief.ID).Scan(&msgCount, &body, &threadTitle); err != nil {
		t.Fatal(err)
	}
	if msgCount != 1 {
		t.Fatalf("advice wake message count = %d, want 1 (coalesced)", msgCount)
	}
	for _, want := range []string{p1, p2, perm, "intelligence bot advise", "look_first", "intelligence bot quiet"} {
		if !strings.Contains(body, want) {
			t.Errorf("wake body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, ownP) {
		t.Errorf("wake body should not include primary bot's own request %s", ownP)
	}

	// No owner notification and no unread increment!
	if n := needsValue[int](t, d, `SELECT count(*) FROM notification_events`); n != notifsBefore {
		t.Fatalf("notification_events = %d, want %d (no new owner notice)", n, notifsBefore)
	}
	if n := needsValue[int](t, d, `SELECT unread_count FROM bot_status WHERE id = $1`, chief.ID); n != 0 {
		t.Fatalf("unread_count = %d, want 0", n)
	}

	// Running WakePrimaryBotForAdvice again does NOT wake a second time.
	if err := ts.srv.wf.WakePrimaryBotForAdvice(t.Context()); err != nil {
		t.Fatalf("second WakePrimaryBotForAdvice: %v", err)
	}
	if n := needsValue[int](t, d, `SELECT count(*) FROM bot_messages m JOIN bot_threads th ON th.id = m.thread_id WHERE m.bot_id = $1 AND th.title = 'Request advice'`, chief.ID); n != 1 {
		t.Fatalf("wake count after idempotent pass = %d, want 1", n)
	}

	// Editing p1 to revision 2 wakes Chief again for the new revision!
	needsExec(t, d, `UPDATE workflow_proposals SET revision = 2, summary = 'Refresh nursery inventory (updated)' WHERE id = $1::uuid`, p1)
	if err := ts.srv.wf.WakePrimaryBotForAdvice(t.Context()); err != nil {
		t.Fatalf("rev 2 WakePrimaryBotForAdvice: %v", err)
	}
	if n := needsValue[int](t, d, `SELECT count(*) FROM bot_messages m JOIN bot_threads th ON th.id = m.thread_id WHERE m.bot_id = $1 AND th.title = 'Request advice'`, chief.ID); n != 2 {
		t.Fatalf("wake count after revision 2 = %d, want 2", n)
	}
}

func TestRequestAdvicePagesRenderPlainTextAndStates(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)

	chief, chiefTurn := startedBotTurn(t, h, "chief")
	needsExec(t, d, `UPDATE bots SET name = 'Chief of Staff', is_primary = true WHERE id = $1`, chief.ID)

	propAdvised := needsProposal(t, h, key, wf, "Water the north greenhouse", map[string]any{"proposedBy": "Gardener"}, nil)
	propNone := needsProposal(t, h, key, wf, "Prune the hedges", map[string]any{"proposedBy": "Gardener"}, nil)
	propOwn := needsProposal(t, h, key, wf, "Chief's own cleanup", map[string]any{"proposedBy": "bot:chief"}, nil)
	run := askedRun(t, h, host, key, wf, "greenhouse job", "agent-a")
	permAdvised := requestAgentToken(t, h, key, `{"scope":"run","scopeValue":"`+run+`","actions":["input"],"ttl":"2h","reason":"Answer while watering"}`).ID

	// Record advice with HTML-like characters to confirm plain-text escaping.
	for _, body := range []string{
		`{"id":"` + propAdvised + `","revision":1,"verdict":"approve","reason":"Safe & <script>alert(1)</script> bounded."}`,
		`{"id":"` + permAdvised + `","revision":0,"verdict":"look_first","reason":"Check the scope first."}`,
	} {
		if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+chiefTurn+"/advise", body, hostJSON(key)); rec.Code != http.StatusOK {
			t.Fatalf("advise = %d %s", rec.Code, rec.Body)
		}
	}

	// 1. Advised proposal page shows escaped plain text.
	rec := call(t, h, http.MethodGet, "/workflow-proposals/"+propAdvised, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET advised proposal = %d", rec.Code)
	}
	html := rec.Body.String()
	if !strings.Contains(html, "Chief of Staff: Approve.") || !strings.Contains(html, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("advised proposal page missing escaped advice:\n%s", html)
	}
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Fatalf("advised proposal page rendered unescaped script tag")
	}

	// 2. Unadvised proposal page shows "No advice yet."
	rec = call(t, h, http.MethodGet, "/workflow-proposals/"+propNone, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "No advice yet.") {
		t.Fatalf("unadvised proposal page = %d, missing No advice yet.", rec.Code)
	}

	// 3. Primary bot's own proposal page shows self-request note.
	rec = call(t, h, http.MethodGet, "/workflow-proposals/"+propOwn, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Own request — no separate advice.") {
		t.Fatalf("own proposal page = %d, missing self-request note", rec.Code)
	}

	// 4. Agent tokens page shows advice on the pending permission request.
	rec = call(t, h, http.MethodGet, "/agent-tokens", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Chief of Staff: Look first.") || !strings.Contains(rec.Body.String(), "Check the scope first.") {
		t.Fatalf("agent tokens page = %d, missing permission advice", rec.Code)
	}

	// 5. Needs you boot payload includes advice fields and fromPrimaryBot.
	rows := needsRows(t, h)
	if r := needOf(rows, propAdvised); r == nil || r.AdviceBotName != "Chief of Staff" || r.AdviceVerdict != "approve" {
		t.Fatalf("needsYou advised proposal row = %+v", r)
	}
	if r := needOf(rows, propOwn); r == nil || !r.FromPrimaryBot || r.AdviceVerdict != "" {
		t.Fatalf("needsYou own proposal row = %+v", r)
	}
}

func TestRequestAdviceAddendumNotNowTellAskersAboutSelfPrefillAndWithdraw(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)

	chief, chiefTurn := startedBotTurn(t, h, "chief")
	needsExec(t, d, `UPDATE bots SET name = 'Chief of Staff', is_primary = true WHERE id = $1`, chief.ID)
	gardener, _ := startedBotTurn(t, h, "gardener")
	needsExec(t, d, `UPDATE bots SET name = 'Gardener' WHERE id = $1`, gardener.ID)
	needsExec(t, d, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE bot_id = $1`, gardener.ID)

	// 1. TellAskers on not_now + replace without duplicate + re-tell on changed reason + withdraw.
	propID := needsProposal(t, h, key, wf, "Water the east beds", map[string]any{"proposedBy": "bot:gardener"}, nil)
	advise := func(turnID string, body map[string]any) int {
		b, _ := json.Marshal(body)
		return call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turnID+"/advise", string(b), hostJSON(key)).Code
	}
	gardenerAdviceMsgs := func() (int, string) {
		var n int
		var latest string
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*), coalesce((SELECT body FROM bot_messages WHERE bot_id = $1 AND origin_class = 'system' ORDER BY id DESC LIMIT 1), '')
			FROM bot_messages WHERE bot_id = $1 AND origin_class = 'system'`, gardener.ID).Scan(&n, &latest); err != nil {
			t.Fatal(err)
		}
		return n, latest
	}

	if code := advise(chiefTurn, map[string]any{"id": propID, "revision": 1, "verdict": "not_now", "reason": "Rain starts in an hour."}); code != http.StatusOK {
		t.Fatalf("not_now advise = %d, want 200", code)
	}
	n, msg := gardenerAdviceMsgs()
	if n != 1 || !strings.Contains(msg, "Chief of Staff") || !strings.Contains(msg, "not Zach's decision") || !strings.Contains(msg, "Rain starts in an hour.") {
		t.Fatalf("gardener not_now notice = (%d, %q)", n, msg)
	}

	// Re-submitting identical not_now advice must NOT tell Gardener again.
	if code := advise(chiefTurn, map[string]any{"id": propID, "revision": 1, "verdict": "not_now", "reason": "Rain starts in an hour."}); code != http.StatusOK {
		t.Fatalf("identical not_now advise = %d, want 200", code)
	}
	if err := h.(*testServer).srv.wf.TellAskers(t.Context()); err != nil {
		t.Fatalf("TellAskers: %v", err)
	}
	if n2, _ := gardenerAdviceMsgs(); n2 != 1 {
		t.Fatalf("duplicate not_now notice count = %d, want 1", n2)
	}

	// Replacing not_now with a changed reason DOES tell Gardener again.
	if code := advise(chiefTurn, map[string]any{"id": propID, "revision": 1, "verdict": "not_now", "reason": "Pump valve is under repair."}); code != http.StatusOK {
		t.Fatalf("updated not_now advise = %d, want 200", code)
	}
	n3, msg3 := gardenerAdviceMsgs()
	if n3 != 2 || !strings.Contains(msg3, "Pump valve is under repair.") {
		t.Fatalf("updated not_now notice = (%d, %q)", n3, msg3)
	}

	// Withdraw clears active advice; non-primary withdraw is refused (403).
	_, scoutTurn := startedBotTurn(t, h, "scout")
	if code := advise(scoutTurn, map[string]any{"id": propID, "revision": 1, "withdraw": true}); code != http.StatusForbidden {
		t.Fatalf("non-primary withdraw = %d, want 403", code)
	}
	if code := advise(chiefTurn, map[string]any{"id": propID, "revision": 1, "withdraw": true}); code != http.StatusOK {
		t.Fatalf("primary withdraw = %d, want 200", code)
	}
	if r := needOf(needsRows(t, h), propID); r == nil || r.AdviceVerdict != "" {
		t.Fatalf("after withdraw needsYou row = %+v, want empty advice", r)
	}

	// 2. M2: Advice and other agents' prefills must NEVER erase each other, while never showing two opinions.
	// Order A: MCP prefill with suggested edits THEN primary-bot advice -> both stay active in DB,
	// page shows primary bot's opinion + MCP suggested edits form WITHOUT MCP's recommendation/note.
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", `{"operation":"run","workflowId":"`+wf+`","summary":"Check soil pH","input":"Test east bed pH","proposedBy":"Gardener"}`, hostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create p2 = %d %s", rec.Code, rec.Body)
	}
	var p2 struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &p2)
	needsExec(t, d, `INSERT INTO workflow_prefill_entries (account_id, proposal_id, target_kind, summary, input, recommendation, note, created_by)
		SELECT account_id, id, 'proposal', 'Check east soil pH', 'Run east bed pH test', 'look_first', 'External client note', 'mcp:12345678-1234-4123-8123-123456789012' FROM workflow_proposals WHERE id = $1::uuid`, p2.ID)
	// Needs you must NOT show MCP prefill as primary bot advice.
	if r := needOf(needsRows(t, h), p2.ID); r == nil || r.AdviceVerdict != "" {
		t.Fatalf("MCP prefill leaked into primary advice: %+v", r)
	}
	// Proposal page shows MCP Suggestion box, NOT "No advice yet." or primary bot advice.
	page1 := call(t, h, http.MethodGet, "/workflow-proposals/"+p2.ID, "", nil).Body.String()
	if !strings.Contains(page1, "External client note") || strings.Contains(page1, "No advice yet.") {
		t.Fatalf("proposal page with MCP prefill unexpected:\n%s", page1)
	}
	// Primary bot advises on p2 -> MCP prefill stays active for its suggested edits, while page shows
	// ONLY primary bot's opinion (no MCP recommendation/note) + usable suggested edits form!
	if code := advise(chiefTurn, map[string]any{"id": p2.ID, "revision": 1, "verdict": "approve", "reason": "Quick soil check is safe."}); code != http.StatusOK {
		t.Fatalf("advise over prefill = %d, want 200", code)
	}
	if n := needsValue[int](t, d, `SELECT count(*) FROM workflow_prefills WHERE active AND proposal_id = $1::uuid AND source = 'mcp'`, p2.ID); n != 1 {
		t.Fatalf("MCP prefill active count after primary advice = %d, want 1 (must not be erased)", n)
	}
	page2 := call(t, h, http.MethodGet, "/workflow-proposals/"+p2.ID, "", nil).Body.String()
	if !strings.Contains(page2, "Chief of Staff: Approve.") || strings.Contains(page2, "External client note") || !strings.Contains(page2, "Run east bed pH test") {
		t.Fatalf("proposal page should show primary opinion + MCP edits without second opinion:\n%s", page2)
	}
	// Order B: Primary-bot advice THEN MCP prefill -> primary-bot advice stays active (never erased)!
	p3 := needsProposal(t, h, key, wf, "Check west soil pH", map[string]any{"proposedBy": "Gardener"}, nil)
	if code := advise(chiefTurn, map[string]any{"id": p3, "revision": 1, "verdict": "not_now", "reason": "Wait for rain to stop."}); code != http.StatusOK {
		t.Fatalf("advise p3 = %d, want 200", code)
	}
	if _, err := h.(*testServer).srv.wf.PrefillForAccount(t.Context(), needsValue[int64](t, d, `SELECT account_id FROM workflow_proposals WHERE id = $1::uuid`, p3),
		"mcp:12345678-1234-4123-8123-123456789012", workflow.PrefillRequest{Target: p3, Recommend: "approve", Note: "Asker says approve", Input: "Updated west pH brief"}); err != nil {
		t.Fatalf("PrefillForAccount after advice: %v", err)
	}
	if r := needOf(needsRows(t, h), p3); r == nil || r.AdviceVerdict != "not_now" || r.AdviceReason != "Wait for rain to stop." {
		t.Fatalf("primary advice erased by later MCP prefill: %+v", r)
	}
	page3 := call(t, h, http.MethodGet, "/workflow-proposals/"+p3, "", nil).Body.String()
	if !strings.Contains(page3, "Chief of Staff: Not now.") || strings.Contains(page3, "Asker says approve") || !strings.Contains(page3, "Updated west pH brief") {
		t.Fatalf("proposal page after later MCP prefill unexpected:\n%s", page3)
	}

	// 3. Request about the primary bot itself filed by another bot -> "Chief of Staff, about itself: ..."
	rec = call(t, anon(h), http.MethodPost, "/api/workflow-proposals",
		`{"operation":"bot_update","botSlug":"chief","summary":"Let Chief of Staff chat while a goal runs","proposedBy":"bot:gardener","bot":{"maxTurns":3}}`, hostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot_update on chief = %d %s", rec.Code, rec.Body)
	}
	var aboutChief struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &aboutChief)
	if code := advise(chiefTurn, map[string]any{"id": aboutChief.ID, "revision": 1, "verdict": "approve", "reason": "Lets me answer chat while a goal runs."}); code != http.StatusOK {
		t.Fatalf("advise about self = %d, want 200", code)
	}
	if r := needOf(needsRows(t, h), aboutChief.ID); r == nil || !r.AdviceAboutSelf || r.AdviceBotName != "Chief of Staff" {
		t.Fatalf("needsYou about-self row = %+v", r)
	}
	aboutPage := call(t, h, http.MethodGet, "/workflow-proposals/"+aboutChief.ID, "", nil).Body.String()
	if !strings.Contains(aboutPage, "Chief of Staff, about itself: Approve.") {
		t.Fatalf("about-self proposal page missing 'Chief of Staff, about itself: Approve.'")
	}
}

// M1: "not now" advice delivered to an asking bot whose turn belongs to a needs_input goal must NOT
// resume the goal, clear its question, remove it from Needs you, or log an owner reply.
func TestNotNowAdviceDoesNotResumeWaitingGoal(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	chief, chiefTurn := startedBotTurn(t, h, "chief")
	needsExec(t, d, `UPDATE bots SET name = 'Chief of Staff', is_primary = true WHERE id = $1`, chief.ID)
	gardener, gardenerTurn := startedBotTurn(t, h, "gardener")
	needsExec(t, d, `UPDATE bots SET name = 'Gardener' WHERE id = $1`, gardener.ID)

	// Attach a needs_input goal to gardenerTurn, and request a bot session from that same turn.
	goalID := needsValue[string](t, d, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, blocked_reason, created_by)
		SELECT account_id, id, $2, 'Plan spring beds', 'Plan beds', 'needs_input', 'Which bed first?', 'owner'
		FROM bots WHERE id = $1 RETURNING id::text`, gardener.ID, gardener.DefaultThreadID)
	needsExec(t, d, `UPDATE bot_turns SET goal_id = $2::uuid WHERE id = $1::uuid`, gardenerTurn, goalID)

	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+gardenerTurn+"/agent-session",
		`{"op":"request","scope":"all","actions":["input"],"ttl":"1h","reason":"Answer garden runs"}`, hostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("gardener session request = %d %s", rec.Code, rec.Body)
	}
	var perm struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &perm)

	// Chief advises not_now on Gardener's permission request (which triggers TellAskers).
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+chiefTurn+"/advise",
		`{"id":"`+perm.ID+`","revision":0,"verdict":"not_now","reason":"Too broad for now."}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Fatalf("not_now advise = %d %s", rec.Code, rec.Body)
	}

	// Goal must STILL be needs_input with its question intact, STILL in needs_you, and NO owner reply event!
	var status, reason string
	if err := d.Owner.QueryRow(t.Context(), `SELECT status, blocked_reason FROM bot_goals WHERE id = $1::uuid`, goalID).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "needs_input" || reason != "Which bed first?" {
		t.Fatalf("goal after not_now advice = (%q, %q), want (needs_input, 'Which bed first?')", status, reason)
	}
	if r := needOf(needsRows(t, h), goalID); r == nil || r.Kind != "goal" {
		t.Fatalf("goal missing from needs_you after not_now advice: %+v", r)
	}
	if n := needsValue[int](t, d, `SELECT count(*) FROM bot_goal_events WHERE goal_id = $1::uuid`, goalID); n != 0 {
		t.Fatalf("unexpected bot_goal_events logged = %d, want 0", n)
	}
	// Advice message WAS still delivered to Gardener's thread.
	if n := needsValue[int](t, d, `SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND origin_class = 'system' AND body LIKE '%Too broad for now.%'`, gardener.ID); n != 1 {
		t.Fatalf("delivered not_now advice count = %d, want 1", n)
	}
}

// M3: A failed/unadvised wake retries after backoff (up to max attempts), while a deliberate
// withdrawal never re-wakes for that revision.
func TestWakePrimaryBotRetriesAfterFailedWakeAndSkipsWithdrawn(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)

	chief, chiefTurn := startedBotTurn(t, h, "chief")
	needsExec(t, d, `UPDATE bots SET name = 'Chief of Staff', is_primary = true WHERE id = $1`, chief.ID)
	needsExec(t, d, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE bot_id = $1`, chief.ID)

	pRetry := needsProposal(t, h, key, wf, "Retryable request", nil, nil)
	pWithdraw := needsProposal(t, h, key, wf, "Withdrawn advice request", nil, nil)

	ts := h.(*testServer)
	adviceWakeCount := func() int {
		return needsValue[int](t, d, `SELECT count(*) FROM bot_messages m JOIN bot_threads th ON th.id = m.thread_id
			WHERE m.bot_id = $1 AND th.title = 'Request advice'`, chief.ID)
	}

	// Attempt 1: initial wake queues a turn in "Request advice".
	if err := ts.srv.wf.WakePrimaryBotForAdvice(t.Context()); err != nil {
		t.Fatalf("wake 1: %v", err)
	}
	if n := adviceWakeCount(); n != 1 {
		t.Fatalf("wake count after attempt 1 = %d, want 1", n)
	}

	// While the wake turn is still queued/running, no second wake happens even if time passed.
	needsExec(t, d, `UPDATE workflow_proposals SET advisor_woken_at = now() - interval '10 minutes' WHERE id IN ($1::uuid, $2::uuid)`, pRetry, pWithdraw)
	if err := ts.srv.wf.WakePrimaryBotForAdvice(t.Context()); err != nil {
		t.Fatalf("wake while busy: %v", err)
	}
	if n := adviceWakeCount(); n != 1 {
		t.Fatalf("wake count while active turn running = %d, want 1", n)
	}

	// Simulate the wake turn failing without advising, and Chief advising then deliberately withdrawing pWithdraw.
	needsExec(t, d, `UPDATE bot_turns SET status = 'failed', finished_at = now() WHERE bot_id = $1 AND status IN ('queued', 'starting', 'running')`, chief.ID)
	needsExec(t, d, `UPDATE bot_turns SET status = 'running', finished_at = NULL WHERE id = $1::uuid`, chiefTurn)
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+chiefTurn+"/advise",
		`{"id":"`+pWithdraw+`","revision":1,"verdict":"look_first","reason":"Checking."}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Fatalf("advise pWithdraw = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+chiefTurn+"/advise",
		`{"id":"`+pWithdraw+`","revision":1,"withdraw":true}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Fatalf("withdraw pWithdraw = %d %s", rec.Code, rec.Body)
	}

	// Attempt 2: after backoff, pRetry gets retried, and pWithdraw is NOT included!
	if err := ts.srv.wf.WakePrimaryBotForAdvice(t.Context()); err != nil {
		t.Fatalf("wake 2: %v", err)
	}
	if n := adviceWakeCount(); n != 2 {
		t.Fatalf("wake count after retry = %d, want 2", n)
	}
	latestWake := needsValue[string](t, d, `SELECT m.body FROM bot_messages m JOIN bot_threads th ON th.id = m.thread_id
		WHERE m.bot_id = $1 AND th.title = 'Request advice' ORDER BY m.id DESC LIMIT 1`, chief.ID)
	if !strings.Contains(latestWake, pRetry) {
		t.Errorf("retry wake missing %s:\n%s", pRetry, latestWake)
	}
	if strings.Contains(latestWake, pWithdraw) {
		t.Errorf("retry wake must NOT re-wake deliberately withdrawn %s:\n%s", pWithdraw, latestWake)
	}

	// Attempt 3 succeeds, then attempt 4 is capped (max 3 attempts).
	needsExec(t, d, `UPDATE bot_turns SET status = 'failed', finished_at = now() WHERE bot_id = $1 AND thread_id IN (SELECT id FROM bot_threads WHERE title = 'Request advice')`, chief.ID)
	needsExec(t, d, `UPDATE workflow_proposals SET advisor_woken_at = now() - interval '10 minutes' WHERE id = $1::uuid`, pRetry)
	if err := ts.srv.wf.WakePrimaryBotForAdvice(t.Context()); err != nil {
		t.Fatalf("wake 3: %v", err)
	}
	if n := adviceWakeCount(); n != 3 {
		t.Fatalf("wake count after attempt 3 = %d, want 3", n)
	}
	needsExec(t, d, `UPDATE bot_turns SET status = 'failed', finished_at = now() WHERE bot_id = $1 AND thread_id IN (SELECT id FROM bot_threads WHERE title = 'Request advice')`, chief.ID)
	needsExec(t, d, `UPDATE workflow_proposals SET advisor_woken_at = now() - interval '10 minutes' WHERE id = $1::uuid`, pRetry)
	if err := ts.srv.wf.WakePrimaryBotForAdvice(t.Context()); err != nil {
		t.Fatalf("wake 4 (capped): %v", err)
	}
	if n := adviceWakeCount(); n != 3 {
		t.Fatalf("wake count after cap = %d, want 3", n)
	}
}

// An agent that is no bot hears "not now" advice in its own chat, once.
func TestNotNowAdviceReachesAnAskingAgent(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	chief, chiefTurn := startedBotTurn(t, h, "chief")
	needsExec(t, d, `UPDATE bots SET name = 'Chief of Staff', is_primary = true WHERE id = $1`, chief.ID)
	agent := needsValue[string](t, d, `SELECT id FROM agents WHERE host = 'host-1' ORDER BY id LIMIT 1`)
	prop := needsProposal(t, h, key, wf, "Print the signs", nil, map[string]string{workflow.AgentHeader: agent})

	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+chiefTurn+"/advise",
		`{"id":"`+prop+`","revision":1,"verdict":"not_now","reason":"The paper is not here yet."}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Fatalf("advise = %d %s", rec.Code, rec.Body)
	}
	if err := h.(*testServer).srv.wf.TellAskers(t.Context()); err != nil {
		t.Fatal(err)
	}
	sent := needsValue[[]string](t, d, `SELECT coalesce(array_agg(args->>'text'), '{}') FROM commands WHERE kind = $1 AND args->>'agentId' = $2`, hostclient.SendMessageKind, agent)
	if len(sent) != 1 || !strings.Contains(sent[0], "The paper is not here yet.") || !strings.Contains(sent[0], "not Zach's decision") {
		t.Fatalf("the agent was told %q", sent)
	}
}

// With the switch on (bots.owner_main), advice keeps to the background: the asker hears of it there, and
// the primary bot is woken for it in its own thread. In Needs you it stands beside an open decision.
func TestAdviceLeavesTheMainChatToTheOwner(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	ts := h.(*testServer)
	chief, chiefTurn := startedBotTurn(t, h, "chief")
	gardener, _ := startedBotTurn(t, h, "gardener")
	needsExec(t, d, `UPDATE bots SET name = 'Chief of Staff', is_primary = true WHERE id = $1`, chief.ID)
	needsExec(t, d, `UPDATE bots SET name = 'Gardener' WHERE id = $1`, gardener.ID)
	for _, slug := range []string{"chief", "gardener"} {
		if rec := call(t, h, http.MethodPut, "/api/bots/"+slug, `{"ownerMain":true}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("switch %s on = %d %s", slug, rec.Code, rec.Body)
		}
	}
	system := func(botID string) string {
		t.Helper()
		return needsValue[string](t, d, `SELECT coalesce(string_agg(CASE WHEN h.is_default THEN 'main' ELSE h.title END, ',' ORDER BY m.id), '')
			FROM bot_messages m JOIN bot_threads h ON h.id = m.thread_id WHERE m.bot_id = $1 AND m.origin_class = 'system'`, botID)
	}
	decision := func(botID, title string) string {
		t.Helper()
		return needsValue[string](t, d, `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body, posted_at)
			SELECT account_id, id, 'decision', 'posted', $2, 'Say which.', now() FROM bots WHERE id = $1 RETURNING id::text`, botID, title)
	}
	ask, own := decision(gardener.ID, "Roses or tulips?"), decision(chief.ID, "Which week?")
	needsExec(t, d, `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body)
		SELECT account_id, id, 'decision', 'waiting', 'Red or white?', 'Say which.' FROM bots WHERE id = $1`, gardener.ID)
	prop := needsProposal(t, h, key, wf, "Water the beds", map[string]any{"proposedBy": "bot:gardener"}, nil)

	if err := ts.srv.wf.WakePrimaryBotForAdvice(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := system(chief.ID); got != workflow.AdviceThreadTitle {
		t.Errorf("the primary bot is woken in %q, want its own thread for it", got)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+chiefTurn+"/advise",
		`{"id":"`+prop+`","revision":1,"verdict":"not_now","reason":"Rain starts in an hour."}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Fatalf("advise = %d %s", rec.Code, rec.Body)
	}
	if got := system(gardener.ID); got != "Background" {
		t.Errorf("the asker hears of the advice in %q, want its background", got)
	}

	rows := needsRows(t, h)
	if len(rows) != 3 {
		t.Fatalf("Needs you = %+v, want two decisions and the proposal", rows)
	}
	if r := needOf(rows, prop); r == nil || r.AdviceVerdict != "not_now" || r.AdviceBotName != "Chief of Staff" || r.AdviceReason != "Rain starts in an hour." || r.Waiting != 0 {
		t.Errorf("the proposal = %+v, want its advice", r)
	}
	if r := needOf(rows, ask); r == nil || r.Kind != "decision" || r.Action != "answer_post" || r.Waiting != 1 || r.AdviceVerdict != "" || r.FromPrimaryBot {
		t.Errorf("the decision = %+v, want one more waiting and no advice", r)
	}
	if r := needOf(rows, own); r == nil || r.Kind != "decision" || r.AdviceVerdict != "" || !r.FromPrimaryBot {
		t.Errorf("the primary bot's decision = %+v, want it named as its own", r)
	}
}
