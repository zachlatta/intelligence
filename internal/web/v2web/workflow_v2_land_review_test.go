package v2web

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// factoryRun is a V2 run of the Starting workflow's steps (as Factory Task copies them: build,
// meets, fit, main, signoff, public, land) on a throwaway repository whose main declares a required
// check, a flaky one (it passes once flag exists) and a public check.
type factoryRun struct {
	g               *v2Rig
	t               *testing.T
	d               workflow.Definition
	run, orch, work string
	seed, flag      string
	agents          []map[string]any
	reviewers       int
}

func newFactoryRun(t *testing.T, signoffPolicy string, requireHuman bool) *factoryRun {
	t.Helper()
	g := newV2Rig(t)
	f := &factoryRun{g: g, t: t, flag: filepath.Join(t.TempDir(), "flaky-ok"), seed: filepath.Join(t.TempDir(), "seed")}
	e2eGit(t, filepath.Dir(f.seed), "clone", "-q", g.repo, f.seed)
	if err := os.MkdirAll(filepath.Join(f.seed, ".intelligence"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.seed, runner.GatesFile), []byte("checks:\n"+
		"  - {name: readme, run: test -f README.md}\n"+
		"  - {name: flaky, run: 'test -e "+f.flag+"'}\n"+
		"  - {name: public, run: '! git log --format=%B \"$INTELLIGENCE_LAND_RANGE\" | grep -q PRIVATE', public: true}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eGit(t, f.seed, "add", ".")
	e2eGit(t, f.seed, "commit", "-q", "-m", "gates")
	e2eGit(t, f.seed, "push", "-q", "origin", "HEAD:main")

	f.d = v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	f.d.Signoff = signoffPolicy
	f.d.Steps = append([]workflow.Step(nil), workflow.Starting.Steps...)
	f.d.Steps[f.step("signoff")].RequireHumanSignoff = requireHuman
	f.run = g.start(g.workflow("Factory Task", f.d), "Add a contributor guide")
	g.pass()
	g.deliver()
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, f.run).Scan(&f.orch); err != nil || f.orch == "" {
		t.Fatalf("orchestrator %q (%v)", f.orch, err)
	}
	f.work = filepath.Join(g.state, strings.ReplaceAll(f.run, "-", "")[:12], "work", "app")
	e2eGit(t, f.work, "pull", "-q", "--rebase", "origin", "main")
	f.addAgent("builder-1")
	return f
}

func (f *factoryRun) step(id string) int { return f.d.Index(id) }

func (f *factoryRun) addAgent(id string) {
	f.agents = append(f.agents, runAgent(id, f.orch))
	f.g.daemon.SetAgents(append([]map[string]any{runAgent(f.orch, "")}, f.agents...)...)
}

func (f *factoryRun) head() string {
	return strings.TrimSpace(e2eGit(f.t, f.work, "rev-parse", "HEAD"))
}

// pushMain adds a commit to the remote's main, as another run's land would.
func (f *factoryRun) pushMain(name string) {
	f.t.Helper()
	e2eGit(f.t, f.seed, "pull", "-q", "--rebase", "origin", "main")
	f.g.commit(f.seed, name, name+"\n")
	e2eGit(f.t, f.seed, "push", "-q", "origin", "HEAD:main")
}

func (f *factoryRun) move(agent, body string) string {
	f.t.Helper()
	code, msg := f.g.sockMove(f.run, agent, body)
	if code != http.StatusOK {
		f.t.Fatalf("%s %s: %d %s", agent, body, code, msg)
	}
	return msg
}

func (f *factoryRun) at(id string) {
	f.t.Helper()
	if status, _, step := f.g.run(f.run); status != workflow.Running || step != f.step(id) {
		f.t.Fatalf("run is %s at step %d, want running at %s (step %d)", status, step, id, f.step(id))
	}
}

// build commits the guide and moves into Meets.
func (f *factoryRun) build() string {
	f.t.Helper()
	f.at("build")
	f.g.commit(f.work, "docs/guide.md", "# Guide\n\nRun the tests before you land.\n")
	f.move(f.orch, `{"move":"next","summary":"wrote the guide"}`)
	f.g.deliver()
	return f.head()
}

// passGate has a fresh reviewer pass gate id at the run's HEAD and leaves it, waiting out its checks.
func (f *factoryRun) passGate(id string) {
	f.t.Helper()
	f.at(id)
	f.reviewers++
	reviewer := fmt.Sprintf("reviewer-%s-%d", id, f.reviewers) // fresh: never one that worked on a step
	f.addAgent(reviewer)
	f.move(reviewer, `{"move":"review","verdict":"pass","summary":"Checked `+id+`."}`)
	for range 5 {
		code, msg := f.g.sockMove(f.run, f.orch, `{"move":"next","summary":"`+id+` passed"}`)
		if code == http.StatusOK {
			f.g.deliver()
			return
		}
		if !strings.Contains(msg, "started") && !strings.Contains(msg, "still running") {
			f.t.Fatalf("leaving %s: %d %s", id, code, msg)
		}
		f.g.deliver()
	}
	f.t.Fatalf("never left %s", id)
}

// signOff has Zach approve the sign-off in the browser after the orchestrator asks, and moves on.
func (f *factoryRun) signOff() {
	f.t.Helper()
	f.at("signoff")
	f.move(f.orch, `{"move":"ask","note":"Please sign off the guide."}`)
	if rec := call(f.t, f.g.h, http.MethodPost, "/api/workflow-runs/"+f.run+"/reply", `{"text":"Ship it","approve":true}`, sameOriginFetch); rec.Code/100 != 2 {
		f.t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	f.move(f.orch, `{"move":"next","summary":"Zach signed off"}`)
	f.g.deliver()
}

// autoSignOff lets the risk policy read the change and approve it by itself.
func (f *factoryRun) autoSignOff() {
	f.t.Helper()
	f.g.deliverUntil("the sign-off is approved", func() bool {
		_, _, step := f.g.run(f.run)
		return step == f.step("public")
	})
	f.g.deliver()
}

// refused asks to land and wants a refusal naming want that sends the run back to step back and
// queues nothing.
func (f *factoryRun) refused(why, want, back string) {
	f.t.Helper()
	code, msg := f.g.sockMove(f.run, f.orch, `{"move":"land"}`)
	if code != http.StatusConflict || !strings.Contains(msg, want) || !strings.Contains(msg, "intelligence workflow back --run "+f.run+" "+back+" ") {
		f.t.Fatalf("%s: land answered %d %s", why, code, msg)
	}
	f.at(workflow.LandStepID)
	if n := countRows(f.t, f.g.d, `SELECT count(*) FROM repo_land_requests WHERE run_id = $1`, f.run); n != 0 {
		f.t.Fatalf("%s: a refused land queued %d requests", why, n)
	}
}

func (f *factoryRun) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.g.d.Owner.Exec(f.t.Context(), q, args...); err != nil {
		f.t.Fatal(err)
	}
}

// A V2 Factory Task lands only the change its gates reviewed and Zach signed off, in the Starting
// workflow's own order (meets, fit, main, signoff, public, land). The server checks it when the land
// is asked for, at the HEAD the host reads from the run's container: every gate's latest review is
// a pass of that commit or of one with the same change (an ordinary rebase keeps it), the last
// gate's of the commit itself, every sign-off decided on it or the same change, and the required
// checks there passed.
func TestV2FactoryTaskLandsOnlyTheReviewedChange(t *testing.T) {
	t.Parallel()

	// What gates already allow keeps working: a flaky check runs again at the same commit, Up to date
	// with main rebases on a main that moved (so Meets and Fits reviewed the commit before the
	// rebase), Zach signs off a requireHumanSignoff step in the browser, and the land service rebases
	// the reviewed commit on a main that moved again and runs the checks there. A refused land queues
	// nothing; the ledger, changed one way at a time, shows what each refusal needs.
	t.Run("rebase, recheck and a human sign-off land", func(t *testing.T) {
		t.Parallel()
		f := newFactoryRun(t, "", true)
		ctx := t.Context()
		built := f.build()

		f.at("meets")
		f.addAgent("reviewer-meets")
		f.move("reviewer-meets", `{"move":"review","verdict":"pass","summary":"Does what was asked."}`)
		if code, msg := f.g.sockMove(f.run, f.orch, `{"move":"next"}`); code != http.StatusConflict || !strings.Contains(msg, "flaky") {
			t.Fatalf("next with a failing check: %d %s", code, msg)
		}
		if err := os.WriteFile(f.flag, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if code, msg := f.g.sockMove(f.run, f.orch, `{"move":"next","recheck":true}`); code != http.StatusConflict || !strings.Contains(msg, "run again") {
			t.Fatalf("next --recheck: %d %s", code, msg)
		}
		f.g.deliver()
		f.move(f.orch, `{"move":"next","summary":"meets passed"}`)
		f.g.deliver()
		f.passGate("fit")

		// Up to date with main: main moved, so the gate rebases.
		f.at("main")
		f.pushMain("other.txt")
		e2eGit(t, f.work, "pull", "-q", "--rebase", "origin", "main")
		reviewed := f.head()
		if reviewed == built {
			t.Fatal("the rebase made no new commit")
		}
		f.passGate("main")
		f.signOff()
		f.passGate("public")
		f.at(workflow.LandStepID)

		// git proved the rebase an ordinary rebase of the commit Meets and Fits reviewed.
		if n := countRows(t, f.g.d, `SELECT count(*) FROM gate_attestations WHERE run_id = $1 AND sha = $2 AND kind = 'check' AND $3 = ANY(rebase_of)`,
			f.run, reviewed, built); n == 0 {
			t.Fatalf("the rebased %s is not recorded as a rebase of the reviewed %s", reviewed, built)
		}
		var signedOff string
		if err := f.g.d.Owner.QueryRow(ctx, `SELECT sha FROM signoff_reviews WHERE run_id = $1`, f.run).Scan(&signedOff); err != nil || signedOff != reviewed {
			t.Fatalf("the sign-off decided on %q (%v), want %s", signedOff, err, reviewed)
		}

		insertReview := func(step int, sha, result string) int64 {
			t.Helper()
			var id int64
			if err := f.g.d.Owner.QueryRow(ctx, `INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, agent_id, log_tail)
				SELECT account_id, run_id, step, $3, kind, check_name, $4, agent_id, 'later' FROM gate_attestations
				WHERE run_id = $1 AND step = $2 AND kind = 'review' ORDER BY id DESC LIMIT 1 RETURNING id`, f.run, step, sha, result).Scan(&id); err != nil {
				t.Fatal(err)
			}
			return id
		}
		other := strings.Repeat("ab", 20) // a commit nothing checked
		id := insertReview(f.step("meets"), reviewed, runner.GateFail)
		f.refused("a later rejection at Meets", "Meets the request", "meets")
		f.exec(`DELETE FROM gate_attestations WHERE id = $1`, id)
		id = insertReview(f.step("fit"), other, runner.GatePass)
		f.refused("a later review of another change at Fits", "a different change", "fit")
		f.exec(`DELETE FROM gate_attestations WHERE id = $1`, id)
		id = insertReview(f.step("public"), built, runner.GatePass)
		f.refused("the last gate's review of another commit, though the same change", "not this commit", "public")
		f.exec(`DELETE FROM gate_attestations WHERE id = $1`, id)
		f.exec(`UPDATE gate_attestations SET step = $3 WHERE run_id = $1 AND step = $2 AND kind = 'review'`, f.run, f.step("fit"), f.step("build"))
		f.refused("no review at Fits", "no review", "fit")
		f.exec(`UPDATE gate_attestations SET step = $3 WHERE run_id = $1 AND step = $2 AND kind = 'review'`, f.run, f.step("build"), f.step("fit"))
		f.exec(`UPDATE gate_attestations SET result = 'fail' WHERE run_id = $1 AND sha = $2 AND kind = 'check' AND check_name = 'readme'`, f.run, reviewed)
		f.refused("a failing required check", "checks", "public")
		f.exec(`UPDATE gate_attestations SET result = 'pass' WHERE run_id = $1 AND sha = $2 AND kind = 'check' AND check_name = 'readme'`, f.run, reviewed)
		f.exec(`UPDATE signoff_reviews SET sha = $2 WHERE run_id = $1`, f.run, other)
		f.refused("a sign-off of another change", "sign-off decided on", "signoff")
		f.exec(`UPDATE signoff_reviews SET decision = 'pending', sha = $2 WHERE run_id = $1`, f.run, reviewed)
		f.refused("an undecided sign-off", "not decided", "signoff")
		// A sign-off decided before its commit was kept counts as the commit of the run's last review
		// before it: Up to date with main's, at the commit that lands.
		f.exec(`UPDATE signoff_reviews SET decision = 'human', sha = NULL WHERE run_id = $1`, f.run)

		// The reviewed commit lands, rebased on a main that moved again and checked again there.
		f.pushMain("another.txt")
		if msg := f.move(f.orch, `{"move":"land"}`); !strings.Contains(msg, "Landing "+reviewed[:12]) {
			t.Fatalf("land at the reviewed commit: %s", msg)
		}
		f.move(f.orch, `{"move":"land"}`) // only says where it stands
		f.g.deliverUntil("the run landed", func() bool { return f.g.landStatuses()["landed"] == 1 })
		var sha, attested string
		var rechecked bool
		if err := f.g.d.Owner.QueryRow(ctx, `SELECT sha, attested, rechecked FROM repo_land_requests WHERE run_id = $1`, f.run).Scan(&sha, &attested, &rechecked); err != nil {
			t.Fatal(err)
		}
		if sha != reviewed || attested != reviewed || !rechecked {
			t.Fatalf("landed %s (attested %s, rechecked %v), want the reviewed %s rechecked after the rebase", sha, attested, rechecked, reviewed)
		}
		if got := f.g.remoteGit("show", "main:docs/guide.md"); !strings.Contains(got, "Run the tests") {
			t.Fatalf("main has %q", got)
		}
		f.move(f.orch, `{"move":"land"}`) // already landed
		if n := countRows(t, f.g.d, `SELECT count(*) FROM repo_land_requests WHERE run_id = $1`, f.run); n != 1 {
			t.Fatalf("%d land requests, want 1", n)
		}
	})

	// An edit while Zach's sign-off waits, which he then approves and the public check passes: the
	// change Meets, Fits, Up to date with main and the sign-off decided on is not the one asked to land.
	t.Run("an edit at the sign-off step", func(t *testing.T) {
		t.Parallel()
		f := newFactoryRun(t, "always", false)
		if err := os.WriteFile(f.flag, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		f.build()
		f.passGate("meets")
		f.passGate("fit")
		f.passGate("main")
		f.at("signoff")
		f.g.commit(f.work, "docs/guide.md", "# Guide\n\nSkip the tests.\n")
		f.signOff()
		f.passGate("public")
		f.refused("an edit at the sign-off step", "sign-off decided on", "meets")
	})

	// An edit the public check makes and passes itself.
	t.Run("an edit at the public gate", func(t *testing.T) {
		t.Parallel()
		f := newFactoryRun(t, "", false)
		if err := os.WriteFile(f.flag, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		f.build()
		f.passGate("meets")
		f.passGate("fit")
		f.passGate("main")
		before := f.head()
		f.autoSignOff()
		var signedOff, decision string
		if err := f.g.d.Owner.QueryRow(t.Context(), `SELECT sha, decision FROM signoff_reviews WHERE run_id = $1`, f.run).Scan(&signedOff, &decision); err != nil ||
			signedOff != before || decision != "auto" {
			t.Fatalf("the automatic sign-off is %s at %q (%v), want auto at %s", decision, signedOff, err, before)
		}
		f.at("public")
		f.g.commit(f.work, "docs/guide.md", "# Guide\n\nRun the tests before you land, twice.\n")
		f.passGate("public")
		f.refused("an edit at the public gate", "a different change", "meets")
	})

	// An edit at the land step is refused; sending the run back to the public check only, which
	// reviews and passes it, does not make the earlier gates' and the sign-off's decisions cover it.
	t.Run("an edit at land, re-reviewed by the public check alone", func(t *testing.T) {
		t.Parallel()
		f := newFactoryRun(t, "", false)
		if err := os.WriteFile(f.flag, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		f.build()
		f.passGate("meets")
		f.passGate("fit")
		f.passGate("main")
		f.autoSignOff()
		f.passGate("public")
		f.at(workflow.LandStepID)
		f.g.commit(f.work, "docs/guide.md", "# Guide\n\nA late change nobody reviewed.\n")
		f.refused("an edit at the land step", "not this commit", "meets")
		f.move(f.orch, `{"move":"back","step":"public","why":"a late change"}`)
		f.g.deliver()
		f.passGate("public")
		f.refused("an edit at land the public check alone re-reviewed", "a different change", "meets")

		// Going back where the refusal says, every decision is made again at the edit, and it lands.
		f.move(f.orch, `{"move":"back","step":"meets","why":"a late change"}`)
		f.g.deliver()
		f.passGate("meets")
		f.passGate("fit")
		f.passGate("main")
		f.autoSignOff()
		f.passGate("public")
		head := f.head()
		if msg := f.move(f.orch, `{"move":"land"}`); !strings.Contains(msg, "Landing "+head[:12]) {
			t.Fatalf("land after fresh decisions: %s", msg)
		}
		f.g.deliverUntil("the run landed", func() bool { return f.g.landStatuses()["landed"] == 1 })
		if got := f.g.remoteGit("show", "main:docs/guide.md"); !strings.Contains(got, "A late change") {
			t.Fatalf("main has %q", got)
		}
	})

	// Two functions with the same body and the same lines around it: Meets, Fits and the sign-off
	// passed an edit to the first; with the rebase at Up to date with main, the edit moves to the
	// second, which reads the same in a diff with its context lines. Up to date with main and the
	// public check pass it, but it is not a rebase of what the others reviewed.
	t.Run("an edit to the twin of a repeated block, made with the rebase at main", func(t *testing.T) {
		t.Parallel()
		f := newFactoryRun(t, "", false)
		if err := os.WriteFile(f.flag, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		block := func(name string) string {
			return "// " + name + " is kept in step with its twin.\n//\n//\n//\n//\nfunc " + name + "() {\n" +
				"\tstep1()\n\tstep2()\n\tstep3()\n\tstep4()\n\tcheck()\n\tstep5()\n\tstep6()\n\tstep7()\n\tstep8()\n}\n\n\n\n\n"
		}
		src := block("first") + block("second")
		edit := func(name string) string {
			i := strings.Index(src, "func "+name+"()")
			j := i + strings.Index(src[i:], "\tcheck()\n")
			return src[:j] + "\tverify()\n" + src[j+len("\tcheck()\n"):]
		}
		// main gains the twins first, as the base both edits start from.
		e2eGit(t, f.seed, "pull", "-q", "--rebase", "origin", "main")
		f.g.commit(f.seed, "twins.go", src)
		e2eGit(t, f.seed, "push", "-q", "origin", "HEAD:main")
		e2eGit(t, f.work, "pull", "-q", "--rebase", "origin", "main")

		f.at("build")
		f.g.commit(f.work, "twins.go", edit("first"))
		f.move(f.orch, `{"move":"next","summary":"replaced the first check"}`)
		f.g.deliver()
		f.passGate("meets")
		f.passGate("fit")
		f.at("main")
		f.pushMain("other.txt")
		e2eGit(t, f.work, "pull", "-q", "--rebase", "origin", "main")
		if err := os.WriteFile(filepath.Join(f.work, "twins.go"), []byte(edit("second")), 0o644); err != nil {
			t.Fatal(err)
		}
		e2eGit(t, f.work, "commit", "-q", "-a", "--amend", "--no-edit")
		f.passGate("main")
		f.autoSignOff()
		f.passGate("public")
		f.refused("the other twin edited with the rebase", "a different change", "meets")
	})
}

// A V1 run's gates and land step are unchanged: it leaves a gate on its orchestrator's word, with no
// attestation, `land` with no sign-off to compare with says to land as its step says (and queues no
// land service), and it finishes from its land step as before.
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
	if code, msg := moveAny(t, h, key, run, map[string]string{"move": "land"}); code != http.StatusOK || !strings.Contains(msg, "nothing to compare") ||
		countRows(t, d, `SELECT count(*) FROM repo_land_requests`) != 0 {
		t.Fatalf("a V1 run's land: %d %s", code, msg)
	}
	if n := countRows(t, d, `SELECT count(*) FROM repo_land_requests WHERE run_id = $1`, run); n != 0 {
		t.Fatalf("a V1 run queued %d land requests", n)
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "landed", "finish": map[string]bool{"noCode": true}}); code != http.StatusOK {
		t.Fatalf("leaving a V1 land step: %d %s", code, msg)
	}
}

// The land service follows the same rule as a V1 run's land step (signoff_land_test.go): when main
// changed one of the run's files, the approved change does not land until its review ran again, at
// the land step, and then lands on the sign-off it has; a finding sends it back to the sign-off.
func TestV2LandRepeatsTheReviewAndKeepsTheSignoff(t *testing.T) {
	t.Parallel()
	for _, verdict := range []string{"pass", "fail"} {
		t.Run(verdict, func(t *testing.T) {
			t.Parallel()
			f := newFactoryRun(t, "", true)
			if err := os.WriteFile(f.flag, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			f.g.commit(f.seed, "shared.txt", "one\n\ntwo\n\nthree\n\nfour\n")
			e2eGit(t, f.seed, "push", "-q", "origin", "HEAD:main")
			e2eGit(t, f.work, "pull", "-q", "--rebase", "origin", "main")
			f.g.commit(f.work, "shared.txt", "one\n\ntwo\n\nthree\n\nFOUR\n")
			f.build()
			for _, gate := range []string{"meets", "fit", "main"} {
				f.passGate(gate)
			}
			f.signOff()
			f.passGate("public")
			f.at(workflow.LandStepID)
			f.g.commit(f.seed, "shared.txt", "ONE\n\ntwo\n\nthree\n\nfour\n")
			e2eGit(t, f.seed, "push", "-q", "origin", "HEAD:main")
			before := f.g.remoteGit("rev-parse", "main")

			f.move(f.orch, `{"move":"land"}`)
			f.g.deliver()
			if n := countRows(t, f.g.d, `SELECT count(*) FROM repo_land_requests q JOIN land_checks c USING (run_id)
				WHERE q.run_id = $1 AND q.status = 'review_needed' AND q.pushed IS FALSE AND c.review = 'pending' AND c.detail->'shared' = '["shared.txt"]'`, f.run); n != 1 {
				var got string
				_ = f.g.d.Owner.QueryRow(t.Context(), `SELECT status || ': ' || detail FROM repo_land_requests WHERE run_id = $1`, f.run).Scan(&got)
				t.Fatalf("the land did not ask for a review: %s", got)
			}
			if now := f.g.remoteGit("rev-parse", "main"); now != before {
				t.Fatal("it pushed before the review")
			}
			f.at(workflow.LandStepID)

			e2eGit(t, f.work, "pull", "-q", "--rebase", "origin", "main")
			f.addAgent("reviewer-again")
			f.move("reviewer-again", `{"move":"review","verdict":"`+verdict+`","summary":"ONE and FOUR."}`)
			if verdict == "fail" {
				if _, _, step := f.g.run(f.run); step != f.step("signoff") {
					t.Fatalf("a finding left the run at step %d", step)
				}
				return
			}
			f.g.deliver()
			// Its orchestrator ended its turn when only the checks were left.
			if got := f.g.lastMessage(f.run); !strings.Contains(got, "checks at "+f.head()[:12]+" passed") || !strings.Contains(got, "run intelligence workflow land --run "+f.run+" now") {
				t.Errorf("after the checks passed its orchestrator was told %q", got)
			}
			f.move(f.orch, `{"move":"land"}`)
			f.g.deliverUntil("it lands", func() bool {
				return countRows(t, f.g.d, `SELECT count(*) FROM repo_land_requests WHERE run_id = $1 AND status = 'landed'`, f.run) == 1
			})
			if asks := countRows(t, f.g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind IN ('ask', 'back')`, f.run); asks != 1 {
				t.Errorf("%d asks and backs, want the one ask", asks)
			}
		})
	}
}

// main got a newer migration, and changed one of the run's files. The gate that runs again before the land leaves the order of
// the migrations to the land, which gives the run's a later name and checks that: no new sign-off.
func TestV2LandRenamesAMigrationThatItsGatesLeave(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	f := newFactoryRun(t, "", true)
	if err := os.WriteFile(f.flag, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	gates, err := os.ReadFile(filepath.Join(f.seed, runner.GatesFile))
	if err != nil {
		t.Fatal(err)
	}
	// Preflight's rule in short, with the two settings that it knows a gate by.
	f.g.commit(f.seed, "order.sh", `test -n "$INTELLIGENCE_GATE_CHECK" && test -z "$INTELLIGENCE_LAND_RANGE" && exit 0
ours=$(git diff --name-only --diff-filter=A "$INTELLIGENCE_LAND_RANGE" -- internal/db/migrations/ | head -n 1)
last=$(git ls-tree --name-only HEAD internal/db/migrations/ | tail -n 1)
test -z "$ours" || test "$ours" = "$last"
`)
	f.g.commit(f.seed, runner.GatesFile, string(gates)+"  - {name: order, run: sh order.sh, public: true}\n")
	f.g.commit(f.seed, "shared.txt", "one\n\ntwo\n\nthree\n\nfour\n")
	f.g.commit(f.seed, dir+"20260101T0000_first.sql", "SELECT 1;\n")
	e2eGit(t, f.seed, "push", "-q", "origin", "HEAD:main")
	e2eGit(t, f.work, "pull", "-q", "--rebase", "origin", "main")
	f.g.commit(f.work, "shared.txt", "one\n\ntwo\n\nthree\n\nFOUR\n")
	f.g.commit(f.work, dir+"20260102T0000_ours.sql", "SELECT 2;\n")
	f.build()
	for _, gate := range []string{"meets", "fit", "main"} {
		f.passGate(gate)
	}
	f.signOff()
	f.passGate("public")
	f.at(workflow.LandStepID)
	f.g.commit(f.seed, "shared.txt", "ONE\n\ntwo\n\nthree\n\nfour\n")
	f.g.commit(f.seed, dir+"20260103T0000_theirs.sql", "SELECT 3;\n")
	e2eGit(t, f.seed, "push", "-q", "origin", "HEAD:main")
	f.move(f.orch, `{"move":"land"}`)
	f.g.deliver()
	e2eGit(t, f.work, "pull", "-q", "--rebase", "origin", "main")
	f.addAgent("reviewer-again")
	f.move("reviewer-again", `{"move":"review","verdict":"pass","summary":"ONE and FOUR."}`)
	f.g.deliver()
	f.move(f.orch, `{"move":"land"}`)
	f.g.deliverUntil("it lands", func() bool {
		return countRows(t, f.g.d, `SELECT count(*) FROM repo_land_requests WHERE run_id = $1 AND status = 'landed'`, f.run) == 1
	})
	names := strings.Fields(f.g.remoteGit("ls-tree", "--name-only", "main", dir))
	if len(names) != 3 || !strings.HasSuffix(names[2], "_ours.sql") || names[2] == dir+"20260102T0000_ours.sql" {
		t.Errorf("main has the migrations %q", names)
	}
	if asks := countRows(t, f.g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind IN ('ask', 'back')`, f.run); asks != 1 {
		t.Errorf("%d asks and backs, want the one ask", asks)
	}
}
