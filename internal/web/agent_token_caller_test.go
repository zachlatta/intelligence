package web

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Everything done with an agent token says who did it (internal/caller; README, Agent approval
// tokens: Who used it). Every name and id here is invented.

const (
	callerSession  = "00000000-0000-4000-8000-0000000000c1"
	oldCLI         = "Go-http-client/1.1" // what the CLI sent as its User-Agent before it named itself
	everyTokenUse  = `{"scope":"all","actions":["approve","deny","input","create","proposal-approve","proposal-reject","proposal-edit","proposal-withdraw","bot_edit","bot_delete"],"ttl":"1h","reason":"Look after things"}`
	callerCutoffAt = "2027-01-02T00:00:00Z"
)

// asCaller are the headers of a direct call with token by name ("" sends no name) from userAgent.
func asCaller(token, name, userAgent string) map[string]string {
	hdr := map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json", "Idempotency-Key": "key-1"}
	if name != "" {
		hdr[workflow.AgentHeader] = name
	}
	if userAgent != "" {
		hdr["User-Agent"] = userAgent
	}
	return hdr
}

func thrice(name string) string { return name + "|" + name + "|" + name }

// callerState is all a token use in these tests could change.
func callerState(t *testing.T, d dbtest.DB) string {
	t.Helper()
	return needsValue[string](t, d, `SELECT concat_ws(' | ',
		(SELECT string_agg(concat_ws(',', id, status, step), ';' ORDER BY id) FROM workflow_runs),
		(SELECT count(*) FROM workflow_run_events), (SELECT count(*) FROM workflows), (SELECT count(*) FROM bot_messages),
		(SELECT count(*) FROM bot_owner_rule_revisions),
		(SELECT string_agg(concat_ws(',', id, status, revision, summary), ';' ORDER BY id) FROM workflow_proposals),
		(SELECT string_agg(concat_ws(',', slug, name, role, deleted_at), ';' ORDER BY id) FROM bots),
		(SELECT string_agg(concat_ws(',', id, name, status, every_seconds), ';' ORDER BY id) FROM bot_routines),
		(SELECT string_agg(concat_ws(',', id, name, revision, deleted_at), ';' ORDER BY id) FROM model_groups),
		(SELECT string_agg(concat_ws(',', account_id, scope, key, value), ';' ORDER BY account_id, scope, key) FROM settings),
		(SELECT string_agg(concat_ws(',', id, use_count, last_used_at, revoked_at), ';' ORDER BY id) FROM agent_approval_tokens))`)
}

func TestAgentTokenUseThatNamesNobodyChangesNothing(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	run := askedRun(t, h, host, key, wf, "Print the signs", "orch-1")
	prop := proposeRunAs(t, h, key, wf, "Print the signs", "Do it", knownFiler, "", "")
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"garden-bot","name":"Garden Bot","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	_, wide := issueAgentToken(t, h, key, everyTokenUse)
	_, launch := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch"],"ttl":"1h"}`)
	_, settings := issueAgentToken(t, h, key, `{"scope":"all","actions":["bot_routine_edit","model_group_edit","plan_edit"],"ttl":"1h"}`)
	_, check := botWithRoutine(t, h, "scout")

	uses := []struct{ method, path, body, token, action string }{
		{"POST", "/api/agent-token/proposals", `{"operation":"bot_routine_update","botSlug":"scout","routineId":"` + check.ID + `","summary":"Pause","routine":{"status":"paused"}}`, settings, "bot_routine_edit"},
		{"POST", "/api/agent-token/proposals", `{"operation":"model_group_create","summary":"New","modelGroup":{"name":"New"}}`, settings, "model_group_edit"},
		{"POST", "/api/agent-token/proposals", `{"operation":"plan_update","summary":"On","plan":{"provider":"gemini","enabled":true}}`, settings, "plan_edit"},
		{"POST", "/api/bots/scout/routines", `{"name":"X","instructions":"X","every":"1h"}`, settings, "bot_routine_create"},
		{"PUT", "/api/bots/scout/routines/" + check.ID, `{"status":"paused"}`, settings, "bot_routine_update"},
		{"DELETE", "/api/bots/scout/routines/" + check.ID, ``, settings, "bot_routine_delete"},
		{"POST", "/api/agent-token/runs/" + run + "/approve", `{}`, wide, "approve"},
		{"POST", "/api/agent-token/runs/" + run + "/deny", `{"text":"No"}`, wide, "deny"},
		{"POST", "/api/agent-token/runs/" + run + "/reply", `{"text":"Yes"}`, wide, "reply"},
		{"POST", "/api/agent-token/runs/" + run + "/input", `{"text":"More"}`, wide, "input"},
		{"POST", "/api/agent-token/runs/" + run + "/escalate", `{"text":"Look"}`, wide, "escalate"},
		{"POST", "/api/agent-token/runs/" + run + "/cancel", `{"text":"Stop"}`, launch, "cancel"},
		{"POST", "/api/agent-token/workflows/" + wf + "/runs", `{"input":"Go"}`, launch, "launch"},
		{"POST", "/api/agent-token/workflows/" + wf + "/runs", `{"input":"Then go","dependsOn":["` + run + `"]}`, launch, "launch"},
		{"POST", "/api/agent-token/workflows", `{"name":"New","definition":{}}`, wide, "create"},
		{"POST", "/api/agent-token/proposals/" + prop + "/approve", `{}`, wide, "proposal-approve"},
		{"POST", "/api/agent-token/proposals/" + prop + "/reject", `{"reason":"No"}`, wide, "proposal-reject"},
		{"POST", "/api/agent-token/proposals/" + prop + "/edit", `{"summary":"Other"}`, wide, "proposal-edit"},
		{"POST", "/api/agent-token/proposals/" + prop + "/withdraw", `{"reason":"No"}`, wide, "proposal-withdraw"},
		{"POST", "/api/agent-token/proposals/" + prop + "/pass", `{"revision":1,"reason":"Not mine"}`, wide, "proposal-pass"},
		{"PUT", "/api/bots/garden-bot", `{"role":"Other"}`, wide, "bot_update"},
		{"POST", "/api/bots/garden-bot/messages", `{"text":"Hello"}`, wide, "bot_message"},
		{"DELETE", "/api/bots/garden-bot", ``, wide, "bot_delete"},
		{"GET", "/api/bots/profile", ``, wide, "bot_owner_rules_read"},
		{"GET", "/api/bots/owner-rules", ``, wide, "bot_owner_rules_read"},
		{"PUT", "/api/bots/profile", `{"content":"Other"}`, wide, "bot_owner_rules_edit"},
		{"PUT", "/api/bots/owner-rules", `{"content":"Other"}`, wide, "bot_owner_rules_edit"},
		{"POST", "/api/bots/profile/revert", `{"revision":1}`, wide, "bot_owner_rules_edit"},
	}
	type try struct{ what, name, agent string }
	tries := []try{
		{"a direct HTTP call with no name", "", ""},
		{"curl with no name", "", "curl/8.0"},
		{"this CLI with no name", "", "intelligence-cli"},
		{"a malformed name", "an agent", oldCLI},
		{"a session with no id", "claude-session:", oldCLI},
		{"a bot's name from no turn of it", "bot:garden-bot", oldCLI},
		{"a name too long", strings.Repeat("a", 201), oldCLI},
	}
	for _, u := range uses {
		for _, tr := range tries {
			before := callerState(t, d)
			had := needsValue[int](t, d, `SELECT count(*) FROM audit WHERE action = 'grant.use'`)
			rec := call(t, anon(h), u.method, u.path, u.body, asCaller(u.token, tr.name, tr.agent))
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "nothing was done") || !strings.Contains(rec.Body.String(), workflow.AgentHeader) {
				t.Errorf("%s by %s = %d %s", u.action, tr.what, rec.Code, rec.Body)
			}
			if after := callerState(t, d); after != before {
				t.Errorf("%s by %s changed\n%s\nto\n%s", u.action, tr.what, before, after)
			}
			got := needsValue[string](t, d, `SELECT concat_ws('|', count(*) - $1, (array_agg(permission ORDER BY id DESC))[1], (array_agg(result = 'done' ORDER BY id DESC))[1],
				(array_agg(agent_id ORDER BY id DESC))[1], (array_agg(data->>'refusal' LIKE '%nothing was done%' ORDER BY id DESC))[1]) FROM audit WHERE action = 'grant.use'`, had)
			if want := "1|" + u.action + "|f||t"; got != want {
				t.Errorf("%s by %s is recorded as %s, want %s", u.action, tr.what, got, want)
			}
			if n := needsValue[int](t, d, `SELECT count(*) FROM audit_log WHERE result = 'refused' AND action = 'agent_token.use.' || $1`, u.action); n == 0 {
				t.Errorf("%s by %s is not in the audit log", u.action, tr.what)
			}
		}
	}
}

