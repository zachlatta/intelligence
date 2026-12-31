package browsertest

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/web/webtest/app"
	"github.com/zachlatta/intelligence/internal/web/webtest/v2rig"
)

// TestV2SignoffBrowser serves a throwaway V2 run parked for sign-off (a migration in its change)
// and runs SIGNOFF_DEMO_SCRIPT (a browser driver) against it, for the What's New demo and reviews:
// SIGNOFF_DEMO_SCRIPT=driver.py SIGNOFF_DEMO_OUT=dir go test -run TestV2SignoffBrowser ./internal/web/browsertest.
// The script gets the URL, the run's and the workflow's ids, the session cookie's name and value,
// and the output directory.
func TestV2SignoffBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("SIGNOFF_DEMO_SCRIPT")
	if script == "" {
		t.Skip("SIGNOFF_DEMO_SCRIPT not set")
	}
	s3 := v2rig.NewFakeS3(t)
	gc := &v2rig.FakeGitCreds{}
	d := dbtest.New(t)
	h := app.NewServer(t, d, func(c *web.Config) {
		c.RunCheckpoints = s3.Store()
		c.GitCredentials = gc
		c.WorkflowContainerRuntime = true
	})
	g := v2rig.AttachToServer(t, d, h, h.App.Workflows(), s3, nil)
	wf := g.Workflow("Factory Task (V2)", v2rig.SignoffDefinition(g.Repo, "", false))
	run, work := g.StartedRun(wf, "Add a widgets table")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET task_summary = 'Add a widgets table' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	g.Commit(work, "internal/db/migrations/20261205T0600_widgets.sql", "CREATE TABLE widgets (id bigint PRIMARY KEY);\n")
	g.Commit(work, "docs/widgets.md", "# Widgets\n")
	g.WorkMove(run, `{"move":"next","summary":"Added the widgets table and its docs."}`)
	g.Deliver()
	g.Move(run, `{"move":"ask","note":"The change adds a migration (the widgets table), so it needs your sign-off. make test and make preflight pass."}`)
	srv := webtest.Serve(t, h)
	out := os.Getenv("SIGNOFF_DEMO_OUT")
	if out == "" {
		out = t.TempDir()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	b, err := exec.CommandContext(ctx, "python3", script, srv.URL, run, wf, h.Cookie.Name, h.Cookie.Value, out).CombinedOutput()
	t.Log(string(b))
	if err != nil {
		t.Fatalf("browser capture failed: %v", err)
	}
}
