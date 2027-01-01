package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

type filedForTest struct {
	ID          string `json:"id"`
	ApprovalURL string `json:"approvalURL"`
	EmbedURL    string `json:"embedURL"`
	Status      string `json:"status"`
	PreApproval string `json:"preApproval"`
}

func fileMCP(t *testing.T, h http.Handler, token string, args map[string]any) filedForTest {
	t.Helper()
	var out filedForTest
	if err := json.Unmarshal([]byte(mcpOK(t, h, token, "propose_mutation", args)), &out); err != nil || out.ID == "" {
		t.Fatalf("propose %v = %+v (%v)", args, out, err)
	}
	return out
}

func decideForTest(t *testing.T, h http.Handler, id, action string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/"+action, `{}`, sameOriginFetch)
}

func mustDecide(t *testing.T, h http.Handler, id, action string) {
	t.Helper()
	if rec := decideForTest(t, h, id, action); rec.Code != http.StatusOK {
		t.Fatalf("%s %s = %d %s", action, id, rec.Code, rec.Body)
	}
}

// oneText is the one text value that the owner's connection reads.
func (s *testServer) oneText(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var text string
	if err := s.d.Owner.QueryRow(t.Context(), `SELECT coalesce((`+sql+`)::text, '')`, args...).Scan(&text); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return text
}

