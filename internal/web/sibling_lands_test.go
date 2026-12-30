package web

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	landBase   = "1111111111111111111111111111111111111111"
	landLanded = "2222222222222222222222222222222222222222"
)

// A land wakes only a run that can use it now. A gate hears nothing of an ordinary land and is woken for renamed files,
// unless it is paused. A paused or stalled run, or one that waits on another live run, is never woken: it keeps its
// state, and the notice goes into its own history.
func TestSiblingLandDoesNotInterruptReviewOrUnrelatedWait(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	other := f.going(wf, "other")
	review := f.going(wf, "checker-parent")
	pausedReview := f.going(wf, "paused-checker-parent")
	paused := f.going(wf, "paused")
	waiter := f.going(wf, "waiter")
	stuck := f.going(wf, "stuck")
	setRun(t, f.d, review, "step=1")
	setRun(t, f.d, pausedReview, "step=1, paused_at=now(), activity_waiting_on='room on the host'")
	setRun(t, f.d, paused, "paused_at=now(), activity_waiting_on='room on the host'")
	setRun(t, f.d, waiter, "activity_waiting_on=$2", review)
	setRun(t, f.d, stuck, "status='stalled', error='inspect first'")
	land := func(landed string, renamed ...string) (told string) {
		t.Helper()
		if code, msg := moveAny(t, f.h, keyOf(t, f.h, "host-1"), other, map[string]any{"move": "landed", "landed": map[string]any{"base": landBase, "landed": landed, "files": 1, "renamed": renamed}}); code != http.StatusOK {
			t.Fatal(msg)
		}
		return needsValue[string](t, f.d, `SELECT text FROM workflow_run_events WHERE run_id = '`+other+`' AND kind = 'land_notice' ORDER BY id DESC LIMIT 1`)
	}
	history := func(landed string, want map[string]int) {
		t.Helper()
		for id, n := range want {
			if got := countRows(t, f.d, "SELECT count(*) FROM workflow_run_events WHERE run_id=$1 AND kind='land_notice' AND strpos(text,$2)>0", id, landed[:12]); got != n {
				t.Errorf("%s has %d notices of %s in history, want %d", id, got, landed[:12], n)
			}
		}
	}
	untouched := func() {
		t.Helper()
		if f.status(stuck) != workflow.Stalled || runField(t, f.h, waiter, "activity_waiting_on") != review {
			t.Error("an unrelated land resumed a run")
		}
		if n := countRows(t, f.d, "SELECT count(*) FROM workflow_runs WHERE id IN ($1,$2) AND status='running' AND paused_at IS NOT NULL AND activity_waiting_on='room on the host'", paused, pausedReview); n != 2 {
			t.Errorf("%d of 2 paused runs are still paused", n)
		}
		if n := countRows(t, f.d, "SELECT count(*) FROM workflow_runs WHERE resume_queued_at IS NOT NULL"); n != 0 {
			t.Errorf("%d runs took a place in the queue", n)
		}
	}

	recorded := func(told string, want map[string]bool) {
		t.Helper()
		for id, in := range want {
			if strings.Contains(told, id) != in {
				t.Errorf("the landing run's record names %s: %v, want %v: %q", id, !in, in, told)
			}
		}
	}

	recorded(land(landLanded), map[string]bool{review: false, pausedReview: false, paused: true, waiter: true, stuck: true})
	if n := countRows(t, f.d, "SELECT count(*) FROM commands WHERE kind='send_message'"); n != 0 {
		t.Errorf("sent %d unnecessary messages", n)
	}
	history(landLanded, map[string]int{review: 0, pausedReview: 0, paused: 1, waiter: 1, stuck: 1})
	untouched()

	moved := strings.Repeat("3", 40)
	recorded(land(moved, "a.go → b.go"), map[string]bool{review: true, pausedReview: true, paused: true, waiter: true, stuck: true})
	if n := countRows(t, f.d, "SELECT count(*) FROM commands WHERE kind='send_message'"); n != 1 || !strings.Contains(f.message("checker-parent"), "a.go → b.go") {
		t.Errorf("a rename sent %d messages, want one, to the gate at work", n)
	}
	history(moved, map[string]int{review: 0, pausedReview: 1, paused: 1, waiter: 1, stuck: 1})
	untouched()
}

