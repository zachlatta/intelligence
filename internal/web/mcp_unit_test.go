package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

func TestEmbedTruncationKeepsUTF8Whole(t *testing.T) {
	t.Parallel()
	got, truncated := truncateLines(strings.Repeat("ü", 900), 10, 800)
	if !truncated || !utf8.ValidString(got) || got != strings.Repeat("ü", 800) {
		t.Errorf("truncateLines cut a rune: %d runes, valid %v, truncated %v", utf8.RuneCountInString(got), utf8.ValidString(got), truncated)
	}
	if got, truncated := truncateLines("short", 10, 800); got != "short" || truncated {
		t.Errorf("truncateLines(short) = %q %v", got, truncated)
	}
}

func TestMCPDocsStatePresignedEmbedCapabilityPlainly(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"mcpInstructions": mcpInstructions,
		"proposalHelp":    proposalHelp,
		"mcpReadme":       mcpReadme,
	} {
		for _, want := range []string{"PUBLIC_URL", "embedURL", "24 hours", "whoever holds the MCP token"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s missing %q", name, want)
			}
		}
		for _, stale := range []string{
			"No change runs until the account owner opens approvalURL and approves.",
			"There is no agent approval or undo tool.",
			"The card cannot approve, reject, undo, sign off or answer",
		} {
			if strings.Contains(text, stale) {
				t.Errorf("%s still contains stale claim %q", name, stale)
			}
		}
	}
	var proposeDesc string
	for _, tool := range proposalMCPTools() {
		if tool.Name == "propose_mutation" {
			proposeDesc = tool.Description
		}
	}
	if !strings.Contains(proposeDesc, "embedURL") || !strings.Contains(proposeDesc, "PUBLIC_URL") {
		t.Errorf("propose_mutation description does not document presigned embedURL: %q", proposeDesc)
	}
	if strings.Contains(proposeDesc, "No workflow edits or runs until a browser-session review approves it") {
		t.Errorf("propose_mutation description still contains stale claim: %q", proposeDesc)
	}
}

func TestMCPGuidesReopeningProposalsThroughShowProposal(t *testing.T) {
	t.Parallel()
	guide := ownerInputGuide("https://intel.example.test")
	for _, want := range []string{"show_proposal", "Approve and Reject", "/embed/workflow-proposals/"} {
		if !strings.Contains(guide, want) {
			t.Errorf("owner-input guide missing %q", want)
		}
	}
	if !strings.Contains(mcpInstructions, "show_proposal") {
		t.Errorf("MCP instructions do not mention show_proposal")
	}
	if !strings.Contains(mcpReadme, "`show_proposal`") {
		t.Errorf("MCP readme's inline review cards section does not name show_proposal")
	}
}

func TestMCPGuidesShowingSchedulesThroughShowSchedule(t *testing.T) {
	t.Parallel()
	guide := ownerInputGuide("https://intel.example.test")
	for _, want := range []string{"show_schedule", "pending_approval", "approved_at IS NULL", "/schedules/<id>", "/embed/workflow-schedules/"} {
		if !strings.Contains(guide, want) {
			t.Errorf("owner-input guide missing %q", want)
		}
	}
	if !strings.Contains(mcpInstructions, "show_schedule") {
		t.Errorf("MCP instructions do not mention show_schedule")
	}
	if !strings.Contains(mcpReadme, "`show_schedule`") {
		t.Errorf("MCP readme does not name show_schedule")
	}
}

func TestMCPOwnerInputSchedulesQueryRuns(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := scheduleWorkflow(t, h)
	asHost := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	_, _, pending := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Pending","input":"x","every":"1h"}`)
	_, _, staged := createSchedule(t, anon(h), asHost, `{"workflowId":"`+wf+`","name":"Staged","input":"x","every":"1h","paused":true}`)
	_, _, mine := createSchedule(t, h, sameOriginFetch, `{"workflowId":"`+wf+`","name":"Mine","input":"x","every":"1h"}`)
	_, token := mintMCP(t, h)
	got := mcpOK(t, h, token, "query", map[string]any{"query": ownerInputSchedulesSQL})
	if !strings.Contains(got, pending) || !strings.Contains(got, staged) || strings.Contains(got, mine) || !strings.Contains(got, `"rowCount":2`) {
		t.Errorf("owner-input schedules = %s", got)
	}
}

func TestEmbedSigningKeySetting(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	base := Config{DB: d.Owner, Readonly: d.Readonly}
	a, b := base, base
	a.EmbedSigningKey, b.EmbedSigningKey = []byte(strings.Repeat("a", 32)), []byte(strings.Repeat("b", 32))
	keys := map[string]bool{}
	for _, cfg := range []Config{base, a, b} {
		key := string(deriveEmbedSignKey(cfg))
		if key != string(deriveEmbedSignKey(cfg)) {
			t.Error("the same settings gave two keys: links would end at each restart")
		}
		keys[key] = true
	}
	if len(keys) != 3 {
		t.Errorf("%d different keys, want 3: unset, and one for each setting", len(keys))
	}
}

