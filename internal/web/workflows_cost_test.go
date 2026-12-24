package web

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// sentQueries records the statements a pool sends.
type sentQueries struct{ sent []pgx.TraceQueryStartData }

func (s *sentQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	s.sent = append(s.sent, d)
	return ctx
}

func (s *sentQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// planRows is how many rows passed through every node of a query's plan, rescans included.
func planRows(t *testing.T, d dbtest.DB, query string, args ...any) float64 {
	t.Helper()
	var plan []byte
	if err := d.Owner.QueryRow(t.Context(), "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+query, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	type node struct {
		Rows  float64 `json:"Actual Rows"`
		Loops float64 `json:"Actual Loops"`
		Plans []node  `json:"Plans"`
	}
	var top []struct{ Plan node }
	if err := json.Unmarshal(plan, &top); err != nil {
		t.Fatal(err)
	}
	var walk func(node) float64
	walk = func(n node) float64 {
		rows := n.Rows * n.Loops
		for _, c := range n.Plans {
			rows += walk(c)
		}
		return rows
	}
	return walk(top[0].Plan)
}

// The Workflows page lists a few runs out of a long history, three times (Needs you, In progress and
// the paged list). Who each run waits on and how it was answered are read for the runs listed: worked
// out for every run ever and searched again for each row, they made the page slower with every run.
func TestWorkflowsPageListsReadOnlyTheirRunsState(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "history", "/w/app")
	sent := &sentQueries{}
	pool := tracedPool(t, d, sent)
	// read is how many rows each of the page's three lists reads, with more runs added to history.
	read := func(more int) (rows []float64) {
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, finished_at)
			SELECT w.account_id, w.id, w.version, 'host-1', 'run ' || i, 'run', 'succeeded', now() - i * interval '1 minute', now(), now()
			FROM workflows w, generate_series(1, $2::int) i WHERE w.id = $1`, wf, more); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), "ANALYZE workflow_runs"); err != nil {
			t.Fatal(err)
		}
		sent.sent = nil
		if list, err := readRunsPage(t.Context(), pool, "", "", false, nil); err != nil || len(list.Runs) != runsPerPage {
			t.Fatalf("list: %d runs, %v", len(list.Runs), err)
		}
		if active, err := readActiveRuns(t.Context(), pool); err != nil || len(active) != 20 {
			t.Fatalf("active: %d runs, %v", len(active), err)
		}
		if waiting, _, err := readWaitingRuns(t.Context(), pool, time.Now()); err != nil || len(waiting) != 20 {
			t.Fatalf("waiting: %d runs, %v", len(waiting), err)
		}
		for _, q := range sent.sent {
			if strings.HasPrefix(q.SQL, runRowSelect) {
				rows = append(rows, planRows(t, d, q.SQL, q.Args...))
			}
		}
		return rows
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		SELECT w.account_id, w.id, w.version, 'host-1', 'run ' || i, 'run', CASE WHEN i <= 20 THEN 'waiting' ELSE 'running' END, now(), now()
		FROM workflows w, generate_series(1, 40) i WHERE w.id = $1`, wf); err != nil {
		t.Fatal(err)
	}
	const more = 400
	before, after := read(more), read(more)
	if len(before) != 3 || len(after) != 3 {
		t.Fatalf("the page read %d and %d lists of runs, want 3", len(before), len(after))
	}
	for i, name := range []string{"paged list", "In progress", "Needs you"} {
		// Choosing and sorting the runs passes over the history a few times, not once for each row listed.
		if each := (after[i] - before[i]) / more; each > 12 {
			t.Errorf("%s: read %.0f rows, then %.0f with %d more runs in history: %.0f more for each, want at most 12", name, before[i], after[i], more, each)
		}
	}
}

