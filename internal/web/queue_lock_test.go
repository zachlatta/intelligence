package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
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

// tracedPool is an owner pool on d of one connection, so that its statements come one at a time and
// share one session's state.
func tracedPool(t *testing.T, d dbtest.DB, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(d.OwnerURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = tracer
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// queuedOnBusyHost leaves one run queued on host-1, which is past its limits, and returns its id.
func queuedOnBusyHost(t *testing.T, h http.Handler, d dbtest.DB) string {
	t.Helper()
	loadedMinute(t, d, time.Now().UTC().Truncate(time.Minute), 97, 24, 0.9)
	run := startRun(t, h, namedWorkflow(t, h, "waits", "/w/app"), "wait for room")
	if got := runField(t, h, run, "status"); got != workflow.Queued {
		t.Fatalf("the run is %v, want it queued", got)
	}
	return run
}

func TestQueueCPUReadsBeforeLocks(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	now := time.Now().UTC().Truncate(time.Minute)
	hosts := []string{"host-1", "host-2", "host-3"}
	for _, host := range hosts {
		b := sendReport(t, h, hostReport(host, "/w/app"))
		hostMinute(t, b, now, 97, 0.3)
	}
	wf := namedWorkflow(t, h, "short history", "/w/app")
	cpuRuns(t, d, wf, 0.1, 0.1, 0.1, 0.1)
	other := namedWorkflow(t, h, "large", "/w/app")
	cpuRuns(t, d, other, 2, 2, 2, 2, 2)
	for _, host := range hosts {
		for _, id := range []string{wf, other} {
			if code, run := startRunOn(t, h, id, "Build", host); code != http.StatusCreated || runField(t, h, run, "status") != workflow.Queued {
				t.Fatalf("expected queued run on %s, got %d %s", host, code, run)
			}
		}
	}

	clock := &fakeClock{t: now}
	trace := &sentQueries{}
	e := workflow.NewEngine(tracedPool(t, d, trace), clock.Now)
	pass := func(want int) {
		t.Helper()
		trace.sent = nil
		if err := e.StartQueued(t.Context()); err != nil {
			t.Fatal(err)
		}
		locks := map[string]bool{}
		var reads, locked int
		for _, q := range trace.sent {
			if strings.Contains(q.SQL, "workflow-queue/") {
				locks[q.Args[0].(string)] = true
			}
			if strings.Contains(q.SQL, "workflow_cpu_estimate") {
				reads++
				if len(locks) > 0 {
					locked++
				}
			}
		}
		t.Logf("%d hosts locked, %d estimate queries (%d after first lock)", len(locks), reads, locked)
		if len(locks) != len(hosts) || reads != want || locked != 0 {
			t.Errorf("want three hosts, %d estimate queries before locking and none after", want)
		}
		var queued int
		if err := d.Owner.QueryRow(t.Context(), "SELECT count(*) FROM workflow_run_queue").Scan(&queued); err != nil || queued != 6 {
			t.Fatalf("want all six still queued (four samples are too few): %d, %v", queued, err)
		}
	}
	pass(1)
	clock.Add(29 * time.Second)
	pass(0)
	clock.Add(time.Second)
	pass(1)
}

// failCPURefresh fails each read of the estimates while broken, as one that runs into its time limit does.
type failCPURefresh struct {
	sentQueries
	broken bool
}

func (f *failCPURefresh) TraceQueryStart(ctx context.Context, conn *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	ctx = f.sentQueries.TraceQueryStart(ctx, conn, q)
	if f.broken && strings.Contains(q.SQL, "workflow_cpu_estimate") {
		failed, cancel := context.WithCancel(ctx)
		cancel()
		return failed
	}
	return ctx
}

// A failed refresh of the estimates is tried again when the next would have been due, not at every pass: each try
// can take ten seconds, in which no queue moves. The estimates from before it stay in use.
func TestAFailedCPURefreshWaitsForItsNextTime(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	sendReport(t, h, wfReport())
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	loadedMinute(t, d, clock.Now(), 97, 24, 0.3)
	wf := namedWorkflow(t, h, "small", "/w/app")
	cpuRuns(t, d, wf, 0.2, 0.2, 0.2, 0.2, 0.2)
	trace := &failCPURefresh{}
	e := workflow.NewEngine(tracedPool(t, d, trace), clock.Now)
	logged := 0
	e.Logf = func(format string, _ ...any) {
		if strings.Contains(format, "refresh CPU estimates") {
			logged++
		}
	}
	reads := func(what string, want int, do func() error) {
		t.Helper()
		trace.sent = nil
		if err := do(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		n := 0
		for _, q := range trace.sent {
			if strings.Contains(q.SQL, "workflow_cpu_estimate") {
				n++
			}
		}
		if n != want {
			t.Errorf("%s: %d reads of the estimates, want %d", what, n, want)
		}
	}
	pass := func() error { return e.StartQueued(t.Context()) }
	reads("the first pass", 1, pass)
	trace.broken = true
	clock.Add(30 * time.Second)
	reads("one that fails", 1, pass)
	clock.Add(15 * time.Second)
	reads("the pass after it", 0, pass)
	cpuRuns(t, d, wf, 4) // a fresh reading would queue the run
	reads("a new run", 0, func() error {
		run, err := e.StartRun(t.Context(), h.acct.ID, wf, "Small job", "")
		if err == nil && runField(t, h, run, "status") != "starting" {
			t.Errorf("a run by the estimates from before = %v, want starting", runField(t, h, run, "status"))
		}
		return err
	})
	clock.Add(15 * time.Second)
	reads("the next time", 1, pass)
	if logged != 2 {
		t.Errorf("logged %d failures, want 2", logged)
	}
	trace.broken = false
	clock.Add(30 * time.Second)
	reads("once it can be read again", 1, pass)
}

func TestQueueCPUFallback(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	sendReport(t, h, wfReport())
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	loadedMinute(t, d, clock.Now(), 97, 24, 0.3)
	wf := namedWorkflow(t, h, "small", "/w/app")
	cpuRuns(t, d, wf, 0.2, 0.2, 0.2, 0.2, 0.2)
	trace := &sentQueries{}
	e := workflow.NewEngine(tracedPool(t, d, trace), clock.Now)
	start := func(name, id, status string, wantReads int) {
		t.Helper()
		trace.sent = nil
		run, err := e.StartRun(t.Context(), h.acct.ID, id, name, "")
		if err != nil {
			t.Fatal(err)
		}
		reads := 0
		for _, q := range trace.sent {
			if strings.Contains(q.SQL, "workflow_cpu_estimate") {
				reads++
			}
		}
		got := runField(t, h, run, "status")
		t.Logf("%s: status %s, direct reads %d", name, got, reads)
		if got != status || reads != wantReads {
			t.Errorf("%s: got %s and %d direct reads, want %s and %d", name, got, reads, status, wantReads)
		}
	}
	start("empty", wf, "starting", 1)
	if err := e.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	cpuRuns(t, d, wf, 4)
	clock.Add(5 * time.Minute)
	loadedMinute(t, d, clock.Now(), 97, 24, 0.3)
	start("five minutes", wf, "starting", 0)
	clock.Add(time.Second)
	start("expired", wf, "queued", 1)
	if err := e.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	other := namedWorkflow(t, h, "new", "/w/app")
	cpuRuns(t, d, other, 0.2, 0.2, 0.2, 0.2, 0.2)
	start("missing", other, "starting", 1)
}

// Pause the second estimate query on its own connection. A move and another pass
// on the same engine must be able to use the previous sample while it waits.
type pauseCPURefresh struct {
	reads            atomic.Int32
	blocked, release chan struct{}
}

func (p *pauseCPURefresh) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.Contains(q.SQL, "workflow_cpu_estimate") && p.reads.Add(1) == 2 {
		close(p.blocked)
		select {
		case <-p.release:
		case <-ctx.Done():
		}
	}
	return ctx
}

func (*pauseCPURefresh) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestQueueCPURefreshAllowsProjectMove(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	wf := createWorkflow(t, h, workflow.Starting)
	run := startRun(t, h, wf, "Choose a project")
	succeed(t, b, b.command(), `{"agentId":"finder"}`)
	cpuRuns(t, d, wf, 0.2, 0.2, 0.2, 0.2, 0.2)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	loadedMinute(t, d, clock.Now(), 97, 24, 0.3)
	trace := &pauseCPURefresh{blocked: make(chan struct{}), release: make(chan struct{})}
	cfg := d.Owner.Config()
	cfg.ConnConfig.Tracer = trace
	cfg.MaxConns = 3
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	e := workflow.NewEngine(pool, clock.Now)
	if err := e.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	cpuRuns(t, d, wf, 4) // a fresh reading would queue the run
	clock.Add(30 * time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- e.StartQueued(ctx) }()
	select {
	case <-trace.blocked:
	case err := <-done:
		t.Fatalf("pass finished without refreshing: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer func() {
		close(trace.release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	moved := make(chan error, 1)
	go func() {
		err := e.StartQueued(ctx)
		if err == nil {
			_, err = e.MoveRun(ctx, "host-1", run, workflow.Move{Move: "project", Directory: "/w/app"})
		}
		moved <- err
	}()
	select {
	case err := <-moved:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("another pass or the move waited for the refresh")
	}
	got := runField(t, h, run, "status")
	t.Logf("during blocked refresh: status %s, estimate queries %d", got, trace.reads.Load())
	if got != "starting" || trace.reads.Load() != 2 {
		t.Errorf("got %v and %d reads, want starting on the previous estimate and just two refreshes", got, trace.reads.Load())
	}
}

// A queue pass holds its host's queue lock while it reads what the host holds, and every move and
// launch on that host waits for it. No such read may depend on fresh planner statistics: Postgres
// gathers host_minutes' only every few days, and once they knew nothing of the last three days, a
// pass read all of workflow_runs again for each minute of them, for seconds.
func TestQueuePassDoesNotDependOnFreshStatistics(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	const minutes = 1000
	add := func(ago string) {
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
			SELECT 'host-1', date_trunc('minute', now() - $1::interval) + i * interval '1 minute', 12, 8, 50, 4, 100, 50 FROM generate_series(1, $2::int) i`, ago, minutes); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Owner.Exec(t.Context(), "DELETE FROM host_minutes"); err != nil {
		t.Fatal(err)
	}
	add("5 days")
	if _, err := d.Owner.Exec(t.Context(), "ANALYZE host_minutes"); err != nil {
		t.Fatal(err)
	}
	add("2 days") // the statistics know neither these nor the host's newest minute
	queuedOnBusyHost(t, h, d)

	pool := tracedPool(t, d, nil)
	scans := func() (n int64) { // of workflow_runs, flushed by the pool's one connection
		if _, err := pool.Exec(t.Context(), "SELECT pg_stat_force_next_flush()"); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(t.Context(), "SELECT coalesce(seq_scan, 0) + coalesce(idx_scan, 0) FROM pg_stat_user_tables WHERE relname = 'workflow_runs'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := scans()
	if err := workflow.NewEngine(pool, nil).StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := scans() - before; n == 0 || n > minutes/10 {
		t.Errorf("a queue pass over one queued run scanned workflow_runs %d times with %d minutes newer than the statistics; want a few", n, minutes)
	}
}

// A call that waits long for a host's queue lock, and a transaction that holds one long, are logged:
// which one, how long, and the slowest step of the one that held it.
func TestSlowQueueLocksAreLogged(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	run := queuedOnBusyHost(t, h, d)
	const slow = 200 * time.Millisecond
	var mu sync.Mutex
	var lines []string
	engine := func(slow time.Duration) *workflow.Engine {
		e := workflow.NewEngine(tracedPool(t, d, &workflow.QueueLockWatch{Slow: slow, Logf: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, fmt.Sprintf(format, args...))
		}}), nil)
		e.Logf = func(string, ...any) {}
		return e
	}
	e := engine(slow)

	// pass runs a queue pass while another transaction holds what block takes, until the pass has
	// waited for it for twice slow, however long a busy machine takes to get there. It is the line
	// that matches want, or all of them.
	pass := func(want *regexp.Regexp, block string, args ...any) (string, bool) {
		t.Helper()
		lines = nil
		tx, err := d.Owner.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(t.Context(), block, args...); err != nil {
			t.Fatal(err)
		}
		released := make(chan error, 1)
		go func() {
			var waits bool
			var err error
			for !waits && err == nil {
				time.Sleep(5 * time.Millisecond)
				err = d.Owner.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits)
			}
			time.Sleep(2 * slow)
			released <- errors.Join(err, tx.Rollback(t.Context()))
		}()
		if err := e.StartQueued(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-released; err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, l := range lines {
			if want.MatchString(l) {
				return l, true
			}
		}
		return strings.Join(lines, "\n"), false
	}

	if err := engine(time.Minute).StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 0 {
		t.Errorf("a quick pass logged %q", lines)
	}
	if got, ok := pass(regexp.MustCompile(`^workflow queue lock: startNext waited \d+ms for host-1's$`),
		"SELECT pg_advisory_xact_lock(hashtextextended('workflow-queue/host-1', 0))"); !ok {
		t.Errorf("a wait for the lock logged %q", got)
	}
	// The pass writes the run's reason, which it cleared, while the row is locked: it holds the lock.
	if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET queue_reason = '' WHERE id = $1", run); err != nil {
		t.Fatal(err)
	}
	if got, ok := pass(regexp.MustCompile(`^workflow queue lock: startNext held host-1's for \d+ms \(\d+ statements\); slowest step, \d+ms: UPDATE workflow_runs SET queue_reason`),
		"SELECT 1 FROM workflow_runs WHERE id = $1 FOR UPDATE", run); !ok {
		t.Errorf("a long hold logged %q", got)
	}
}
