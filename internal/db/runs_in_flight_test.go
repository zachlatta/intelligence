package db_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// flight is a database with a workflow, for tests of the view workflow_runs_in_flight.
type flight struct {
	t  *testing.T
	d  dbtest.DB
	wf string
	n  int
}

func newFlight(t *testing.T) *flight {
	t.Helper()
	return flightOn(t, dbtest.New(t))
}

func flightOn(t *testing.T, d dbtest.DB) *flight {
	t.Helper()
	f := &flight{t: t, d: d}
	f.exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'owner', 'x', 'flight_reader') ON CONFLICT (id) DO NOTHING`)
	f.exec(`INSERT INTO hosts (name, last_seen) VALUES ('host-1', now())`)
	f.wf = f.text(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'Garden task', 1, now(), now()) RETURNING id::text`)
	f.exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, 1,
		'{"steps": [{"id": "build", "title": "Do the work", "kind": "step"}, {"id": "signoff", "title": "Sign-off", "kind": "signoff"}, {"id": "land", "title": "Land it", "kind": "step"}]}', now())`, f.wf)
	return f
}

func (f *flight) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.d.Owner.Exec(ctx, sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *flight) text(sql string, args ...any) (s string) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return s
}

// run is a new run with an easily read id (00000001-…), its status and any other columns set.
func (f *flight) run(name, status, set string) string {
	f.t.Helper()
	f.n++
	id := fmt.Sprintf("%08d-0000-4000-8000-000000000000", f.n)
	f.exec(`INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, task_summary, input, status, current_activity, activity_updated_at, created_at, updated_at)
		VALUES ($1, 1, $2, 1, 'host-1', 'Repo: garden', $3, 'the brief', $4, 'Digs', now() - interval '5 minutes', now(), now())`, id, f.wf, name, status)
	if set != "" {
		f.exec(`UPDATE workflow_runs SET `+set+` WHERE id = $1`, id)
	}
	return id
}

func (f *flight) held(id, by, kind string) {
	f.t.Helper()
	f.exec(`INSERT INTO signoff_changes (account_id, run_id, step, created_at, approved_at, hold_kind, hold_run_id, hold_state) VALUES (1, $1, 1, now(), now(), $3, $2, 'waiting')`, id, by, kind)
}

// row is what the view says of run id, its values joined with |.
func (f *flight) row(id, columns string) string {
	f.t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_runs_in_flight WHERE run_id = $1`, id).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	if n != 1 {
		return fmt.Sprintf("%d rows", n)
	}
	got := f.text(`SELECT concat_ws('|', `+columns+`) FROM workflow_runs_in_flight WHERE run_id = $1`, id)
	// concat_ws writes a boolean as t or f; the last value of a row is often one.
	if s, ok := strings.CutSuffix(got, "|t"); ok {
		return s + "|true"
	}
	if s, ok := strings.CutSuffix(got, "|f"); ok {
		return s + "|false"
	}
	return got
}