func botWithRoutine(t *testing.T, h http.Handler, slug string) (bot.Bot, bot.Routine) {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"`+strings.ToUpper(slug[:1])+slug[1:]+`","provider":"claude","model":"claude-opus-5-5"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("bot = %d %s", rec.Code, rec.Body)
	}
	var b bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &b)
	rec = call(t, h, http.MethodPost, "/api/bots/"+slug+"/routines", `{"name":"Hourly","instructions":"Check the garden.","every":"1h"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("routine = %d %s", rec.Code, rec.Body)
	}
	var r bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &r)
	return b, r
}

// An agent with no token proposes a routine's creation, change and deletion; the owner decides each on the
// page or in the card, sees each setting before and after, and can undo it.
func TestRoutineProposals(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.com")
	ts := h.(*testServer)
	_, token := mintMCP(t, h)
	b, r := botWithRoutine(t, h, "scout")
	state := func(id string) string {
		return ts.oneText(t, `SELECT status || ' ' || coalesce(every_seconds::text, cron) || ' ' || instructions || ' ' || gate_command || ' ' || model_class FROM bot_routines WHERE id = $1`, id)
	}
	const was = "active 3600 Check the garden.  background"

	up := fileMCP(t, h, token, map[string]any{"operation": "bot_routine_update", "botSlug": "scout", "routineId": r.ID, "summary": "Pause the garden check",
		"routine": map[string]any{"status": "paused", "every": "2h", "gateCommand": "test -f go", "instructions": "Check the garden twice.", "modelClass": "foreground"}})
	if up.EmbedURL == "" || up.Status != "pending" {
		t.Errorf("an MCP proposal = %+v, want one that waits, with a card", up)
	}
	if got := state(r.ID); got != was {
		t.Fatalf("before approval the routine is %q", got)
	}
	page := call(t, h, http.MethodGet, "/workflow-proposals/"+up.ID, "", nil).Body.String()
	u, err := url.Parse(up.EmbedURL)
	if err != nil {
		t.Fatal(err)
	}
	panel := call(t, anon(h), http.MethodGet, u.RequestURI(), "", nil).Body.String()
	for name, body := range map[string]string{"page": page, "panel": panel} {
		for _, want := range []string{"Status", "When it runs", "every 1 h", "every 2 h", "Gate command", "test -f go", "Model class", "foreground", "Scout", "Hourly"} {
			if !strings.Contains(body, want) {
				t.Errorf("the %s does not say %q", name, want)
			}
		}
	}
	if !strings.Contains(panel, "Routine change proposal") || strings.Contains(panel, "workflow change") {
		t.Errorf("the panel does not say what it decides: %s", panel)
	}
	if rec := call(t, h, http.MethodGet, "/workflow-proposals", "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Pause the garden check") {
		t.Errorf("the list = %d", rec.Code)
	}

	// approved in the card
	rec := call(t, anon(h), http.MethodPost, "/embed/api/workflow-proposals/"+up.ID+"/approve", `{"revision":1}`,
		map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin", "X-Embed-Token": u.Query().Get("token")})
	if rec.Code != http.StatusOK {
		t.Fatalf("approve in the card = %d %s", rec.Code, rec.Body)
	}
	if got := state(r.ID); got != "paused 7200 Check the garden twice. test -f go foreground" {
		t.Errorf("approved, the routine is %q", got)
	}
	if got := ts.oneText(t, `SELECT bot_id::text || ' ' || object_id || ' ' || pre_approval || (after_state->>'status') FROM workflow_proposal_status WHERE id = $1`, up.ID); got != b.ID+" "+r.ID+" paused" {
		t.Errorf("its record = %q", got)
	}
	mustDecide(t, h, up.ID, "undo")
	if got := state(r.ID); got != was {
		t.Errorf("undone, the routine is %q", got)
	}

	// one changed since is out of date, though its own firing is no change
	late := fileMCP(t, h, token, map[string]any{"operation": "bot_routine_update", "botId": b.ID, "routineId": r.ID, "summary": "Rename", "routine": map[string]any{"name": "Often"}})
	if _, err := ts.d.Owner.Exec(t.Context(), `UPDATE bot_routines SET next_at = now() + interval '3 hours', last_fired_at = now(), updated_at = now() + interval '1 minute' WHERE id = $1`, r.ID); err != nil {
		t.Fatal(err)
	}
	effective := `SELECT effective_status FROM workflow_proposal_status WHERE id = $1`
	if got := ts.oneText(t, effective, late.ID); got != "pending" {
		t.Errorf("after a firing it is %q", got)
	}
	if rec := call(t, h, http.MethodPut, "/api/bots/scout/routines/"+r.ID, `{"instructions":"Water it."}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("owner's change = %d %s", rec.Code, rec.Body)
	}
	if got := ts.oneText(t, effective, late.ID); got != "stale" {
		t.Errorf("after a change it is %q", got)
	}
	staleURL, err := url.Parse(late.EmbedURL)
	if err != nil {
		t.Fatal(err)
	}
	if panel := call(t, anon(h), http.MethodGet, staleURL.RequestURI(), "", nil); !strings.Contains(panel.Body.String(), "Stale: routine changed") {
		t.Errorf("the stale panel does not say the routine changed (HTTP %d)", panel.Code)
	}
	if rec := decideForTest(t, h, late.ID, "approve"); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "routine changed") {
		t.Errorf("approve one out of date = %d %s", rec.Code, rec.Body)
	}

	// deleted, and brought back as it was
	del := fileMCP(t, h, token, map[string]any{"operation": "bot_routine_delete", "botSlug": "scout", "routineId": r.ID, "summary": "Drop the check"})
	mustDecide(t, h, del.ID, "approve")
	if got := state(r.ID); got != "" {
		t.Errorf("deleted, the routine is %q", got)
	}
	mustDecide(t, h, del.ID, "undo")
	if got := state(r.ID); got != "active 3600 Water it.  background" {
		t.Errorf("brought back, the routine is %q", got)
	}

	// made, and removed again
	add := fileMCP(t, h, token, map[string]any{"operation": "bot_routine_create", "botSlug": "scout", "summary": "Weekly sum",
		"routine": map[string]any{"name": "Weekly", "instructions": "Sum up.", "cron": "0 9 * * 1", "tz": "America/New_York"}})
	mustDecide(t, h, add.ID, "approve")
	made := ts.oneText(t, `SELECT object_id FROM workflow_proposals WHERE id = $1`, add.ID)
	if got := state(made); got != "active 0 9 * * 1 Sum up.  background" {
		t.Errorf("made, the routine is %q", got)
	}
	mustDecide(t, h, add.ID, "undo")
	if got := state(made); got != "" {
		t.Errorf("undone, the new routine is %q", got)
	}

	// a one-time routine's time reads the same however many digits it was kept with
	once := fileMCP(t, h, token, map[string]any{"operation": "bot_routine_create", "botSlug": "scout", "summary": "Once", "routine": map[string]any{"name": "Once", "instructions": "Go.", "at": "2099-01-02T03:04:10.5Z"}})
	mustDecide(t, h, once.ID, "approve")
	renamed := fileMCP(t, h, token, map[string]any{"operation": "bot_routine_update", "botSlug": "scout", "routineId": ts.oneText(t, `SELECT object_id FROM workflow_proposals WHERE id = $1`, once.ID), "summary": "Rename", "routine": map[string]any{"name": "One time"}})
	if got := ts.oneText(t, `SELECT string_agg(e->>'key', ',') FROM workflow_proposals p, jsonb_array_elements(proposal_setting_effects(p.operation, p.before_state, p.proposed_state)) e WHERE p.id = $1`, renamed.ID); got != "name" {
		t.Errorf("a new name changes %q", got)
	}

	for want, args := range map[string]map[string]any{
		"changes nothing":          {"operation": "bot_routine_update", "botSlug": "scout", "routineId": r.ID, "routine": map[string]any{"status": "active"}},
		"routineId is required":    {"operation": "bot_routine_delete", "botSlug": "scout"},
		"routine is required":      {"operation": "bot_routine_create", "botSlug": "scout"},
		"takes no routine":         {"operation": "bot_routine_delete", "botSlug": "scout", "routineId": r.ID, "routine": map[string]any{"name": "x"}},
		"only supported for":       {"operation": "bot_delete", "botSlug": "scout", "routineId": r.ID},
		"model class is":           {"operation": "bot_routine_update", "botSlug": "scout", "routineId": r.ID, "routine": map[string]any{"modelClass": "best"}},
		"unknown field":            {"operation": "bot_routine_update", "botSlug": "scout", "routineId": r.ID, "routine": map[string]any{"mood": "good"}},
		"botId or botSlug is requ": {"operation": "bot_routine_create", "routine": map[string]any{"name": "x"}},
	} {
		args["summary"] = "Try"
		mcpRefused(t, h, token, "propose_mutation", args, want)
	}
}

