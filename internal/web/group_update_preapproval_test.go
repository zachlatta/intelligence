package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// Pre-approval of one proposal that updates several workflows or schedules: a grant covers all of it or none, and
// never a schedule. Every name here is invented.

const bothAutoApprove = `"actions":["proposal-auto-approve","proposal-auto-approve-privileged"],"ttl":"1h"`

// withFiler is the headers of f's agent, showing token.
func (f *groupFixture) withFiler(token string) map[string]string {
	hdr := withPreapproval(f.key, token, "")
	hdr[workflow.AgentHeader] = f.filer
	return hdr
}

func (f *groupFixture) claiming(items ...map[string]any) string {
	body := f.request(items...)
	body["autoApprove"] = true
	return proposalJSON(f.t, body)
}

// refusedOrWaits proposes items with token: claimed it is refused, logged with why and not filed, and unclaimed
// it waits for the owner. Neither changes anything. The log has why without the name of a workflow.
func (f *groupFixture) refusedOrWaits(name, tokenID, token, why string, items ...map[string]any) {
	f.t.Helper()
	filed := func() int { return needsValue[int](f.t, f.d, `SELECT count(*)::int FROM workflow_proposals`) }
	log := strings.Replace(why, groupNames[1], "…", 1)
	before, logged := filed(), refusedUses(f.t, f.d, tokenID, log)
	if _, raw := proposeWith(f.t, f.h, f.claiming(items...), f.withFiler(token), http.StatusForbidden); !strings.Contains(raw, why) {
		f.t.Errorf("%s: claimed = %s, want %q", name, raw, why)
	}
	if n := filed(); n != before {
		f.t.Errorf("%s: a refused claim left %d proposals", name, n-before)
	}
	if n := refusedUses(f.t, f.d, tokenID, log); n != logged+1 {
		f.t.Errorf("%s: %d refusals in the token's log, want 1", name, n-logged)
	}
	out, raw := proposeWith(f.t, f.h, proposalJSON(f.t, f.request(items...)), f.withFiler(token), http.StatusCreated)
	if out.Status != "pending" || out.AutoApproved || !strings.Contains(out.AutoApprovalNote, why) {
		f.t.Errorf("%s: unclaimed = %s, want pending and why", name, raw)
	}
	f.wantStatus(out.ID, "pending")
	f.want(name, false)
}

// A grant for every workflow of a group applies all of it as it is filed, once, on record as one use, and the
// owner undoes it as a whole.
func TestGroupUpdatePreapprovedWorkflowsApplyTogether(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "workflow")
	tokenID, token := issueAgentToken(t, f.h, f.key, proposalJSON(t, map[string]any{"scope": "workflows", "workflows": f.ids,
		"actions": []string{"proposal-auto-approve", "proposal-auto-approve-privileged"}, "ttl": "1h"}))
	hdr := f.withFiler(token)
	hdr["Idempotency-Key"] = "both"
	out, raw := proposeWith(t, f.h, f.claiming(f.item(0), f.item(1)), hdr, http.StatusCreated)
	if out.Status != "applied" || !out.AutoApproved || out.Grant != "proposal-auto-approve-privileged" || out.AgentTokenID != tokenID {
		t.Fatalf("a group in scope = %s", raw)
	}
	f.want("pre-approved", true)
	f.wantStatus(out.ID, "applied")
	if ok := scalar[bool](t, f.d, `SELECT auto_approved_action = 'proposal-auto-approve-privileged' AND decided_agent_token_id = $2
			AND decided_agent_id = $3 AND filed_by_agent_id = $3
			AND before_state->'items'->1->'state'->>'version' = '1' AND after_state->'items'->1->'state'->>'version' = '2'
			AND jsonb_array_length(after_state->'items') = 2
		FROM workflow_proposal_status WHERE id = $1`, out.ID, tokenID, f.filer); !ok {
		t.Error("who acted, the grant and the snapshots are not on record")
	}
	uses := func() int {
		return scalar[int](t, f.d, `SELECT count(*)::int FROM audit WHERE action = 'grant.use' AND request_id = $1 AND result = 'done' AND permission = 'proposal-auto-approve-privileged'`, out.ID)
	}
	if n := uses(); n != 1 {
		t.Errorf("%d uses recorded, want 1", n)
	}
	if again, raw := proposeWith(t, f.h, f.claiming(f.item(0), f.item(1)), hdr, http.StatusOK); again.ID != out.ID || !again.Replayed || uses() != 1 {
		t.Errorf("a retry = %s", raw)
	}
	if rec := f.decide(out.ID, "undo"); rec.Code != http.StatusOK {
		t.Fatalf("the owner undoes it = %d %s", rec.Code, rec.Body)
	}
	f.want("undone", false)
}