// Each open run is in one of five states, with what it waits on, read from what the server records
// and never from the words of its status.
func TestRunsInFlightStates(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	other := f.run("Paint the fence", "running", "")
	for _, tc := range []struct{ name, status, set, want string }{
		{"at work", "running", "", "moving||false"},
		{"at work, and only its words say paused", "running", "current_activity = 'Paused for room'", "moving||false"},
		{"starting", "starting", "", "moving||false"},
		{"finding its project", "finding_project", "", "moving||false"},
		{"at its sign-off step, before it asks", "running", "step = 1, activity_waiting_on = 'Zach'", "moving||false"},
		{"paused", "running", "paused_at = now()", "paused||false"},
		{"paused for another run", "running", "paused_at = now(), activity_waiting_on = '" + other + "'", "paused|run 00000001 (Paint the fence)|false"},
		{"queued", "queued", "queue_reason = 'no room on host-1'", "queued|no room on host-1|false"},
		{"queued, with no reason yet", "queued", "", "queued|room on host-1|false"},
		{"queued after its answer", "queued", "step = 1, resume_queued_at = now(), queue_reason = 'no room on host-1'", "queued|no room on host-1|false"},
		{"a start retry in the queue", "starting", "start_retry_queued = true, start_retry_at = now()", "queued|room on host-1|false"},
		{"asking the owner", "waiting", "note = 'Which colour?'", "waiting|Zach|true"},
		{"parked for its sign-off", "parked_signoff", "step = 1", "waiting|Zach|true"},
		{"waiting on another run", "running", "activity_waiting_on = '" + strings.ToUpper(other) + "'", "waiting|run 00000001 (Paint the fence)|false"},
		{"waiting on someone", "running", "activity_waiting_on = 'the seed shop'", "waiting|the seed shop|false"},
		{"waiting on a model", "running", "step = 1, activity_waiting_on = 'model quota'", "waiting|model quota|false"},
		{"waiting on a login", "waiting_quota", "", "waiting|model quota|false"},
		{"waiting on the gateway", "waiting_gateway", "", "waiting|the model gateway|false"},
		{"over its budget", "waiting_budget", "", "waiting|its token budget|false"},
		{"its host is away", "starting", "start_retry_at = now(), reconnect_wait_due_at = now()", "waiting|host-1 to reconnect|false"},
		{"between start tries", "starting", "start_retry_at = now()", "waiting|its next try to start|false"},
		{"stalled", "stalled", "", "stalled||false"},
	} {
		id := f.run(tc.name, tc.status, tc.set)
		if got := f.row(id, "state, waits_on, needs_owner"); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	for _, status := range []string{"succeeded", "failed", "canceled"} {
		if got := f.row(f.run(status, status, "finished_at = now()"), "state"); got != "0 rows" {
			t.Errorf("a run that %s is in flight: %s", status, got)
		}
	}
	// The run it waited on is over: it no longer waits on it.
	f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, other)
	if got := f.text(`SELECT string_agg(name || ' ' || state || ' ' || waits_on, ', ' ORDER BY run_id) FROM workflow_runs_in_flight WHERE name LIKE '%another run'`); got != "paused for another run paused , waiting on another run moving " {
		t.Errorf("after the other run: %s", got)
	}
}

// Three runs, each approved and held for the next: one query says what each waits on and that the
// last one is at the head, and what that one waits on.
func TestRunsInFlightShowsTheHeadOfAHoldChain(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	first := f.run("Lay the path", "waiting", "step = 1")
	second := f.run("Paint the fence", "waiting", "step = 1")
	third := f.run("Water the seedlings", "running", "step = 2, paused_at = now()")
	f.held(first, second, "lands")
	f.held(second, third, "watch")
	const head = "run 00000003 (Water the seedlings): paused"
	for _, tc := range []struct{ id, want string }{
		{first, "waiting|run 00000002 (Paint the fence) to land|{" + second + "}|" + head + "|{" + third + "}|0|false"},
		{second, "waiting|run 00000003 (Water the seedlings) to end its watch|{" + third + "}|" + head + "|{" + third + "}|1|false"},
		{third, "paused||{}||{}|2|false"},
	} {
		if got := f.row(tc.id, "state, waits_on, waits_on_run_ids, head, head_run_ids, runs_behind, needs_owner"); got != tc.want {
			t.Errorf("%s:\n got  %s\n want %s", tc.id[:8], got, tc.want)
		}
	}
	// The head asks: everything behind it waits on the owner's answer to that one run.
	f.exec(`UPDATE workflow_runs SET step = 0, status = 'waiting' WHERE id = $1`, third)
	if got := f.row(first, "head, needs_owner"); got != "run 00000003 (Water the seedlings): waiting on Zach|false" {
		t.Errorf("behind a run that asks: %s", got)
	}
	if got := f.text(`SELECT name FROM workflow_runs_in_flight WHERE head_run_ids = '{}' AND runs_behind > 0`); got != "Water the seedlings" {
		t.Errorf("the run at the head is %q", got)
	}
}