// Every bot may change its own routines without the owner's yes, never another bot's; each such change is a
// proposal on record, approved in advance.
func TestBotsOwnRoutinesArePreApproved(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b, mine := botWithRoutine(t, h, "scout")
	_, theirs := botWithRoutine(t, h, "chief")
	started, err := ts.srv.bots.PostMessage(t.Context(), ts.acct.ID, bot.Owner("ann"), "scout", "", "Look after the garden.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, started.TurnID, "host-1", knownFiler); err != nil {
		t.Fatal(err)
	}
	record := func(id string) string {
		return ts.oneText(t, `SELECT p.operation || ' ' || p.status || ' ' || p.pre_approval || ' ' || coalesce((SELECT string_agg((e.data->>'decision') || ':' || (e.turn_id = $2::uuid)::text, ',') FROM audit e WHERE e.action = 'request.decided' AND e.request_id = p.id), '')
			|| ' ' || (p.asker_told_at IS NOT NULL)::text FROM workflow_proposals p WHERE p.id = $1`, id, started.TurnID)
	}
	file := func(agent string, body map[string]any) filedForTest {
		t.Helper()
		raw, _ := json.Marshal(body)
		hdr := hostJSON(key)
		hdr[workflow.AgentHeader] = agent
		if agent == knownFiler { // the turn's own agent, which has its key
			hdr[workflow.BotTurnHeader], hdr[workflow.BotTurnKeyHeader] = started.TurnID, botTurnKey(ts.srv.embedSignKey, started.TurnID)
		}
		rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(raw), hdr)
		if rec.Code != http.StatusCreated {
			t.Fatalf("propose = %d %s", rec.Code, rec.Body)
		}
		var out filedForTest
		decodeBotBody(t, rec.Body.Bytes(), &out)
		return out
	}
	pause := func(slug, id string) map[string]any {
		return map[string]any{"operation": "bot_routine_update", "botSlug": slug, "routineId": id, "summary": "Pause it", "routine": map[string]any{"status": "paused"}}
	}
	status := `SELECT status FROM bot_routines WHERE id = $1`

	// by a proposal
	own := file(knownFiler, pause("scout", mine.ID))
	if own.Status != "applied" || own.PreApproval != "own_routine" || ts.oneText(t, status, mine.ID) != "paused" {
		t.Errorf("its own = %+v, the routine %q", own, ts.oneText(t, status, mine.ID))
	}
	if got := record(own.ID); got != "bot_routine_update applied own_routine approved:true true" {
		t.Errorf("on record as %q", got)
	}
	if got := ts.oneText(t, `SELECT count(*) FROM audit WHERE action = 'bot_routine.update' AND object_id = $1`, mine.ID); got != "1" {
		t.Errorf("%s audit rows of the change", got)
	}
	if got := ts.oneText(t, `SELECT count(*) FROM needs_you`); got != "0" {
		t.Errorf("%s rows ask the owner", got)
	}
	if page := call(t, h, http.MethodGet, "/workflow-proposals/"+own.ID, "", nil).Body.String(); !strings.Contains(page, "Approved in advance") {
		t.Error("the page does not say that it was approved in advance")
	}
	mustDecide(t, h, own.ID, "undo")
	if got := ts.oneText(t, status, mine.ID); got != "active" {
		t.Errorf("undone it is %q", got)
	}

	// another bot's waits, as does its own from an agent that is not at the bot's work, and what only the owner chooses
	posts := pause("scout", mine.ID)
	posts["routine"] = map[string]any{"postsToMain": true}
	for name, p := range map[string]filedForTest{
		"another bot's": file(knownFiler, pause("chief", theirs.ID)), "a stranger's": file("agent-stranger", pause("scout", mine.ID)), "posts to the main chat": file(knownFiler, posts)} {
		if got := record(p.ID); p.Status != "pending" || got != strings.Join([]string{"bot_routine_update pending ", "", "false"}, " ") {
			t.Errorf("%s = %+v, on record as %q, want one that waits", name, p, got)
		}
	}
	if a, c := ts.oneText(t, status, mine.ID), ts.oneText(t, status, theirs.ID); a != "active" || c != "active" {
		t.Errorf("while they wait the routines are %q and %q", a, c)
	}

	// with the commands of a turn
	op := func(body string, want int) []byte {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+started.TurnID+"/routines", body, withTurnKey(ts, hostJSON(key), started.TurnID))
		if rec.Code != want {
			t.Fatalf("%s = %d %s, want %d", body, rec.Code, rec.Body, want)
		}
		return rec.Body.Bytes()
	}
	last := `SELECT id FROM workflow_proposals WHERE object_id = $1 AND operation = $2 AND status = 'applied' ORDER BY created_at DESC LIMIT 1`
	var made bot.Routine
	decodeBotBody(t, op(`{"op":"create","name":"Daily","instructions":"Water.","every":"24h"}`, http.StatusCreated), &made)
	op(`{"op":"update","id":"`+made.ID+`","status":"paused"}`, http.StatusOK)
	op(`{"op":"delete","id":"`+made.ID+`"}`, http.StatusOK)
	for _, o := range []string{"bot_routine_create", "bot_routine_update", "bot_routine_delete"} {
		if got := record(ts.oneText(t, last, made.ID, o)); got != o+" applied own_routine approved:true true" {
			t.Errorf("%s in a turn is on record as %q", o, got)
		}
	}
	op(`{"op":"update","id":"`+theirs.ID+`","status":"paused"}`, http.StatusNotFound)

	// with a token that allows it, and none with one that does not
	tok := botToken(t, h, ts.acct.ID, "bot_edit")
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/chief/routines/"+theirs.ID, `{"every":"3h"}`, tokenJSON(tok)); rec.Code != http.StatusOK {
		t.Fatalf("with a token = %d %s", rec.Code, rec.Body)
	}
	if got := ts.oneText(t, `SELECT auto_approved_action || ' ' || status || ' ' || (decided_agent_token_id IS NOT NULL)::text || pre_approval FROM workflow_proposals WHERE object_id = $1 AND status = 'applied'`, theirs.ID); got != "bot_edit applied true" {
		t.Errorf("with a token it is on record as %q", got)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/chief/routines/"+theirs.ID, `{"every":"4h"}`, tokenJSON(botToken(t, h, ts.acct.ID, "input"))); rec.Code != http.StatusForbidden {
		t.Errorf("with a token for something else = %d", rec.Code)
	}
	if got := ts.oneText(t, `SELECT count(*) FROM workflow_proposals WHERE bot_id <> $1 AND pre_approval = 'own_routine'`, b.ID); got != "0" {
		t.Errorf("%s changes to another bot were approved in advance", got)
	}
}

