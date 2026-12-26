package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func (s *testServer) startTurnFor(t *testing.T, slug, agent string) string {
	t.Helper()
	m, err := s.srv.bots.PostMessage(t.Context(), s.acct.ID, bot.Owner("ann"), slug, "", "Look after it.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.srv.bots.StartTurn(t.Context(), s.acct.ID, m.TurnID, "host-1", agent); err != nil {
		t.Fatal(err)
	}
	return m.TurnID
}

// Two bots work on one computer, whose agents share its key, and each can read the other's turn and agent. Neither
// that nor its own turn's key lets one change the other's routines.
func TestABotOnTheSameHostChangesNoOthersRoutines(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	_, victims := botWithRoutine(t, h, "scout")
	_, own := botWithRoutine(t, h, "chief")
	victimTurn, ownTurn := ts.startTurnFor(t, "scout", knownFiler), ts.startTurnFor(t, "chief", "agent-b")
	status := func(id string) string {
		return ts.oneText(t, `SELECT status FROM bot_routines WHERE id = $1`, id)
	}
	forged := map[string]map[string]string{
		"no key":                 {workflow.AgentHeader: "agent-b"},
		"the other's agent":      {workflow.AgentHeader: knownFiler},
		"the other's turn":       {workflow.AgentHeader: knownFiler, workflow.BotTurnHeader: victimTurn},
		"its own key":            {workflow.AgentHeader: knownFiler, workflow.BotTurnHeader: ownTurn, workflow.BotTurnKeyHeader: botTurnKey(ts.srv.embedSignKey, ownTurn)},
		"its key for their turn": {workflow.AgentHeader: knownFiler, workflow.BotTurnHeader: victimTurn, workflow.BotTurnKeyHeader: botTurnKey(ts.srv.embedSignKey, ownTurn)},
	}
	for name, more := range forged {
		hdr := hostJSON(key)
		for k, v := range more {
			hdr[k] = v
		}
		for _, body := range []string{`{"op":"update","id":"` + victims.ID + `","status":"paused"}`, `{"op":"delete","id":"` + victims.ID + `"}`, `{"op":"create","name":"X","instructions":"X","every":"1h"}`} {
			if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+victimTurn+"/routines", body, hdr); rec.Code != http.StatusForbidden {
				t.Errorf("%s: in the other's turn %s = %d %s, want 403", name, body, rec.Code, rec.Body)
			}
		}
		rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", `{"operation":"bot_routine_update","botSlug":"scout","routineId":"`+victims.ID+`","summary":"Pause","routine":{"status":"paused"}}`, hdr)
		if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "applied") {
			t.Errorf("%s: a proposal = %d %s, want one that waits", name, rec.Code, rec.Body)
		}
	}
	if got := status(victims.ID); got != "active" {
		t.Errorf("the other's routine is %q", got)
	}
	if got := ts.oneText(t, `SELECT count(*) FROM workflow_proposals WHERE status <> 'pending' OR pre_approval <> ''`); got != "0" {
		t.Errorf("%s were applied", got)
	}
	// what any agent of the host can read holds no key
	if got := ts.oneText(t, `SELECT count(*) FROM commands WHERE args::text LIKE '%' || $1 || '%'`, botTurnKey(ts.srv.embedSignKey, victimTurn)); got != "0" {
		t.Error("commands holds a turn's key")
	}
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+ownTurn+"/routines", `{"op":"update","id":"`+own.ID+`","status":"paused"}`, withTurnKey(ts, hostJSON(key), ownTurn))
	if rec.Code != http.StatusOK || status(own.ID) != "paused" {
		t.Errorf("its own = %d %s", rec.Code, rec.Body)
	}
	// a key ends with its turn
	if _, err := ts.srv.bots.Done(t.Context(), ts.acct.ID, "host-1", ownTurn, "done"); err != nil {
		t.Fatal(err)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/workflow-proposals", `{"operation":"bot_routine_update","botSlug":"chief","routineId":"`+own.ID+`","summary":"Go on","routine":{"status":"active"}}`, withTurnKey(ts, hostJSON(key), ownTurn))
	if rec.Code != http.StatusCreated || status(own.ID) != "paused" {
		t.Errorf("after its turn = %d %s, the routine %q", rec.Code, rec.Body, status(own.ID))
	}
}