// Each kind of use is recorded under the name its caller gave, whichever the kind of name.
func TestAgentTokenUseIsRecordedByName(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	run := launchedRun(t, h, host, wf, "Print the signs", "orch-1")
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"garden-bot","name":"Garden Bot","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	_, token := issueAgentToken(t, h, key, everyTokenUse)
	_, launch := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch"],"ttl":"1h"}`)
	_, settings := issueAgentToken(t, h, key, `{"scope":"all","actions":["bot_routine_edit"],"ttl":"1h"}`)
	_, check := botWithRoutine(t, h, "scout")
	for _, name := range []string{knownFiler, "claude-session:" + callerSession, "codex-session:" + callerSession} {
		prop := proposeRunAs(t, h, key, wf, "Print the signs", "Do it", knownFiler, "", "")
		for _, u := range []struct{ method, path, body, token, action string }{
			{"POST", "/api/agent-token/runs/" + run + "/input", `{"text":"More"}`, token, "input"},
			{"POST", "/api/agent-token/workflows/" + wf + "/runs", `{"input":"For ` + name + `"}`, launch, "launch"},
			{"POST", "/api/agent-token/proposals/" + prop + "/reject", `{"reason":"No"}`, token, "proposal-reject"},
			{"PUT", "/api/bots/garden-bot", `{"role":"For ` + name + `"}`, token, "bot_update"},
			{"PUT", "/api/bots/scout/routines/" + check.ID, `{"instructions":"For ` + name + `"}`, settings, "bot_routine_update"},
			{"POST", "/api/agent-token/proposals", `{"operation":"bot_routine_update","botSlug":"scout","routineId":"` + check.ID + `","summary":"Rename","routine":{"name":"For ` + name + `"}}`, settings, "bot_routine_edit"},
		} {
			hdr := asCaller(u.token, name, "")
			hdr["Idempotency-Key"] = "key-" + name
			if rec := call(t, anon(h), u.method, u.path, u.body, hdr); rec.Code/100 != 2 {
				t.Fatalf("%s as %s = %d %s", u.action, name, rec.Code, rec.Body)
			}
			if got := needsValue[string](t, d, `SELECT concat_ws('|', permission, agent_id, (result = 'done')) FROM audit WHERE action = 'grant.use' ORDER BY id DESC LIMIT 1`); got != u.action+"|"+name+"|t" {
				t.Errorf("%s as %s is recorded as %s", u.action, name, got)
			}
		}
	}
	// a change approved in advance says on its proposal, too, who made it
	if got := needsValue[string](t, d, `SELECT string_agg(DISTINCT concat_ws('|', p.filed_by_agent_id, p.decided_agent_id, e.agent_id), ' ' ORDER BY concat_ws('|', p.filed_by_agent_id, p.decided_agent_id, e.agent_id))
		FROM workflow_proposals p JOIN audit e ON e.action LIKE 'request.%' AND e.request_id = p.id WHERE p.auto_approved_action IN ('bot_edit', 'bot_routine_edit') AND p.operation LIKE 'bot\_routine\_%'`); got != thrice(knownFiler)+" "+thrice("claude-session:"+callerSession)+" "+thrice("codex-session:"+callerSession) {
		t.Errorf("the proposals are by %s", got)
	}
	// About you: a named token reads it, and its refused edit says whose it was
	for _, name := range []string{knownFiler, "claude-session:" + callerSession, "codex-session:" + callerSession} {
		if rec := call(t, anon(h), http.MethodGet, "/api/bots/profile", "", asCaller(token, name, "")); rec.Code != http.StatusOK {
			t.Errorf("About you read as %s = %d %s", name, rec.Code, rec.Body)
		}
		for path, method := range map[string]string{"/api/bots/profile": http.MethodPut, "/api/bots/profile/revert": http.MethodPost} {
			if rec := call(t, anon(h), method, path, `{}`, asCaller(token, name, "")); rec.Code != http.StatusForbidden {
				t.Errorf("%s %s as %s = %d %s", method, path, name, rec.Code, rec.Body)
			}
			if got := needsValue[string](t, d, `SELECT concat_ws('|', permission, agent_id, (result = 'done')) FROM audit WHERE action = 'grant.use' ORDER BY id DESC LIMIT 1`); got != "bot_owner_rules_edit|"+name+"|f" {
				t.Errorf("%s %s as %s is recorded as %s", method, path, name, got)
			}
		}
	}
	// what a token changes elsewhere says the name too
	if got := needsValue[string](t, d, `SELECT agent_id FROM audit WHERE action = 'bot.update' ORDER BY id DESC LIMIT 1`); got != "codex-session:"+callerSession {
		t.Errorf("the bot's change is by %q", got)
	}
}