func TestStalledRunStillHearsTheLandItWaitedFor(t *testing.T) {
	t.Parallel()
	f := newBurstHost(t)
	wf := fixedWorkflow(t, f.h)
	other, waiter := f.going(wf, "other"), f.going(wf, "waiter")
	setRun(t, f.d, waiter, "status='stalled', error='idle', activity_waiting_on=$2", other)
	if code, msg := moveAny(t, f.h, keyOf(t, f.h, "host-1"), other, map[string]any{"move": "landed", "landed": map[string]any{"base": landBase, "landed": landLanded, "files": 1}}); code != http.StatusOK {
		t.Fatal(msg)
	}
	if f.status(waiter) != workflow.Running || !strings.Contains(f.message("waiter"), other) {
		t.Fatal("cleared a wait without resuming its run")
	}
}

// The 2026-12-06 case, replayed for V1 runs, which push to main themselves: one run lands a
// rename on the repository while two others build on it. The landing run reports its push, and
// Intelligence tells each other live run on that repository at once, with the landed range, how
// many files changed and what was renamed, so its builder rebases now rather than at a gate. A run
// on another repository hears nothing.
func TestALandTellsTheOtherLiveRunsOnItsRepository(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wf := createWorkflow(t, h, def)
	orch := map[string]string{}
	var runs []string
	for _, name := range []string{"rename", "enrich", "redesign", "elsewhere"} {
		run := startRun(t, h, wf, "Change: "+name)
		startedOrchestrator(t, b, "orch-"+name)
		orch[run] = "orch-" + name
		runs = append(runs, run)
	}
	rename, enrich, redesign, elsewhere := runs[0], runs[1], runs[2], runs[3]
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET repo = '/w/other' WHERE id = $1`, elsewhere); err != nil {
		t.Fatal(err)
	}

	code, msg := moveAny(t, h, key, rename, map[string]any{"move": "landed", "landed": map[string]any{
		"base": landBase, "landed": landLanded, "files": 3, "renamed": []string{"pkg/growth/a.go → pkg/crm/a.go"}}})
	if code != http.StatusOK || !strings.Contains(msg, "Told 2 other live runs") {
		t.Fatalf("landed: %d %s", code, msg)
	}
	texts := func(agent string) []string {
		rows, err := d.Owner.Query(t.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1 ORDER BY created_at, id`, agent)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			out = append(out, s)
		}
		return out
	}
	for _, run := range []string{enrich, redesign} {
		got := texts(orch[run])
		if len(got) != 1 {
			t.Fatalf("%s heard %d messages, want one: %q", orch[run], len(got), got)
		}
		for _, want := range []string{"Another run landed on this repository's main", rename, landBase[:12] + ".." + landLanded[:12],
			"3 files changed", "pkg/growth/a.go → pkg/crm/a.go", "git rebase origin/main", "paseo send"} {
			if !strings.Contains(got[0], want) {
				t.Errorf("%s's message lacks %q:\n%s", orch[run], want, got[0])
			}
		}
	}
	for _, agent := range []string{orch[rename], orch[elsewhere]} {
		if got := texts(agent); len(got) != 0 {
			t.Errorf("%s was told: %q", agent, got)
		}
	}
	var notice string
	if err := d.Owner.QueryRow(t.Context(), `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'land_notice'`, rename).Scan(&notice); err != nil ||
		!strings.Contains(notice, enrich) || !strings.Contains(notice, redesign) {
		t.Fatalf("the landing run's record of whom it told: %q (%v)", notice, err)
	}

	// A malformed report is refused.
	if code, msg := moveAny(t, h, key, rename, map[string]any{"move": "landed", "landed": map[string]any{"base": "nope", "landed": landLanded}}); code != http.StatusBadRequest {
		t.Fatalf("a bad range: %d %s", code, msg)
	}
}