func TestSettingsTokens(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.com")
	ts := h.(*testServer)
	modelsForTest(t, h)
	key := keyOf(t, h, "host-1")
	scout, r := botWithRoutine(t, h, "scout")
	_, other := botWithRoutine(t, h, "chief")
	group := func(name string) (g workflow.ModelGroup) {
		rec := call(t, h, http.MethodPost, "/api/model-groups", `{"name":"`+name+`","members":[]}`, sameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("group = %d %s", rec.Code, rec.Body)
		}
		decodeBotBody(t, rec.Body.Bytes(), &g)
		return g
	}
	hard, soft := group("Hard"), group("Soft")

	// asked for, decided and claimed as any token is
	issue := func(scope, value, action string) (string, string) {
		t.Helper()
		asked := requestAgentToken(t, h, key, `{"scope":"`+scope+`","scopeValue":"`+value+`","actions":["`+action+`"],"ttl":"1h","reason":"Keep it in order"}`)
		page := call(t, h, http.MethodGet, "/agent-tokens", "", nil).Body.String()
		if strings.Contains(page, "This page does not know") {
			t.Errorf("the page does not know %s", action)
		}
		if got := ts.oneText(t, `SELECT title FROM needs_you WHERE id = $1`, asked.ID); strings.Contains(got, "one run") || strings.Contains(got, action) {
			t.Errorf("the owner is asked %q", got)
		}
		_, mcp := mintMCP(t, h)
		var shown struct{ EmbedURL string }
		if err := json.Unmarshal([]byte(mcpOK(t, h, mcp, "show_agent_token", map[string]any{"id": asked.ID})), &shown); err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(shown.EmbedURL)
		if err != nil || shown.EmbedURL == "" {
			t.Fatalf("no card for %s: %v", action, err)
		}
		if panel := call(t, anon(h), http.MethodGet, u.RequestURI(), "", nil).Body.String(); !strings.Contains(panel, `data-action="approve"`) || strings.Contains(panel, "cannot show") {
			t.Errorf("the panel does not offer %s", action)
		}
		if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+asked.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("approve %s = %d %s", action, rec.Code, rec.Body)
		}
		rec := call(t, anon(h), http.MethodPost, "/api/agent-tokens/"+asked.ID+"/claim", `{"claimSecret":"`+asked.ClaimSecret+`"}`, hostJSON(key))
		var got struct{ Token string }
		decodeBotBody(t, rec.Body.Bytes(), &got)
		return asked.ID, got.Token
	}
	file := func(token string, body map[string]any) (int, string) {
		t.Helper()
		body["summary"] = "Keep it in order"
		raw, _ := json.Marshal(body)
		rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals", string(raw), tokenJSON(token))
		return rec.Code, rec.Body.String()
	}
	routine := func(slug, id string, change map[string]any) map[string]any {
		return map[string]any{"operation": "bot_routine_update", "botSlug": slug, "routineId": id, "routine": change}
	}
	rename := func(id string) map[string]any {
		return map[string]any{"operation": "model_group_update", "modelGroupId": id, "modelGroup": map[string]any{"name": "Renamed " + id[:4]}}
	}
	plan := func(provider string, on bool) map[string]any {
		return map[string]any{"operation": "plan_update", "plan": map[string]any{"provider": provider, "enabled": on}}
	}
	botID, botTok := issue("bot", "scout", "bot_routine_edit")
	_, groupTok := issue("model_group", hard.Token, "model_group_edit")
	_, planTok := issue("provider", "antigravity", "plan_edit")
	for name, tc := range map[string]struct {
		token   string
		change  map[string]any
		allowed bool
	}{
		"its bot's routine":         {botTok, routine("scout", r.ID, map[string]any{"status": "paused"}), true},
		"a new routine of its bot":  {botTok, map[string]any{"operation": "bot_routine_create", "botSlug": "scout", "routine": map[string]any{"name": "New", "instructions": "Go.", "every": "2h"}}, true},
		"another bot's routine":     {botTok, routine("chief", other.ID, map[string]any{"status": "paused"}), false},
		"what reaches the main":     {botTok, routine("scout", r.ID, map[string]any{"postsToMain": true}), false},
		"the bot itself":            {botTok, map[string]any{"operation": "bot_update", "botSlug": "scout", "bot": map[string]any{"name": "X"}}, false},
		"a group with a bot's":      {botTok, rename(hard.ID), false},
		"its group":                 {groupTok, rename(hard.ID), true},
		"another group":             {groupTok, rename(soft.ID), false},
		"a new group":               {groupTok, map[string]any{"operation": "model_group_create", "modelGroup": map[string]any{"name": "Newer"}}, false},
		"a routine with a group's":  {groupTok, routine("scout", r.ID, map[string]any{"every": "5h"}), false},
		"its provider":              {planTok, plan("antigravity", true), true},
		"another provider":          {planTok, plan("claude", false), false},
		"a routine with a selected": {scopedBotToken(t, h, ts.acct.ID, "workflows", "", "approve"), routine("scout", r.ID, map[string]any{"every": "5h"}), false},
	} {
		if _, err := ts.d.Owner.Exec(t.Context(), `INSERT INTO provider_plan_settings VALUES ('antigravity', false) ON CONFLICT (provider) DO UPDATE SET enabled = false`); err != nil {
			t.Fatal(err)
		}
		before := ts.oneText(t, `SELECT count(*) FROM workflow_proposals`)
		code, body := file(tc.token, tc.change)
		if tc.allowed && (code != http.StatusCreated || !strings.Contains(body, `"applied"`)) || !tc.allowed && code != http.StatusForbidden && code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", name, code, body)
		}
		if after := ts.oneText(t, `SELECT count(*) FROM workflow_proposals`); !tc.allowed && after != before {
			t.Errorf("%s was refused and filed", name)
		}
	}
	if got := ts.oneText(t, `SELECT status FROM bot_routines WHERE id = $1`, other.ID); got != "active" {
		t.Errorf("another bot's routine is %q", got)
	}
	if got := ts.oneText(t, `SELECT string_agg(DISTINCT concat_ws(':', p.operation, p.auto_approved_action, u.action, u.allowed, p.pre_approval), ' ' ORDER BY concat_ws(':', p.operation, p.auto_approved_action, u.action, u.allowed, p.pre_approval))
		FROM workflow_proposals p JOIN agent_approval_token_uses u ON u.proposal_id = p.id AND u.token_id = p.decided_agent_token_id`); got != "bot_routine_create:bot_routine_edit:bot_routine_edit:t: bot_routine_update:bot_routine_edit:bot_routine_edit:t: model_group_update:model_group_edit:model_group_edit:t: plan_update:plan_edit:plan_edit:t:" {
		t.Errorf("on record: %s", got)
	}
	if got := ts.oneText(t, `SELECT count(*) > 5 FROM agent_approval_token_uses WHERE NOT allowed`); got != "true" {
		t.Error("the refusals are not on record")
	}
	// the routine routes take it too, for its bot alone
	for path, want := range map[string]int{"scout/routines/" + r.ID: http.StatusOK, "chief/routines/" + other.ID: http.StatusForbidden} {
		if rec := call(t, anon(h), http.MethodPut, "/api/bots/"+path, `{"every":"3h"}`, tokenJSON(botTok)); rec.Code != want {
			t.Errorf("PUT %s = %d %s, want %d", path, rec.Code, rec.Body, want)
		}
	}
	for path, body := range map[string]string{"scout/routines/" + r.ID: `{"postsToMain":true}`, "scout": `{"name":"X"}`} {
		if rec := call(t, anon(h), http.MethodPut, "/api/bots/"+path, body, tokenJSON(botTok)); rec.Code != http.StatusForbidden {
			t.Errorf("PUT %s %s = %d, want 403", path, body, rec.Code)
		}
	}
	// it goes with nothing else, and ends
	for _, ask := range []string{`"scope":"repo","scopeValue":"/srv/app","actions":["bot_routine_edit"]`, `"scope":"bot","scopeValue":"` + scout.ID + `","actions":["bot_routine_edit","approve"]`,
		`"scope":"bot","scopeValue":"nobody","actions":["bot_routine_edit"]`, `"scope":"bot","scopeValue":"scout","actions":["bot_edit"]`, `"scope":"provider","scopeValue":"nobody","actions":["plan_edit"]`} {
		if rec := call(t, anon(h), http.MethodPost, "/api/agent-tokens", `{`+ask+`,"ttl":"1h"}`, hostJSON(key)); rec.Code != http.StatusBadRequest {
			t.Errorf("ask %s = %d %s, want 400", ask, rec.Code, rec.Body)
		}
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+botID+"/revoke", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	if _, err := ts.d.Owner.Exec(t.Context(), `UPDATE agent_approval_tokens SET expires_at = now() - interval '1 minute' WHERE scope = 'model_group'`); err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{"a revoked token": botTok, "an expired token": groupTok} {
		if code, body := file(token, routine("scout", r.ID, map[string]any{"status": "active"})); code != http.StatusUnauthorized {
			t.Errorf("%s = %d %s, want 401", name, code, body)
		}
	}
}

