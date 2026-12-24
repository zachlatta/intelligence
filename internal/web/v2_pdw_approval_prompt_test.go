package web

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A run admitted waiting for the owner's approval of PDW, which they decide before its orchestrator
// starts, is told what they decided: the access it has once approved, and none once denied.
func TestV2PDWApprovalDecidedBeforeTheOrchestratorStarts(t *testing.T) {
	t.Parallel()
	g, ch := newPDWRig(t)
	ctx := t.Context()
	wf := g.workflow("Waits", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	var acct int64
	if err := g.d.Owner.QueryRow(ctx, `SELECT account_id FROM workflows WHERE id = $1`, wf).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.CreateCatalog(ctx, acct, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw", Sensitivity: "low"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.admin.Grant(ctx, acct, "owner", secretbroker.GrantSpec{Catalog: "pdw", PrincipalKind: "workflow", Principal: wf, Approval: "per_run"}); err != nil {
		t.Fatal(err)
	}
	for approve, told := range map[bool]string{true: "read-only access", false: "no access now"} {
		decided := func(d *secretbroker.Decision) {
			if d.Status != "awaiting_approval" {
				t.Errorf("admission: %+v, want it waiting for approval", *d)
			} else if err := ch.admin.DecideApproval(ctx, acct, "owner", d.ApprovalID, approve); err != nil {
				t.Error(err)
			}
		}
		ch.answer.Store(&decided)
		run := g.start(wf, "Read the warehouse")
		g.pass()
		g.deliver()
		if p := g.orchestratorPrompt(run); !strings.Contains(p, "PDW in this V2 run: its agents have "+told) {
			t.Errorf("approved %v before it started, the orchestrator is not told it has %s", approve, told)
		}
	}
}