// Only a bot's turn passes a proposal back to the owner. The server names it, whatever the caller calls
// itself; anyone else's attempt is refused and recorded by the name they gave.
func TestAgentTokenPassNamesItsCaller(t *testing.T) {
	t.Parallel()
	cutoff, err := time.Parse(time.RFC3339, callerCutoffAt)
	if err != nil {
		t.Fatal(err)
	}
	const pass = `{"revision":1,"reason":"Check the seedlings"}`
	const last = `SELECT concat_ws('|', permission, agent_id, (result = 'done'), turn_id IS NOT NULL) FROM audit WHERE action = 'grant.use' ORDER BY id DESC LIMIT 1`

	r := newPostRig(t)
	turn := r.reviewer(r.bot, `"scope":"all"`)
	id := r.fileRun(nil)
	r.routed(id, r.bot.ID)
	hdr := hostJSON(r.key)
	hdr[workflow.AgentHeader] = "bot:mint"
	if rec := call(t, anon(r.h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+id+"/pass", pass, hdr); rec.Code != http.StatusOK {
		t.Fatalf("the bot's pass = %d %s", rec.Code, rec.Body)
	}
	if got := needsValue[string](t, r.d, last); got != "proposal-pass|bot:fern|t|t" {
		t.Errorf("the bot's pass is recorded as %s", got)
	}
	if page := shownText(htmlFind(tokenPage(t, r.h, "/agent-tokens"), "id", "uses")); !strings.Contains(page, "Passed to you the proposal") || strings.Contains(page, "proposal-pass") {
		t.Errorf("the page says %s", page)
	}

	clock := &fakeClock{t: cutoff.Add(-time.Minute)}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	prop := proposeRunAs(t, h, key, agentTokenSignoffWorkflow(t, h, "/w/app"), "Print the signs", "Do it", knownFiler, "", "")
	_, token := issueAgentToken(t, h, key, everyTokenUse)
	try := func(name, agent string, want int) {
		t.Helper()
		before := callerState(t, d)
		rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+prop+"/pass", pass, asCaller(token, name, agent))
		if rec.Code != want {
			t.Errorf("pass at %s by %q from %q = %d %s, want %d", clock.Now(), name, agent, rec.Code, rec.Body, want)
		}
		recorded := name
		if want == http.StatusBadRequest {
			recorded = ""
		}
		if got := needsValue[string](t, d, `SELECT coalesce((`+last+`), 'nothing')`); got != "proposal-pass|"+recorded+"|f|f" {
			t.Errorf("pass by %q from %q is recorded as %s", name, agent, got)
		}
		if after := callerState(t, d); after != before {
			t.Errorf("pass by %q changed\n%s\nto\n%s", name, before, after)
		}
	}
	try("", oldCLI, 403)
	try("", "intelligence-cli", 400)
	try("an agent", oldCLI, 400)
	clock.Add(time.Minute)
	try("", oldCLI, 400)
	for _, name := range []string{knownFiler, "claude-session:" + callerSession, "codex-session:" + callerSession} {
		try(name, "intelligence-cli", 403)
	}
}