// Only a run at a work step hears of a land that renamed nothing: a gate checks the base itself, and each notice is a
// turn of an orchestrator's model. One that waits on the landing run hears of it wherever it is.
func TestALandTellsOnlyRunsThatCanUseIt(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wf := createWorkflow(t, h, def)
	lands := startRun(t, h, wf, "Change: menu")
	startedOrchestrator(t, b, "orch-lands")
	at := map[string]string{}
	for _, step := range append(slices.Clone(workflow.Starting.Steps), workflow.Step{ID: "waits on it"}) {
		if step.ID == workflow.LandStepID {
			continue
		}
		run := startRun(t, h, wf, "Change: "+step.ID)
		startedOrchestrator(t, b, "orch-"+step.ID)
		at[step.ID] = run
		i := slices.IndexFunc(workflow.Starting.Steps, func(s workflow.Step) bool { return s.ID == step.ID })
		if i < 0 {
			ownerExec(t, d, `UPDATE workflow_runs SET step = 1, activity_waiting_on = $2 WHERE id = $1`, run, lands)
			continue
		}
		ownerExec(t, d, `UPDATE workflow_runs SET step = $2 WHERE id = $1`, run, i)
	}
	report := func(landed string, renamed ...string) string {
		t.Helper()
		if code, msg := moveAny(t, h, key, lands, map[string]any{"move": "landed", "landed": map[string]any{"base": landBase, "landed": landed, "files": 3, "renamed": renamed}}); code != http.StatusOK {
			t.Fatalf("landed: %d %s", code, msg)
		}
		return needsValue[string](t, d, `SELECT text FROM workflow_run_events WHERE run_id = '`+lands+`' AND kind = 'land_notice' ORDER BY id DESC LIMIT 1`)
	}
	told := report(landLanded)
	for id, run := range at {
		i := slices.IndexFunc(workflow.Starting.Steps, func(s workflow.Step) bool { return s.ID == id })
		want := i < 0 || workflow.Starting.Steps[i].Kind == workflow.KindStep && id != "main"
		if got := strings.Contains(told, run); got != want {
			t.Errorf("the run at %q was told: %v, want %v", id, got, want)
		}
	}
	told = report(strings.Repeat("3", 40), "a.go → b.go")
	for id, run := range at {
		if !strings.Contains(told, run) {
			t.Errorf("the run at %q was not told of a rename", id)
		}
	}
}

