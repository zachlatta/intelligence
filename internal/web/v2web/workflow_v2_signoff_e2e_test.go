package v2web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// V2 T3.4 acceptance: a migration-touching diff needs a human. Its run parks for sign-off without
// holding room, so an unrelated run takes its place on a one-slot host; a batch digest tells Zach,
// at most once in 2 hours; only his browser approval moves the run past the step.
func TestV2SignoffMigrationNeedsZachAndParks(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	spy := &digestSpy{}
	g.h.App.Workflows().Push = spy
	if _, err := g.d.Owner.Exec(ctx, `UPDATE hosts SET run_slots = 1 WHERE name = 'host-a'`); err != nil {
		t.Fatal(err)
	}
	wf := g.workflow("Ship schema", signoffDefinition(g.repo, "", false))
	run, work := g.startedRun(wf, "Add a table")

	// An unrelated run waits: the host's one slot is taken.
	other := g.workflow("Other chain", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	unrelated := g.start(other, "Something else")
	g.pass()
	if status, _, _ := g.run(unrelated); status != workflow.Queued {
		t.Fatalf("with the slot taken the unrelated run is %s", status)
	}

	g.commit(work, "internal/db/migrations/20261205T0600_add_table.sql", "CREATE TABLE t (id int);\n")
	if out := g.workMove(run, `{"move":"next","summary":"built it"}`); !strings.Contains(out, "reading the change") {
		t.Fatalf("next into the sign-off said %s", out)
	}
	// While the change is read, the orchestrator cannot move past or ask.
	if code, _ := g.moveCode(run, `{"move":"ask","note":"Sign off?"}`); code != http.StatusConflict {
		t.Fatalf("ask while reading the change: %d", code)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint,send_message" {
		t.Fatalf("after next host-a ran %v", kinds)
	}
	decision, reasons, files := g.review(run)
	if decision != "human" || files != 1 || !strings.Contains(strings.Join(reasons, ";"), "migration: internal/db/migrations/20261205T0600_add_table.sql") {
		t.Fatalf("review %s %v (%d files)", decision, reasons, files)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'signoff_required' AND step = 1`, run); n != 1 {
		t.Fatalf("%d signoff_required events", n)
	}
	if msg := g.lastMessage(run); !strings.Contains(msg, "This sign-off needs Zach: migration:") || !strings.Contains(msg, "Ask Zach to sign off.") {
		t.Fatalf("the orchestrator was told %q", msg)
	}
	if status, _, step := g.run(run); status != workflow.Running || step != 1 {
		t.Fatalf("after the review the run is %s at step %d", status, step)
	}
	// Only Zach moves it on.
	if code, body := g.moveCode(run, `{"move":"next","summary":"looks fine"}`); code != http.StatusConflict || !strings.Contains(body, "human browser approval") {
		t.Fatalf("next without Zach: %d %s", code, body)
	}
	if code, _ := g.moveCode(run, `{"move":"skip","why":"no time"}`); code != http.StatusConflict {
		t.Fatalf("skip without Zach: %d", code)
	}

	// It asks: the run parks, and the unrelated run takes the slot.
	g.move(run, `{"move":"ask","note":"Please sign off the new table."}`)
	if status, _, _ := g.run(run); status != workflow.ParkedSignoff {
		t.Fatalf("after its ask the run is %s", status)
	}
	// Its page asks Zach for his approval, as a requireHumanSignoff step does, and lists it under Needs you.
	page := call(t, g.h, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String()
	for _, want := range []string{`id="approve-signoff"`, `id="parked-signoff-note"`, "Please sign off the new table.", "needs your sign-off", "Sign-off needs Zach: migration: "} {
		if !strings.Contains(page, want) {
			t.Fatalf("the parked run's page lacks %q", want)
		}
	}
	if list := call(t, g.h, http.MethodGet, "/workflows?status=waiting", "", nil).Body.String(); !strings.Contains(list, run[:8]) {
		t.Fatal("the Needs you tab does not list the parked run")
	}
	g.pass()
	if status, host, _ := g.run(unrelated); status != workflow.StartingOrchestrator || host != "host-a" {
		t.Fatalf("with one run parked the unrelated run is %s on %q", status, host)
	}
	var active int
	if err := g.d.Owner.QueryRow(ctx, `SELECT active_runs FROM host_capacity WHERE host = 'host-a'`).Scan(&active); err != nil || active != 1 {
		t.Fatalf("host_capacity counts %d active runs (%v), want only the unrelated one", active, err)
	}

	// One digest, not one per ask; none again within 2 hours.
	if err := g.h.App.Workflows().SendSignoffDigests(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.h.App.Workflows().SendSignoffDigests(ctx); err != nil {
		t.Fatal(err)
	}
	if d := spy.Digests(); len(d) != 1 || d[0].Title != "1 run waits for your sign-off" || d[0].URL != "/workflow-runs/"+run {
		t.Fatalf("digests %+v", d)
	}
	for _, m := range spy.Messages() {
		if strings.HasPrefix(m.Title, "Needs your reply") {
			t.Fatalf("a parked sign-off sent its own ask push: %+v", m)
		}
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM notices WHERE kind = 'signoff_digest' AND data->'run_ids' ? $1`, run); n != 1 {
		t.Fatalf("%d digests recorded", n)
	}
	if _, err := g.d.Owner.Exec(ctx, `UPDATE notices SET created_at = created_at - interval '2 hours 1 minute', sent_at = sent_at - interval '2 hours 1 minute' WHERE kind = 'signoff_digest'`); err != nil {
		t.Fatal(err)
	}
	if err := g.h.App.Workflows().SendSignoffDigests(ctx); err != nil {
		t.Fatal(err)
	}
	if d := spy.Digests(); len(d) != 2 {
		t.Fatalf("%d digests after 2 hours, want 2", len(d))
	}

	// Zach approves in the browser: the run goes on, and may now move past the step.
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Ship it","approve":true}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("after approval the run is %s", status)
	}
	if code, body := g.moveCode(run, `{"move":"next","summary":"Zach signed off"}`); code != http.StatusOK {
		t.Fatalf("next after approval: %d %s", code, body)
	}
	if _, _, step := g.run(run); step != 2 {
		t.Fatalf("after approval and next the run is at step %d", step)
	}
}

