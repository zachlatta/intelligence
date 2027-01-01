package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// Tests that a pre-approved proposal keeps the rules of the direct use of its grant: who uses a token says so, one
// request starts one run, and a launch goes only where its repositories allow. Every name here is invented.

func TestRepositorySetupProposalSkipsReviewer(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	turn := r.reviewer(r.bot, `"scope":"workflow","scopeValue":"`+r.wf+`"`)
	needsExec(t, r.d, `UPDATE workflows SET builtin = 'repository_setup' WHERE id = $1`, r.wf)
	id := r.fileRun(nil)
	r.routed(id, "")
	r.proposalAction(turn, id, "approve", `{"revision":1}`, http.StatusForbidden)
}

func TestPreapprovalLeavesRepositorySetupToOwner(t *testing.T) {
	t.Parallel()
	access := &fakeGitHubAccess{}
	g := newV2RigWith(t, nil, func(c *Config) { c.SeedWorkflows, c.GitHubAccess = true, access })
	g.workflow("Other", v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick."}))
	setup := setupWorkflow(t, g)
	needsExec(t, g.d, `UPDATE workflows SET name = 'Prepare a repo' WHERE id = $1`, setup)
	body := proposalJSON(t, map[string]any{"name": "Setup variant", "definition": workflow.RepositorySetup, "variantOf": setup})
	rec := call(t, g.h, http.MethodPost, "/api/workflows", body, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("variant: %d %s", rec.Code, rec.Body)
	}
	var variant struct{ ID string }
	decodeBotBody(t, rec.Body.Bytes(), &variant)
	_, token := issueAgentToken(t, g.h, g.key, proposalJSON(t, map[string]any{
		"scope": "workflows", "workflows": []string{setup, variant.ID},
		"actions": []string{"proposal-auto-approve", "proposal-auto-approve-privileged"}, "ttl": "1h",
	}))
	hdr := withPreapproval(g.key, token, "")
	for _, id := range []string{setup, variant.ID} {
		run := map[string]any{"operation": "run", "workflowId": id, "summary": "Prepare", "input": "Prepare", "repo": demoRepo}
		out, raw := proposeWith(t, g.h, proposalJSON(t, run), hdr, http.StatusCreated)
		if out.Status != "pending" || !strings.Contains(out.AutoApprovalNote, "owner") {
			t.Fatalf("setup proposal = %s", raw)
		}
		run["autoApprove"] = true
		proposeWith(t, g.h, proposalJSON(t, run), hdr, http.StatusForbidden)
	}
	change := map[string]any{"operation": "update", "workflowId": setup, "baseVersion": 1, "summary": "Rename", "autoApprove": true,
		"workflow": map[string]any{"name": "New name", "definition": workflow.RepositorySetup}}
	proposeWith(t, g.h, proposalJSON(t, change), hdr, http.StatusForbidden)
	if access.calls() != 0 || countRows(t, g.d, `SELECT count(*) FROM workflow_runs`) != 0 ||
		countRows(t, g.d, `SELECT count(*) FROM workflow_proposals`) != 2 {
		t.Fatal("only the two pending proposals should remain, without a GitHub check or a run")
	}
}

// A token shown by nobody, or by a name Intelligence does not take, files nothing and starts nothing, claimed or not,
// and the refusal is in the token's log.
func TestPreapprovalSaysWhoUsesTheToken(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	id, token := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch"],"ttl":"1h"}`)
	body := map[string]any{"operation": "run", "workflowId": wf, "summary": "Check the docs", "input": "Check the docs"}
	refused := 0
	for what, name := range map[string]string{"no name": "", "a malformed name": "an agent", "a bot's name": "bot:docs-bot", "a session with no id": "claude-session:"} {
		for _, claimed := range []bool{true, false} {
			delete(body, "autoApprove")
			if claimed {
				body["autoApprove"] = true
			}
			hdr := with(withPreapproval(key, token, ""), workflow.AgentHeader, name)
			if _, said := proposeWith(t, h, proposalJSON(t, body), hdr, http.StatusBadRequest); !strings.Contains(said, workflow.AgentHeader) {
				t.Errorf("%s: the refusal does not say how to name oneself: %s", what, said)
			}
			refused++
			if n := refusedUses(t, d, id, "nothing was done"); n != refused {
				t.Errorf("%s, claimed %v: %d refusals logged, want %d", what, claimed, n, refused)
			}
		}
	}
	if n := scalar[int](t, d, `SELECT (SELECT count(*) FROM workflow_proposals)::int + (SELECT count(*) FROM workflow_runs)::int`); n != 0 {
		t.Fatalf("%d proposals and runs, want none", n)
	}
	const session = "claude-session:0123abcd"
	out, raw := proposeWith(t, h, proposalJSON(t, body), with(withPreapproval(key, token, ""), workflow.AgentHeader, session), http.StatusCreated)
	if out.Status != "applied" {
		t.Fatalf("a named session's = %s", raw)
	}
	if ok := scalar[bool](t, d, `SELECT count(*) = 1 AND bool_and(agent_id = $2) FROM audit WHERE action = 'grant.use' AND grant_id = $1 AND result = 'done'`, id, session); !ok {
		t.Error("the use is not recorded by the session's name")
	}
	if n := scalar[int](t, d, `SELECT count(*)::int FROM audit WHERE action = 'grant.use' AND result = 'done' AND agent_id = ''`); n != 0 {
		t.Errorf("%d allowed uses name nobody", n)
	}
}

// A bot's session pre-approves no second run for a request that another turn of the bot has, as a launch starts none:
// a claim is refused, and a plain proposal waits with why. Runs started by either grant count.
func TestPreapprovalStartsOneRunForOneRequest(t *testing.T) {
	t.Parallel()
	for _, grant := range []string{"launch", "proposal-auto-approve"} {
		t.Run(grant, func(t *testing.T) {
			t.Parallel()
			f := newJobFixture(t)
			needsExec(t, f.d, `UPDATE agent_approval_tokens SET actions = ARRAY[$1], requested_actions = ARRAY[$1] WHERE bot_id IS NOT NULL`, grant)
			sender := f.sender("alpha-bot")
			first, second := f.asked(sender, "running"), f.asked(sender, "succeeded")
			propose := func(turn string, claim bool, want int) (preapproved, string) {
				body := map[string]any{"operation": "run", "workflowId": f.wf, "summary": "Fix the docs", "input": "Fix the docs"}
				if claim {
					body["autoApprove"] = true
				}
				return proposeAt(t, f.h, "/api/bot-turns/"+turn+"/proposals", proposalJSON(t, body), hostJSON(f.key), want)
			}
			out, raw := propose(first, true, http.StatusCreated)
			if out.Status != "applied" || out.Grant != grant {
				t.Fatalf("the first = %s", raw)
			}
			needsExec(t, f.d, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, first)
			needsExec(t, f.d, `UPDATE bot_turns SET status = 'running', finished_at = NULL WHERE id = $1`, second)
			if _, said := propose(second, true, http.StatusConflict); !strings.Contains(said, out.StartedRunID) || !strings.Contains(said, "same request") {
				t.Errorf("the refusal does not name run %s: %s", out.StartedRunID, said)
			}
			if again, raw := propose(second, false, http.StatusCreated); again.Status != "pending" || !strings.Contains(again.AutoApprovalNote, out.StartedRunID) {
				t.Errorf("unclaimed = %s, want it to wait and say why", raw)
			}
			f.wantRuns("1")
		})
	}
}

// A pre-approved run of a grant that launches only in one folder is placed where that folder is, as a launch is, not
// on the machine with most room, to be refused there.
func TestPreapprovedRunIsPlacedInItsLaunchRepositories(t *testing.T) {
	t.Parallel()
	f := newLaunchFleet(t)
	id, token := f.token(t, "/w/app")
	body := proposalJSON(t, map[string]any{"operation": "run", "workflowId": f.wf, "summary": "Fix it", "input": "Fix it", "autoApprove": true})
	out, raw := proposeWith(t, f.h, body, withPreapproval(keyOf(t, f.h, "host-a"), token, ""), http.StatusCreated)
	if out.Status != "applied" {
		t.Fatalf("pre-approved run = %s", raw)
	}
	f.on(t, out.StartedRunID, "host-a", true)
	f.uses(t, id, 1, 1)
}