func TestMCPConfiguredOrigin(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequest("POST", "http://backend.example/mcp", nil)
	r.Header.Set("Origin", "https://public.example")
	if !mcpOrigin(Config{PublicURL: "https://public.example"}, r) {
		t.Fatal("configured public origin refused")
	}
	r.Header.Set("Origin", "http://public.example")
	if mcpOrigin(Config{PublicURL: "https://public.example"}, r) {
		t.Fatal("wrong scheme allowed")
	}
}

// TestMCPReviewAppBehaviour runs ts/mcp_app.test.ts: the review app against a fake MCP Apps host.
func TestMCPReviewAppBehaviour(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/mcp_app.test.ts", "")
}

var mcpAppSQLRe = regexp.MustCompile("`(SELECT /\\* mcp-app:([a-z_-]+) \\*/[^`]*)`")

// TestMCPReviewAppQueriesMatchTheSchema runs every read the served review app makes, through the
// MCP query tool as the app does, against real proposals, a waiting ask and their prefills, so a
// renamed column fails here rather than in a host's chat.
func TestMCPReviewAppQueriesMatchTheSchema(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	_, token := mintMCP(t, h)

	var proposal struct{ ID string }
	_ = json.Unmarshal([]byte(mcpOK(t, h, token, "propose_mutation", map[string]any{"operation": "run", "workflowId": wf, "input": "Ship it", "summary": "Ship"})), &proposal)
	var proposalPrefill, askPrefill struct{ ID string }
	_ = json.Unmarshal([]byte(mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": proposal.ID, "recommend": "approve"})), &proposalPrefill)
	run := startRun(t, h, wf, "Deploy the app")
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Which region?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	_ = json.Unmarshal([]byte(mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": run, "input": "us-east-1"})), &askPrefill)
	_, _, schedule := createSchedule(t, anon(h), map[string]string{"Authorization": "Bearer " + key},
		`{"workflowId":"`+wf+`","name":"Watch","input":"Watch it.","cron":"0 2 * * *","timezone":"America/New_York"}`)

	asked := requestAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve"],"ttl":"1h","reason":"Docs"}`)
	granted := requestAgentToken(t, h, key, `{"scope":"all","actions":["input"],"ttl":"1h"}`)
	if r := call(t, h, http.MethodPost, "/api/agent-tokens/"+granted.ID+"/approve", `{"scope":"run","scopeValue":"`+run+`"}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("approve agent token = %d %s", r.Code, r.Body)
	}

	ts := h.(*testServer)
	access := webtest.SeedRunAccess(t, h, ts.d)
	ids := map[string][]string{
		"devbox":           {rental(t, ts)},
		"standing_input":   {pendingInput(t, ts)},
		"run_access":       {access.ProxyApproval, access.PDWApproval},
		"proposal-details": {proposal.ID}, "proposal-status": {proposal.ID}, "proposal-prefill": {proposal.ID},
		"run": {run}, "prefill": {proposalPrefill.ID, askPrefill.ID}, "schedule": {schedule},
		"agent-token": {asked.ID, granted.ID}, "signoff": {run},
	}
	var askID string
	if err := ts.d.Owner.QueryRow(t.Context(), `SELECT max(id)::text FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, run).Scan(&askID); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, m := range mcpAppSQLRe.FindAllStringSubmatch(mcpReviewAppHTML, -1) {
		name := m[2]
		found[name] = true
		if id := "11111111-2222-4333-8444-555555555555"; !isReviewRead(strings.NewReplacer(`\\`, `\`, "$ID", id, "$ASK", "7").Replace(strings.TrimSpace(m[1]))) {
			t.Errorf("the server refuses the app's own %s query", name)
		}
		if len(ids[name]) == 0 {
			t.Errorf("no fixture for the app's %s query", name)
		}
		for _, id := range ids[name] {
			got := mcpOK(t, h, token, "query", map[string]any{"query": strings.Replace(strings.Replace(m[1], "$ID", id, 1), "$ASK", askID, 1), "limit": 5})
			if !strings.Contains(got, `"rowCount":1`) {
				t.Errorf("%s for %s: %s", name, id, got)
			}
		}
	}
	for name := range ids {
		if !found[name] {
			t.Errorf("the served app has no %s query", name)
		}
	}
}

func TestRunAndProposalPrefillScripts(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/workflows_run.test.ts", "prefill")
	runBunTest(t, "ts/proposals.test.ts", "prefill")
}
