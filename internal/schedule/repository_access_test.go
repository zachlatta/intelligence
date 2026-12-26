package schedule

import (
	"context"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A slot, or a run now, that starts a setup of a repository asks GitHub once, while no transaction is
// open, and fires once. One the App does not reach is recorded as refused, with why.
func TestAScheduledSetupAsksGitHubWithNothingLocked(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	f := newFixtureOn(t, d)
	if err := dbtest.ContainerHost(f.ctx, d, f.account, "box-1"); err != nil {
		t.Fatal(err)
	}
	var asked []string
	f.svc.Engine.ContainerRuntime = true
	f.svc.Engine.RepositoryAccess = func(ctx context.Context, _ int64, repo string) error {
		asked = append(asked, repo)
		if n, err := dbtest.OpenTransactions(ctx, d); err != nil || n != 0 {
			t.Errorf("GitHub is asked with %d transactions open (%v)", n, err)
		}
		if repo != "github.com/example/demo" {
			return &workflow.Refusal{Msg: "the GitHub App cannot reach it"}
		}
		return nil
	}
	if err := f.svc.Engine.SeedRepositorySetup(f.ctx); err != nil {
		t.Fatal(err)
	}
	var wf string
	if err := f.pool.QueryRow(f.ctx, `SELECT id::text FROM workflows WHERE builtin = $1 AND account_id = $2`, workflow.BuiltinRepositorySetup, f.account).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	reached := f.create(browser, Spec{WorkflowID: wf, Name: "Set up the demo", Every: "1h", Repo: "github.com/example/demo", Overlap: OverlapAllow})
	other := f.create(browser, Spec{WorkflowID: wf, Name: "Set up the other", Every: "1h", Repo: "github.com/example/other"})
	asked = nil
	f.clock.Set(f.clock.Now().Add(time.Hour))
	f.tick()
	if len(asked) != 2 {
		t.Errorf("GitHub was asked about %v, want each repository once", asked)
	}
	if got := f.firings(reached); len(got) != 1 || got[0].outcome != "started" || got[0].run == "" {
		t.Errorf("the one the App reaches: %+v", got)
	}
	if got := f.firings(other); len(got) != 1 || got[0].outcome != "refused" || got[0].reason != "the GitHub App cannot reach it" {
		t.Errorf("the one it does not: %+v", got)
	}
	asked = nil
	if run, err := f.svc.RunNow(f.ctx, f.account, browser, reached, nil); err != nil || run == "" || len(asked) != 1 {
		t.Errorf("run now: %q %v, asked %v", run, err, asked)
	}
	var runs int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM workflow_runs`).Scan(&runs); err != nil || runs != 2 {
		t.Errorf("%d runs (%v), want the slot's and the run now's", runs, err)
	}
}