// The chain also goes through dependencies and what a run says it waits on, forks, and ends when
// runs wait on each other.
func TestRunsInFlightFollowsEveryKindOfWait(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	dig := f.run("Dig the bed", "running", "")
	buy := f.run("Buy the seeds", "waiting", "")
	sow := f.run("Sow the seeds", "waiting_dependency", "")
	net := f.run("Hang the net", "running", "activity_waiting_on = '"+sow+"'")
	f.exec(`INSERT INTO workflow_run_dependencies (account_id, run_id, depends_on_run_id) VALUES (1, $1, $2), (1, $1, $3)`, sow, dig, buy)
	if got, want := f.row(sow, "state, waits_on"), "waiting|run 00000001 (Dig the bed) to succeed; run 00000002 (Buy the seeds) to succeed"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if got, want := f.row(net, "waits_on, head"), "run 00000003 (Sow the seeds)|run 00000001 (Dig the bed): moving; run 00000002 (Buy the seeds): waiting on Zach"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	// A satisfied or overridden dependency is over; a failed one stops the run until a person acts.
	f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, dig)
	if got, want := f.row(sow, "waits_on, head"), "run 00000002 (Buy the seeds) to succeed|run 00000002 (Buy the seeds): waiting on Zach"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	f.exec(`UPDATE workflow_runs SET status = 'failed', finished_at = now() WHERE id = $1`, buy)
	f.exec(`UPDATE workflow_runs SET status = 'dependency_blocked' WHERE id = $1`, sow)
	if got, want := f.row(sow, "state, waits_on, head"), "stalled|run 00000002 (Buy the seeds) to succeed, but it failed|run 00000002 (Buy the seeds): failed"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}

	a, b := f.run("Hold the ladder", "running", ""), f.run("Climb the ladder", "running", "")
	f.exec(`UPDATE workflow_runs SET activity_waiting_on = CASE id::text WHEN $1 THEN $2 ELSE $1 END WHERE id::text IN ($1, $2)`, a, b)
	if got, want := f.row(a, "state, waits_on, head, head_run_ids, runs_behind"), "waiting|run 00000006 (Climb the ladder)|runs that wait on each other|{}|1"; got != want {
		t.Errorf("a circle: got %s, want %s", got, want)
	}
}