func withTurnKey(ts *testServer, hdr map[string]string, turn string) map[string]string {
	hdr[workflow.BotTurnHeader], hdr[workflow.BotTurnKeyHeader] = turn, botTurnKey(ts.srv.embedSignKey, turn)
	return hdr
}

func modelsForTest(t *testing.T, h http.Handler) {
	t.Helper()
	rep := wfReport()
	rep.Paseo.Providers = withStartingOrchestrator([]hostclient.Provider{{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Thinking: []string{"high", "low"}}}}})
	sendReport(t, h, rep)
	for _, s := range []string{
		`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES('claude','one',now(),now())`,
		`INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES('host-1','claude','one',true,now())`,
		`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed) VALUES('claude','one','7d',604800,30,now()+interval '1 day',now(),now())`,
	} {
		if _, err := h.(*testServer).d.Owner.Exec(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
}

func TestModelGroupAndPlanProposals(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.com")
	ts := h.(*testServer)
	_, token := mintMCP(t, h)
	modelsForTest(t, h)
	member := func(thinking string) map[string]any {
		return map[string]any{"provider": "claude", "model": "claude-opus-5-5", "thinking": thinking, "login": "one", "longWindow": "7d"}
	}
	groups := `SELECT string_agg(g.name || ':' || g.revision || ':' || (SELECT coalesce(string_agg(m.thinking || m.enabled, ','), '') FROM model_group_members m WHERE m.group_id = g.id), ' ') FROM model_groups g WHERE g.deleted_at IS NULL`

	add := fileMCP(t, h, token, map[string]any{"operation": "model_group_create", "summary": "A group for hard work", "modelGroup": map[string]any{"name": "Hard", "members": []any{member("high")}}})
	if got := ts.oneText(t, groups); got != "" {
		t.Fatalf("before approval there is %q", got)
	}
	mustDecide(t, h, add.ID, "approve")
	if got := ts.oneText(t, groups); got != "Hard:1:hightrue" {
		t.Errorf("made it is %q", got)
	}

	up := fileMCP(t, h, token, map[string]any{"operation": "model_group_update", "modelGroupId": "hard_model", "baseRevision": 1, "summary": "Add the cheap one", "modelGroup": map[string]any{"members": []any{member("high"), member("low")}}})
	u, err := url.Parse(up.EmbedURL)
	if err != nil || up.EmbedURL == "" {
		t.Fatalf("no card for %+v", up)
	}
	for name, body := range map[string]string{
		"page":  call(t, h, http.MethodGet, "/workflow-proposals/"+up.ID, "", nil).Body.String(),
		"panel": call(t, anon(h), http.MethodGet, u.RequestURI(), "", nil).Body.String()} {
		for _, want := range []string{"Models", "claude/claude-opus-5-5 low on one", "Hard"} {
			if !strings.Contains(body, want) {
				t.Errorf("the %s does not say %q", name, want)
			}
		}
		if strings.Contains(body, "Workflow deleted") || strings.Contains(body, "Complete workflow before and after") {
			t.Errorf("the %s shows a workflow", name)
		}
	}
	other := fileMCP(t, h, token, map[string]any{"operation": "model_group_update", "modelGroupId": "hard_model", "summary": "Rename", "modelGroup": map[string]any{"name": "Harder"}})
	mustDecide(t, h, up.ID, "approve")
	if got := ts.oneText(t, groups); got != "Hard:2:hightrue,lowtrue" {
		t.Errorf("changed it is %q", got)
	}
	if got := ts.oneText(t, `SELECT effective_status FROM workflow_proposal_status WHERE id = $1`, other.ID); got != "stale" {
		t.Errorf("the other change is %q", got)
	}
	if rec := decideForTest(t, h, other.ID, "approve"); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "model group changed") {
		t.Errorf("the other change = %d %s", rec.Code, rec.Body)
	}
	mustDecide(t, h, up.ID, "undo")
	if got := ts.oneText(t, groups); got != "Hard:3:hightrue" {
		t.Errorf("undone it is %q", got)
	}
	del := fileMCP(t, h, token, map[string]any{"operation": "model_group_delete", "modelGroupId": "hard_model", "summary": "Not used"})
	mustDecide(t, h, del.ID, "approve")
	if got := ts.oneText(t, groups); got != "" {
		t.Errorf("deleted it is %q", got)
	}
	mustDecide(t, h, del.ID, "undo")
	if got := ts.oneText(t, groups); got != "Hard:3:hightrue" {
		t.Errorf("brought back it is %q", got)
	}

	// a provider's plan
	plan := `SELECT value->>'enabled' FROM settings WHERE scope = 'provider' AND key = 'claude'`
	off := fileMCP(t, h, token, map[string]any{"operation": "plan_update", "summary": "Stop paying for it", "plan": map[string]any{"provider": "claude", "enabled": false}})
	if got := ts.oneText(t, plan); got != "" {
		t.Fatalf("before approval the plan is %q", got)
	}
	if page := call(t, h, http.MethodGet, "/workflow-proposals/"+off.ID, "", nil).Body.String(); !strings.Contains(page, "Plan of claude") {
		t.Error("the page does not name the plan")
	}
	mustDecide(t, h, off.ID, "approve")
	if got := ts.oneText(t, plan); got != "false" {
		t.Errorf("approved the plan is %q", got)
	}
	mustDecide(t, h, off.ID, "undo")
	if got := ts.oneText(t, plan); got != "true" {
		t.Errorf("undone the plan is %q", got)
	}
	if got := ts.oneText(t, `SELECT string_agg(DISTINCT action, ' ') FROM audit WHERE action LIKE 'model_group.%' OR action LIKE 'provider_plan.%'`); got != "model_group.create model_group.delete model_group.restore model_group.update provider_plan.update" {
		t.Errorf("audited: %q", got)
	}

	for want, args := range map[string]map[string]any{
		"not in an owned host": {"operation": "model_group_create", "modelGroup": map[string]any{"name": "X", "members": []any{member("max")}}},
		"group changed":        {"operation": "model_group_update", "modelGroupId": "hard_model", "baseRevision": 1, "modelGroup": map[string]any{"name": "X"}},
		"changes nothing":      {"operation": "model_group_update", "modelGroupId": "hard_model", "modelGroup": map[string]any{"name": "Hard"}},
		"modelGroupId is requ": {"operation": "model_group_delete"},
		"no such model group":  {"operation": "model_group_delete", "modelGroupId": "soft_model"},
		"unknown provider":     {"operation": "plan_update", "plan": map[string]any{"provider": "nobody", "enabled": false}},
		"already on":           {"operation": "plan_update", "plan": map[string]any{"provider": "claude", "enabled": true}},
		"plan is required":     {"operation": "plan_update"},
		"enabled is required":  {"operation": "plan_update", "plan": map[string]any{"provider": "claude"}},
	} {
		args["summary"] = "Try"
		mcpRefused(t, h, token, "propose_mutation", args, want)
	}
}

