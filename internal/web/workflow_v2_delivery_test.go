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

// writeFile writes body at path, making its directory.
func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// landRequests is how many land requests run has.
func (g *v2Rig) landRequests(run string) int {
	g.t.Helper()
	return g.count(`SELECT count(*) FROM repo_land_requests WHERE run_id = $1`, run)
}

// refused checks that move body on run is refused with a 409 whose text has every one of want, and
// that the run is still running at step.
func (g *v2Rig) refused(run, agent, body string, step int, want ...string) string {
	g.t.Helper()
	code, msg := g.sockMove(run, agent, body)
	if code != http.StatusConflict {
		g.t.Fatalf("%s: %d %s, want a refusal", body, code, msg)
	}
	for _, w := range want {
		if !strings.Contains(msg, w) {
			g.t.Fatalf("%s: the refusal lacks %q:\n%s", body, w, msg)
		}
	}
	if status, _, at := g.run(run); status != workflow.Running || at != step {
		g.t.Fatalf("after the refused %s the run is %s at step %d, want running at step %d", body, status, at, step)
	}
	return msg
}

// accepted makes move body on run through its agent socket and fails the test unless it is taken.
func (g *v2Rig) accepted(run, agent, body string) string {
	g.t.Helper()
	code, msg := g.sockMove(run, agent, body)
	if code != http.StatusOK {
		g.t.Fatalf("%s: %d %s", body, code, msg)
	}
	return msg
}

