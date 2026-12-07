package web

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// The hero badge tells a run from a workflow edit at a glance.
func TestProposalOperationIcon(t *testing.T) {
	t.Parallel()
	for op, want := range map[string]string{"run": "▶", "create": "+", "update": "✎", "delete": "−", "other": "•"} {
		if got := (proposalView{Operation: op}).OperationIcon(); got != want {
			t.Errorf("%s: %q, want %q", op, got, want)
		}
	}
}

// The decision dock says in a few words what the proposal is waiting for and what approving does.
func TestProposalDecisionCue(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		p            proposalView
		title, after string
	}{
		{proposalView{Status: "pending", Operation: "run", Pending: true}, "Ready to approve", "Starts one run on approval"},
		{proposalView{Status: "pending", Operation: "update", Pending: true}, "Ready to approve", "Later workflow edits block it"},
		{proposalView{Status: "stale", Operation: "update"}, "Out of date", "The workflow changed"},
		{proposalView{Status: "rejected", Operation: "run", Reopenable: true}, "Rejected", "Reopen"},
		{proposalView{Status: "applied", Operation: "run"}, "Approved", "run started"},
		{proposalView{Status: "applied", Operation: "update", Applied: true}, "Applied", "unless the workflow changed since"},
		{proposalView{Status: "withdrawn", Operation: "run"}, "Withdrawn", "withdrew"},
		{proposalView{Status: "expired", Operation: "run"}, "Expired", "fresh proposal"},
		{proposalView{Status: "undone", Operation: "update"}, "Undone", "prior workflow"},
	} {
		got := c.p.Decision()
		if got.Title != c.title || !strings.Contains(got.Detail, c.after) {
			t.Errorf("%s %s: %+v, want %q / …%q…", c.p.Status, c.p.Operation, got, c.title, c.after)
		}
	}
}

// The review page reads like a review: one hero card with a tinted status pill, a floating
// decision dock, the run's brief as rendered Markdown (its plain text one click away), its
// parameters as chips, each changed field in its own card, and a carded discussion.
func TestProposalReviewLayout(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := createWorkflow(t, h, workflow.Starting)
	hostKey := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	propose := func(body map[string]any) string {
		t.Helper()
		b, _ := json.Marshal(body)
		r := call(t, anon(h), "POST", "/api/workflow-proposals", string(b), hostKey)
		if r.Code != 201 {
			t.Fatalf("propose: %d %s", r.Code, r.Body)
		}
		var p struct{ ID string }
		_ = json.Unmarshal(r.Body.Bytes(), &p)
		return p.ID
	}
	run := propose(map[string]any{"operation": "run", "workflowId": wf, "summary": "Add **export**", "host": "host-1", "repo": "/w/app",
		"input": "## Goal\n\nShip the *export*.\n\n<script>alert(1)</script>"})
	page := get(t, h, "/workflow-proposals/"+run, nil).Body.String()
	for _, want := range []string{
		`<section class="review-hero">`, `<span class="review-hero-icon op-run" aria-hidden="true">▶</span>`,
		`<span class="pill s-pending">pending</span>`, `<h1>Review Task from Intelligence</h1>`,
		`<div class="decision-dock" id="decision">`, `<strong>Ready to approve</strong>`, "Starts one run on approval",
		`<dl class="review-facts">`, `<dt>Host</dt><dd>host-1</dd>`, `<dt>Repository</dt><dd><code>/w/app</code></dd>`,
		`<div class="task-input md">`, `<h2>Goal</h2>`, `<em>export</em>`, `&lt;script&gt;alert(1)&lt;/script&gt;`,
		`<details class="review-raw"><summary>Plain text</summary>`, "## Goal",
		`<section class="review-card review-discussion" id="discussion">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("run review misses %q", want)
		}
	}
	if strings.Contains(page, "<script>alert(1)") {
		t.Fatal("the brief ran as HTML")
	}
	if strings.Contains(page, `class="review-toolbar"`) || strings.Contains(page, "<blockquote><pre") {
		t.Error("the old toolbar or quoted brief is still there")
	}

	var state workflow.WorkflowState
	b, _ := json.Marshal(map[string]any{"name": "Task from Intelligence", "description": "changed", "definition": workflow.Starting})
	_ = json.Unmarshal(b, &state)
	state.Definition.Host = "host-1"
	update := propose(map[string]any{"operation": "update", "workflowId": wf, "baseVersion": 1, "summary": "Describe it", "workflow": state})
	page = get(t, h, "/workflow-proposals/"+update, nil).Body.String()
	for _, want := range []string{
		`<span class="review-hero-icon op-update" aria-hidden="true">✎</span>`, `Approve change`, "Applies this change on approval",
		`<section class="review-card change-card">`, `<h3>Description</h3>`, `class="review-inline"`,
		`<details class="review-raw"><summary>Compare before and after</summary>`, `<details class="review-raw"><summary>Line diff</summary>`,
		`<details class="review-card review-full"><summary>Raw JSON</summary>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("update review misses %q", want)
		}
	}

	list := get(t, h, "/workflow-proposals", nil).Body.String()
	for _, want := range []string{
		`<div class="proposal-list">`, `<article class="proposal-row pending">`, `<span class="review-hero-icon op-run" aria-hidden="true">▶</span>`,
		`<span class="pill s-pending">pending</span>`, `<h2><a href="/workflow-proposals/` + run + `">Add export</a></h2>`,
	} {
		if !strings.Contains(list, want) {
			t.Errorf("list misses %q", want)
		}
	}
}