// One workflow of a group that the grant does not reach, or one change that no grant pre-approves, leaves the
// whole group to the owner.
func TestGroupUpdatePreapprovalNeedsEveryWorkflowInItsGrant(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "workflow")
	issue := func(grant string) (string, string) {
		t.Helper()
		return issueAgentToken(t, f.h, f.key, `{`+grant+`}`)
	}
	oneID, one := issue(`"scope":"workflow","scopeValue":"` + f.ids[0] + `",` + bothAutoApprove)
	repoID, repo := issue(`"scope":"repo","scopeValue":"/w/app",` + bothAutoApprove)
	both := `"scope":"workflows","workflows":["` + f.ids[0] + `","` + f.ids[1] + `"],`
	runsID, runs := issue(both + `"actions":["proposal-auto-approve"],"ttl":"1h"`)
	bothID, token := issue(both + bothAutoApprove)

	const missing = "this change needs proposal-auto-approve-privileged"
	f.refusedOrWaits("one workflow in scope", oneID, one, groupNames[1]+": this agent's grant", f.item(0), f.item(1))
	f.refusedOrWaits("the other named first", oneID, one, groupNames[1]+": this agent's grant", f.item(1), f.item(0))
	f.refusedOrWaits("one repository in scope", repoID, repo, missing, f.item(0), f.item(1))
	f.refusedOrWaits("runs only", runsID, runs, missing, f.item(0), f.item(1))

	changed := func(change func(*workflow.Definition)) map[string]any {
		def := groupWorkflow(f.repos[1], "Do it with care.")
		change(&def)
		return map[string]any{"workflowId": f.ids[1], "baseVersion": 1, "workflow": json.RawMessage(wfBody(t, groupNames[1], def))}
	}
	v2 := func(d *workflow.Definition) {
		d.Runtime, d.Project.Directory = workflow.RuntimeV2, "https://github.com/example/widget"
	}
	for name, c := range map[string]struct {
		why    string
		change func(*workflow.Definition)
	}{
		"api trigger": {"it changes what starts the workflow", func(d *workflow.Definition) { d.APITrigger = true }},
		"project":     {"it changes the workflow's project", func(d *workflow.Definition) { d.Project.Directory = "/w/app" }},
		"secrets":     {"only the owner approves", func(d *workflow.Definition) { v2(d); d.Secrets = []string{"example/key"} }},
		"pdw write":   {"only the owner approves", func(d *workflow.Definition) { v2(d); d.PDW = workflow.PDWWrite }},
	} {
		f.refusedOrWaits(name, bothID, token, c.why, f.item(0), changed(c.change))
	}

	// a sign-off of the second one, taken away
	signed := groupWorkflow(f.repos[1], "Do it.")
	signed.Steps[0].RequireHumanSignoff = true
	b, _ := json.Marshal(signed)
	needsExec(t, f.d, `UPDATE workflow_versions SET definition = $2::jsonb WHERE workflow_id = $1`, f.ids[1], string(b))
	f.refusedOrWaits("sign-off", bothID, token, "it changes a sign-off", f.item(0), f.item(1))
	if n := scalar[int](t, f.d, `SELECT count(*)::int FROM workflow_proposals WHERE auto_approved_action <> ''`); n != 0 {
		t.Errorf("%d proposals were pre-approved", n)
	}

	// what it covers alone it covers as a group of one
	if out, raw := proposeWith(t, f.h, f.claiming(f.item(0)), f.withFiler(one), http.StatusCreated); out.Status != "applied" {
		t.Errorf("a group of one in scope = %s", raw)
	}
}