// Needs you reads who its runs wait on together, not with a query for each.
func TestNeedsYouReadsItsRunsTogether(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "asks", "/w/app")
	sent := &sentQueries{}
	pool := tracedPool(t, d, sent)
	var counts []int
	for _, n := range []int{1, 6} {
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
			SELECT w.account_id, w.id, w.version, 'host-1', 'run', 'run', 'waiting', now(), now() FROM workflows w, generate_series(1, $2::int) WHERE w.id = $1`, wf, n); err != nil {
			t.Fatal(err)
		}
		sent.sent = nil
		if _, _, err := readWaitingRuns(t.Context(), pool, time.Now()); err != nil {
			t.Fatal(err)
		}
		counts = append(counts, len(sent.sent))
	}
	if counts[0] != counts[1] {
		t.Errorf("sent %d queries for one waiting run and %d for seven, want the same", counts[0], counts[1])
	}
}

// Every run's row shows what the views say of it, read one run at a time: its wait, its activity and
// its answer.
func TestRunRowsMatchTheViewsOfEveryRun(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "states", "/w/app")
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at,
			activity_eta, activity_eta_estimated, activity_waiting_on, answer_expected, owner_bot_slug, step)
		SELECT w.account_id, w.id, w.version, 'host-1', 'run', 'run', s.status, now(), now(), now() + e.eta, e.estimated, o.waiting_on, true, o.slug, 0
		FROM workflows w,
			unnest(ARRAY['running', 'waiting', 'parked_signoff', 'stalled', 'succeeded', 'failed']) s(status),
			(VALUES (interval '1 hour', true), (interval '-1 hour', true), (interval '-1 hour', false), (NULL, false)) e(eta, estimated),
			(VALUES ('', ''), ('model quota', ''), ('', 'gone-bot')) o(waiting_on, slug)
		WHERE w.id = $1`, wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_answers (run_id, account_id, channel, message_id, sent_at, checked)
		SELECT id, account_id, 'email', id::text, now(), row_number() OVER (ORDER BY id) % 2 = 0 FROM workflow_runs WHERE status = 'succeeded'`); err != nil {
		t.Fatal(err)
	}
	rows, err := d.Owner.Query(t.Context(), runRowSelect+"ORDER BY r.id")
	if err != nil {
		t.Fatal(err)
	}
	runs, err := pgx.CollectRows(rows, scanRunRow)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	line := func(waitingOn string, eta *time.Time, estimated, needsOwner bool, answered *time.Time) string {
		return fmt.Sprintf("waiting on %q eta %t estimated %t needs owner %t answered %t", waitingOn, eta != nil, estimated, needsOwner, answered != nil)
	}
	for _, r := range runs {
		got[r.ID] = line(r.ActivityWaitingOn, r.ActivityETA, r.ActivityETAEstimated, r.WaitNeedsOwner, r.AnsweredAt)
		if r.WaitTargetName != r.ActivityWaitingOn {
			t.Errorf("run waits on %q, its activity on %q", r.WaitTargetName, r.ActivityWaitingOn)
		}
	}
	rows, err = d.Owner.Query(t.Context(), `SELECT w.run_id::text, w.waiting_on, a.activity_eta, a.activity_eta_estimated, w.needs_owner, st.answered_at
		FROM workflow_run_wait_status w JOIN workflow_run_activity a USING (run_id) JOIN workflow_run_answer_status st ON st.id = w.run_id`)
	if err != nil {
		t.Fatal(err)
	}
	var id, waitingOn string
	var eta, answered *time.Time
	var estimated, needsOwner bool
	want := 0
	if _, err := pgx.ForEachRow(rows, []any{&id, &waitingOn, &eta, &estimated, &needsOwner, &answered}, func() error {
		want++
		if w := line(waitingOn, eta, estimated, needsOwner, answered); got[id] != w {
			t.Errorf("run row: %s\nviews:   %s", got[id], w)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if want != 72 || len(got) != want {
		t.Fatalf("%d rows for %d runs, want 72", len(got), want)
	}
}

// Who several runs wait on, read together, is what reading each alone says.
func TestRunWaitTargetsTogetherMatchEachAlone(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "targets", "/w/app")
	rows, err := d.Owner.Query(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, owner_bot_slug, escalated_to_owner)
		SELECT w.account_id, w.id, w.version, 'host-1', 'run', 'run', 'waiting', now(), now(), slug, escalated
		FROM workflows w, unnest(ARRAY['', 'gone-bot']) slug, unnest(ARRAY[true, false]) escalated WHERE w.id = $1 RETURNING id::text`, wf)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	all, err := workflow.EvaluateRunWaitTargets(t.Context(), d.Owner, ids, now)
	if err != nil || len(all) != 4 {
		t.Fatalf("%d targets, %v", len(all), err)
	}
	for _, id := range ids {
		if one, err := workflow.EvaluateRunWaitTarget(t.Context(), d.Owner, id, now); err != nil || one != all[id] {
			t.Errorf("alone %+v (%v), together %+v", one, err, all[id])
		}
	}
	if _, err := workflow.EvaluateRunWaitTarget(t.Context(), d.Owner, "00000000-0000-4000-8000-000000000000", now); err != pgx.ErrNoRows {
		t.Errorf("a run that does not exist: %v, want no rows", err)
	}
}