// The delivery gap, on a disposable local server and a bare local repository: a V2 run of a
// two-step workflow (work, land) that made a new commit may not end as succeeded until the land
// service delivered that commit. Saying done before the land step, or done, next or skip at the
// land step without asking the service to land, is refused with what to do instead, and nothing
// is pushed, queued or approved by it; nor does a caller's summary claiming a push count. Once the
// service lands it (a real push to the local repository), the run finishes. An edit after a land
// needs landing again; a land the service rebased counts for the commit asked; and an unchanged
// run, a run that only caught up with main, and a run that fails or goes back end as before.
func TestV2RunEndsOnlyAfterTheLandServiceDeliveredItsWork(t *testing.T) {
	t.Parallel()
	g, runs := landRig(t, 6)
	ctx := t.Context()
	early, edit, unchanged, viaLand, gives, noReport := runs[0], runs[1], runs[2], runs[3], runs[4], runs[5]
	before := g.remoteGit("rev-parse", "main")
	sentBefore := g.count(`SELECT count(*) FROM commands WHERE kind = $1`, "run_container_land")

	// An early terminal move: a new report commit, then done at the work step.
	early.commit(t, "report", map[string]string{"report.md": "# Report\n"})
	msg := g.refused(early.id, early.orch, `{"move":"done","summary":"wrote the report"}`, 0,
		"not delivered", "intelligence workflow next --run "+early.id, "intelligence workflow land --run "+early.id)
	if strings.Contains(msg, "git push") {
		t.Fatalf("the refusal tells the run to push:\n%s", msg)
	}
	// Asking again is refused the same way, and changes nothing.
	g.refused(early.id, early.orch, `{"move":"done","summary":"wrote the report"}`, 0, "not delivered")
	if n := g.landRequests(early.id); n != 0 {
		t.Fatalf("a refused done queued %d land requests", n)
	}

	// Into the land step, then every way of leaving it without asking the service to land.
	msg = g.accepted(early.id, early.orch, `{"move":"next","summary":"wrote the report"}`)
	if !strings.Contains(msg, "intelligence workflow land --run "+early.id) {
		t.Fatalf("entering the land step: %s", msg)
	}
	g.deliver() // the move's checkpoint
	for _, body := range []string{
		`{"move":"done","summary":"done"}`,
		`{"move":"next","summary":"landed it: pushed to main"}`, // a caller's claim of a push is not evidence
		`{"move":"skip","why":"nothing to land"}`,
		// A claimed push range, which the base branch never got.
		`{"move":"next","summary":"landed","landed":{"base":"` + before + `","landed":"` + strings.Repeat("a", 40) + `","files":1}}`,
	} {
		code, msg := g.sockMove(early.id, early.orch, body)
		if code == http.StatusOK {
			t.Fatalf("%s left the land step undelivered: %s", body, msg)
		}
		if status, _, step := g.run(early.id); status != workflow.Running || step != 1 {
			t.Fatalf("after %s the run is %s at step %d", body, status, step)
		}
	}
	g.refused(early.id, early.orch, `{"move":"next"}`, 1, "not delivered", "intelligence workflow land --run "+early.id)
	if got := g.remoteGit("rev-parse", "main"); got != before {
		t.Fatalf("the refusals moved main to %s", got)
	}
	if n := g.landRequests(early.id); n != 0 {
		t.Fatalf("refused moves queued %d land requests", n)
	}
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = $1`, "run_container_land"); n != sentBefore {
		t.Fatalf("refused moves sent %d lands", n-sentBefore)
	}

	// A real local service push: the land service lands it on the bare repository, then the run ends.
	g.accepted(early.id, early.orch, `{"move":"land"}`)
	g.deliverUntil("the early run landed", func() bool { return g.landStatuses()["landed"] == 1 })
	if got := g.remoteGit("show", "main:report.md"); !strings.Contains(got, "# Report") {
		t.Fatalf("main lacks the report: %q", got)
	}
	// A tracked edit of the report after the land, never committed: HEAD is still the landed commit,
	// but the checkout holds work the land did not deliver, so the run does not claim delivery.
	// Scratch the repository's exclude file names does not count.
	writeFile(t, filepath.Join(early.work, "report.md"), "# Report\n\nA later section.\n")
	writeFile(t, filepath.Join(early.work, ".factory-scratch", "notes.md"), "scratch\n")
	writeFile(t, filepath.Join(early.work, ".git", "info", "exclude"), ".factory-scratch/\n")
	for _, body := range []string{`{"move":"next","summary":"landed"}`, `{"move":"done","summary":"landed"}`, `{"move":"skip","why":"landed"}`} {
		g.refused(early.id, early.orch, body, 1, "not delivered", "1 uncommitted change", "intelligence workflow land --run "+early.id)
	}
	e2eGit(t, early.work, "checkout", "--", "report.md")
	g.seenLive(early.id)
	g.accepted(early.id, early.orch, `{"move":"next","summary":"landed"}`)
	if status, _, _ := g.run(early.id); status != workflow.Succeeded {
		t.Fatalf("after its land the run is %s", status)
	}

	// An edit after a land: the run lands a commit, then commits again at the land step.
	edit.commit(t, "first edit", map[string]string{"edit.md": "one\n"})
	g.accepted(edit.id, edit.orch, `{"move":"next","summary":"first edit"}`)
	g.deliver()
	g.accepted(edit.id, edit.orch, `{"move":"land"}`)
	g.deliverUntil("the first edit landed", func() bool { return g.landStatuses()["landed"] == 2 })
	// Main had moved (the early run's land), so the service landed it rebased: the run's own commit
	// is not on main as it is, and the land of that very commit is the evidence.
	var sha, landed string
	if err := g.d.Owner.QueryRow(ctx, `SELECT sha, landed_sha FROM repo_land_requests WHERE run_id = $1 AND status = 'landed'`, edit.id).Scan(&sha, &landed); err != nil || sha == landed {
		t.Fatalf("the edit run's land %s landed as %s (%v), want a rebase", sha, landed, err)
	}
	edit.commit(t, "second edit", map[string]string{"edit.md": "two\n"})
	// The host cannot read the run's HEAD for a moment, after the earlier land: the earlier land is
	// no evidence for what the run has now, so the run stays, and is told to try again.
	gitDir := filepath.Join(edit.work, ".git")
	if err := os.Rename(gitDir, gitDir+"-away"); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"move":"next","summary":"landed"}`, `{"move":"done","summary":"landed"}`} {
		g.refused(edit.id, edit.orch, body, 1, "could not read this run's checkout", "again")
	}
	if err := os.Rename(gitDir+"-away", gitDir); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"move":"next","summary":"landed"}`, `{"move":"done","summary":"landed"}`, `{"move":"skip","why":"landed already"}`} {
		g.refused(edit.id, edit.orch, body, 1, "not delivered", "landed "+sha[:12], "intelligence workflow land --run "+edit.id)
	}
	g.accepted(edit.id, edit.orch, `{"move":"land"}`)
	g.deliverUntil("the second edit landed", func() bool { return g.landStatuses()["landed"] == 3 })
	if got := g.remoteGit("show", "main:edit.md"); got != "two" {
		t.Fatalf("main's edit.md is %q", got)
	}
	g.seenLive(edit.id)
	g.accepted(edit.id, edit.orch, `{"move":"next","summary":"landed both"}`)
	if status, _, _ := g.run(edit.id); status != workflow.Succeeded {
		t.Fatalf("after its second land the edit run is %s", status)
	}

	// An unmodified run ends at its work step, as before, with nothing to land.
	g.accepted(unchanged.id, unchanged.orch, `{"move":"done","summary":"nothing needed changing"}`)
	if status, _, _ := g.run(unchanged.id); status != workflow.Succeeded {
		t.Fatalf("the unchanged run is %s", status)
	}
	// One that only caught up with main (which has the other runs' lands) has nothing of its own
	// to deliver either, at the land step or past it.
	e2eGit(t, viaLand.work, "pull", "-q", "--rebase", "origin", "main")
	g.accepted(viaLand.id, viaLand.orch, `{"move":"next","summary":"nothing to change"}`)
	g.deliver()
	g.accepted(viaLand.id, viaLand.orch, `{"move":"skip","why":"nothing to land"}`)
	if status, _, _ := g.run(viaLand.id); status != workflow.Succeeded || g.landRequests(viaLand.id) != 0 {
		t.Fatalf("the caught-up run is %s with %d land requests", status, g.landRequests(viaLand.id))
	}

	// Send-back and failure stay open to a run with undelivered work.
	gives.commit(t, "half done", map[string]string{"half.md": "half\n"})
	g.accepted(gives.id, gives.orch, `{"move":"next","summary":"half"}`)
	g.deliver()
	g.accepted(gives.id, gives.orch, `{"move":"back","step":"build","why":"the report needs another section"}`)
	if status, _, step := g.run(gives.id); status != workflow.Running || step != 0 {
		t.Fatalf("after back the run is %s at step %d", status, step)
	}
	g.accepted(gives.id, gives.orch, `{"move":"fail","why":"the source data is gone"}`)
	if status, _, _ := g.run(gives.id); status != workflow.Failed {
		t.Fatalf("after fail the run is %s", status)
	}

	// A move that did not come through the run's agent socket has no HEAD from the host: even after
	// the run's own land (and with a caller's count claiming nothing is left), it shows nothing.
	noReport.commit(t, "report", map[string]string{"other.md": "other\n"})
	g.accepted(noReport.id, noReport.orch, `{"move":"next","summary":"wrote it"}`)
	g.deliver()
	g.accepted(noReport.id, noReport.orch, `{"move":"land"}`)
	g.deliverUntil("the no-report run landed", func() bool { return g.landStatuses()["landed"] == 4 })
	noReport.commit(t, "report, second version", map[string]string{"other.md": "other, second version\n"})
	for _, body := range []string{`{"move":"next","summary":"landed"}`, `{"move":"done","summary":"landed"}`} {
		// The host key and the run's agents, as workMove sends them, but no HEAD.
		rec := call(t, anon(g.h), http.MethodPost, "/api/workflow-runs/"+noReport.id+"/moves", body, map[string]string{"Authorization": "Bearer " + g.key,
			runner.AgentsHeader: runner.EncodeRunAgents([]runner.RunAgent{{ID: noReport.orch}}), runner.AheadHeader: "0", runner.UncommittedHeader: "0"})
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "could not read this run's checkout") {
			t.Fatalf("%s without the host's HEAD: %d %s", body, rec.Code, rec.Body)
		}
	}
	if status, _, step := g.run(noReport.id); status != workflow.Running || step != 1 {
		t.Fatalf("the run without the host's report is %s at step %d", status, step)
	}
	// Made again through its socket, the move has the host's report: the second version needs its
	// own land, and once the service landed it the run ends with it on main.
	g.refused(noReport.id, noReport.orch, `{"move":"next","summary":"landed"}`, 1, "not delivered", "intelligence workflow land --run "+noReport.id)
	g.accepted(noReport.id, noReport.orch, `{"move":"land"}`)
	g.deliverUntil("the second version landed", func() bool { return g.landStatuses()["landed"] == 5 })
	g.seenLive(noReport.id)
	g.accepted(noReport.id, noReport.orch, `{"move":"next","summary":"landed"}`)
	if status, _, _ := g.run(noReport.id); status != workflow.Succeeded {
		t.Fatalf("the landed run is %s", status)
	}
	if got := g.remoteGit("show", "main:other.md"); got != "other, second version" {
		t.Fatalf("main's other.md is %q", got)
	}

	// A deliberate workflow without a land step ends with its new commit once it says it stays there.
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = []workflow.Step{{ID: "build", Kind: workflow.KindStep, Title: "Write the report", Instructions: "Write {{input}}."}}
	g.deliver() // the finished runs' container removals
	run, work := g.startedRun(g.workflow("Report only", d), "a report")
	var orch string
	if err := g.d.Owner.QueryRow(ctx, `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&orch); err != nil {
		t.Fatal(err)
	}
	agents := []map[string]any{runAgent(orch, "")}
	for _, r := range runs {
		agents = append(agents, runAgent(r.orch, ""))
	}
	g.daemon.SetAgents(agents...)
	g.commit(work, "report.md", "# Kept in the run\n")
	g.refused(run, orch, `{"move":"done","summary":"wrote the report"}`, 0, "not on the base branch", "--nothing '<why>'")
	g.keepsItsWork(run)
	g.accepted(run, orch, `{"move":"done","summary":"wrote the report"}`)
	if status, _, _ := g.run(run); status != workflow.Succeeded {
		t.Fatalf("the run without a land step is %s", status)
	}
}

