package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func proposalPageBody(t *testing.T, h http.Handler, id string) string {
	t.Helper()
	rec := call(t, h, http.MethodGet, "/workflow-proposals/"+id, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("proposal page = %d %s", rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func embedProposalBody(t *testing.T, h http.Handler, id string) string {
	t.Helper()
	ts, ok := h.(*testServer)
	if !ok {
		t.Fatal("not a test server")
	}
	tok := ts.srv.signEmbedToken(embedScopeProposal, ts.acct.ID, id)
	return get(t, anon(h), "/embed/workflow-proposals/"+id+"?token="+tok, nil).Body.String()
}

// partOf is the part of body from start up to the next end, so a check reads one part of a page.
func partOf(t *testing.T, body, start, end string) string {
	t.Helper()
	_, rest, ok := strings.Cut(body, start)
	if !ok {
		t.Fatalf("page has no %q", start)
	}
	part, _, _ := strings.Cut(rest, end)
	return part
}

// A run id is only what the filer writes: the run is proof only when one of its own agents files.
// Anyone else who names it, on its host or another, is shown as claiming it, and never shares a
// card with the run itself.
func TestBotUpdateRunNamedByAStrangerIsOnlyClaimed(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	runID := askedRun(t, h, host, key, fixedWorkflow(t, h), "Upgrade garden bots", "agent-run-1")
	rep := wfReport()
	rep.Paseo.Agents = append([]hostclient.Agent(nil), rep.Paseo.Agents...)
	rep.Paseo.Agents[0].ID, rep.Paseo.Agents[0].Title = "titled-stranger", "Compost chat"
	sendReport(t, h, rep)
	other := keyOf(t, h, "host-2")

	file := func(key, slug, agent string) string {
		t.Helper()
		createLegacyBotForTest(t, h, slug, strings.ToUpper(slug[:1])+slug[1:], "", true)
		var headers map[string]string
		if agent != "" {
			headers = map[string]string{workflow.AgentHeader: agent}
		}
		return proposeBotUpdateForTest(t, h, key, slug, "Change "+slug, map[string]any{"legacyPrompt": false}, map[string]any{"runId": runID}, headers)
	}
	own := file(key, "maple", "agent-run-1")
	stranger := file(key, "clover", "stranger-agent")
	stranger2 := file(key, "birch", "stranger-agent")
	nameless := file(key, "cedar", "")
	titled := file(key, "sage", "titled-stranger")
	elsewhere := file(other, "willow", "agent-run-1") // the run's agent id, from a host the run is not on

	rows := needsRows(t, h)
	rowOf := func(id string) needsYouRow {
		t.Helper()
		for _, r := range rows {
			if r.BotUpdate != nil && slices.ContainsFunc(r.BotUpdate.Members, func(m needsYouBotMember) bool { return m.ProposalID == id }) {
				return r
			}
		}
		t.Fatalf("no row for %s in %+v", id, rows)
		return needsYouRow{}
	}
	if r := rowOf(own); r.AskerKind != "run" || !r.AskerVerified || r.AskerRunID != runID || r.GroupCount != 1 {
		t.Errorf("the run's own filing = %+v, want the verified run, alone on its card", r)
	}
	if r := rowOf(titled); r.AskerKind != "agent" || r.Asker != "Compost chat" || r.GroupCount != 1 {
		t.Errorf("a session with a title that names the run = %+v, want its title", r)
	}
	for _, id := range []string{stranger, nameless, elsewhere} {
		r := rowOf(id)
		if r.AskerKind != "claimed" || r.AskerVerified || r.AskerClaimed != "Run: Upgrade garden bots" || r.AskerRunID != runID {
			t.Errorf("a stranger naming the run = %+v, want it claimed", r)
		}
		if banner := partOf(t, proposalPageBody(t, h, id), `class="asker-banner"`, "</div>"); !strings.Contains(banner, "claimed — not verified") || !strings.Contains(banner, "/workflow-runs/"+runID) {
			t.Errorf("proposal page's asker = %s, want the run linked and marked claimed", banner)
		}
		if body := embedProposalBody(t, h, id); !strings.Contains(body, "Claimed asker (not verified): Run: Upgrade garden bots") {
			t.Errorf("embedded panel does not mark the claimed run: %s", body)
		}
	}
	if a, b := rowOf(stranger), rowOf(stranger2); a.GroupKey != b.GroupKey || a.GroupCount != 2 {
		t.Errorf("one stranger's two equal filings = %+v and %+v, want one card", a, b)
	}
	if a, b := rowOf(nameless), rowOf(elsewhere); a.GroupCount != 1 || b.GroupCount != 1 {
		t.Errorf("claims from other sessions and hosts share a card: %+v and %+v", a, b)
	}
	if banner := partOf(t, proposalPageBody(t, h, own), `class="asker-banner"`, "</div>"); strings.Contains(banner, "claimed") {
		t.Errorf("the run's own filing is marked claimed: %s", banner)
	}
	if n := needsValue[int](t, d, `SELECT count(*) FROM bot_update_proposal_groups WHERE asker_verified <> (asker_kind IN ('bot', 'run', 'agent'))`); n != 0 {
		t.Errorf("%d proposals have an asker that is verified but not of a verified kind, or the reverse", n)
	}
}

// Every agent that works for a run is the run asking: its orchestrator, its project finder, a step's
// agent, the orchestrator's own sub-agents and whoever else is in its workspace; only on its host.
func TestProposalAskerIsTheRunOfAnyOfItsAgents(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	runID := askedRun(t, h, host, keyOf(t, h, "host-1"), fixedWorkflow(t, h), "Upgrade garden bots", "orch")
	needsExec(t, d, `UPDATE workflow_runs SET orchestrator_id = 'orch', project_agent_id = 'finder', workspace_id = 'ws-run' WHERE id = $1`, runID)
	needsExec(t, d, `INSERT INTO workflow_run_step_agents (run_id, account_id, step, agent_id) SELECT id, account_id, 0, 'stepper' FROM workflow_runs WHERE id = $1`, runID)
	needsExec(t, d, `INSERT INTO workspaces (host, id) VALUES ('host-1', 'ws-run'), ('host-1', 'ws-else')`)
	needsExec(t, d, `INSERT INTO agents (host, id, workspace_id, parent_id) VALUES ('host-1', 'child', 'ws-else', 'orch'), ('host-1', 'neighbour', 'ws-run', ''), ('host-1', 'other', 'ws-else', '')`)
	asker := func(host, agent string) string {
		t.Helper()
		return needsValue[string](t, d, `SELECT asker_key FROM proposal_asker((SELECT account_id FROM workflow_runs WHERE id = $1), 'host:' || $2::text, $3, '', '', now(), NULL)`, runID, host, agent)
	}
	for _, agent := range []string{"orch", "finder", "stepper", "child", "neighbour"} {
		if got := asker("host-1", agent); got != "run:"+runID {
			t.Errorf("%s asks as %q, want the run", agent, got)
		}
		if got := asker("host-2", agent); strings.HasPrefix(got, "run:") {
			t.Errorf("%s on another host asks as %q", agent, got)
		}
	}
	for _, agent := range []string{"other", ""} {
		if got := asker("host-1", agent); strings.HasPrefix(got, "run:") {
			t.Errorf("agent %q asks as %q, want no run", agent, got)
		}
	}
}

// One bot's reason is never shown as the reason for all: what the group shares is said once, and
// reasons that differ or are missing are said bot by bot.
func TestBotUpdateGroupReasonsThatDifferAreSaidPerBot(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	propose := func(slug, reason string, patch map[string]any) string {
		t.Helper()
		return proposeBotUpdateForTest(t, h, key, slug, "Change "+slug, patch, map[string]any{"reason": reason}, nil)
	}
	for _, slug := range []string{"maple", "clover", "sage", "fern"} {
		createLegacyBotForTest(t, h, slug, strings.ToUpper(slug[:1])+slug[1:], "", true)
	}
	legacy, turns := map[string]any{"legacyPrompt": false}, map[string]any{"maxTurns": 3}
	maple := propose("maple", "Request A", legacy)
	propose("clover", "Request B", legacy)
	propose("fern", "Request B", legacy)
	propose("sage", "", legacy)
	same := propose("maple", "Request C", turns)
	propose("clover", "Request C", turns)

	for _, r := range needsRows(t, h) {
		switch r.GroupCount {
		case 4:
			if r.Reason != "" {
				t.Errorf("reason of a group whose reasons differ = %q, want none", r.Reason)
			}
		case 2:
			if r.Reason != "Request C" {
				t.Errorf("reason the group shares = %q", r.Reason)
			}
		default:
			t.Errorf("unexpected row %+v", r)
		}
	}
	banner := partOf(t, proposalPageBody(t, h, maple), `class="asker-banner"`, "<ul class=\"effect-list\"")
	for _, want := range []string{"<strong>Clover, Fern:</strong> Request B", "<strong>Maple:</strong> Request A", "<strong>Sage:</strong> no reason given"} {
		if !strings.Contains(banner, want) {
			t.Errorf("proposal page's reasons lack %q: %s", want, banner)
		}
	}
	if banner := partOf(t, proposalPageBody(t, h, same), `class="asker-banner"`, "<ul class=\"effect-list\""); strings.Count(banner, "Request C") != 1 {
		t.Errorf("a shared reason is not said once: %s", banner)
	}
	list := call(t, h, http.MethodGet, "/workflow-proposals", "", nil).Body.String()
	if !strings.Contains(list, "Why (Maple): Request A") || !strings.Contains(list, "Why (Clover, Fern): Request B") {
		t.Error("the proposals list gives one bot's reason for the whole group")
	}
}

// A file or long text is shown as the lines that change, on the proposal's page and in the embedded
// panel, not as two whole copies.
func TestBotUpdateLongChangeIsALineDiff(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	createLegacyBotForTest(t, h, "maple", "Maple", "", true)
	id := proposeBotUpdateForTest(t, h, keyOf(t, h, "host-1"), "maple", "Water at night", map[string]any{"maxTurns": 3}, nil, nil)
	var before, after []string
	for i := range 60 {
		line := fmt.Sprintf("Line %d: water the beds in the morning.", i+1)
		before, after = append(before, line), append(after, line)
	}
	after[40] = "Line 41: water the beds <b>at night</b>."
	needsExec(t, d, `UPDATE workflow_proposals SET before_state = before_state || jsonb_build_object('files', jsonb_build_object('SKILL.md', $2::text)),
		proposed_state = proposed_state || jsonb_build_object('files', jsonb_build_object('SKILL.md', $3::text, 'NEW.md', $4::text)) WHERE id = $1`,
		id, strings.Join(before, "\n"), strings.Join(after, "\n"), "First line\nSecond line")

	for name, part := range map[string]string{
		"proposal page":  partOf(t, proposalPageBody(t, h, id), "data-bot-effects", "</ul>"),
		"embedded panel": partOf(t, embedProposalBody(t, h, id), `class="changes"`, "</ul>"),
	} {
		for _, want := range []string{"− Line 41: water the beds in the morning.", "+ Line 41: water the beds &lt;b&gt;at night&lt;/b&gt;.", "Line 40:", "Line 42:", "+ First line", "+ Second line", "<code>3</code>"} {
			if !strings.Contains(part, want) {
				t.Errorf("%s lacks %q", name, want)
			}
		}
		if strings.Contains(part, "Line 5:") || strings.Contains(part, "(not present)") {
			t.Errorf("%s shows lines that do not change: %s", name, part)
		}
	}
}

// Only changes to bots may be decided more than ten at once: a card for one change lists every bot.
func TestProposalBatchOverTenIsOnlyForBotChanges(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key, wf := keyOf(t, h, "host-1"), fixedWorkflow(t, h)
	var bots, runs []string
	for i := range 11 {
		slug := fmt.Sprintf("bot-%d", i)
		createLegacyBotForTest(t, h, slug, "Bot", "", true)
		bots = append(bots, proposeBotUpdateForTest(t, h, key, slug, "Same change", map[string]any{"legacyPrompt": false}, nil, nil))
		rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals",
			jsonBody(t, map[string]string{"operation": "run", "workflowId": wf, "input": "Water bed", "summary": "Water bed"}), map[string]string{"Authorization": "Bearer " + key})
		var p struct{ ID string }
		if err := json.Unmarshal(rec.Body.Bytes(), &p); rec.Code != http.StatusCreated || err != nil {
			t.Fatalf("propose run = %d %s", rec.Code, rec.Body)
		}
		runs = append(runs, p.ID)
	}
	for _, route := range []string{"approve-batch", "reject-batch"} {
		rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+route, jsonBody(t, map[string][]string{"ids": runs}), sameOriginFetch)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at most 10") {
			t.Errorf("%s of 11 runs = %d %s, want 400", route, rec.Code, rec.Body)
		}
	}
	if n := needsValue[int](t, d, `SELECT count(*) FROM workflow_proposals WHERE status <> 'pending'`); n != 0 {
		t.Fatalf("%d proposals were decided by a refused batch", n)
	}
	rec := call(t, h, http.MethodPost, "/api/workflow-proposals/approve-batch", jsonBody(t, map[string][]string{"ids": bots}), sameOriginFetch)
	if rec.Code != http.StatusOK || strings.Count(rec.Body.String(), `"approved"`) != 11 {
		t.Errorf("approve-batch of 11 bots = %d %s", rec.Code, rec.Body)
	}
}
