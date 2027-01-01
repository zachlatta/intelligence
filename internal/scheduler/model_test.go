package scheduler

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/capacity"
)

// TestModelPlacementInvariants drives the scheduler through random runs, finishes, waits, host
// losses and returns, and after every pass checks what must always hold:
//
//   - no host is booked past what it can give (memory, CPUs, disk, run slots), and no GPU is given
//     to two runs;
//   - every run that holds room is placed, on the host workflow_runs names, and that host is not
//     lost or silent; every queued run is unplaced;
//   - no queued run fits a host it could go on now (the pass is work-conserving);
//   - a run lost at most once is placed again or waits, and one that lost a second host failed.
func TestModelPlacementInvariants(t *testing.T) {
	t.Parallel()
	for seed := uint64(1); seed <= 3; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			modelRun(t, seed, 40)
		})
	}
}

func modelRun(t *testing.T, seed uint64, steps int) {
	f := setup(t)
	f.s.Logf = func(string, ...any) {}
	rng := rand.New(rand.NewPCG(seed, seed*7919))
	hosts := []string{"h1", "h2", "h3", "h4"}
	f.host("h1", hostSpec{mem: 16 * gib, cpus: 8})
	f.host("h2", hostSpec{mem: 24 * gib, cpus: 8, slots: 3})
	f.host("h3", hostSpec{mem: 12 * gib, cpus: 4, ephemeral: true})
	f.host("h4", hostSpec{mem: 32 * gib, cpus: 16, runtimes: "{runc,nvidia}"})
	f.gpus("h4", capacity.GPU{UUID: "G0", Model: "L4", VRAMBytes: 24 << 30}, capacity.GPU{UUID: "G1", Index: 1, Model: "L4", VRAMBytes: 24 << 30})
	var runs []string
	for step := range steps {
		switch op := rng.IntN(10); {
		case op < 4:
			req := Request{CPUs: float64(1 + rng.IntN(4)), Mem: int64(1+rng.IntN(8)) * gib}
			if rng.IntN(5) == 0 {
				req.GPUs = 1
			}
			runs = append(runs, f.enqueue(fmt.Sprintf("r%d", step), req, 0))
		case op < 6 && len(runs) > 0:
			r := runs[rng.IntN(len(runs))]
			status := []string{"succeeded", "running", "waiting", "canceled"}[rng.IntN(4)]
			f.exec(`UPDATE workflow_runs SET status = $2 WHERE id = $1 AND status IN ('starting', 'running')`, r, status)
		case op < 8:
			h := hosts[rng.IntN(len(hosts))]
			f.exec(`UPDATE hosts SET stream_id = NULL, last_seen = $2 WHERE name = $1`, h, f.now.Add(-10*time.Minute))
		default:
			h := hosts[rng.IntN(len(hosts))]
			f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $2 WHERE name = $1`, h, f.now)
		}
		f.pass()
		modelCheck(t, f, step)
		if t.Failed() {
			return
		}
	}
	// The run must have exercised placing, waiting and losing hosts, or it checked little.
	t.Logf("decisions: %s", f.str(`SELECT string_agg(outcome || '=' || n, ' ' ORDER BY outcome) FROM
		(SELECT outcome, count(*) n FROM scheduler_decisions GROUP BY outcome) x`))
	for _, o := range []string{"placed", "queued", "lost"} {
		if f.num(`SELECT count(*) FROM scheduler_decisions WHERE outcome = $1`, o) == 0 {
			t.Errorf("no %s decision in %d steps", o, steps)
		}
	}
}

func modelCheck(t *testing.T, f *fixture, step int) {
	t.Helper()
	fail := func(q, what string) {
		t.Helper()
		var bad string
		if err := f.d.Owner.QueryRow(ctx, q).Scan(&bad); err != nil {
			t.Fatalf("step %d: %s: %v", step, what, err)
		}
		if bad != "" {
			t.Errorf("step %d: %s: %s", step, what, bad)
		}
	}
	const live = `r.status NOT IN ('failed', 'canceled', 'succeeded', 'waiting', 'queued', 'waiting_dependency', 'dependency_blocked')`
	fail(`SELECT coalesce(string_agg(c.host, ','), '') FROM host_capacity c
		JOIN (SELECT p.host, sum(p.req_mem) m, sum(p.req_cpus) cp, sum(p.req_disk) d, count(*) n
		      FROM run_placements p JOIN workflow_runs r ON r.id = p.run_id WHERE `+live+` GROUP BY p.host) b ON b.host = c.host
		WHERE b.m > c.allocatable_mem OR b.cp > c.allocatable_cpus OR b.d > c.disk_free OR (c.slots IS NOT NULL AND b.n > c.slots)`,
		"hosts booked past what they can give")
	fail(`SELECT coalesce(string_agg(u, ','), '') FROM (
		SELECT u FROM run_placements p JOIN workflow_runs r ON r.id = p.run_id, unnest(p.gpu_uuids) u WHERE `+live+`
		GROUP BY u HAVING count(*) > 1) x`, "GPUs given twice")
	fail(`SELECT coalesce(string_agg(r.title || '@' || r.host || '/' || coalesce(p.host, '-'), ','), '')
		FROM workflow_runs r JOIN run_placements p ON p.run_id = r.id
		WHERE `+live+` AND (p.host IS NULL OR p.host <> r.host)`, "room-holding runs not placed where they say")
	fail(`SELECT coalesce(string_agg(r.title || '@' || h.name, ','), '')
		FROM workflow_runs r JOIN run_placements p ON p.run_id = r.id JOIN hosts h ON h.name = p.host
		WHERE `+live+` AND (h.lifecycle = 'lost' OR h.stream_id IS NULL AND h.last_seen < now() - interval '5 minutes')`,
		"runs left on lost hosts")
	fail(`SELECT coalesce(string_agg(r.title, ','), '') FROM workflow_runs r JOIN run_placements p ON p.run_id = r.id
		WHERE r.status = 'queued' AND (p.host IS NOT NULL OR r.host <> '')`, "queued runs with a host")
	fail(`SELECT coalesce(string_agg(r.title || ':' || r.status || ':' || p.losses, ','), '')
		FROM workflow_runs r JOIN run_placements p ON p.run_id = r.id
		WHERE (p.losses > 1 AND r.status <> 'failed') OR p.losses > 2`, "runs that outlived their losses")

	// Work-conserving: nothing still queued fits anywhere now.
	err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
		hosts, err := loadHosts(ctx, tx, 1, DefaultPool, f.now)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT r.title, p.req_cpus, p.req_mem, p.req_disk, p.gpus FROM run_placements p
			JOIN workflow_runs r ON r.id = p.run_id WHERE r.status = 'queued'`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var title string
			req := Request{Pool: DefaultPool, Labels: map[string]string{}}
			if err := rows.Scan(&title, &req.CPUs, &req.Mem, &req.Disk, &req.GPUs); err != nil {
				return err
			}
			for _, h := range hosts {
				if h.reason(req) == "" {
					t.Errorf("step %d: %s still queued but fits %s", step, title, h.name)
				}
			}
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("step %d: %v", step, err)
	}
}