// An automatic move that ends a run keeps its own evidence: a risk sign-off after the land step
// approves on the checkpoint it read, which the host took. A clean checkout whose work the land
// service landed ends the run by itself; one with a tracked edit made after the land, uncommitted,
// is approved but the run stays on the step, and its orchestrator is told why and how to go on.
func TestV2AutomaticSignoffEndsARunOnlyOnItsCheckpointsEvidence(t *testing.T) {
	t.Parallel()
	g, _ := landRig(t, 0)
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Write the report", Instructions: "Write {{input}}."},
		{ID: workflow.LandStepID, Kind: workflow.KindStep, Title: "Land and deploy", Instructions: "Land it."},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign off", Instructions: "Decide."},
	}
	wf := g.workflow("Report, land, sign-off", d)
	type started struct{ id, orch, work string }
	var runs []started
	var agents []map[string]any
	for _, input := range []string{"a clean report", "an edited report", "an unchecked report"} {
		g.deliver()
		id, work := g.startedRun(wf, input)
		var orch string
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, id).Scan(&orch); err != nil {
			t.Fatal(err)
		}
		e2eGit(t, work, "pull", "-q", "--rebase", "origin", "main")
		runs = append(runs, started{id, orch, work})
		agents = append(agents, runAgent(orch, ""))
		g.daemon.SetAgents(agents...)
	}
	for i, r := range runs {
		name := []string{"clean.md", "edited.md", "unchecked.md"}[i]
		g.commit(r.work, name, "# Report\n")
		g.accepted(r.id, r.orch, `{"move":"next","summary":"wrote it"}`)
		g.deliver()
		g.accepted(r.id, r.orch, `{"move":"land"}`)
		g.deliverUntil("the run landed", func() bool { return g.landStatuses()["landed"] == i+1 })
		if i == 0 {
			g.seenLive(r.id)
		}
		g.accepted(r.id, r.orch, `{"move":"next","summary":"landed"}`) // into the sign-off; its checkpoint is queued
		if i == 1 {
			// Edited after the land, before the sign-off's checkpoint reads the checkout.
			writeFile(t, filepath.Join(r.work, name), "# Report\n\nA later section.\n")
		}
		g.deliver() // the checkpoint, and the decision it leads to
	}

	clean, edited, unchecked := runs[0], runs[1], runs[2]
	if status, _, _ := g.run(clean.id); status != workflow.Succeeded {
		t.Fatalf("the clean run is %s after its automatic sign-off", status)
	}
	if status, _, step := g.run(edited.id); status != workflow.Running || step != 2 {
		t.Fatalf("the edited run is %s at step %d, want running at its sign-off", status, step)
	}
	// One that landed and says nothing of its live check is approved and stays too.
	if status, _, step := g.run(unchecked.id); status != workflow.Running || step != 2 {
		t.Fatalf("the unchecked run is %s at step %d, want running at its sign-off", status, step)
	}
	if msg := g.lastMessageTo(unchecked.orch, "%live check%"); !strings.Contains(msg, "stays approved") || !strings.Contains(msg, "live-check --run "+unchecked.id) {
		t.Fatalf("the unchecked run's orchestrator was told:\n%s", msg)
	}
	g.seenLive(unchecked.id)
	g.accepted(unchecked.id, unchecked.orch, `{"move":"next","summary":"checked"}`)
	var decision string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT decision FROM signoff_reviews WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, edited.id).Scan(&decision); err != nil || decision != "auto" {
		t.Fatalf("the edited run's sign-off is %q (%v), want approved automatically", decision, err)
	}
	if msg := g.lastMessageTo(edited.orch, "%uncommitted%"); !strings.Contains(msg, "stays approved") || !strings.Contains(msg, "intelligence workflow next --run "+edited.id) {
		t.Fatalf("the orchestrator was told:\n%s", msg)
	}
	// Its orchestrator commits nothing more: it drops the edit, records its live check and moves on itself.
	e2eGit(t, edited.work, "checkout", "--", "edited.md")
	g.refused(edited.id, edited.orch, `{"move":"next","summary":"dropped the stray edit"}`, 2, "live check")
	g.seenLive(edited.id)
	g.accepted(edited.id, edited.orch, `{"move":"next","summary":"dropped the stray edit"}`)
	if status, _, _ := g.run(edited.id); status != workflow.Succeeded {
		t.Fatalf("the edited run is %s", status)
	}
}