// The built-in repository setup workflow is the owner's in a group too, whether a grant would pre-approve the
// change or a token approve another agent's.
func TestGroupUpdateLeavesRepositorySetupToOwner(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "workflow")
	needsExec(t, f.d, `UPDATE workflows SET builtin = 'repository_setup' WHERE id = $1`, f.ids[1])
	const why = "only the owner can approve a repository setup proposal"
	id, token := issueAgentToken(t, f.h, f.key, `{"scope":"workflows","workflows":["`+f.ids[0]+`","`+f.ids[1]+`"],`+bothAutoApprove+`}`)
	f.refusedOrWaits("setup", id, token, why, f.item(0), f.item(1))

	pending := f.proposeBoth()
	_, approver := issueAgentToken(t, f.h, f.key, `{"scope":"all","actions":["proposal-approve","proposal-approve-privileged"],"ttl":"1h","reason":"Approve changes"}`)
	knownApprover(t, f.d)
	rec := call(t, anon(f.h), http.MethodPost, "/api/agent-token/proposals/"+pending+"/approve", `{}`, tokenJSON(approver))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), why) {
		t.Errorf("a token approves a group with the setup workflow: %d %s, want 403", rec.Code, rec.Body)
	}
	f.want("refused", false)
	f.wantStatus(pending, "pending")
}

// No grant and no bot's session pre-approves a change to schedules.
func TestGroupUpdateSchedulesAreNeverPreapproved(t *testing.T) {
	t.Parallel()
	f := newGroupFixture(t, "schedule")
	const why = "only the owner approves a change to a schedule"
	repoID, repo := issueAgentToken(t, f.h, f.key, `{"scope":"repo","scopeValue":"/w/app",`+bothAutoApprove+`}`)
	f.refusedOrWaits("repository", repoID, repo, why, f.item(0), f.item(1))
	all := botToken(t, f.h, f.h.acct.ID, "create", "bot_edit", "proposal-approve", "proposal-approve-privileged")
	allID := scalar[string](t, f.d, `SELECT id::text FROM agent_approval_tokens WHERE token_hash = encode(sha256(convert_to($1, 'UTF8')), 'hex')`, all)
	f.refusedOrWaits("scope all", allID, all, why, f.item(0), f.item(1))
	f.refusedOrWaits("a group of one", allID, all, why, f.item(0))

	_, turn := startedBotTurn(t, f.h, "helper")
	grantBotSession(t, f.h, f.key, turn, `{"op":"request","scope":"repo","scopeValue":"/w/app","actions":["proposal-auto-approve","proposal-auto-approve-privileged"],"ttl":"1d"}`)
	if _, raw := proposeAt(t, f.h, "/api/bot-turns/"+turn+"/proposals", f.claiming(f.item(0)), hostJSON(f.key), http.StatusForbidden); !strings.Contains(raw, why) {
		t.Errorf("a bot's session, claimed = %s", raw)
	}
	f.want("refused", false)
}

// A bot whose session does not cover a group is asked to check it first, and then files that same request.
func TestGroupUpdateIsFiledUnchangedAfterABotsCheck(t *testing.T) {
	t.Parallel()
	f := newFilingFixture(t)
	base := "/api/bot-turns/" + f.turn
	checked := func(path, body string) string {
		t.Helper()
		rec := call(t, anon(f.h), http.MethodPost, path, body, hostJSON(f.key))
		m := askCheckIDRe.FindStringSubmatch(rec.Body.String())
		if rec.Code != http.StatusUnprocessableEntity || m == nil {
			t.Fatalf("%s = %d %s, want a check", path, rec.Code, rec.Body)
		}
		return strings.TrimSuffix(body, "}") + `,"check":"` + m[1] + `"}`
	}
	g := &groupFixture{t: t, kind: "workflow", ids: f.group("workflow"), repos: []string{"/w/app", "/w/other"}}
	session := `{"op":"request","scope":"workflow","scopeValue":"` + g.ids[0] + `","actions":["launch"],"ttl":"1d","reason":"Docs"}`
	grantBotSession(t, f.h, f.key, f.turn, checked(base+"/agent-session", session))
	body := checked(base+"/proposals", proposalJSON(t, g.request(g.item(0), g.item(1))))
	if out, raw := proposeAt(t, f.h, base+"/proposals", body, hostJSON(f.key), http.StatusCreated); out.Status != "pending" {
		t.Errorf("filed after the check = %s", raw)
	}
}