// A branch that a sibling's land left stale goes back for a rebase before any gate's diff tests:
// next into Meets the request is refused, and Meets' checker's base-check, which comes before its
// test run, sends the run back to Do the work at once and tells its orchestrator. A fresh branch
// goes on.
func TestAStaleBranchGoesBackForARebaseBeforeTheGateRunsTests(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "Interaction-driven enrichment")
	startedOrchestrator(t, b, "orch-enrich")
	step := func() float64 { return readRun(t, h, run)["step"].(float64) }

	stale := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 1,
		Renamed: []string{"pkg/growth/warehouse.go → pkg/crm/warehouse.go"}, Stale: true,
		Detail: "111111111111 is 1 commit behind origin/main (222222222222): origin/main renamed or moved paths it changes: pkg/growth/warehouse.go → pkg/crm/warehouse.go. Rebase it on origin/main now."}
	fresh := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 2}

	code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "built", "base": stale})
	if code != http.StatusConflict || !strings.Contains(msg, "pkg/growth/warehouse.go → pkg/crm/warehouse.go") || !strings.Contains(msg, "Rebase") || step() != 0 {
		t.Fatalf("next into Meets on a stale branch: %d %s (step %v)", code, msg, step())
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "rebased", "base": fresh}); code != http.StatusOK || step() != 1 {
		t.Fatalf("next into Meets on a fresh branch: %d %s", code, msg)
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "base-check", "base": fresh}); code != http.StatusOK || !strings.Contains(msg, "diff tests") || step() != 1 {
		t.Fatalf("a fresh base-check: %d %s (step %v)", code, msg, step())
	}

	// main moves under the gate: its checker checks the base before running the tests.
	code, msg = moveAny(t, h, key, run, map[string]any{"move": "base-check", "base": stale})
	if code != http.StatusOK || !strings.Contains(msg, "Sent back to step 1 (Do the work)") || !strings.Contains(msg, "do not run the tests") {
		t.Fatalf("a stale base-check at Meets: %d %s", code, msg)
	}
	if step() != 0 {
		t.Fatalf("the run is at step %v, want back at Do the work", step())
	}
	var told string
	if err := d.Owner.QueryRow(t.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'agentId' = 'orch-enrich'
		ORDER BY created_at DESC LIMIT 1`).Scan(&told); err != nil || !strings.Contains(told, "pkg/growth/warehouse.go → pkg/crm/warehouse.go") || !strings.Contains(told, "rebase") {
		t.Fatalf("the orchestrator was not told: %q (%v)", told, err)
	}
	var checks, backs int
	_ = d.Owner.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE kind = 'base_check'), count(*) FILTER (WHERE kind = 'back' AND text LIKE '%crm/warehouse.go%')
		FROM workflow_run_events WHERE run_id = $1`, run).Scan(&checks, &backs)
	if checks != 2 || backs != 1 {
		t.Fatalf("%d base_check events and %d back events, want 2 and 1", checks, backs)
	}

	// From Meets into Fits, a stale branch goes back too; from Fits into Up to date with main, whose
	// work is the rebase, it goes on.
	setStep := func(i int) {
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET step = $2 WHERE id = $1`, run, i); err != nil {
			t.Fatal(err)
		}
	}
	setStep(1)
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "meets it", "base": stale}); code != http.StatusOK ||
		!strings.Contains(msg, "Sent back to step 1") || step() != 0 {
		t.Fatalf("next from Meets into Fits on a stale branch: %d %s (step %v)", code, msg, step())
	}
	setStep(2)
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "fits", "base": stale}); code != http.StatusOK || step() != 3 {
		t.Fatalf("next from Fits into Up to date with main on a stale branch: %d %s (step %v)", code, msg, step())
	}

	// At Up to date with main, rebasing is the work: a stale base-check moves nothing.
	setStep(3)
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "base-check", "base": stale}); code != http.StatusOK || step() != 3 || !strings.Contains(msg, "Rebase") {
		t.Fatalf("a stale base-check at Up to date with main: %d %s (step %v)", code, msg, step())
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "base-check"}); code != http.StatusBadRequest {
		t.Fatalf("a base-check with no result: %d %s", code, msg)
	}
}

// The 2026-12-07 case: a busy repository, where a sibling lands a conflicting change between the
// build and the second gate. Sending the run back to rebase there is thrown away (main moves again
// before the run reaches Up to date with main), so the gates before the rebase step review the
// stale branch as it is, against its merge base, and skip the diff tests; Up to date with main
// rebases once. The run never goes back to Do the work.
func TestAStaleBranchIsReviewedAsItIsAndRebasesOnceAtUpToDateWithMain(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "Busy repository")
	startedOrchestrator(t, b, "orch-busy")
	step := func() float64 { return readRun(t, h, run)["step"].(float64) }

	fresh := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 1}
	conflicting := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 3,
		Conflicts: []string{"internal/web/app.go"}, Stale: true,
		Detail: "111111111111 is 3 commits behind origin/main (222222222222): merging it with origin/main conflicts in internal/web/app.go. Rebase it on origin/main now."}

	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "built", "base": fresh}); code != http.StatusOK || step() != 1 {
		t.Fatalf("next into Meets: %d %s", code, msg)
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "meets it", "base": fresh}); code != http.StatusOK || step() != 2 {
		t.Fatalf("next into Fits: %d %s", code, msg)
	}

	// A sibling lands a conflicting change: Fits' checker checks the base and reviews it as it is.
	code, msg := moveAny(t, h, key, run, map[string]any{"move": "base-check", "base": conflicting})
	if code != http.StatusOK || step() != 2 {
		t.Fatalf("a conflicting base-check at Fits: %d %s (step %v)", code, msg, step())
	}
	for _, want := range []string{"git diff $(git merge-base HEAD origin/main)", "skip the diff tests", "step 4 (Up to date with main)", "internal/web/app.go"} {
		if !strings.Contains(msg, want) {
			t.Errorf("Fits' base-check lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "Sent back") {
		t.Errorf("Fits' base-check sent the run back:\n%s", msg)
	}

	// Fits passes on content; next into Up to date with main, whose work is the rebase, goes on.
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "fits", "base": conflicting}); code != http.StatusOK || step() != 3 {
		t.Fatalf("next into Up to date with main: %d %s (step %v)", code, msg, step())
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "base-check", "base": conflicting}); code != http.StatusOK || step() != 3 {
		t.Fatalf("a stale base-check at Up to date with main: %d %s (step %v)", code, msg, step())
	}
	var checks, backs int
	_ = d.Owner.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE kind = 'base_check' AND step = 2 AND text LIKE 'Stale, reviewed as it is:%skips the diff tests; step 4 (Up to date with main) rebases it once.'),
		count(*) FILTER (WHERE kind = 'back') FROM workflow_run_events WHERE run_id = $1`, run).Scan(&checks, &backs)
	if checks != 1 || backs != 0 {
		t.Fatalf("%d stale base_check events at Fits and %d back events, want 1 and 0", checks, backs)
	}
}