// V2 T3.4 acceptance: a docs-only diff is approved automatically, with signoff_auto and its reasons,
// and the run moves on to the next step by itself.
func TestV2SignoffDocsOnlyAutoApproves(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Write docs", signoffDefinition(g.repo, "risk", false))
	run, work := g.startedRun(wf, "Document it")
	g.commit(work, "docs/guide.md", "# Guide\n\nRun the tests before you push.\n")
	g.workMove(run, `{"move":"next","summary":"wrote the guide"}`)
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint,send_message" {
		t.Fatalf("after next host-a ran %v", kinds)
	}
	decision, reasons, files := g.review(run)
	if decision != "auto" || files != 1 || !strings.Contains(strings.Join(reasons, ";"), "nothing risky added") {
		t.Fatalf("review %s %v (%d files)", decision, reasons, files)
	}
	var auto string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'signoff_auto' AND step = 1`, run).Scan(&auto); err != nil ||
		!strings.Contains(auto, "paths: none of the 1 changed files is high risk") {
		t.Fatalf("signoff_auto %q (%v)", auto, err)
	}
	if status, _, step := g.run(run); status != workflow.Running || step != 2 {
		t.Fatalf("after the auto approval the run is %s at step %d", status, step)
	}
	if msg := g.lastMessage(run); !strings.Contains(msg, "approved automatically") || !strings.Contains(msg, "Land the change.") {
		t.Fatalf("the orchestrator was told %q", msg)
	}
}

// signoff none approves at once and always needs Zach at once, with no change read; a step's
// requireHumanSignoff needs him whatever the policy.
func TestV2SignoffPolicies(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	for _, tc := range []struct {
		name, policy string
		requireHuman bool
		step         int
		event        string
	}{
		{"None", "none", false, 2, "signoff_auto"},
		{"Always", "always", false, 1, "signoff_required"},
		{"Required", "none", true, 1, "signoff_required"},
	} {
		wf := g.workflow("Policy "+tc.name, signoffDefinition(g.repo, tc.policy, tc.requireHuman))
		run, work := g.startedRun(wf, "Policy "+tc.name)
		g.commit(work, "internal/db/migrations/20261205T0601_x.sql", "SELECT 1;\n")
		out := g.workMove(run, `{"move":"next","summary":"built it"}`)
		if _, _, step := g.run(run); step != tc.step {
			t.Fatalf("%s: step %d after next (%s)", tc.name, step, out)
		}
		if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = $2`, run, tc.event); n != 1 {
			t.Fatalf("%s: %d %s events", tc.name, n, tc.event)
		}
		if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_checkpoint" {
			t.Fatalf("%s: host-a ran %v", tc.name, kinds)
		}
	}
}