// A dependency on a proposal that nobody approved yet has no run to name.
func TestRunsInFlightWaitsOnAProposal(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	p := f.text(`INSERT INTO workflow_proposals (account_id, operation, workflow_id, summary, input, status, proposer, proposed_by, created_at, expires_at)
		VALUES (1, 'run', $1, 'Buy the seeds', 'x', 'pending', 'host:host-1', 'an agent', now(), now() + interval '1 day') RETURNING id::text`, f.wf)
	f.exec(`UPDATE workflow_proposals p SET before_state = jsonb_build_object('name', w.name, 'description', w.description, 'version', w.version, 'isDefault', w.is_default,
		'deleted', false, 'definition', v.definition) FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id WHERE p.id::text = $1 AND w.id = p.workflow_id`, p)
	sow := f.run("Sow the seeds", "waiting_dependency", "")
	f.exec(`INSERT INTO workflow_run_dependencies (account_id, run_id, depends_on_proposal_id) VALUES (1, $1, $2)`, sow, p)
	if got, want := f.row(sow, "state, waits_on, head, waits_on_run_ids"), "waiting|proposal (Buy the seeds) to be approved||{}"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// Whose run it is: its bot, else who asked for it.
func TestRunsInFlightNamesTheOwner(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	bot := f.text(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, 'head-gardener', 'Head Gardener', 'claude', 'm', 'claude', 'm') RETURNING id::text`)
	schedule := f.text(`INSERT INTO workflow_schedules (account_id, name, workflow_id, input, every_seconds, status, updated_by) VALUES (1, 'Morning watering', $1, 'Go', 86400, 'active', 'x') RETURNING id::text`, f.wf)
	proposed := f.run("d", "running", "")
	f.exec(`INSERT INTO workflow_proposals (account_id, operation, workflow_id, summary, input, status, proposer, proposed_by, created_at, expires_at, started_run_id)
		VALUES (1, 'run', $1, 'x', 'x', 'applied', 'host:host-1', 'Morgan', now(), now() + interval '1 day', $2)`, f.wf, proposed)
	for _, tc := range []struct{ id, want string }{
		{f.run("a", "running", "owner_bot_id = '"+bot+"', owner_bot_slug = 'head-gardener'"), "head-gardener"},
		{f.run("b", "running", "schedule_id = '"+schedule+"'"), "schedule Morning watering"},
		{f.run("c", "running", ""), "Zach"},
		{proposed, "Morgan"},
	} {
		if got := f.row(tc.id, "owner"); got != tc.want {
			t.Errorf("owner is %s, want %s", got, tc.want)
		}
	}
}

// The status text comes with its age, and is not called current on a run that is queued, held or
// waiting, nor once it is old.
func TestRunsInFlightSaysWhenAStatusIsOld(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	other := f.run("Paint the fence", "running", "")
	held := f.run("Lay the path", "waiting", "step = 1")
	f.held(held, other, "lands")
	for _, tc := range []struct{ id, want string }{
		{other, "Digs|5|true"},
		{held, "Digs|5|false"},
		{f.run("a", "queued", ""), "Digs|5|false"},
		{f.run("b", "waiting", ""), "Digs|5|false"},
		{f.run("c", "running", "paused_at = now()"), "Digs|5|true"},
		{f.run("d", "running", "activity_updated_at = now() - interval '4 hours'"), "Digs|240|false"},
		{f.run("e", "running", "activity_updated_at = NULL, current_activity = ''"), "|false"},
	} {
		if got := f.row(tc.id, "status_text, status_age_minutes, status_current"); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.id[:8], got, tc.want)
		}
	}
}

// The schema describes the view and each column, and none of them is the run's brief, its question,
// its error or anything out of a transcript.
func TestRunsInFlightIsDescribedAndPrivate(t *testing.T) {
	t.Parallel()
	f := newFlight(t)
	view := description(t, f.d, "workflow_runs_in_flight", "")
	for _, want := range []string{"moving", "paused", "queued", "waiting", "stalled", "head", "SELECT"} {
		if !strings.Contains(view, want) {
			t.Errorf("the view's description lacks %q: %s", want, view)
		}
	}
	columns := strings.Split(f.text(`SELECT string_agg(attname, ' ' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 'workflow_runs_in_flight'::regclass AND attnum > 0`), " ")
	for _, column := range columns {
		if description(t, f.d, "workflow_runs_in_flight", column) == "" {
			t.Errorf("column %s has no description", column)
		}
	}
	for _, private := range []string{"input", "note", "error", "item", "resume_prompt"} {
		if slices.Contains(columns, private) {
			t.Errorf("the view has the column %s", private)
		}
	}
	f.run("a", "stalled", "input = 'SECRET-1', note = 'SECRET-2', error = 'SECRET-3', resume_prompt = 'SECRET-4'")
	if got := f.text(`SELECT string_agg(row_to_json(v)::text, '') FROM workflow_runs_in_flight v`); strings.Contains(got, "SECRET") {
		t.Errorf("the view shows a brief, note, error or prompt: %s", got)
	}
}

// An account reads its own runs in flight through its read-only role, chain and all, and nothing of
// another's.
func TestRunsInFlightShowsAnAccountItsOwn(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	f := flightOn(t, d)
	held, by := f.run("Lay the path", "waiting", "step = 1"), f.run("Paint the fence", "running", "")
	f.held(held, by, "lands")
	const q = `SELECT name || ': ' || waits_on || '; ' || head FROM workflow_runs_in_flight ORDER BY name`
	want := []string{"Lay the path: run 00000002 (Paint the fence) to land; run 00000002 (Paint the fence): moving", "Paint the fence: ; "}
	if got := strings1(t, ann, q); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := strings1(t, bob, q); len(got) != 0 {
		t.Errorf("another account reads %q", got)
	}
}