// next into a gate before the rebase step on a branch that only conflicts or is far behind goes
// on, records the check, and tells the gate to review it as it is.
func TestNextIntoAGateOnAStaleBranchGoesOnWhenALaterStepRebases(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "Far behind")
	startedOrchestrator(t, b, "orch-behind")
	step := func() float64 { return readRun(t, h, run)["step"].(float64) }

	behind := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 41, Stale: true,
		Detail: "111111111111 is 41 commits behind origin/main (222222222222): more than 30 commits. Rebase it on origin/main now."}
	code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "built", "base": behind})
	if code != http.StatusOK || step() != 1 || !strings.Contains(msg, "git merge-base HEAD origin/main") || !strings.Contains(msg, "41 commits behind") {
		t.Fatalf("next into Meets on a far-behind branch: %d %s (step %v)", code, msg, step())
	}
	var checks int
	_ = d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'base_check' AND step = 1 AND text LIKE 'Stale%'`, run).Scan(&checks)
	if checks != 1 {
		t.Fatalf("%d base_check events at Meets, want 1", checks)
	}
	// From Meets into Fits, the same.
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "meets it", "base": behind}); code != http.StatusOK || step() != 2 {
		t.Fatalf("next into Fits on a far-behind branch: %d %s (step %v)", code, msg, step())
	}
}

// A renamed or moved path the branch changes changes what the gate reviews: that branch still goes
// back for a rebase, at every gate before the rebase step.
func TestAStaleBranchThatChangesARenamedPathStillGoesBack(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "Renamed under it")
	startedOrchestrator(t, b, "orch-renamed")
	step := func() float64 { return readRun(t, h, run)["step"].(float64) }
	setStep := func(i int) {
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET step = $2 WHERE id = $1`, run, i); err != nil {
			t.Fatal(err)
		}
	}
	renamed := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 2,
		Conflicts: []string{"pkg/growth/warehouse.go"}, Renamed: []string{"pkg/growth/warehouse.go → pkg/crm/warehouse.go"}, Stale: true,
		Detail: "111111111111 is 2 commits behind origin/main (222222222222): origin/main renamed or moved paths it changes: pkg/growth/warehouse.go → pkg/crm/warehouse.go. Rebase it on origin/main now."}

	setStep(2)
	code, msg := moveAny(t, h, key, run, map[string]any{"move": "base-check", "base": renamed})
	if code != http.StatusOK || step() != 0 || !strings.Contains(msg, "Sent back to step 1 (Do the work)") || !strings.Contains(msg, "do not run the tests") {
		t.Fatalf("a renamed base-check at Fits: %d %s (step %v)", code, msg, step())
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "built", "base": renamed}); code != http.StatusConflict || step() != 0 {
		t.Fatalf("next into Meets on a renamed branch: %d %s (step %v)", code, msg, step())
	}
}

