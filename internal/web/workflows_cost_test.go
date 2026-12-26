package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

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
		if list, err := readRunsPage(t.Context(), pool, "", "", nil); err != nil || len(list.Runs) != runsPerPage {
			t.Fatalf("list: %d runs, %v", len(list.Runs), err)
		}
		if active, err := readActiveRuns(t.Context(), pool); err != nil || len(active) != 20 {
			t.Fatalf("active: %d runs, %v", len(active), err)
		}
		if waiting, err := readWaitingRuns(t.Context(), pool, time.Now()); err != nil || len(waiting) != 20 {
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
		if _, err := readWaitingRuns(t.Context(), pool, time.Now()); err != nil {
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

// heldQueries counts the queries of one page: how many read the ended unanswered runs, and how many ran
// at once. Each waits until together has been reached, or a while, so that reads that can run side by
// side do, on a machine of any speed.
type heldQueries struct {
	together int

	mu               sync.Mutex
	running, most    int
	unanswered, sent int
	reached          chan struct{}
}

func (h *heldQueries) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.running, h.most, h.unanswered, h.sent, h.reached = 0, 0, 0, 0, make(chan struct{})
}

func (h *heldQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	h.mu.Lock()
	h.sent++
	h.running++
	if strings.Contains(d.SQL, "workflow_runs_ended_unanswered") {
		h.unanswered++
	}
	if h.running > h.most {
		if h.most = h.running; h.most == h.together {
			close(h.reached)
		}
	}
	first, reached := h.sent <= h.together, h.reached
	h.mu.Unlock()
	if first {
		select {
		case <-reached:
			time.Sleep(20 * time.Millisecond) // a read too many would come now
		case <-time.After(2 * time.Second):
		}
	}
	return ctx
}

func (h *heldQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.running--
}

// The Workflows page makes its reads side by side, at most three at once, and reads the ended runs
// that owed an answer once, whichever tab is open. Its numbers agree: the tabs' counts, the Needs you
// section's and the lists', also when more owe an answer than the section lists, and when none does.
func TestWorkflowsPageReadsSideBySideAndItsCountsAgree(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	held := &heldQueries{together: 3}
	held.reset()
	cfg, err := pgxpool.ParseConfig(d.ReadonlyURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = held // the account's pools are made from this one
	readonly, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(readonly.Close)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Readonly = readonly })
	sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "history", "/w/app")
	add := func(n int, status string, owed bool) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, finished_at, answer_expected)
			SELECT w.account_id, w.id, w.version, 'host-1', 'run ' || i, 'run', $3, now() - i * interval '1 minute', now(), now() - i * interval '1 minute', $4
			FROM workflows w, generate_series(1, $2::int) i WHERE w.id = $1`, wf, n, status, owed); err != nil {
			t.Fatal(err)
		}
	}
	number := func(page, pattern string) int {
		t.Helper()
		m := regexp.MustCompile(pattern).FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("the page has no %s", pattern)
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	check := func(want map[string]int, section, listed int) {
		t.Helper()
		for tab, runs := range want {
			held.reset()
			rec := get(t, h, "/workflows?status="+tab, nil)
			page := rec.Body.String()
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", tab, rec.Code, page)
			}
			if held.unanswered != 1 {
				t.Errorf("%s: read the ended unanswered runs %d times, want once", tab, held.unanswered)
			}
			if held.most != 3 {
				t.Errorf("%s: %d reads at once, want 3", tab, held.most)
			}
			for other, n := range want {
				if got := number(page, `data-run-count="`+other+`">(\d+)<`); got != n {
					t.Errorf("%s: the %s tab counts %d, want %d", tab, other, got, n)
				}
			}
			if runs > 0 {
				if got := number(page, `(?s)<div id="runs">.*?of (\d+)`); got != runs {
					t.Errorf("%s: the list is of %d runs, want %d", tab, got, runs)
				}
			}
			if section > 0 {
				if got := number(page, `Needs you</h2><span class="badge">(\d+)<`); got != section {
					t.Errorf("%s: the Needs you section counts %d, want %d", tab, got, section)
				}
			}
			if got := strings.Count(page, "data-unanswered-run="); got != listed {
				t.Errorf("%s: lists %d ended unanswered runs, want %d", tab, got, listed)
			}
		}
	}
	add(7, "succeeded", true) // the answers these owe are not asked for here
	add(2, "failed", false)
	check(map[string]int{"all": 9, "waiting": 0, "failed": 2, "completed": 7}, 0, 0)
	add(4, "waiting", false)
	add(3, "running", false)
	add(unansweredRunsLimit+11, "failed", true)
	owed := unansweredRunsLimit + 11
	check(map[string]int{"all": 16 + owed, "waiting": 4 + owed, "failed": 2 + owed, "completed": 7, "running": 3}, 4+owed, unansweredRunsLimit)
}

// sideBySide bounds how many reads run at once, gives back the first failure and stops the rest, and
// lets a read's panic reach the request, whose server recovers it, rather than end the process.
func TestSideBySide(t *testing.T) {
	t.Parallel()
	var running, most, done atomic.Int32
	read := func(context.Context) error {
		n := running.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		running.Add(-1)
		done.Add(1)
		return nil
	}
	if err := sideBySide(t.Context(), 3, read, read, read, read, read, read, read, read); err != nil || done.Load() != 8 || most.Load() > 3 {
		t.Errorf("%d of 8 reads done, %d at once, %v", done.Load(), most.Load(), err)
	}
	failed := errors.New("example failure")
	var after atomic.Int32
	err := sideBySide(t.Context(), 2,
		func(context.Context) error { return failed },
		func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
		func(context.Context) error { after.Add(1); return nil },
		func(context.Context) error { after.Add(1); return nil })
	if !errors.Is(err, failed) {
		t.Errorf("err = %v, want the failure that stopped the rest", err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if err := sideBySide(gone, 2, func(context.Context) error { after.Store(100); return nil }); !errors.Is(err, context.Canceled) || after.Load() == 100 {
		t.Errorf("a request that is gone: %v, read anyway: %v", err, after.Load() == 100)
	}
	defer func() {
		if p := recover(); p != "example panic" {
			t.Errorf("recovered %v", p)
		}
	}()
	_ = sideBySide(t.Context(), 2, read, func(context.Context) error { panic("example panic") })
	t.Error("the panic was lost")
}
