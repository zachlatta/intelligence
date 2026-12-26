package db_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestRepositoryNamesAreOneForEveryWayToWriteARemote(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	const at = "@" // apart from the names around it, which would read as an email address
	const ssh = "git" + at
	for _, tc := range []struct{ host, repo, origin, want string }{
		{"host-1", "/w/app", "https://github.com/Example-Org/App.git", "example-org/app"},
		{"host-2", "/srv/app", ssh + "github.com:example-org/app.git", "example-org/app"},
		{"", "https://github.com/example-org/app", "", "example-org/app"},
		{"host-1", "/w/lib", "https://user:pass" + at + "git.example.com:8443/team/lib.git/", "git.example.com/team/lib"},
		{"host-2", "/w/lib", ssh + "git.example.com:team/lib.git", "git.example.com/team/lib"},
		{"host-2", "/w/lib", "ssh://" + ssh + "git.example.com:2222/team/lib", "git.example.com/team/lib"},
		{"host-1", "/w/Notes", "", "host-1:/w/Notes"},
		{"host-1", "/w/notes", "/srv/mirrors/notes.git", "host-1:/w/notes"},
	} {
		if got := f.text(`SELECT repository_name($1, $2, $3)`, tc.host, tc.repo, tc.origin); got != tc.want {
			t.Errorf("repository_name(%q, %q, %q) = %q, want %q", tc.host, tc.repo, tc.origin, got, tc.want)
		}
	}
}

func TestWhatARunCarriesIsReadFromItsBriefOrItsWords(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	for _, tc := range []struct{ title, summary, input, want string }{
		{"Add a dark theme", "", "Add a dark theme.\nIt says nothing about a rollback here.", ""},
		{"Add a training page", "Shows live scores", "", ""},
		{"Six changes", "", "Six changes go out together.\nCarries: release train\r\nMore.", "release train"},
		{"Undo it", "", "  CARRIES: Rollback  ", "rollback"},
		{"Undo it", "", "Carries: rollback of a week's work", ""},
		{"x", "", "Carries: live fix", "live fix"},
		{"Assemble release train 7", "", "", "release train"},
		{"x", "Roll back the new search", "", "rollback"},
		{"Revert the menu change", "", "", "rollback"},
		{"The site is down after the last deploy", "", "", "live fix"},
		{"Hotfix: sign-in", "", "", "live fix"},
	} {
		if got := f.text(`SELECT workflow_run_carries($1, $2, $3)`, tc.title, tc.summary, tc.input); got != tc.want {
			t.Errorf("a run %q, %q, %q carries %q, want %q", tc.title, tc.summary, tc.input, got, tc.want)
		}
	}
}

// Open runs began and have neither landed nor ended. The limit comes only from what the same
// repository lands: one that has landed nothing has none.
func TestARepositorysOpenRunsAgainstWhatItLands(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	const began = `repo = '/w/app', orchestrator_id = 'a'`
	land := func(id, kind, ago string) {
		t.Helper()
		f.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, text) VALUES ($1, 1, now() - $3::text::interval, $2, '')`, id, kind, ago)
	}
	want := func(what, repo, row string) {
		t.Helper()
		if got := f.text(`SELECT coalesce((SELECT concat_ws(' ', open_runs, runs_waiting_for_runs, landed_runs, coalesce(run_limit::text, 'none'), "full")
			FROM repository_open_runs WHERE repository = 'host-1:' || $1), 'no row')`, repo); got != row {
			t.Errorf("%s: open, waiting for runs, landed, limit, full = %q, want %q", what, got, row)
		}
	}
	want("nothing", "/w/app", "no row")
	f.run("at work", "running", began)
	f.run("waits for an answer", "waiting", began)
	f.run("starting", "starting", `repo = '/w/app'`)
	f.run("a start being tried again", "queued", `repo = '/w/app', start_retry_at = now()`)
	f.run("ended", "failed", began+`, finished_at = now()`)
	f.run("forgotten", "waiting", began+`, updated_at = now() - interval '4 days'`)
	f.run("not started", "waiting_dependency", `repo = '/w/app'`)
	next := f.run("new", "queued", `repo = '/w/app'`)
	f.run("waits for the new one", "running", began+`, activity_waiting_on = '`+next+`'`)
	held := f.run("signed, held for the new one", "waiting", began)
	f.exec(`INSERT INTO signoff_changes (account_id, run_id, step, created_at, approved_at, hold_kind, hold_run_id, hold_state) VALUES (1, $1, 1, now(), now(), 'lands', $2, 'waiting')`, held, next)
	want("nothing ever landed", "/w/app", "4 2 0 none f")

	for i := range 13 {
		id := f.run(fmt.Sprint("landed ", i), "succeeded", began+`, finished_at = now()`)
		land(id, "landed", "1 day")
		land(id, "landed", "1 hour")
	}
	want("13 landed in 3 days, 5 a day", "/w/app", "4 2 13 5 f")
	f.run("one more", "running", began)
	want("as many as it lands", "/w/app", "5 2 13 5 t")
	land(f.run("landed, in its watch", "running", began), "landed", "1 hour")
	land(f.run("carried by a train", "running", began), "landed_by", "1 hour")
	want("two landed that are not over", "/w/app", "5 2 15 5 t")

	for range 6 {
		f.run("elsewhere", "running", `repo = '/w/other', orchestrator_id = 'b'`)
	}
	want("another repository's landings count for it alone", "/w/other", "6 0 0 none f")
	land(f.run("landed last week", "succeeded", `repo = '/w/other', finished_at = now()`), "landed", "7 days")
	want("a slow repository still takes four", "/w/other", "6 0 0 4 t")
}

// The queue counts a repository's open runs under a host's lock, and every start of an agent's run asks:
// it must not read every run's events.
func TestOpenRunsAreCountedByIndex(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	f.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, repo, orchestrator_id, created_at, updated_at, finished_at)
		SELECT 1, $1, 1, 'host-1', 'Run', 'in', CASE WHEN i <= 200 THEN 'running' ELSE 'succeeded' END, '/w/app', 'a', now(), now(), CASE WHEN i > 200 THEN now() END
		FROM generate_series(1, 1000) i`, f.wf)
	f.exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, text)
		SELECT r.id, 1, now() - interval '1 hour', CASE WHEN k = 1 AND r.finished_at IS NOT NULL THEN 'landed' ELSE 'status' END, 'x' FROM workflow_runs r, generate_series(1, 50) k`)
	f.exec(`ANALYZE workflow_runs, workflow_run_events`)
	rows, err := f.d.Owner.Query(ctx, `EXPLAIN SELECT * FROM repository_open_runs`)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if plan := strings.Join(lines, "\n"); strings.Contains(plan, "Seq Scan on workflow_run_events") {
		t.Errorf("reads every event:\n%s", plan)
	}
}