// When a gate that reviewed a stale branch as it is blocks on content anyway, its back carries the
// rebase too: one trip to the build step, not two. A back after a fresh check carries none.
func TestABackFromAGateThatReviewedAStaleBranchCarriesTheRebase(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "Blocked on content")
	startedOrchestrator(t, b, "orch-blocked")
	step := func() float64 { return readRun(t, h, run)["step"].(float64) }

	fresh := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 1}
	conflicting := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 3,
		Conflicts: []string{"internal/web/app.go"}, Stale: true,
		Detail: "111111111111 is 3 commits behind origin/main (222222222222): merging it with origin/main conflicts in internal/web/app.go. Rebase it on origin/main now."}

	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "built", "base": fresh}); code != http.StatusOK || step() != 1 {
		t.Fatalf("next into Meets: %d %s", code, msg)
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "base-check", "base": conflicting}); code != http.StatusOK || step() != 1 {
		t.Fatalf("a conflicting base-check at Meets: %d %s", code, msg)
	}
	code, msg := moveAny(t, h, key, run, map[string]any{"move": "back", "step": "build", "why": "It misses the export button."})
	if code != http.StatusOK || step() != 0 {
		t.Fatalf("back from Meets: %d %s", code, msg)
	}
	for _, want := range []string{"It misses the export button.", "git rebase origin/main", "internal/web/app.go"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the back lacks %q:\n%s", want, msg)
		}
	}
	var text string
	if err := d.Owner.QueryRow(t.Context(), `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'back' ORDER BY id DESC LIMIT 1`, run).Scan(&text); err != nil ||
		!strings.Contains(text, "git rebase origin/main") {
		t.Fatalf("the back event lacks the rebase: %q (%v)", text, err)
	}

	// Rebased and fixed: a fresh check at Meets, then a back on content carries no rebase.
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "rebased and fixed", "base": fresh}); code != http.StatusOK || step() != 1 {
		t.Fatalf("next into Meets again: %d %s", code, msg)
	}
	code, msg = moveAny(t, h, key, run, map[string]any{"move": "back", "step": "build", "why": "Still no export button."})
	if code != http.StatusOK || strings.Contains(msg, "git rebase origin/main") {
		t.Fatalf("a back after a fresh entry carried a rebase: %d %s", code, msg)
	}
}

// A back from a gate that reviewed a stale branch as it is to an earlier gate carries no rebase:
// that gate's checker cannot rebase, and checks the base itself before its own review.
func TestABackToAnEarlierGateCarriesNoRebase(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "Back to Meets")
	startedOrchestrator(t, b, "orch-back-gate")
	step := func() float64 { return readRun(t, h, run)["step"].(float64) }

	fresh := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 1}
	conflicting := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 3,
		Conflicts: []string{"internal/web/app.go"}, Stale: true,
		Detail: "111111111111 is 3 commits behind origin/main (222222222222): merging it with origin/main conflicts in internal/web/app.go. Rebase it on origin/main now."}

	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "built", "base": fresh}); code != http.StatusOK || step() != 1 {
		t.Fatalf("next into Meets: %d %s", code, msg)
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "meets it", "base": conflicting}); code != http.StatusOK || step() != 2 {
		t.Fatalf("next into Fits on a conflicting branch: %d %s (step %v)", code, msg, step())
	}
	code, msg := moveAny(t, h, key, run, map[string]any{"move": "back", "step": "meets", "why": "Meets missed the export button."})
	if code != http.StatusOK || step() != 1 || strings.Contains(msg, "Rebase in the same trip") {
		t.Fatalf("a back from Fits to Meets carried a rebase: %d %s (step %v)", code, msg, step())
	}
}

