package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// What a run last said it does is not what it does now once it is queued, held for another run or
// waiting: its page and the list of runs say so, and so does workflow_run_activity.
func TestAnOldActivityIsNotShownAsCurrent(t *testing.T) {
	t.Parallel()
	g := newPausedRig(t)
	other := startRun(t, g.h, createWorkflow(t, g.h, func() workflow.Definition {
		def := workflow.Starting
		def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
		return def
	}()), "Paint the fence")
	const line = "The checker reads the change"
	g.must(map[string]any{"move": "status", "now": line})
	label := regexp.MustCompile(`class="now-label">(\w+)<`)
	shown := func(name, by, words string) {
		t.Helper()
		var got string
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT activity_superseded_by FROM workflow_run_activity WHERE run_id = $1`, g.run).Scan(&got); err != nil || got != by {
			t.Errorf("%s: activity_superseded_by is %q (%v), want %q", name, got, err, by)
		}
		page := call(t, g.h, http.MethodGet, "/workflow-runs/"+g.run, "", nil).Body.String()
		m := label.FindStringSubmatch(page)
		want := map[bool]string{true: "Now", false: "Last"}[by == ""]
		if m == nil || m[1] != want {
			t.Errorf("%s: the page heads the activity with %v, want %s", name, m, want)
		}
		for where, body := range map[string]string{"page": page, "list": call(t, g.h, http.MethodGet, "/workflows", "", nil).Body.String()} {
			if !strings.Contains(body, words+line+"</div>") {
				t.Errorf("%s: the %s does not say %q", name, where, words+line)
			}
			if by != "" && strings.Contains(body, "<div>"+line) {
				t.Errorf("%s: the %s shows the old activity as current", name, where)
			}
		}
	}
	shown("at work", "", "<div>")
	g.exec(`UPDATE workflow_runs SET status = 'queued', resume_queued_at = now(), queue_reason = 'no room' WHERE id = $1`, g.run)
	shown("queued", "queued", "<div>Queued now. Last report: ")
	g.exec(`UPDATE workflow_runs SET status = 'waiting', resume_queued_at = NULL, queue_reason = '' WHERE id = $1`, g.run)
	shown("waiting", "waiting", "<div>Waiting now. Last report: ")
	g.exec(`INSERT INTO signoff_changes (account_id, run_id, step, created_at, approved_at, hold_kind, hold_run_id, hold_state)
		SELECT account_id, id, step, now(), now(), 'lands', $2, 'waiting' FROM workflow_runs WHERE id = $1`, g.run, other)
	shown("held", "held", "<div>Held for another run now. Last report: ")
	g.exec(`UPDATE signoff_changes SET hold_state = 'released' WHERE run_id = $1`, g.run)
	g.exec(`UPDATE workflow_runs SET status = 'stalled' WHERE id = $1`, g.run)
	shown("stalled", "stalled", "<div>Stalled now. Last report: ")
	g.exec(`UPDATE workflow_runs SET status = 'running' WHERE id = $1`, g.run)
	shown("at work again", "", "<div>")

	// At work, but said long ago: marked stale as before, and no longer headed Now.
	g.exec(`UPDATE workflow_runs SET activity_updated_at = now() - interval '4 hours' WHERE id = $1`, g.run)
	page := call(t, g.h, http.MethodGet, "/workflow-runs/"+g.run, "", nil).Body.String()
	if m := label.FindStringSubmatch(page); m == nil || m[1] != "Last" || !strings.Contains(page, "Stale · Updated") {
		t.Errorf("a four hour old activity is headed %v", m)
	}
}
