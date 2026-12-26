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

// A run that waits on another names it by its title, linked, on its page and in the lists of runs. Its
// stored id stays, for the server to follow.
func TestARunThatWaitsOnAnotherNamesItByItsTitle(t *testing.T) {
	t.Parallel()
	g := newPausedRig(t)
	other := startRun(t, g.h, createWorkflow(t, g.h, workflow.Starting), "Paint the fence")
	g.exec(`UPDATE workflow_runs SET task_summary = 'Paint the *fence* & gate' WHERE id = $1`, other)
	_, _, foreign := otherAccount(t, g.h, g.d)
	g.exec(`UPDATE workflow_runs SET title = 'Secret garden', task_summary = '' WHERE id = $1`, foreign)

	pages := func() map[string]string {
		return map[string]string{
			"page": call(t, g.h, http.MethodGet, "/workflow-runs/"+g.run, "", nil).Body.String(),
			"list": call(t, g.h, http.MethodGet, "/workflows", "", nil).Body.String(),
		}
	}
	for _, tc := range []struct{ name, on, want string }{
		{"its id", other, `waiting on <a href="/workflow-runs/` + other + `">Paint the fence &amp; gate</a></span>`},
		{"its id, in capitals and with spaces", " " + strings.ToUpper(other) + " ", `waiting on <a href="/workflow-runs/` + other + `">Paint the fence &amp; gate</a></span>`},
		{"another account's run", foreign, `waiting on another run</span>`},
		{"no run", "00000000-0000-4000-8000-000000000001", `waiting on another run</span>`},
		{"a person", "Zach", `waiting on Zach</span>`},
		{"a model", "model quota", `waiting on model quota</span>`},
		{"words", "room for run 2 on <host-1>", `waiting on room for run 2 on &lt;host-1&gt;</span>`},
	} {
		g.must(map[string]any{"move": "status", "now": "Waiting for the fence", "waitingOn": tc.on})
		var stored string
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT activity_waiting_on FROM workflow_runs WHERE id = $1`, g.run).Scan(&stored); err != nil || stored != strings.TrimSpace(tc.on) {
			t.Errorf("%s: stored %q (%v)", tc.name, stored, err)
		}
		for where, body := range pages() {
			if !strings.Contains(body, tc.want) {
				t.Errorf("%s: the %s lacks %s", tc.name, where, tc.want)
			}
			if waitsOnRunID.MatchString(tc.on) && strings.Contains(body, "waiting on "+stored) {
				t.Errorf("%s: the %s shows the id", tc.name, where)
			}
			if strings.Contains(body, "Secret garden") || strings.Contains(body, foreign) {
				t.Errorf("%s: the %s shows another account's run", tc.name, where)
			}
		}
	}
	// what happened names it too
	if page := pages()["page"]; !strings.Contains(page, "waiting on “Paint the fence &amp; gate”") {
		t.Error("the run's history does not name the run it waited on")
	}

	// A sign-off's approval held for a run: the server writes "run 0a1b2c3d (its title) to land".
	g.exec(`UPDATE workflow_runs SET task_summary = 'Paint the fence' WHERE id = $1`, other)
	g.exec(`UPDATE workflow_runs SET status = 'parked_signoff' WHERE id = $1`, g.run)
	g.exec(`INSERT INTO signoff_changes (account_id, run_id, step, created_at, approved_at, hold_kind, hold_run_id, hold_state)
		SELECT account_id, id, step, now(), now(), 'lands', $2, 'waiting' FROM workflow_runs WHERE id = $1`, g.run, other)
	link := `<a href="/workflow-runs/` + other + `">Paint the fence</a> to land`
	for where, body := range pages() {
		if !strings.Contains(body, "waiting on "+link+"</span>") || !strings.Contains(body, `waiting on “Paint the fence” to land`) || strings.Contains(body, "run "+other[:8]+" (") {
			t.Errorf("the %s does not name the run that the approval is held for", where)
		}
	}
	if !strings.Contains(pages()["page"], "with a hold: it waits on "+link+",") {
		t.Error("the page's note of the hold does not link the run")
	}
}

func TestWhatARunWaitsOnInWords(t *testing.T) {
	t.Parallel()
	const id = "0a1b2c3d-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		on, id, title string
		want          runWait
		words         string
	}{
		{"Zach", "", "", runWait{Name: "Zach"}, "Zach"},
		{id, id, "Paint the fence", runWait{RunID: id, Name: "Paint the fence"}, "“Paint the fence”"},
		{id, id, "", runWait{RunID: id, Name: "another run"}, "another run"},
		{id, "", "", runWait{Name: "another run"}, "another run"},
		{"run 0a1b2c3d (Paint (all) of it) to end its watch", id, "Paint (all) of it", runWait{RunID: id, Name: "Paint (all) of it", After: " to end its watch"}, "“Paint (all) of it” to end its watch"},
		{"run 0a1b2c3d (Paint) to land", "", "", runWait{Name: "run 0a1b2c3d (Paint) to land"}, "run 0a1b2c3d (Paint) to land"},
		{"run 0a1b2c3d (Paint) to land", "ffffffff-0000-4000-8000-000000000001", "Other", runWait{Name: "run 0a1b2c3d (Paint) to land"}, "run 0a1b2c3d (Paint) to land"},
	} {
		if got := readRunWait(tc.on, tc.id, tc.title); got != tc.want || got.String() != tc.words {
			t.Errorf("%q: %+v %q, want %+v %q", tc.on, got, got, tc.want, tc.words)
		}
	}
}