// A workflow with no step that rebases on main keeps sending a stale branch back from its gates.
func TestAWorkflowWithNoRebaseStepStillSendsAStaleBranchBack(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	var steps []workflow.Step
	for _, s := range def.Steps {
		if s.ID == "build" || s.ID == "meets" || s.ID == "fit" {
			steps = append(steps, s)
		}
	}
	def.Steps = steps
	run := startRun(t, h, createWorkflow(t, h, def), "No rebase step")
	startedOrchestrator(t, b, "orch-norebase")
	step := func() float64 { return readRun(t, h, run)["step"].(float64) }

	fresh := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 1}
	conflicting := &runner.BaseCheck{Head: landBase, Base: landLanded, BaseRef: "origin/main", Behind: 3,
		Conflicts: []string{"internal/web/app.go"}, Stale: true,
		Detail: "111111111111 is 3 commits behind origin/main (222222222222): merging it with origin/main conflicts in internal/web/app.go. Rebase it on origin/main now."}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "built", "base": conflicting}); code != http.StatusConflict || step() != 0 {
		t.Fatalf("next into Meets on a stale branch with no rebase step: %d %s (step %v)", code, msg, step())
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "next", "summary": "built", "base": fresh}); code != http.StatusOK || step() != 1 {
		t.Fatalf("next into Meets: %d %s", code, msg)
	}
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "base-check", "base": conflicting}); code != http.StatusOK || step() != 0 ||
		!strings.Contains(msg, "Sent back to step 1") {
		t.Fatalf("a stale base-check with no rebase step: %d %s (step %v)", code, msg, step())
	}
}

