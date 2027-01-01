package secretbroker

import (
	"errors"
	"testing"
	"time"
)

// setRunStatus moves account 1's run to status, as the runner would.
func (f fixture) setRunStatus(t *testing.T, run, status string) {
	t.Helper()
	if _, err := f.d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = $2, updated_at = now() WHERE id = $1`, run, status); err != nil {
		t.Fatal(err)
	}
}

// approvalRow is an approval as stored: status, who decided it and when, unchanged by its run ending.
func (f fixture) approvalRow(t *testing.T, id string) (status, by string, decided bool) {
	t.Helper()
	if err := f.d.Owner.QueryRow(ctx, `SELECT status, decided_by, decided_at IS NOT NULL FROM secret_approvals WHERE id = $1`, id).
		Scan(&status, &by, &decided); err != nil {
		t.Fatal(err)
	}
	return status, by, decided
}

// derived is an approval as secret_approval_status reads it.
func (f fixture) derived(t *testing.T, id string) (effective string, actionable bool) {
	t.Helper()
	if err := f.d.Owner.QueryRow(ctx, `SELECT effective_status, actionable FROM secret_approval_status WHERE id = $1`, id).
		Scan(&effective, &actionable); err != nil {
		t.Fatal(err)
	}
	return effective, actionable
}

// A per_run approval asked for at admission outlives a run that then ends (succeeded, failed or
// canceled): it is no longer a decision anyone can make. The stored row keeps its evidence as
// asked (still pending, decided by no one), secret_approval_status reads it as run_ended, the
// workflow's PDW panel counts only approvals of runs still going, and deciding it is refused
// (ErrRunEnded) without approving, denying or granting anything, however often it is retried.
// Runs that wait (queued, waiting, a parked sign-off) keep theirs.
func TestPendingApprovalOfAnEndedRunIsNoLongerActionable(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.v2(t, 1, f.wf, "read", "")
	until := f.clk.now().Add(48 * time.Hour)
	if _, err := f.admin.GrantWorkflowPDWRead(ctx, 1, "zach", f.wf, WorkflowPDWGrant{ExpiresAt: &until, SetUp: true}); err != nil {
		t.Fatal(err)
	}
	runs := map[string]string{}
	approvals := map[string]string{}
	for _, status := range []string{"succeeded", "failed", "canceled", "queued", "waiting", "parked_signoff", "running"} {
		run := f.otherRunOf(t, f.wf)
		d := f.pdwDecision(t, run)
		if d.Status != "awaiting_approval" || d.ApprovalID == "" {
			t.Fatalf("%s run's decision: %+v", status, d)
		}
		f.setRunStatus(t, run, status)
		runs[status], approvals[status] = run, d.ApprovalID
	}
	var grantsBefore, eventsBefore int
	if err := f.d.Owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM secret_grants), (SELECT count(*) FROM audit WHERE action LIKE 'secret.%')`).Scan(&grantsBefore, &eventsBefore); err != nil {
		t.Fatal(err)
	}

	if a := f.access(t, 1, f.wf); a.PendingApprovals != 4 {
		t.Fatalf("pending approvals counts ended runs: %d", a.PendingApprovals)
	}
	for _, status := range []string{"succeeded", "failed", "canceled"} {
		id := approvals[status]
		if eff, act := f.derived(t, id); eff != "run_ended" || act {
			t.Fatalf("%s run's approval reads %q actionable=%v", status, eff, act)
		}
		// Another account learns nothing: not found, as for any id it does not own.
		if err := f.admin.DecideApproval(ctx, 2, "intruder", id, true); !errors.Is(err, ErrNotFound) {
			t.Fatalf("another account on %s run's approval: %v", status, err)
		}
		for _, approve := range []bool{true, false, true} { // retries change nothing
			if err := f.admin.DecideApproval(ctx, 1, "zach", id, approve); !errors.Is(err, ErrRunEnded) {
				t.Fatalf("deciding %s run's approval (approve=%v): %v", status, approve, err)
			}
		}
		if st, by, decided := f.approvalRow(t, id); st != "pending" || by != "" || decided {
			t.Fatalf("%s run's approval was rewritten: %q %q %v", status, st, by, decided)
		}
	}
	for _, status := range []string{"queued", "waiting", "parked_signoff", "running"} {
		if eff, act := f.derived(t, approvals[status]); eff != "pending" || !act {
			t.Fatalf("%s run's approval reads %q actionable=%v", status, eff, act)
		}
	}
	var grantsAfter, eventsAfter int
	if err := f.d.Owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM secret_grants), (SELECT count(*) FROM audit WHERE action LIKE 'secret.%')`).Scan(&grantsAfter, &eventsAfter); err != nil {
		t.Fatal(err)
	}
	if grantsAfter != grantsBefore || eventsAfter != eventsBefore {
		t.Fatalf("refused decisions made grants %d→%d or events %d→%d", grantsBefore, grantsAfter, eventsBefore, eventsAfter)
	}

	// A waiting run's approval is still the owner's to decide.
	if err := f.admin.DecideApproval(ctx, 1, "zach", approvals["parked_signoff"], true); err != nil {
		t.Fatal(err)
	}
	if eff, act := f.derived(t, approvals["parked_signoff"]); eff != "approved" || act {
		t.Fatalf("approved: %q %v", eff, act)
	}
	// An approval decided while its run was going keeps its decision after the run ends.
	f.setRunStatus(t, runs["parked_signoff"], "succeeded")
	if eff, _ := f.derived(t, approvals["parked_signoff"]); eff != "approved" {
		t.Fatalf("a decided approval after its run ended reads %q", eff)
	}
	if a := f.access(t, 1, f.wf); a.PendingApprovals != 3 {
		t.Fatalf("pending approvals after one approval: %d", a.PendingApprovals)
	}
}

// A per_use approval a run asked for is no longer actionable once the run ends, as a per_run one.
func TestPendingPerUseApprovalOfAnEndedRun(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, CatalogEntry{Name: "acme/APIFY_TOKEN", VaultItemID: "item-apify", Field: "TOKEN", DeliveryDefault: "exec_env", Sensitivity: "spend"})
	f.grant(t, 1, GrantSpec{Catalog: "acme/APIFY_TOKEN", PrincipalKind: "account_default"})
	f.request(t, 1, f.run, "acme/APIFY_TOKEN")
	tok, _ := f.mint(t, 1, f.run, "c1")
	var pending *PendingError
	if _, err := f.b.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "acme/APIFY_TOKEN", Why: "one page"}); !errors.As(err, &pending) {
		t.Fatalf("first use: %v", err)
	}
	f.setRunStatus(t, f.run, "failed")
	if eff, act := f.derived(t, pending.ApprovalID); eff != "run_ended" || act {
		t.Fatalf("per_use approval of an ended run reads %q actionable=%v", eff, act)
	}
	if err := f.admin.DecideApproval(ctx, 1, "zach", pending.ApprovalID, true); !errors.Is(err, ErrRunEnded) {
		t.Fatalf("deciding it: %v", err)
	}
	if st, by, decided := f.approvalRow(t, pending.ApprovalID); st != "pending" || by != "" || decided {
		t.Fatalf("rewritten: %q %q %v", st, by, decided)
	}
}

// An owner's click and the run ending race: whichever commits first wins, and a decision never
// lands on a run that had already ended.
func TestDecideApprovalWaitsOnARunEndingAtTheSameMoment(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e := apiKey
	e.Sensitivity = "high"
	f.catalog(t, 1, e)
	f.grant(t, 1, GrantSpec{Catalog: "acme/API_KEY", PrincipalKind: "workflow", Principal: f.wf})
	ds := f.request(t, 1, f.run, "acme/API_KEY")

	tx, err := f.d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = 'canceled' WHERE id = $1`, f.run); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.admin.DecideApproval(ctx, 1, "zach", ds[0].ApprovalID, true) }()
	select {
	case err := <-done:
		t.Fatalf("decided before the run's end committed: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrRunEnded) {
		t.Fatalf("after the run ended: %v", err)
	}
	if st, by, decided := f.approvalRow(t, ds[0].ApprovalID); st != "pending" || by != "" || decided {
		t.Fatalf("rewritten: %q %q %v", st, by, decided)
	}
}