// An agent token approves these only with the permission for changes other than runs; a bot's session never does.
func TestRoutineAndModelProposalsWithAgentTokens(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	_, r := botWithRoutine(t, h, "scout")
	id := proposeBot(t, h, key, knownFiler, map[string]any{"operation": "bot_routine_update", "botId": "scout", "routineId": r.ID, "summary": "Pause it", "routine": map[string]any{"status": "paused"}})
	for _, actions := range [][]string{{"bot_edit"}, {"proposal-approve"}} {
		rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/approve", `{}`, tokenJSON(botToken(t, h, ts.acct.ID, actions...)))
		if rec.Code != http.StatusForbidden {
			t.Errorf("approve with %v = %d %s, want 403", actions, rec.Code, rec.Body)
		}
	}
	if got := ts.oneText(t, `SELECT status FROM bot_routines WHERE id = $1`, r.ID); got != "active" {
		t.Errorf("after refusals the routine is %q", got)
	}
}

// The plan of a provider is the whole server's: only the account that was here first proposes a change to it.
func TestPlanProposalsAreTheFirstAccounts(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	other := extraAccountFor(t, h, "other")
	var on bool
	req := workflow.ProposalRequest{Operation: "plan_update", Summary: "Off", Plan: &workflow.PlanSetting{Provider: "antigravity", Enabled: &on}}
	if _, err := ts.srv.wf.Propose(t.Context(), other.ID, "host:x", req); err == nil || !strings.Contains(err.Error(), "whole server") {
		t.Errorf("another account's = %v", err)
	}
	if _, err := ts.srv.wf.Propose(t.Context(), ts.acct.ID, "host:x", req); err != nil {
		t.Errorf("the first account's = %v", err)
	}
}