func TestOnlyTheOwnerOrBotEditChoosesWhatPostsToTheMainChat(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	_, r := botWithRoutine(t, h, "scout")
	file := func(posts bool, op string) string {
		routine := map[string]any{"every": "2h", "postsToMain": posts}
		body := map[string]any{"operation": op, "botSlug": "scout", "summary": "Change it", "routine": routine}
		if op == "bot_routine_create" {
			routine["name"], routine["instructions"] = "New", "Go."
		} else {
			body["routineId"] = r.ID
		}
		return proposeBot(t, h, key, knownFiler, body)
	}
	for _, op := range []string{"bot_routine_create", "bot_routine_update"} {
		for _, tc := range []struct {
			posts   bool
			actions []string
			want    int
		}{
			{true, []string{"proposal-approve", "proposal-approve-privileged"}, http.StatusForbidden},
			{false, []string{"proposal-approve", "proposal-approve-privileged"}, http.StatusOK},
			{true, []string{"proposal-approve", "proposal-approve-privileged", "bot_edit"}, http.StatusOK},
		} {
			if _, err := ts.d.Owner.Exec(t.Context(), `UPDATE bot_routines SET posts_to_main = false, every_seconds = 3600 WHERE id = $1`, r.ID); err != nil {
				t.Fatal(err)
			}
			id := file(tc.posts, op)
			token := knownToken(t, h, tc.actions...)
			rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/approve", `{}`, tokenJSON(token))
			if rec.Code != tc.want {
				t.Errorf("%s, posts to the main chat %v, with %v = %d %s, want %d", op, tc.posts, tc.actions, rec.Code, rec.Body, tc.want)
			}
			if tc.want == http.StatusForbidden {
				if !strings.Contains(rec.Body.String(), "main chat") {
					t.Errorf("refused for another reason: %s", rec.Body)
				}
				mustDecide(t, h, id, "approve") // the owner may
			}
		}
	}
}

