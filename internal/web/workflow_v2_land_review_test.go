package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A gated V2 run lands only a commit its gates' reviews and checks still cover. The server checks
// it when the land is asked for, at the HEAD the host reads from the run's container: the last
// gate's latest review must be a pass at that commit, every earlier gate's latest review a pass,
// and the latest required checks there must pass. A commit made after the last review (a late
// edit at the land step) is refused and queues nothing, as is a later rejection, a later review of
// another commit, a missing review or a failing check. What gates already allow keeps working: a
// later gate rebases on main (so the earlier gate reviewed the commit before the rebase), a flaky
// check runs again at the same commit (next --recheck), Zach signs off in the browser, and the
// land service rebases the reviewed commit on a main that moved and runs the checks again.
func TestV2LandOnlyLandsTheReviewedCommit(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()

	// A check that fails until its flag exists: a flaky check, outside the change.
	flag := filepath.Join(t.TempDir(), "flaky-ok")
	seed := filepath.Join(t.TempDir(), "seed")
	e2eGit(t, filepath.Dir(seed), "clone", "-q", g.repo, seed)
	if err := os.MkdirAll(filepath.Join(seed, ".intelligence"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, runner.GatesFile), []byte("checks:\n"+
		"  - {name: readme, run: test -f README.md}\n"+
		"  - {name: flaky, run: 'test -e "+flag+"'}\n"+
		"  - {name: public, run: '! git log --format=%B \"$INTELLIGENCE_LAND_RANGE\" | grep -q PRIVATE', public: true}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eGit(t, seed, "add", ".")
	e2eGit(t, seed, "commit", "-q", "-m", "gates")
	e2eGit(t, seed, "push", "-q", "origin", "HEAD:main")
	// pushMain adds a commit to the remote's main, as another land would.
	pushMain := func(name string) {
		t.Helper()
		e2eGit(t, seed, "pull", "-q", "--rebase", "origin", "main")
		g.commit(seed, name, name+"\n")
		e2eGit(t, seed, "push", "-q", "origin", "HEAD:main")
	}

	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		{ID: "meets", Kind: workflow.KindGate, Title: "Meets the request", Instructions: "Review it."},
		{ID: "main", Kind: workflow.KindGate, Title: "Up to date with main", Instructions: "Rebase on origin/main and review it."},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Zach's sign-off", Instructions: "Ask Zach to sign off.", RequireHumanSignoff: true},
		{ID: workflow.LandStepID, Kind: workflow.KindStep, Title: "Land and deploy", Instructions: "Land it."},
	}
	stepOf := func(id string) int { return d.Index(id) }
	run := g.start(g.workflow("Factory Task", d), "Add a contributor guide")
	g.pass()
	g.deliver()
	var orch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil || orch == "" {
		t.Fatalf("orchestrator %q (%v)", orch, err)
	}
	move := func(agent, body string) string {
		t.Helper()
		code, msg := g.sockMove(run, agent, body)
		if code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", agent, body, code, msg)
		}
		return msg
	}
	at := func(want int) {
		t.Helper()
		if status, _, step := g.run(run); status != workflow.Running || step != want {
			t.Fatalf("run is %s at step %d, want running at step %d (%s)", status, step, want, d.Steps[want].ID)
		}
	}
	work := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")
	e2eGit(t, work, "pull", "-q", "--rebase", "origin", "main")
	agents := []map[string]any{runAgent(orch, ""), runAgent("builder-1", orch)}
	g.daemon.SetAgents(agents...)
	headOf := func() string { return strings.TrimSpace(e2eGit(t, work, "rev-parse", "HEAD")) }

	// Build, then Meets: its checks fail on the flaky check, and run again at the same commit.
	g.commit(work, "docs/guide.md", "# Guide\n\nRun the tests before you land.\n")
	built := headOf()
	move(orch, `{"move":"next","summary":"wrote the guide"}`)
	g.deliver()
	at(stepOf("meets"))
	agents = append(agents, runAgent("reviewer-meets", orch))
	g.daemon.SetAgents(agents...)
	move("reviewer-meets", `{"move":"review","verdict":"pass","summary":"Does what was asked."}`)
	if code, msg := g.sockMove(run, orch, `{"move":"next"}`); code != http.StatusConflict || !strings.Contains(msg, "flaky") {
		t.Fatalf("next with a failing check: %d %s", code, msg)
	}
	if err := os.WriteFile(flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, msg := g.sockMove(run, orch, `{"move":"next","recheck":true}`); code != http.StatusConflict || !strings.Contains(msg, "run again") {
		t.Fatalf("next --recheck: %d %s", code, msg)
	}
	g.deliver()
	move(orch, `{"move":"next","summary":"meets passed"}`)
	g.deliver()

	// Up to date with main: main moved, so the gate rebases; its reviewer reviews the rebased
	// commit, which Meets never saw.
	at(stepOf("main"))
	pushMain("other.txt")
	e2eGit(t, work, "pull", "-q", "--rebase", "origin", "main")
	reviewed := headOf()
	if reviewed == built {
		t.Fatal("the rebase made no new commit")
	}
	agents = append(agents, runAgent("reviewer-main", orch))
	g.daemon.SetAgents(agents...)
	move("reviewer-main", `{"move":"review","verdict":"pass","summary":"Current with main."}`)
	if code, msg := g.sockMove(run, orch, `{"move":"next"}`); code != http.StatusConflict || !strings.Contains(msg, "started") {
		t.Fatalf("next at the rebased commit with no checks yet: %d %s", code, msg)
	}
	g.deliver()
	move(orch, `{"move":"next","summary":"main passed"}`)
	g.deliver()

	// Zach signs off in the browser.
	at(stepOf("signoff"))
	move(orch, `{"move":"ask","note":"Please sign off the guide."}`)
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Ship it","approve":true}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	move(orch, `{"move":"next","summary":"Zach signed off"}`)
	at(stepOf(workflow.LandStepID))
	g.deliver()

	refused := func(why, want string) {
		t.Helper()
		code, msg := g.sockMove(run, orch, `{"move":"land"}`)
		if code != http.StatusConflict || !strings.Contains(msg, want) || !strings.Contains(msg, "intelligence workflow back --run "+run+" build") {
			t.Fatalf("%s: land answered %d %s", why, code, msg)
		}
		at(stepOf(workflow.LandStepID))
		if n := countRows(t, g.d, `SELECT count(*) FROM repo_land_requests WHERE run_id = $1`, run); n != 0 {
			t.Fatalf("%s: a refused land queued %d requests", why, n)
		}
	}

	// A late edit after the reviews and the sign-off: never landed.
	g.commit(work, "docs/guide.md", "# Guide\n\nA late change nobody reviewed.\n")
	refused("a late commit", "review")
	e2eGit(t, work, "commit", "-q", "--amend", "-m", "an amended late change")
	refused("an amended late commit", "review")
	e2eGit(t, work, "reset", "-q", "--hard", reviewed)

	// The ledger, changed one way at a time and restored: a later rejection at an earlier gate, a
	// later review of another commit at the last gate, a missing review, a failing required check.
	insertReview := func(step int, sha, result string) int64 {
		t.Helper()
		var id int64
		if err := g.d.Owner.QueryRow(ctx, `INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, agent_id, log_tail)
			SELECT account_id, run_id, step, $3, kind, check_name, $4, agent_id, 'later' FROM gate_attestations
			WHERE run_id = $1 AND step = $2 AND kind = 'review' ORDER BY id DESC LIMIT 1 RETURNING id`, run, step, sha, result).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := g.d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	id := insertReview(stepOf("meets"), built, runner.GateFail)
	refused("a later rejection at Meets", "Meets the request")
	exec(`DELETE FROM gate_attestations WHERE id = $1`, id)
	id = insertReview(stepOf("main"), built, runner.GatePass)
	refused("a later review of another commit at the last gate", "review")
	exec(`DELETE FROM gate_attestations WHERE id = $1`, id)
	exec(`UPDATE gate_attestations SET step = $3 WHERE run_id = $1 AND step = $2 AND kind = 'review'`, run, stepOf("meets"), stepOf("build"))
	refused("no review at Meets", "Meets the request")
	exec(`UPDATE gate_attestations SET step = $3 WHERE run_id = $1 AND step = $2 AND kind = 'review'`, run, stepOf("build"), stepOf("meets"))
	exec(`UPDATE gate_attestations SET result = 'fail' WHERE run_id = $1 AND sha = $2 AND kind = 'check' AND check_name = 'readme'`, run, reviewed)
	refused("a failing required check", "checks")
	exec(`UPDATE gate_attestations SET result = 'pass' WHERE run_id = $1 AND sha = $2 AND kind = 'check' AND check_name = 'readme'`, run, reviewed)

	// The reviewed commit lands, rebased on a main that moved again and checked again there.
	pushMain("another.txt")
	if msg := move(orch, `{"move":"land"}`); !strings.Contains(msg, "Landing "+reviewed[:12]) {
		t.Fatalf("land at the reviewed commit: %s", msg)
	}
	move(orch, `{"move":"land"}`) // only says where it stands
	g.deliverUntil("the run landed", func() bool { return g.landStatuses()["landed"] == 1 })
	var sha, attested string
	var rechecked bool
	if err := g.d.Owner.QueryRow(ctx, `SELECT sha, attested, rechecked FROM repo_land_requests WHERE run_id = $1`, run).Scan(&sha, &attested, &rechecked); err != nil {
		t.Fatal(err)
	}
	if sha != reviewed || attested != reviewed || !rechecked {
		t.Fatalf("landed %s (attested %s, rechecked %v), want the reviewed %s rechecked after the rebase", sha, attested, rechecked, reviewed)
	}
	if got := g.remoteGit("show", "main:docs/guide.md"); !strings.Contains(got, "Run the tests") || strings.Contains(got, "late") {
		t.Fatalf("main has %q", got)
	}
	move(orch, `{"move":"land"}`) // already landed
	if n := countRows(t, g.d, `SELECT count(*) FROM repo_land_requests WHERE run_id = $1`, run); n != 1 {
		t.Fatalf("%d land requests, want 1", n)
	}
}

// A V1 run's gates and land step are unchanged: it leaves a gate on its orchestrator's word, with no
// attestation, `land` (the V2 land service) is refused, and it finishes from its land step as before.
func TestV1LandStepUnchanged(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	steps := []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "build"},
		{ID: "meets", Kind: workflow.KindGate, Title: "Meets", Instructions: "review"},
		{ID: workflow.LandStepID, Kind: workflow.KindStep, Title: "Land", Instructions: "land"},
	}
	key, run := setupRunningWorkflowWith(t, h, d, steps[0])
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_versions SET definition = jsonb_set(definition, '{steps}', $2::jsonb)
		WHERE workflow_id = (SELECT workflow_id FROM workflow_runs WHERE id = $1)`, run, mustJSON(t, steps)); err != nil {
		t.Fatal(err)
	}
	for _, m := range []map[string]string{{"move": "next", "summary": "built"}, {"move": "next", "summary": "reviewed"}} {
		if code, msg := moveAny(t, h, key, run, m); code != http.StatusOK {
			t.Fatalf("%v: %d %s", m, code, msg)
		}
	}
	if code, msg := moveAny(t, h, key, run, map[string]string{"move": "land"}); code != http.StatusBadRequest || !strings.Contains(msg, "not V2") {
		t.Fatalf("a V1 run's land: %d %s", code, msg)
	}
	if n := countRows(t, d, `SELECT count(*) FROM repo_land_requests WHERE run_id = $1`, run); n != 0 {
		t.Fatalf("a V1 run queued %d land requests", n)
	}
	if code, msg := moveAny(t, h, key, run, map[string]string{"move": "next", "summary": "landed"}); code != http.StatusOK {
		t.Fatalf("leaving a V1 land step: %d %s", code, msg)
	}
}
