package web

import (
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestWorkflowMapBrowser seeds throwaway unfinished runs, proposals and dependencies, serves the
// app and runs WORKFLOW_MAP_SCRIPT (a browser driver) against /workflows and Grimm, for the
// What's New demo and reviews: WORKFLOW_MAP_SCRIPT=driver.py WORKFLOW_MAP_OUT=dir go test -run
// TestWorkflowMapBrowser ./internal/web. The script gets the URL, the Grimm session id, the
// session cookie's name and value, and the output directory.
func TestWorkflowMapBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("WORKFLOW_MAP_SCRIPT")
	if script == "" {
		t.Skip("WORKFLOW_MAP_SCRIPT not set")
	}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	session, stream := readySession(t, h)
	rep := wfReport()
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	_ = enrollPushTestHost(t, h, h.cookie, "host-2")

	def := workflow.Starting
	def.Host = "host-1"
	def.Trigger = workflow.TriggerTask
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "plan", Kind: workflow.KindStep, Title: "Plan the change", Instructions: "Plan."},
		{ID: "build", Kind: workflow.KindStep, Title: "Build and test", Instructions: "Build."},
		{ID: "review", Kind: workflow.KindStep, Title: "Independent review", Instructions: "Review."},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask."},
		{ID: "land", Kind: workflow.KindStep, Title: "Land on main", Instructions: "Land."},
	}
	wfID := createWorkflow(t, h, def)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflows SET name = 'Factory Task' WHERE id = $1`, wfID); err != nil {
		t.Fatal(err)
	}
	var acct int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM workflows WHERE id = $1`, wfID).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	now := time.Now()
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	run := func(title, status, host string, step int, mins int, extra string) string {
		t.Helper()
		var id string
		q := `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, task_summary, input, status, step, repo, note, queue_reason, created_at, updated_at, finished_at)
			SELECT $1, w.id, w.version, $3, $4, $4, $4, $5, $6, '/w/app', $7, $8, $9::timestamptz, $9::timestamptz, CASE WHEN $5::text IN ('succeeded','failed','canceled') THEN $9::timestamptz END
			FROM workflows w WHERE w.id = $2 RETURNING id::text`
		note, reason := "", ""
		switch status {
		case workflow.Waiting:
			note = extra
		case workflow.Queued:
			reason = extra
		}
		if err := d.Owner.QueryRow(ctx, q, acct, wfID, host, title, status, step, note, reason, ago(mins)).Scan(&id); err != nil {
			t.Fatalf("seed run %q: %v", title, err)
		}
		return id
	}
	proposal := func(title string, mins int) string {
		t.Helper()
		var id string
		q := `INSERT INTO workflow_proposals (account_id, proposer, operation, workflow_id, summary, input, host, before_state, created_at, expires_at)
			SELECT $1, 'host-1', 'run', w.id, $3, $3, 'host-1',
				jsonb_build_object('name', w.name, 'description', w.description, 'version', w.version, 'isDefault', w.is_default, 'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition),
				$4, now() + interval '7 days'
			FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version WHERE w.id = $2 RETURNING id::text`
		if err := d.Owner.QueryRow(ctx, q, acct, wfID, title, ago(mins)).Scan(&id); err != nil {
			t.Fatalf("seed proposal %q: %v", title, err)
		}
		return id
	}
	runDep := func(runID, onRun, cond string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_run_dependencies (account_id, run_id, depends_on_run_id, condition) VALUES ($1, $2, $3, $4)`, acct, runID, onRun, cond); err != nil {
			t.Fatal(err)
		}
	}
	propDep := func(propID, onRun, onProp, cond string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_proposal_dependencies (account_id, proposal_id, depends_on_run_id, depends_on_proposal_id, condition) VALUES ($1, $2, nullif($3,'')::uuid, nullif($4,'')::uuid, $5)`, acct, propID, onRun, onProp, cond); err != nil {
			t.Fatal(err)
		}
	}

	// A chain this Grimm session drives: migrate -> backfill -> ship, and docs on any finish.
	migrate := run("Migrate billing schema to v2 with zero-downtime dual writes and rollback checks", workflow.Running, "host-1", 2, 48, "")
	backfill := run("Backfill historical invoice totals across active accounts before enabling v2 reads", workflow.WaitingDependency, "host-1", 0, 40, "")
	runDep(backfill, migrate, "on_success")
	ship := proposal("Ship billing v2 behind a gradual rollout flag with latency alerts", 35)
	propDep(ship, backfill, "", "on_success")
	docs := proposal("Update the billing API docs and webhook examples for v2", 30)
	propDep(docs, migrate, "", "on_any_finish")
	// Fan-in: a release waits on a sign-off and a finished key rotation.
	audit := run("Audit auth token lifetimes and verify refresh rotation before release", workflow.Waiting, "host-2", 3, 70, "Review the token audit and sign off before the release goes out.")
	rotate := run("Rotate the production signing keys", workflow.Succeeded, "host-2", 4, 90, "")
	release := run("Cut release 4.2 and publish verified checksums", workflow.WaitingDependency, "host-2", 0, 25, "")
	runDep(release, audit, "on_success")
	runDep(release, rotate, "on_success")
	// Blocked: its upstream failed.
	load := run("Load test the checkout flow", workflow.Failed, "host-1", 1, 120, "")
	tune := run("Tune the checkout autoscaler", workflow.DependencyBlocked, "host-1", 0, 110, "")
	runDep(tune, load, "on_success")
	// Standalone work.
	run("Fix the flaky login test", workflow.Running, "host-1", 1, 15, "")
	run("Write the onboarding guide", workflow.Waiting, "host-2", 1, 55, "Should the guide cover self-hosted installs, or only the cloud app?")
	run("Nightly dependency bump", workflow.Queued, "host-1", 0, 8, "Waiting for 6 GiB of memory on host-1")
	run("Refactor the search index", workflow.Stalled, "host-2", 2, 200, "")
	proposal("Tidy the README", 5)
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET current_activity = 'Running the migration against a staging copy', activity_updated_at = now() WHERE id = $1`, migrate); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE grimm_sessions SET title = 'billing v2' WHERE id = $1`, session); err != nil {
		t.Fatal(err)
	}
	var other string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO grimm_sessions (account_id, host, repo, title, branch) VALUES ($1, 'host-2', '/w/app', 'release 4.2', 'g-rel') RETURNING id::text`, acct).Scan(&other); err != nil {
		t.Fatal(err)
	}
	for _, l := range []struct{ sess, run, prop, mode string }{
		{session, migrate, "", "steer"}, {session, backfill, "", "watch"}, {session, "", ship, "requested"},
		{other, audit, "", "steer"}, {other, release, "", "watch"},
	} {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO grimm_workflow_runs (session_id, account_id, run_id, proposal_id, mode) VALUES ($1, $2, nullif($3,'')::uuid, nullif($4,'')::uuid, $5)`, l.sess, acct, l.run, l.prop, l.mode); err != nil {
			t.Fatal(err)
		}
	}

	srv := serve(t, h)
	out := os.Getenv("WORKFLOW_MAP_OUT")
	if out == "" {
		out = t.TempDir()
	}
	cmd := exec.CommandContext(ctx, "python3", script, srv.URL, session, h.cookie.Name, h.cookie.Value, out)
	b, err := cmd.CombinedOutput()
	fmt.Println(string(b))
	if err != nil {
		t.Fatalf("browser capture failed: %v", err)
	}
}