// knownToken is a token that an agent on the server's record, other than knownFiler, asked for.
func knownToken(t *testing.T, h http.Handler, actions ...string) string {
	t.Helper()
	raw := botToken(t, h, h.(*testServer).acct.ID, actions...)
	if _, err := h.(*testServer).d.Owner.Exec(t.Context(), `UPDATE agent_approval_tokens SET requested_host = 'host-1',
		requested_agent_id = (SELECT id FROM recorded_agents WHERE host = 'host-1' AND id <> $1 AND coalesce(parent_id, '') = '' ORDER BY id LIMIT 1) WHERE claimed_at IS NOT NULL`, knownFiler); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestARoutinesTimeZoneShowsWhereverItIsDecided(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.com")
	ts := h.(*testServer)
	_, token := mintMCP(t, h)
	_, r := botWithRoutine(t, h, "scout")
	up := fileMCP(t, h, token, map[string]any{"operation": "bot_routine_update", "botSlug": "scout", "routineId": r.ID, "summary": "Move it", "routine": map[string]any{"tz": "America/New_York"}})
	const want = `[{"key": "tz", "new": "America/New_York", "old": "UTC", "label": "Time zone", "effect": "", "ownerOnly": false}]`
	if got := ts.oneText(t, `SELECT proposal_setting_effects(operation, before_state, proposed_state) FROM workflow_proposals WHERE id = $1`, up.ID); got != want {
		t.Errorf("the change is %s", got)
	}
	u, err := url.Parse(up.EmbedURL)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"page": call(t, h, http.MethodGet, "/workflow-proposals/"+up.ID, "", nil).Body.String(), "panel": call(t, anon(h), http.MethodGet, u.RequestURI(), "", nil).Body.String()} {
		for _, w := range []string{"Time zone", "UTC", "America/New_York"} {
			if !strings.Contains(body, w) {
				t.Errorf("the %s does not say %q", name, w)
			}
		}
		if strings.Contains(body, "No editable fields changed") {
			t.Errorf("the %s says that nothing changes", name)
		}
	}
	mustDecide(t, h, up.ID, "approve")
	if got := ts.oneText(t, `SELECT tz FROM bot_routines WHERE id = $1`, r.ID); got != "America/New_York" {
		t.Errorf("the time zone is %q", got)
	}
}

