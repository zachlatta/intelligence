package web

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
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