// Old CLIs name nobody outside Paseo. They keep working until the cutoff, by when every host has
// updated its own, and are refused from then on.
func TestAgentTokenOldCLIUntilTheCutoff(t *testing.T) {
	t.Parallel()
	cutoff, err := time.Parse(time.RFC3339, callerCutoffAt)
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{t: cutoff.Add(-time.Minute)}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := launchedRun(t, h, host, agentTokenSignoffWorkflow(t, h, "/w/app"), "Print the signs", "orch-1")
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"garden-bot","name":"Garden Bot","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	_, token := issueAgentToken(t, h, key, everyTokenUse)
	send := func(name, agent string, want int) {
		t.Helper()
		if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/runs/"+run+"/input", `{"text":"More"}`, asCaller(token, name, agent)); rec.Code != want {
			t.Errorf("input at %s by %q from %q = %d %s, want %d", clock.Now(), name, agent, rec.Code, rec.Body, want)
		}
		if rec := call(t, anon(h), http.MethodPut, "/api/bots/garden-bot", `{"role":"`+clock.Now().String()+`"}`, asCaller(token, name, agent)); rec.Code != want {
			t.Errorf("bot update at %s by %q from %q = %d %s, want %d", clock.Now(), name, agent, rec.Code, rec.Body, want)
		}
		if rec := call(t, anon(h), http.MethodGet, "/api/bots/profile", "", asCaller(token, name, agent)); rec.Code != want {
			t.Errorf("About you at %s by %q from %q = %d %s, want %d", clock.Now(), name, agent, rec.Code, rec.Body, want)
		}
		edit := want
		if edit == 200 {
			edit = 403 // only the owner edits it, whatever the name
		}
		if rec := call(t, anon(h), http.MethodPut, "/api/bots/profile", `{}`, asCaller(token, name, agent)); rec.Code != edit {
			t.Errorf("About you's edit at %s by %q from %q = %d %s, want %d", clock.Now(), name, agent, rec.Code, rec.Body, edit)
		}
	}
	send("", oldCLI, 200)
	if got := needsValue[string](t, d, `SELECT string_agg(agent_id || '|' || (result = 'done'), ',' ORDER BY id) FROM audit WHERE action = 'grant.use'`); got != "|true,|true,|false" {
		t.Errorf("an old CLI's uses are recorded as %q", got)
	}
	send("", "intelligence-cli", 400)
	send("", "", 400)
	send("an agent", oldCLI, 400)
	clock.Add(time.Minute)
	send("", oldCLI, 400)
	send("agent-1", oldCLI, 200) // in Paseo an old CLI names its agent, and works on
	send("claude-session:"+callerSession, "intelligence-cli", 200)
}