// The 2026-12-08 case: run A, at its land step, asks Zach whether to fix an unrelated failing
// image build; run B fixes it and lands. A's ask was resolved by the landing, so A is told at
// once: its parked orchestrator wakes with the notice, which says to check whether the ask is
// still needed and, if not, to go on, or else to ask again. A run at its land step with no
// open ask is still not told (it rebases as it lands).
func TestALandTellsALandStepRunWaitingOnAnOpenAsk(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wf := createWorkflow(t, h, def)
	land := def.Index(workflow.LandStepID)
	orch := map[string]string{}
	var runs []string
	for _, name := range []string{"asking", "landing", "fixer"} {
		run := startRun(t, h, wf, "Change: "+name)
		startedOrchestrator(t, b, "orch-"+name)
		orch[run] = "orch-" + name
		runs = append(runs, run)
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET step = $2 WHERE id = $1`, run, land); err != nil {
			t.Fatal(err)
		}
	}
	asking, landing, fixer := runs[0], runs[1], runs[2]
	if code, msg := moveAny(t, h, key, asking, map[string]any{"move": "ask", "note": "Every image build fails on an unrelated test. Fix it in this run?"}); code != http.StatusOK {
		t.Fatalf("ask: %d %s", code, msg)
	}
	if s := readRun(t, h, asking)["status"]; s != workflow.Waiting {
		t.Fatalf("the asking run is %v, want waiting", s)
	}

	code, msg := moveAny(t, h, key, fixer, map[string]any{"move": "landed", "landed": map[string]any{"base": landBase, "landed": landLanded, "files": 1}})
	if code != http.StatusOK || !strings.Contains(msg, "Told 1 other live run") {
		t.Fatalf("landed: %d %s", code, msg)
	}
	texts := func(agent string) []string {
		rows, err := d.Owner.Query(t.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1 ORDER BY created_at, id`, agent)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			out = append(out, s)
		}
		return out
	}
	got := texts(orch[asking])
	if len(got) != 1 {
		t.Fatalf("the asking run's orchestrator heard %d messages, want one: %q", len(got), got)
	}
	for _, want := range []string{"Another run landed on this repository's main", fixer, landBase[:12] + ".." + landLanded[:12],
		"open ask", "still needed", "no longer shows to Zach", "go on", "ask again"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("the asking run's message lacks %q:\n%s", want, got[0])
		}
	}
	// Woken, the ask is already over: there is nothing to withdraw (withdraw is for proposals).
	if strings.Contains(got[0], "withdraw") {
		t.Errorf("the asking run's message says to withdraw an ask that is already over:\n%s", got[0])
	}
	if got := texts(orch[landing]); len(got) != 0 {
		t.Errorf("a land-step run with no open ask was told: %q", got)
	}
	var messages int
	_ = d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'message'`, asking).Scan(&messages)
	if messages != 1 {
		t.Errorf("%d message events on the asking run, want 1", messages)
	}
	var notice string
	if err := d.Owner.QueryRow(t.Context(), `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'land_notice'`, fixer).Scan(&notice); err != nil ||
		!strings.Contains(notice, asking) || strings.Contains(notice, landing) {
		t.Fatalf("the landing run's record of whom it told: %q (%v)", notice, err)
	}
	// Woken, the orchestrator goes on, or asks again.
	if s := readRun(t, h, asking)["status"]; s != workflow.Running {
		t.Fatalf("the asking run is %v after the notice, want running", s)
	}
}

// A land cannot give what only Zach can: a land-step run waiting on an ask for a secret, or on an
// ask made ahead for the land step (--for-step), is not woken. It stays waiting with its ask and
// secret fields intact, and the notice waits for his reply with it.
func TestALandDoesNotWakeARunWaitingOnASecretOrAnAskAhead(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wf := createWorkflow(t, h, def)
	land := def.Index(workflow.LandStepID)
	setStep := func(run string, i int) {
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET step = $2 WHERE id = $1`, run, i); err != nil {
			t.Fatal(err)
		}
	}
	var runs []string
	for _, name := range []string{"secret", "ahead", "plain-ahead", "fixer"} {
		run := startRun(t, h, wf, "Change: "+name)
		startedOrchestrator(t, b, "orch-"+name)
		runs = append(runs, run)
	}
	secret, ahead, plainAhead, fixer := runs[0], runs[1], runs[2], runs[3]

	setStep(secret, land)
	if code, msg := moveAny(t, h, key, secret, map[string]any{"move": "ask", "note": "Publishing needs an npm token.",
		"secrets": []map[string]any{{"name": "NPM_TOKEN", "purpose": "publish the package"}}}); code != http.StatusOK {
		t.Fatalf("ask with a secret: %d %s", code, msg)
	}
	// Asked ahead for the land step, then reached it unanswered: the run waits on it there.
	setStep(ahead, land-1)
	if code, msg := moveAny(t, h, key, ahead, map[string]any{"move": "ask", "forStep": workflow.LandStepID, "note": "Landing needs a deploy key.",
		"secrets": []map[string]any{{"name": "DEPLOY_KEY", "purpose": "deploy"}}}); code != http.StatusOK {
		t.Fatalf("ask ahead: %d %s", code, msg)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET step = $2, status = $3 WHERE id = $1`, ahead, land, workflow.Waiting); err != nil {
		t.Fatal(err)
	}
	// The same with no secret: the ask ahead alone keeps it waiting on Zach.
	setStep(plainAhead, land-1)
	if code, msg := moveAny(t, h, key, plainAhead, map[string]any{"move": "ask", "forStep": workflow.LandStepID, "note": "Land this before Friday's demo?"}); code != http.StatusOK {
		t.Fatalf("ask ahead with no secret: %d %s", code, msg)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET step = $2, status = $3 WHERE id = $1`, plainAhead, land, workflow.Waiting); err != nil {
		t.Fatal(err)
	}

	if code, msg := moveAny(t, h, key, fixer, map[string]any{"move": "landed", "landed": map[string]any{"base": landBase, "landed": landLanded, "files": 1}}); code != http.StatusOK {
		t.Fatalf("landed: %d %s", code, msg)
	}
	for run, wantSecrets := range map[string]int{secret: 1, ahead: 1, plainAhead: 0} {
		if s := readRun(t, h, run)["status"]; s != workflow.Waiting {
			t.Errorf("run %s is %v after a sibling landed, want still waiting", run, s)
		}
		var pending int
		_ = d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending'`, run).Scan(&pending)
		if pending != wantSecrets {
			t.Errorf("run %s has %d pending secret requests, want %d", run, pending, wantSecrets)
		}
		var resume string
		_ = d.Owner.QueryRow(t.Context(), `SELECT resume_prompt FROM workflow_runs WHERE id = $1`, run).Scan(&resume)
		if !strings.Contains(resume, "Another run landed on this repository's main") || strings.Contains(resume, "woke you") {
			t.Errorf("run %s's notice waiting for the reply: %q", run, resume)
		}
	}
}