// A one-time routine that a bot makes for something the owner asked reports to them, also when it was made by a
// proposal and when it was deleted and brought back; and one made with a token stays that token's.
func TestARoutineKeepsWhereItCameFrom(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	botWithRoutine(t, h, "scout")
	turn := ts.startTurnFor(t, "scout", knownFiler)
	at := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	raw := `{"operation":"bot_routine_create","botSlug":"scout","summary":"Look later","routine":{"name":"Later","instructions":"Look.","at":"` + at + `"}}`
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", raw, withTurnKey(ts, hostJSON(key), turn))
	var made filedForTest
	decodeBotBody(t, rec.Body.Bytes(), &made)
	if made.PreApproval != "own_routine" {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body)
	}
	id := ts.oneText(t, `SELECT object_id FROM workflow_proposals WHERE id = $1`, made.ID)
	asked := ts.oneText(t, `SELECT asked_message_id FROM bot_turns WHERE id = $1`, turn)
	from := `SELECT coalesce(asked_message_id::text, '-') || ' ' || coalesce(created_by_agent_token_id::text, '-') FROM bot_routines WHERE id = $1`
	if got := ts.oneText(t, from, id); asked == "" || asked == "0" || got != asked+" -" {
		t.Fatalf("made by the turn it is from %q, want message %s", got, asked)
	}
	deleteAndUndo := func(id string) {
		t.Helper()
		slug := ts.oneText(t, `SELECT b.slug FROM bots b JOIN bot_routines r ON r.bot_id = b.id WHERE r.id = $1`, id)
		del := proposeBot(t, h, key, knownFiler, map[string]any{"operation": "bot_routine_delete", "botSlug": slug, "routineId": id, "summary": "Drop it"})
		mustDecide(t, h, del, "approve")
		mustDecide(t, h, del, "undo")
		if got := ts.oneText(t, `SELECT count(*) FROM bot_request_removed_routines WHERE id = $1`, id); got != "0" {
			t.Errorf("brought back, the routine still counts as removed")
		}
	}
	deleteAndUndo(id)
	deleteAndUndo(id) // it can be deleted again
	if got := ts.oneText(t, from, id); got != asked+" -" {
		t.Errorf("brought back it is from %q", got)
	}
	if _, err := ts.srv.bots.RunRoutine(t.Context(), ts.acct.ID, bot.Owner("ann"), "scout", id); err != nil {
		t.Fatal(err)
	}
	if got := ts.oneText(t, `SELECT reports FROM bot_turns WHERE routine_id = $1`, id); got != "true" {
		t.Errorf("its run reports to the owner: %q", got)
	}

	token := botToken(t, h, ts.acct.ID, "create")
	rec = call(t, anon(h), http.MethodPost, "/api/bots/scout/routines", `{"name":"By token","instructions":"Go.","every":"1h"}`, tokenJSON(token))
	var byToken bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &byToken)
	was := ts.oneText(t, from, byToken.ID)
	deleteAndUndo(byToken.ID)
	if got := ts.oneText(t, from, byToken.ID); strings.HasSuffix(was, " -") || got != was {
		t.Errorf("made with a token it was from %q, brought back from %q", was, got)
	}
}

