package grimm

import (
	"slices"
	"strings"
	"testing"
)

func TestParseCLIWorkflowRequestAfterFlags(t *testing.T) {
	t.Parallel()
	call, err := ParseCLI([]string{
		"ctl", "workflow", "request",
		"--workflow", "Factory Task",
		"--after", "4f26ce01",
		"--after", "932e56a1",
		"--after-condition", "on_any_finish",
		"--host", "host-2",
		"--repo", "/w/app-next",
		"Build the dependent feature",
	}, nil)
	if err != nil {
		t.Fatalf("ParseCLI: %v", err)
	}
	if call.Verb != "workflow" || len(call.Args) != 1 || call.Args[0] != "request" {
		t.Fatalf("unexpected verb/args: %+v", call)
	}
	wantAfter := []string{"4f26ce01", "932e56a1"}
	if !slices.Equal(call.After, wantAfter) {
		t.Fatalf("After = %v, want %v", call.After, wantAfter)
	}
	if call.AfterCondition != "on_any_finish" {
		t.Fatalf("AfterCondition = %q, want on_any_finish", call.AfterCondition)
	}
	if call.Host != "host-2" || call.Repo != "/w/app-next" {
		t.Fatalf("Host=%q Repo=%q", call.Host, call.Repo)
	}
	if call.Text != "Build the dependent feature" {
		t.Fatalf("Text = %q", call.Text)
	}

	// Missing value for --after returns an error.
	if _, err := ParseCLI([]string{"ctl", "workflow", "request", "--workflow", "Factory Task", "--after"}, nil); err == nil || !strings.Contains(err.Error(), "--after") {
		t.Fatalf("expected --after value error, got %v", err)
	}
}

func TestGrimmWorkflowRequestAfterAndDeferRepoCheck(t *testing.T) {
	t.Parallel()
	r, wf, _, sid := hostRig(t)
	ctx := t.Context()

	// Request proposal A first.
	propA, _, _, err := requestCard(t, r, sid, Call{Text: "Set up /w/new-repo on host-2"})
	if err != nil {
		t.Fatalf("request A: %v", err)
	}

	// Request proposal B --after <prefix of A> targeting /w/new-repo on host-2 (not reported yet!).
	propB, _, out, err := requestCard(t, r, sid, Call{
		Text:           "Build feature in /w/new-repo",
		Host:           "host-2",
		Repo:           "/w/new-repo",
		After:          []string{propA[:8]},
		AfterCondition: "on_success",
	})
	if err != nil {
		t.Fatalf("request B with --after: %v", err)
	}
	if !strings.Contains(out, propA[:8]) || !strings.Contains(out, "on_success") {
		t.Fatalf("output missing dependency note: %s", out)
	}

	// Verify grimm_workflow_run_status exposes dependencies on B and dependents on A.
	var depsB, dependentsA string
	if err := r.d.Owner.QueryRow(ctx, `SELECT dependencies::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, propB).Scan(&depsB); err != nil {
		t.Fatalf("query depsB: %v", err)
	}
	if !strings.Contains(depsB, propA) {
		t.Fatalf("depsB = %s, want %s", depsB, propA)
	}
	if err := r.d.Owner.QueryRow(ctx, `SELECT dependents::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, propA).Scan(&dependentsA); err != nil {
		t.Fatalf("query dependentsA: %v", err)
	}
	if !strings.Contains(dependentsA, propB) {
		t.Fatalf("dependentsA = %s, want %s", dependentsA, propB)
	}

	// Approve both A and B; B enters waiting_dependency.
	if err := wf.Decide(ctx, r.acct, propA, "approve"); err != nil {
		t.Fatalf("approve A: %v", err)
	}
	if err := wf.Decide(ctx, r.acct, propB, "approve"); err != nil {
		t.Fatalf("approve B: %v", err)
	}
	var runStatusB string
	if err := r.d.Owner.QueryRow(ctx, `SELECT run_status FROM grimm_workflow_run_status WHERE proposal_id = $1`, propB).Scan(&runStatusB); err != nil {
		t.Fatalf("query runStatusB: %v", err)
	}
	if runStatusB != "waiting_dependency" {
		t.Fatalf("runStatusB = %q, want waiting_dependency", runStatusB)
	}
}
