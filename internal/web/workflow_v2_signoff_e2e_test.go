package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// signoffDefinition is a V2 workflow that builds, signs off and ships, with sign-off policy policy.
func signoffDefinition(repo, policy string, requireHuman bool) workflow.Definition {
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: repo})
	d.Signoff = policy
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Zach's sign-off", Instructions: "Ask Zach to sign off.", RequireHumanSignoff: requireHuman},
		{ID: "ship", Kind: workflow.KindStep, Title: "Ship it", Instructions: "Land the change."},
	}
	return d
}

// startedRun starts a run of wf and plays host-a until its orchestrator runs at step 0; it returns
// the run and its container's checkout.
func (g *v2Rig) startedRun(wf, input string) (string, string) {
	g.t.Helper()
	run := g.start(wf, input)
	// host-a's stream, which nothing here holds open, would have kept it seen: the scheduler places no
	// run on a host not seen for a minute, and a test can take longer than that to get here.
	ownerExec(g.t, g.d, `UPDATE hosts SET last_seen = now() WHERE name = 'host-a'`)
	g.pass()
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_workspace" {
		g.t.Fatalf("starting %s host-a ran %v", input, kinds)
	}
	if status, _, step := g.run(run); status != workflow.Running || step != 0 {
		g.t.Fatalf("started run is %s at step %d", status, step)
	}
	return run, filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
}

// commit commits body at name in checkout work.
func (g *v2Rig) commit(work, name, body string) {
	g.t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o755); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o644); err != nil {
		g.t.Fatal(err)
	}
	e2eGit(g.t, work, "add", name)
	e2eGit(g.t, work, "commit", "-q", "-m", "change "+name)
}

// moveCode is move, returning the status code instead of failing on a refusal.
func (g *v2Rig) moveCode(run, body string) (int, string) {
	g.t.Helper()
	rec := call(g.t, anon(g.h), http.MethodPost, "/api/workflow-runs/"+run+"/moves", body, map[string]string{"Authorization": "Bearer " + g.key})
	return rec.Code, rec.Body.String()
}

// workMove is move out of a work step with the agent list the run's agent socket adds: without it
// a V2 run does not leave a work step.
func (g *v2Rig) workMove(run, body string) string {
	g.t.Helper()
	rec := call(g.t, anon(g.h), http.MethodPost, "/api/workflow-runs/"+run+"/moves", body, map[string]string{"Authorization": "Bearer " + g.key,
		runner.AgentsHeader: runner.EncodeRunAgents([]runner.RunAgent{{ID: "agent-1"}})})
	if rec.Code != http.StatusOK {
		g.t.Fatalf("move %s: %d %s", body, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

// lastMessage is the text of the newest message sent to run's orchestrator.
func (g *v2Rig) lastMessage(run string) string {
	g.t.Helper()
	var text string
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'runContainer' = $1
		ORDER BY created_at DESC LIMIT 1`, run).Scan(&text); err != nil {
		g.t.Fatal(err)
	}
	return text
}

func (g *v2Rig) review(run string) (decision string, reasons []string, files int) {
	g.t.Helper()
	var raw []byte
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT decision, reasons, coalesce(jsonb_array_length(files), -1) FROM signoff_reviews
		WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, run).Scan(&decision, &raw, &files); err != nil {
		g.t.Fatal(err)
	}
	_ = json.Unmarshal(raw, &reasons)
	return decision, reasons, files
}

type digestSpy struct {
	mu   sync.Mutex
	msgs []webpush.Message
}

func (s *digestSpy) SendAccount(_ context.Context, _ int64, msg webpush.Message) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, msg)
	return 1, 0, nil
}

func (s *digestSpy) digests() []webpush.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []webpush.Message
	for _, m := range s.msgs {
		if m.Tag == "signoff-digest" {
			out = append(out, m)
		}
	}
	return out
}

// V2 T3.4 acceptance: a migration-touching diff needs a human. Its run parks for sign-off without
// holding room, so an unrelated run takes its place on a one-slot host; a batch digest tells Zach,
// at most once in 2 hours; only his browser approval moves the run past the step.
func TestV2SignoffMigrationNeedsZachAndParks(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	spy := &digestSpy{}
	g.h.srv.wf.Push = spy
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
	if err := g.h.srv.wf.SendSignoffDigests(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.h.srv.wf.SendSignoffDigests(ctx); err != nil {
		t.Fatal(err)
	}
	if d := spy.digests(); len(d) != 1 || d[0].Title != "1 run waits for your sign-off" || d[0].URL != "/workflow-runs/"+run {
		t.Fatalf("digests %+v", d)
	}
	for _, m := range spy.msgs {
		if strings.HasPrefix(m.Title, "Needs your reply") {
			t.Fatalf("a parked sign-off sent its own ask push: %+v", m)
		}
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM signoff_digests WHERE $1::uuid = ANY(run_ids)`, run); n != 1 {
		t.Fatalf("%d digests recorded", n)
	}
	if _, err := g.d.Owner.Exec(ctx, `UPDATE signoff_digests SET sent_at = sent_at - interval '2 hours 1 minute'`); err != nil {
		t.Fatal(err)
	}
	if err := g.h.srv.wf.SendSignoffDigests(ctx); err != nil {
		t.Fatal(err)
	}
	if d := spy.digests(); len(d) != 2 {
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

// TestV2SignoffBrowser serves a throwaway V2 run parked for sign-off (a migration in its change)
// and runs SIGNOFF_DEMO_SCRIPT (a browser driver) against it, for the What's New demo and reviews:
// SIGNOFF_DEMO_SCRIPT=driver.py SIGNOFF_DEMO_OUT=dir go test -run TestV2SignoffBrowser ./internal/web.
// The script gets the URL, the run's and the workflow's ids, the session cookie's name and value,
// and the output directory.
func TestV2SignoffBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("SIGNOFF_DEMO_SCRIPT")
	if script == "" {
		t.Skip("SIGNOFF_DEMO_SCRIPT not set")
	}
	g := newV2Rig(t)
	wf := g.workflow("Factory Task (V2)", signoffDefinition(g.repo, "", false))
	run, work := g.startedRun(wf, "Add a widgets table")
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET task_summary = 'Add a widgets table' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	g.commit(work, "internal/db/migrations/20261205T0600_widgets.sql", "CREATE TABLE widgets (id bigint PRIMARY KEY);\n")
	g.commit(work, "docs/widgets.md", "# Widgets\n")
	g.workMove(run, `{"move":"next","summary":"Added the widgets table and its docs."}`)
	g.deliver()
	g.move(run, `{"move":"ask","note":"The change adds a migration (the widgets table), so it needs your sign-off. make test and make preflight pass."}`)
	srv := serve(t, g.h)
	out := os.Getenv("SIGNOFF_DEMO_OUT")
	if out == "" {
		out = t.TempDir()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	b, err := exec.CommandContext(ctx, "python3", script, srv.URL, run, wf, g.h.cookie.Name, g.h.cookie.Value, out).CombinedOutput()
	t.Log(string(b))
	if err != nil {
		t.Fatalf("browser capture failed: %v", err)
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