func TestAgentTokenRevokesItselfWithoutAName(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	for _, name := range []string{"", "an agent", "bot:garden-bot", strings.Repeat("a", 300), "claude-session:" + callerSession} {
		id, token := issueAgentToken(t, h, key, everyTokenUse)
		if rec := call(t, anon(h), http.MethodGet, "/api/agent-token", "", asCaller(token, name, "")); rec.Code != http.StatusOK {
			t.Errorf("status as %q = %d %s", name, rec.Code, rec.Body)
		}
		if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/revoke", `{}`, asCaller(token, name, "")); rec.Code != http.StatusOK {
			t.Errorf("revoke as %q = %d %s", name, rec.Code, rec.Body)
		}
		want := "agent"
		if strings.HasPrefix(name, "claude-session:") {
			want = "agent:" + name
		}
		if by := needsValue[string](t, d, `SELECT revoked_by FROM agent_approval_tokens WHERE id = $1 AND revoked_at IS NOT NULL`, id); by != want {
			t.Errorf("revoked as %q by %q, want %q", name, by, want)
		}
	}
}

// Only the server names a bot. A caller that calls itself one asks for a token, and gives it up, as an
// agent with no name: neither the card the owner decides on nor the audit log shows the bot.
func TestAgentTokenCallerCannotPassAsABot(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	const claim = "bot:garden-bot"
	ask := hostJSON(key)
	ask[workflow.AgentHeader] = claim
	rec := call(t, anon(h), http.MethodPost, "/api/agent-tokens", everyTokenUse, ask)
	if rec.Code != http.StatusCreated {
		t.Fatalf("ask = %d %s", rec.Code, rec.Body)
	}
	var req agentTokenRequested
	decodeBotBody(t, rec.Body.Bytes(), &req)
	if got := needsValue[string](t, d, `SELECT requested_agent_id FROM agent_approval_tokens WHERE id = $1`, req.ID); got != "" {
		t.Errorf("asked as %q", got)
	}
	card := shownAll(tokenOn(t, tokenPage(t, h, "/agent-tokens"), req.ID))
	if !strings.Contains(card, "An agent on host-1 wants ") || strings.Contains(card, "garden-bot") {
		t.Errorf("the approval card says %s", card)
	}
	approveToken(t, h, req.ID, `{}`)
	token := claimed(t, h, key, req)
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/revoke", `{}`, asCaller(token, claim, "")); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	if got := needsValue[string](t, d, `SELECT revoked_by FROM agent_approval_tokens WHERE id = $1`, req.ID); got != "agent" {
		t.Errorf("revoked by %q", got)
	}
	if ended := shownAll(tokenOn(t, tokenPage(t, h, "/agent-tokens"), req.ID)); !strings.Contains(ended, "the agent itself") || strings.Contains(ended, "garden-bot") {
		t.Errorf("the ended token says %s", ended)
	}
	says := strings.Join(auditSays(t, h, "/audit?object="+req.ID), "\n")
	if !strings.Contains(says, "An agent on host-1 revoked agent token") || strings.Contains(says, "garden-bot") {
		t.Errorf("the audit log says\n%s", says)
	}
	if n := needsValue[int](t, d, `SELECT count(*) FROM audit_log WHERE summary::text LIKE '%bot:garden-bot%'`); n != 0 {
		t.Errorf("%d rows of the audit log hold the claimed name", n)
	}
}

// A session's name is the caller's own word. It never makes an approver of anyone: not of the agent
// that filed the proposal using another's token, not of one that asked for its token as a session, and
// not of an editor the server would otherwise know.
func TestAgentTokenSessionNameNeverApprovesAProposal(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	const session, other = "claude-session:" + callerSession, "a1000000-0000-4000-8000-000000000001" // host-1 reports other
	// even a host that reported an agent by that name does not put a session on record
	needsExec(t, d, `INSERT INTO agents (host, id, workspace_id) VALUES ('host-1', $1, 'w-app')`, session)
	token := func(asker string) string {
		t.Helper()
		id, tok := issueAgentToken(t, h, key, everyTokenUse)
		needsExec(t, d, `UPDATE agent_approval_tokens SET requested_agent_id = $2 WHERE id = $1`, id, asker)
		return tok
	}
	act := func(what, action, body, prop, tok, name string, want int) {
		t.Helper()
		if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+prop+"/"+action, body, asCaller(tok, name, "")); rec.Code != want {
			t.Errorf("%s: %d %s, want %d", what, rec.Code, rec.Body, want)
		}
	}
	file := func(agent string) string {
		return proposeRunAs(t, h, key, wf, "Print the signs", "Do it", agent, "", "")
	}
	filers, others, sessions := token(knownFiler), token(other), token(session)
	act("the filer's token, as a session", "approve", `{}`, file(knownFiler), filers, session, 403)
	act("another agent's token, as a session", "approve", `{}`, file(knownFiler), others, session, 403)
	act("a token a session asked for, as that session", "approve", `{}`, file(knownFiler), sessions, session, 403)
	act("a token a session asked for, as an agent", "approve", `{}`, file(knownFiler), sessions, other, 403)
	act("a proposal a session filed", "approve", `{}`, file(session), others, other, 403)
	edited := file(knownFiler)
	act("an edit as a session", "edit", `{"summary":"Edited"}`, edited, filers, session, 200)
	act("what a session edited", "approve", `{}`, edited, others, other, 403)
	act("another agent's token, as that agent", "approve", `{}`, file(knownFiler), others, other, 200)
}