// A question about a routine, a model group or a plan starts an agent that is given what would change, as the default
// workflow's agent.
func TestRoutineAndModelProposalQuestions(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	modelsForTest(t, h)
	_, token := mintMCP(t, h)
	_, r := botWithRoutine(t, h, "scout")
	def := workflow.Starting
	def.Host, def.Orchestrator.Provider, def.Orchestrator.Model = "host-1", "claude", "claude-opus-5-5"
	raw, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflows SET is_default = false`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `WITH w AS (INSERT INTO workflows (account_id, name, version, created_at, updated_at, is_default) VALUES ($1, 'Example default', 1, now(), now(), true) RETURNING id)
		INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) SELECT id, 1, $1, $2, now() FROM w`, ts.acct.ID, raw); err != nil {
		t.Fatal(err)
	}
	for want, args := range map[string]map[string]any{
		"Look at the pond.": {"operation": "bot_routine_update", "botSlug": "scout", "routineId": r.ID, "summary": "S", "routine": map[string]any{"instructions": "Look at the pond."}},
		"Heavy": {"operation": "model_group_create", "summary": "S", "modelGroup": map[string]any{"name": "Heavy", "members": []any{
			map[string]any{"provider": "claude", "model": "claude-opus-5-5", "thinking": "high", "login": "one", "longWindow": "7d"}}}},
		"enabled": {"operation": "plan_update", "summary": "S", "plan": map[string]any{"provider": "claude", "enabled": false}},
	} {
		id := fileMCP(t, h, token, args).ID
		if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/comments", `{"text":"Why now?"}`, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Errorf("ask about %s = %d %s", args["operation"], rec.Code, rec.Body)
			continue
		}
		if prompt := ts.oneText(t, `SELECT c.args->>'prompt' FROM workflow_proposal_questions q JOIN workflow_proposal_comments m ON m.id = q.question_id JOIN commands c ON c.id = q.command_id WHERE m.proposal_id = $1`, id); !strings.Contains(prompt, want) {
			t.Errorf("asked about %s, the agent is given %s", args["operation"], prompt)
		}
	}
}

// A login that the broker enrolled joins a group by itself, which makes a proposal about the group out of date. One
// that an approved proposal takes out of the group is not put back in while its enrollment still adds logins.
func TestModelGroupProposalsAndBrokerLogins(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.com")
	ts := h.(*testServer)
	_, token := mintMCP(t, h)
	modelsForTest(t, h)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES('claude','two',now(),now())`)
	exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed,source) VALUES('claude','two','7d',604800,10,now()+interval '1 day',now(),now(),'gateway')`)
	exec(`INSERT INTO broker_provider_logins(account_id,provider,login,sealed,access_expires_at,enrolled_at,updated_at) VALUES($1,'claude','two','\x00',now()+interval '1 hour',now(),now())`, ts.acct.ID)
	member := func(login string) map[string]any {
		return map[string]any{"provider": "claude", "model": "claude-opus-5-5", "thinking": "high", "login": login, "longWindow": "7d"}
	}
	group := func(name string, logins ...string) filedForTest {
		t.Helper()
		var members []any
		for _, l := range logins {
			members = append(members, member(l))
		}
		args := map[string]any{"operation": "model_group_create", "summary": "S", "modelGroup": map[string]any{"name": name, "members": members}}
		if ts.oneText(t, `SELECT count(*) FROM model_groups WHERE name = $1`, name) != "0" {
			args["operation"], args["modelGroupId"], args["modelGroup"] = "model_group_update", strings.ToLower(name)+"_model", map[string]any{"members": members}
		}
		return fileMCP(t, h, token, args)
	}
	const logins = `SELECT string_agg(m.login, ',' ORDER BY m.position) FROM model_group_members m JOIN model_groups g ON g.id = m.group_id WHERE g.name = $1`

	mustDecide(t, h, group("Kept", "one", "two").ID, "approve") // a login that only the gateway reports
	mustDecide(t, h, group("Kept", "one").ID, "approve")
	mustDecide(t, h, group("Joined", "one").ID, "approve")
	waits := fileMCP(t, h, token, map[string]any{"operation": "model_group_update", "modelGroupId": "joined_model", "summary": "S", "modelGroup": map[string]any{"name": "Renamed"}})
	if err := workflow.JoinBrokerModelGroups(t.Context(), d.Owner); err != nil {
		t.Fatal(err)
	}
	if got := ts.oneText(t, logins, "Joined"); got != "one,two" {
		t.Errorf("the group has %q, want the new login too", got)
	}
	if got := ts.oneText(t, logins, "Kept"); got != "one" {
		t.Errorf("the group whose change took it out has %q", got)
	}
	if got := ts.oneText(t, `SELECT effective_status FROM workflow_proposal_status WHERE id = $1`, waits.ID); got != "stale" {
		t.Errorf("the proposal about the group that it joined is %q", got)
	}
	if rec := decideForTest(t, h, waits.ID, "approve"); rec.Code != http.StatusConflict || ts.oneText(t, logins, "Joined") != "one,two" {
		t.Errorf("approve = %d %s", rec.Code, rec.Body)
	}
}

// Routines, model groups and plans go through the one pipeline that files proposals: a token shown beside a host's key
// applies what it covers and has the rest wait, autoApprove claims or declines that, a retry files nothing more, and a
// bot's own routine needs no grant on its turn's route either.
func TestRoutineAndModelProposalsUseTheOnePipeline(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "", func(c *Config) { c.BotAskChecks = true })
	ts := h.(*testServer)
	modelsForTest(t, h)
	key := keyOf(t, h, "host-1")
	_, mine := botWithRoutine(t, h, "scout")
	_, theirs := botWithRoutine(t, h, "chief")
	turn := ts.startTurnFor(t, "scout", knownFiler)
	change := func(bot, id, routine, more string) string {
		return `{"operation":"bot_routine_update","botSlug":"` + bot + `","routineId":"` + id + `","summary":"S","routine":` + routine + more + `}`
	}
	type answer struct {
		Status, PreApproval, Grant, AutoApprovalNote string
		AutoApproved, Replayed                       bool
	}
	post := func(path, body string, hdr map[string]string, want int) (out answer) {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, path, body, hdr)
		if rec.Code != want {
			t.Fatalf("%s = %d %s, want %d", body, rec.Code, rec.Body, want)
		}
		if want < 300 {
			decodeBotBody(t, rec.Body.Bytes(), &out)
		}
		return out
	}
	const route = "/api/workflow-proposals"
	records := func() string { return ts.oneText(t, `SELECT count(*) FROM workflow_proposals`) }

	token := botToken(t, h, ts.acct.ID, "bot_routine_edit")
	with := func() map[string]string {
		hdr := hostJSON(key)
		hdr[workflow.AgentTokenHeader], hdr[workflow.AgentHeader] = token, knownFiler+"-other"
		return hdr
	}
	if out := post(route, change("chief", theirs.ID, `{"every":"2h"}`, ""), with(), http.StatusCreated); out.Status != "applied" || out.Grant != "bot_routine_edit" || !out.AutoApproved || out.PreApproval != "" {
		t.Errorf("what the token covers = %+v", out)
	}
	if out := post(route, change("chief", theirs.ID, `{"postsToMain":true}`, ""), with(), http.StatusCreated); out.Status != "pending" || !strings.Contains(out.AutoApprovalNote, "main chat") {
		t.Errorf("what only the owner chooses = %+v", out)
	}
	before := records()
	post(route, change("chief", theirs.ID, `{"postsToMain":true}`, `,"autoApprove":true`), with(), http.StatusForbidden)
	post(route, `{"operation":"plan_update","summary":"S","plan":{"provider":"claude","enabled":false},"autoApprove":true}`, with(), http.StatusForbidden)
	if records() != before {
		t.Error("a claim that was refused filed something")
	}

	own := func(more string) map[string]string {
		hdr := withTurnKey(ts, hostJSON(key), turn)
		if more != "" {
			hdr["Idempotency-Key"] = more
		}
		return hdr
	}
	for i, path := range []string{route, "/api/bot-turns/" + turn + "/proposals"} {
		body := change("scout", mine.ID, `{"every":"`+[]string{"3h", "4h"}[i]+`"}`, "")
		if out := post(path, body, own("again-"+path), http.StatusCreated); out.Status != "applied" || out.PreApproval != "own_routine" || out.Grant != "" {
			t.Errorf("its own routine at %s = %+v", path, out)
		}
		before := records()
		if out := post(path, body, own("again-"+path), http.StatusOK); !out.Replayed || out.PreApproval != "own_routine" || records() != before {
			t.Errorf("the same request again at %s = %+v", path, out)
		}
	}
	post(route, change("scout", mine.ID, `{"every":"5h"}`, `,"autoApprove":false`), own(""), http.StatusUnprocessableEntity) // the owner is to decide: check first
	post(route, change("chief", theirs.ID, `{"every":"5h"}`, ""), own(""), http.StatusUnprocessableEntity)
	if got := ts.oneText(t, `SELECT string_agg(name || every_seconds, ' ' ORDER BY every_seconds) FROM bot_routines`); got != "Hourly7200 Hourly14400" {
		t.Errorf("the routines are %q", got)
	}
}
