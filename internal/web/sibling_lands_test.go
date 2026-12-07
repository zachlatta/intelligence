package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	landBase   = "1111111111111111111111111111111111111111"
	landLanded = "2222222222222222222222222222222222222222"
)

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

// A branch that a sibling's land left stale goes back for a rebase before any gate's full test run:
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
	if code, msg := moveAny(t, h, key, run, map[string]any{"move": "base-check", "base": fresh}); code != http.StatusOK || !strings.Contains(msg, "full test run") || step() != 1 {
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