// Turning a provider's plan off stops what waits for a computer that is away, and nothing that already runs.
func TestAPlanTurnedOffStopsWaitingLaunches(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	_, token := mintMCP(t, h)
	modelsForTest(t, h)
	if _, err := ts.d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen) VALUES ('attic', now() - interval '1 hour')`); err != nil { // which is away
		t.Fatal(err)
	}
	if _, err := ts.d.Owner.Exec(t.Context(), `INSERT INTO schedules (host, id, name, prompt, status, target, provider, received_at) VALUES ('attic', 's1', 'Nightly', 'Go', 'active', 'new-agent', 'claude', now())`); err != nil {
		t.Fatal(err)
	}
	reg := fleet.New(ts.d.Owner)
	queue := func(kind, args, status string) string {
		t.Helper()
		c, err := reg.Enqueue(t.Context(), "attic", kind, json.RawMessage(args), time.Hour, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ts.d.Owner.Exec(t.Context(), `UPDATE commands SET status = $2 WHERE id = $1`, c.ID, status); err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	launch := `{"cwd":"/srv/app","provider":"claude","model":"claude-opus-5-5","prompt":"Go"}`
	waits, sent, runs := queue(hostclient.CreateAgentKind, launch, "queued"), queue(hostclient.CreateAgentKind, launch, "sent"), queue(hostclient.CreateAgentKind, launch, "running")
	resume, stays := queue(hostclient.ResumeScheduleKind, `{"scheduleId":"s1"}`, "queued"), queue(hostclient.CreateAgentKind, strings.ReplaceAll(launch, "claude", "codex"), "queued")

	off := fileMCP(t, h, token, map[string]any{"operation": "plan_update", "summary": "Stop", "plan": map[string]any{"provider": "claude", "enabled": false}})
	mustDecide(t, h, off.ID, "approve")
	status := func(id string) string {
		return ts.oneText(t, `SELECT status || ' ' || error FROM commands WHERE id = $1`, id)
	}
	for id, want := range map[string]string{waits: "failed provider claude is disabled", resume: "failed provider claude is disabled", sent: "sent ", runs: "running ", stays: "queued "} {
		if got := status(id); got != want {
			t.Errorf("turned off, a command is %q, want %q", got, want)
		}
	}
	// one that got in as the plan went off is refused as it would be delivered
	late := ts.oneText(t, `SELECT id FROM commands WHERE id = $1`, waits)
	if _, err := ts.d.Owner.Exec(t.Context(), `UPDATE commands SET status = 'queued', error = '', finished_at = NULL WHERE id = $1`, late); err != nil {
		t.Fatal(err)
	}
	got, err := reg.Claim(t.Context(), "attic", fleet.ClaimOptions{Replay: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, c := range got {
		kinds = append(kinds, c.Kind)
		if c.ID == late || c.ID == sent || c.ID == resume {
			t.Errorf("delivered %s %s", c.Kind, c.ID)
		}
	}
	if status(late) != "failed provider claude is disabled" || status(runs) != "running " || !strings.Contains(strings.Join(kinds, " "), "pause_schedule") {
		t.Errorf("late %q, running %q, delivered %v", status(late), status(runs), kinds)
	}
	// a host that had it all along still reports
	if err := reg.UpdateCommand(t.Context(), "attic", hostclient.CommandUpdate{ID: sent, Status: hostclient.CommandSucceeded}, time.Now()); err != nil || !strings.HasPrefix(status(sent), "succeeded") {
		t.Errorf("a late result = %v, %q", err, status(sent))
	}
}

// A gate that is out while its routine's gate or computer changes was sent for the old one, so its pass says nothing of
// where the new one belongs: also when a proposal makes the change.
func TestARoutineProposalForgetsWhereItsOldGateBelongs(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	_, token := mintMCP(t, h)
	b, r := botWithRoutine(t, h, "scout")
	if _, err := ts.d.Owner.Exec(t.Context(), `INSERT INTO bot_routine_firings (account_id, bot_id, routine_id, kind, slot, status, fired_by, gate_settles_over) VALUES ($1, $2, $3, 'scheduled', now(), 'gating', 'scheduler', '')`, ts.acct.ID, b.ID, r.ID); err != nil {
		t.Fatal(err)
	}
	settles := `SELECT (gate_settles_over IS NOT NULL) FROM bot_routine_firings WHERE routine_id = $1`
	for change, want := range map[string]string{"instructions": "true", "gateCommand": "false"} {
		if _, err := ts.d.Owner.Exec(t.Context(), `UPDATE bot_routine_firings SET gate_settles_over = '' WHERE routine_id = $1`, r.ID); err != nil {
			t.Fatal(err)
		}
		p := fileMCP(t, h, token, map[string]any{"operation": "bot_routine_update", "botSlug": "scout", "routineId": r.ID, "summary": "Change it", "routine": map[string]any{change: "test -f new"}})
		mustDecide(t, h, p.ID, "approve")
		if got := ts.oneText(t, settles, r.ID); got != want {
			t.Errorf("after a new %s its old gate settles where it belongs: %s, want %s", change, got, want)
		}
	}
}