// When an async sign-off review auto-approves the last step and ends the run as succeeded, any
// live run waiting on it (status --waiting-on <holder>) has its wait cleared, receives the
// run-ended notice event, and has its orchestrator resumed.
func TestV2AsyncSignoffAutoApprovalEndingRunWakesWaiter(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	def := signoffDefinition(g.repo, "risk", false)
	def.Steps = def.Steps[:2] // build -> signoff (last step)
	wf := g.workflow("Signoff End (V2)", def)

	holder, work := g.startedRun(wf, "docs tweak")
	waiter, _ := g.startedRun(wf, "wait on holder")

	g.commit(work, "docs.txt", "small doc update\n")
	g.keepsItsWork(holder)
	g.workMove(holder, `{"move":"next","summary":"updated docs"}`)
	if code, body := g.moveCode(waiter, `{"move":"status","now":"Waiting on holder sign-off","waitingOn":"`+holder+`"}`); code != http.StatusOK {
		t.Fatalf("waiter status: %d %s", code, body)
	}

	// Delivering the checkpoint completes the async review, auto-approves sign-off, and finishes holder.
	if kinds := g.deliver(); len(kinds) == 0 {
		t.Fatal("expected checkpoint command for sign-off review")
	}
	if st, _, _ := g.run(holder); st != workflow.Succeeded {
		t.Fatalf("holder status = %s, want %s", st, workflow.Succeeded)
	}
	var waitingOn string
	if err := g.d.Owner.QueryRow(ctx, `SELECT activity_waiting_on FROM workflow_runs WHERE id = $1`, waiter).Scan(&waitingOn); err != nil || waitingOn != "" {
		t.Fatalf("waiter still waits on %q (err=%v)", waitingOn, err)
	}
	var eventText string
	if err := g.d.Owner.QueryRow(ctx, `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'message' ORDER BY id DESC LIMIT 1`, waiter).Scan(&eventText); err != nil {
		t.Fatalf("waiter has no notice event after holder auto-approved last sign-off: %v", err)
	}
	if !strings.Contains(eventText, holder) || !strings.Contains(eventText, workflow.Succeeded) {
		t.Fatalf("waiter notice event = %q, want holder id %s and status %s", eventText, holder, workflow.Succeeded)
	}
	told := g.lastMessage(waiter)
	if !strings.Contains(told, holder) || !strings.Contains(told, workflow.Succeeded) || !strings.Contains(strings.ToLower(told), "claim") {
		t.Fatalf("waiter resume message = %q, want holder id %s, status %s, and claim notice", told, holder, workflow.Succeeded)
	}
}