// The CLI names the session it runs in, when it asks for a token and when it uses one.
func TestAgentTokenCLINamesItsSession(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	run := launchedRun(t, h, host, agentTokenSignoffWorkflow(t, h, "/w/app"), "Print the signs", "orch-1")
	srv := httptest.NewServer(h)
	defer srv.Close()
	for name, set := range map[string]map[string]string{
		"agent-cli":                       {"PASEO_AGENT_ID": "agent-cli", "CLAUDE_CODE_SESSION_ID": callerSession},
		"claude-session:" + callerSession: {"CLAUDE_CODE_SESSION_ID": callerSession},
		"codex-session:" + callerSession:  {"CODEX_THREAD_ID": callerSession},
		"":                                {},
	} {
		home := t.TempDir()
		set["HOME"], set["HOST_SERVER"], set["HOST_KEY_FILE"] = home, srv.URL, filepath.Join(home, "host.key")
		if err := os.WriteFile(set["HOST_KEY_FILE"], []byte(keyOf(t, h, "host-1")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cli := func(args ...string) (int, string) {
			var out bytes.Buffer
			code := cli.AgentTokenCLI(t.Context(), args, func(k string) string { return set[k] }, strings.NewReader(""), &out, &out, srv.Client(), func(time.Duration) {})
			return code, out.String()
		}
		if code, out := cli("request", "--scope", "all", "--actions", "input"); code != 0 {
			t.Fatalf("request as %q: %s", name, out)
		}
		id := needsValue[string](t, d, `SELECT id::text FROM agent_approval_tokens ORDER BY created_at DESC LIMIT 1`)
		if got := needsValue[string](t, d, `SELECT requested_agent_id FROM agent_approval_tokens WHERE id = $1`, id); got != name {
			t.Errorf("asked as %q, want %q", got, name)
		}
		approveToken(t, h, id, `{}`)
		if code, out := cli("claim", id); code != 0 {
			t.Fatalf("claim as %q: %s", name, out)
		}
		code, out := cli("input", "--run", run, "--text", "More")
		if (code == 0) != (name != "") {
			t.Errorf("input as %q: %d %s", name, code, out)
		}
		if name == "" && !strings.Contains(out, "CLAUDE_CODE_SESSION_ID") {
			t.Errorf("the refusal does not say how to name oneself: %s", out)
		}
		if got := needsValue[string](t, d, `SELECT agent_id FROM audit WHERE action = 'grant.use' ORDER BY id DESC LIMIT 1`); got != name {
			t.Errorf("used as %q, want %q", got, name)
		}
		if code, out := cli("propose", settingsFile(t, home)); code == 0 || strings.Contains(out, "does not say who makes it") != (name == "") {
			t.Errorf("propose as %q with a token for something else: %d %s", name, code, out)
		}
		if got := needsValue[string](t, d, `SELECT concat_ws('|', permission, agent_id, (result = 'done')) FROM audit WHERE action = 'grant.use' ORDER BY id DESC LIMIT 1`); got != "plan_edit|"+name+"|f" {
			t.Errorf("its proposal as %q is recorded as %s", name, got)
		}
		if code, out := cli("revoke"); code != 0 {
			t.Errorf("revoke as %q: %s", name, out)
		}
	}
}

// A bot's session is named by its bot and turn, whatever its caller calls itself; and both pages say
// in words who used a token, with uses from before names as not recorded.
func TestAgentTokenPagesSayWhoInWords(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := launchedRun(t, h, host, agentTokenSignoffWorkflow(t, h, "/w/app"), "Print the signs", "orch-1")
	_, turn := startedBotTurn(t, h, "garden-bot") // named Example Manager
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["input"],"ttl":"1d","reason":"Look after runs"}`)
	hdr := hostJSON(key)
	delete(hdr, workflow.AgentHeader)
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+run+"/input", `{"text":"More"}`, hdr); rec.Code != http.StatusOK {
		t.Fatalf("a bot's input = %d %s", rec.Code, rec.Body)
	}
	if got := needsValue[string](t, d, `SELECT agent_id || '|' || turn_id FROM audit WHERE action = 'grant.use' ORDER BY id DESC LIMIT 1`); got != "bot:garden-bot|"+turn {
		t.Errorf("a bot's use is recorded as %s", got)
	}
	id, _ := issueAgentToken(t, h, key, everyTokenUse)
	for _, name := range []string{"", "agent-7", "claude-session:" + callerSession, "codex-session:" + callerSession} {
		if err := audit.RecordUse(t.Context(), d.Owner, audit.GrantUse{At: time.Now(), Account: h.(*testServer).acct.ID, TokenID: id, Permission: "reply", AgentID: name, RunID: run}); err != nil {
			t.Fatal(err)
		}
	}

	var who []string
	for n := range htmlFind(tokenPage(t, h, "/agent-tokens"), "id", "uses").Descendants() {
		if by, _ := htmlAttr(n, "class"); by == "meta by" {
			who = append(who, shownText(n.FirstChild))
		}
	}
	if want := []string{"Codex session " + short(callerSession), "Claude Code session " + short(callerSession), "Paseo agent agent-7", "Not recorded", "Example Manager"}; !slices.Equal(who, want) {
		t.Errorf("the uses are by %q, want %q", who, want)
	}
	says := strings.Join(auditSays(t, h, "/audit?object="+run), "\n")
	for _, want := range []string{"An agent on host-1 (Codex session " + short(callerSession) + ")", "An agent on host-1 (Claude Code session " + short(callerSession) + ")",
		"An agent on host-1 (Paseo agent agent-7)", "An agent on host-1 (caller not recorded)", "Bot Example Manager"} {
		if !strings.Contains(says, want+" ") {
			t.Errorf("the audit log does not say %q:\n%s", want, says)
		}
	}
	if strings.Contains(says, "Bot Example Manager (") {
		t.Errorf("a bot is named twice:\n%s", says)
	}
}

// Whether bots may run on a host is no one bot's. A token's use for it still says who made it, in the token's uses
// and in the audit log, and one that names nobody changes nothing and is recorded with no bot.
func TestAgentTokenNamesWhoSwitchesBotTurns(t *testing.T) {
	t.Parallel()
	cutoff, err := time.Parse(time.RFC3339, callerCutoffAt)
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{t: cutoff.Add(-time.Minute)}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now; c.QueueInterval = time.Hour })
	sendReport(t, h, wfReport())
	_, token := issueAgentToken(t, h, keyOf(t, h, "host-1"), everyTokenUse)
	const path = "/api/hosts/host-1/bot-turns"
	const last = `SELECT concat_ws('|', count(*) OVER (), permission, agent_id, (result = 'done'), bot_id IS NULL, coalesce(data->>'refusal', '') LIKE '%nothing was done%') FROM audit WHERE action = 'grant.use' ORDER BY id DESC LIMIT 1`
	allowed := func() bool {
		return needsValue[bool](t, d, `SELECT bot_turns_allowed FROM hosts WHERE name = 'host-1'`)
	}
	uses := 0
	refused := func(what, name, agent string) {
		t.Helper()
		needsExec(t, d, `UPDATE hosts SET bot_turns_allowed = false`)
		before := callerState(t, d)
		audited := needsValue[int](t, d, `SELECT count(*) FROM audit WHERE action <> 'grant.use'`)
		rec := call(t, anon(h), http.MethodPost, path, `{"allowed":true}`, asCaller(token, name, agent))
		uses++
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "nothing was done") {
			t.Errorf("%s = %d %s", what, rec.Code, rec.Body)
		}
		if allowed() || callerState(t, d) != before || needsValue[int](t, d, `SELECT count(*) FROM audit WHERE action <> 'grant.use'`) != audited {
			t.Errorf("%s changed something", what)
		}
		if got, want := needsValue[string](t, d, last), fmt.Sprintf("%d|bot_host_turns||f|t|t", uses); got != want {
			t.Errorf("%s is recorded as %s, want %s", what, got, want)
		}
		if n := needsValue[int](t, d, `SELECT count(*) FROM audit_log WHERE action = 'agent_token.use.bot_host_turns' AND result = 'refused'`); n != uses {
			t.Errorf("%s: the audit log has %d refusals, want %d", what, n, uses)
		}
	}
	for what, c := range map[string][2]string{
		"no name":                 {"", ""},
		"this CLI with no name":   {"", "intelligence-cli"},
		"a malformed name":        {"an agent", oldCLI},
		"a session with no id":    {"claude-session:", oldCLI},
		"a bot's name":            {"bot:garden-bot", oldCLI},
		"a name that is too long": {strings.Repeat("a", 201), oldCLI},
	} {
		refused(what, c[0], c[1])
	}

	if rec := call(t, anon(h), http.MethodPost, path, `{"allowed":true}`, asCaller(token, "", oldCLI)); rec.Code != http.StatusNoContent || !allowed() {
		t.Errorf("an old CLI before the cutoff = %d %s", rec.Code, rec.Body)
	}
	clock.Add(time.Minute)
	dbtest.EditAudit(t, d.Owner, `DELETE FROM audit WHERE action = 'grant.use' AND result = 'done'`)
	refused("an old CLI at the cutoff", "", oldCLI)

	for name, words := range map[string]string{
		knownFiler: "Paseo agent " + short(knownFiler), "claude-session:" + callerSession: "Claude Code session " + short(callerSession),
		"codex-session:" + callerSession: "Codex session " + short(callerSession),
	} {
		needsExec(t, d, `UPDATE hosts SET bot_turns_allowed = false`)
		if rec := call(t, anon(h), http.MethodPost, path, `{"allowed":true}`, asCaller(token, name, "")); rec.Code != http.StatusNoContent || !allowed() {
			t.Fatalf("on by %s = %d %s", name, rec.Code, rec.Body)
		}
		uses++
		if got, want := needsValue[string](t, d, last), fmt.Sprintf("%d|bot_host_turns|%s|t|t|f", uses, name); got != want {
			t.Errorf("on by %s is recorded as %s, want %s", name, got, want)
		}
		if got := needsValue[string](t, d, `SELECT concat_ws('|', action, actor_kind, agent_id, data->>'after') FROM audit ORDER BY id DESC LIMIT 1`); got != "host.update|agent_token|"+name+"|true" {
			t.Errorf("on by %s is audited as %s", name, got)
		}
		says := strings.Join(auditSays(t, h, "/audit"), "\n")
		if !strings.Contains(says, "An agent on host-1 ("+words+") changed host host-1") {
			t.Errorf("the audit log does not name %s:\n%s", words, says)
		}
	}
	page := shownText(htmlFind(tokenPage(t, h, "/agent-tokens"), "id", "uses"))
	for _, want := range []string{"Said whether bots may run on one of your computers", "Tried to say whether bots may run on one of your computers",
		"Claude Code session " + short(callerSession), "Codex session " + short(callerSession), "Not recorded"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page does not say %q: %s", want, page)
		}
	}
	if strings.Contains(page, "bot_host_turns") || strings.Contains(page, "no record of which") {
		t.Errorf("the page shows a raw action: %s", page)
	}
}

// `intelligence hosts bot-turns` names its session with a token. The host's key, which only turns bots off, needs no name.
func TestHostsCLINamesItsSession(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	_, token := issueAgentToken(t, h, keyOf(t, h, "host-1"), everyTokenUse)
	var agents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents = append(agents, r.UserAgent())
		anon(h).ServeHTTP(w, r)
	}))
	defer srv.Close()
	home := t.TempDir()
	keyFile := filepath.Join(home, "host.key")
	if err := os.WriteFile(keyFile, []byte(keyOf(t, h, "host-1")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := func(set map[string]string, state string) (int, string) {
		var out bytes.Buffer
		getenv := func(k string) string {
			return map[string]string{"HOME": home, "HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile}[k] + set[k]
		}
		code := cli.HostsCLI(t.Context(), []string{"bot-turns", "host-1", state}, getenv, &out, &out, srv.Client())
		return code, out.String()
	}
	for name, set := range map[string]map[string]string{
		"agent-cli":                       {"PASEO_AGENT_ID": "agent-cli", "CLAUDE_CODE_SESSION_ID": callerSession},
		"claude-session:" + callerSession: {"CLAUDE_CODE_SESSION_ID": callerSession, "CODEX_THREAD_ID": "x"},
		"codex-session:" + callerSession:  {"CODEX_THREAD_ID": callerSession},
	} {
		if code, out := cli(nil, "off"); code != 0 || needsValue[bool](t, d, `SELECT bot_turns_allowed FROM hosts WHERE name = 'host-1'`) {
			t.Fatalf("off with the host's key and no name = %d %s", code, out)
		}
		set["INTELLIGENCE_AGENT_TOKEN"] = token
		if code, out := cli(set, "on"); code != 0 {
			t.Fatalf("on as %s = %d %s", name, code, out)
		}
		if got := needsValue[string](t, d, `SELECT concat_ws('|', permission, agent_id, (result = 'done')) FROM audit WHERE action = 'grant.use' ORDER BY id DESC LIMIT 1`); got != "bot_host_turns|"+name+"|t" {
			t.Errorf("on as %s is recorded as %s", name, got)
		}
	}
	if code, out := cli(map[string]string{"INTELLIGENCE_AGENT_TOKEN": token}, "on"); code == 0 || !strings.Contains(out, "CLAUDE_CODE_SESSION_ID") {
		t.Errorf("on with a token and no name = %d %s", code, out)
	}
	if n := needsValue[int](t, d, `SELECT count(*) FROM audit WHERE action = 'grant.use' AND result = 'done'`); n != 3 {
		t.Errorf("%d uses, want the 3 with the token: the host's key uses none", n)
	}
	for _, a := range agents {
		if a != "intelligence-cli" {
			t.Errorf("the CLI calls itself %q", a)
		}
	}
}

func settingsFile(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "plan.json")
	if err := os.WriteFile(path, []byte(`{"operation":"plan_update","summary":"On","plan":{"provider":"gemini","enabled":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
