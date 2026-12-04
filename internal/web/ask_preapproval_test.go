package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// preApprovalInput is the shape of the input Grimm relayed to a run on 2026-12-03, after
// which the run still asked Zach three times to confirm its own recommendation.
const preApprovalInput = "Update from Zach. Zach pre-approves landing and deploying this task as briefed. " +
	"Ask Zach only if you're absolutely blocked: something irreversible or destructive beyond the brief, a missing credential or secret, " +
	"a real security risk, spending money, a material change from the brief."

// A run whose input carries Zach's pre-approval refuses an ask without a blocking reason, and
// puts the reason it is given at the top of the question Zach sees.
func TestAskUnderPreApprovalNeedsABlockingReason(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, fixedWorkflow(t, h), "Add a weekly restore drill")
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)

	// Without a pre-approval an ask needs no reason, as before.
	other := startRun(t, h, fixedWorkflow(t, h), "Fix the help page")
	succeed(t, host, host.command(), `{"workspaceId":"w-other","agentId":"orch-2"}`)
	if code, msg := move(t, h, key, other, map[string]string{"move": "ask", "note": "Which page?"}); code != http.StatusOK {
		t.Fatalf("ask without pre-approval = %d %s", code, msg)
	}

	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"`+preApprovalInput+`"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("input = %d %s", rec.Code, rec.Body)
	}
	succeed(t, host, host.command(), `{}`)

	const recommend = "Recommend continuing and fixing this before landing.\n\nContinue and fix now, or land with a follow-up?"
	code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": recommend})
	if code != http.StatusBadRequest {
		t.Fatalf("ask without --blocked-by = %d %s, want 400", code, msg)
	}
	for _, want := range []string{"pre-approv", "--blocked-by", "take your recommendation", "decided under Zach's pre-approval", "continue"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q lacks %q", msg, want)
		}
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": recommend, "blockedBy": "other"}); code != http.StatusBadRequest || !strings.Contains(msg, "--why") {
		t.Fatalf("ask --blocked-by other without --why = %d %s", code, msg)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": recommend, "blockedBy": "convenience"}); code != http.StatusBadRequest {
		t.Fatalf("ask --blocked-by convenience = %d %s", code, msg)
	}
	if r := readRun(t, h, run); r["status"] != workflow.Running || r["note"] != "" {
		t.Fatalf("a refused ask paused the run: %v", r)
	}
	if code, res := sqlPost(t, h, q(`SELECT id FROM workflow_run_events WHERE kind='ask' AND run_id=`+sqlString(run))); code != http.StatusOK || len(res.Rows) != 0 {
		t.Fatalf("refused asks recorded ask events: %d %+v", code, res)
	}

	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Spend $40 on a larger restore volume?", "blockedBy": "money"}); code != http.StatusOK {
		t.Fatalf("ask --blocked-by money = %d %s", code, msg)
	}
	r := readRun(t, h, run)
	if r["status"] != workflow.Waiting || r["note"] != "**Blocked by:** money (spending money)\n\nSpend $40 on a larger restore volume?" {
		t.Fatalf("blocked ask = %v", r)
	}
}

// The reason given with other is shown to Zach; a step that requires a human sign-off can always
// ask for it, since only his browser approval moves it on.
func TestAskUnderPreApprovalOtherReasonAndHumanSignoff(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	run := startRun(t, h, fixedWorkflow(t, h), "Add a weekly restore drill")
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"Don't stop to ask unless you truly can't proceed safely."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("input = %d %s", rec.Code, rec.Body)
	}
	succeed(t, host, host.command(), `{}`)
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Which region?", "blockedBy": "other", "why": "Both regions are down; nothing can deploy."}); code != http.StatusOK {
		t.Fatalf("ask --blocked-by other = %d %s", code, msg)
	}
	if r := readRun(t, h, run); r["note"] != "**Blocked by:** other: Both regions are down; nothing can deploy.\n\nWhich region?" {
		t.Fatalf("other's reason not shown: %v", r["note"])
	}

	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	d.Steps = []workflow.Step{
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Human sign-off", Instructions: "Ask for approval.", RequireHumanSignoff: true},
		{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Land it."},
	}
	guarded := startRun(t, h, createWorkflow(t, h, d), "Land the drill")
	succeed(t, host, host.command(), `{"workspaceId":"w-guard","agentId":"orch-3"}`)
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+guarded+"/input", `{"text":"`+preApprovalInput+`"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("input = %d %s", rec.Code, rec.Body)
	}
	succeed(t, host, host.command(), `{}`)
	if code, msg := move(t, h, key, guarded, map[string]string{"move": "ask", "note": "Ready for your sign-off."}); code != http.StatusOK {
		t.Fatalf("required human sign-off ask = %d %s", code, msg)
	}
}
