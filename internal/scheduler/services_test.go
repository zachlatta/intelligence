package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func (f *fixture) bookServices(run string, mem int64) string {
	f.t.Helper()
	var why string
	if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) (err error) {
		why, err = BookServices(ctx, tx, run, mem, f.now)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return why
}

// The memory of a run's services is booked on its host beside the run's own: the next run finds
// that much less room, the run's own container keeps its limit, and the services go with it.
func TestServicesMemoryIsBooked(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("a", hostSpec{mem: 16 * gib}) // 14 GiB to give, past the reserve
	var launched []Placement
	f.s.Launch = func(_ context.Context, _ pgx.Tx, p Placement) error { launched = append(launched, p); return nil }
	first := f.enqueue("first", Request{Mem: 6 * gib}, 0)
	f.pass()
	if why := f.bookServices(first, 4*gib); why != "" {
		t.Fatalf("no room: %s", why)
	}
	second := f.enqueue("second", Request{Mem: 6 * gib}, 0)
	f.pass()
	if got := f.str(`SELECT status || ' ' || queue_reason FROM workflow_runs WHERE id = $1`, second); !strings.HasPrefix(got, "queued needs 6.0 GiB") || !strings.Contains(got, "only has 4.0 GiB") {
		t.Fatalf("the second run: %s", got)
	}
	f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, first)
	f.pass()
	if got := f.str(`SELECT status FROM workflow_runs WHERE id = $1`, second); got != "starting" {
		t.Fatalf("the second run is %s once the first and its services are gone", got)
	}
	if len(launched) != 2 || launched[0].Mem != 6*gib {
		t.Fatalf("launched %+v", launched)
	}
}

func TestPermanentMemoryCeiling(t *testing.T) {
	t.Parallel()
	for name, ceiling := range map[string]int64{"measured": 19 * gib, "unmeasured": 20 * gib} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.host("small", hostSpec{mem: 8 * gib})
			f.host("best", hostSpec{mem: 22 * gib})
			if name == "measured" {
				f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
					VALUES ('best', $1, 6, 16, 10, 1, $2, $2)`, f.now, 22*gib)
			}
			check := func(mem int64) error {
				return pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
					return checkEligible(ctx, tx, 1, Request{Pool: DefaultPool, Mem: mem - gib, services: gib}, f.now)
				})
			}
			for _, mem := range []int64{ceiling - 1, ceiling} {
				if err := check(mem); err != nil {
					t.Fatalf("%d: %v", mem, err)
				}
			}
			for _, mem := range []int64{ceiling + 1, ceiling + gib} {
				err := check(mem)
				if !errors.Is(err, ErrNoEligibleHost) || !strings.Contains(err.Error(), gibs(mem)) ||
					!strings.Contains(err.Error(), "best") || !strings.Contains(err.Error(), gibs(ceiling)) {
					t.Fatalf("%d: %v", mem, err)
				}
			}
		})
	}
}

func TestTemporaryShortagesStillWait(t *testing.T) {
	t.Parallel()
	for _, why := range []string{"busy", "pressure", "away"} {
		t.Run(why, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.host("only", hostSpec{mem: 22 * gib})
			switch why {
			case "busy":
				f.enqueue("first", Request{Mem: 4 * gib}, time.Minute)
				f.pass()
			case "pressure":
				f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min, psi_mem_some)
					VALUES ('only', $1, 6, 16, 10, 1, $2, 0, 97)`, f.now, 22*gib)
			case "away":
				f.exec(`UPDATE hosts SET stream_id = NULL, last_seen = $1`, f.now.Add(-2*time.Minute))
			}
			run := f.enqueue("wait", Request{Mem: 18 * gib}, 0)
			f.pass()
			if got := f.str(`SELECT status FROM workflow_runs WHERE id = $1`, run); got != "queued" {
				t.Fatalf("%s host: %s", why, got)
			}
		})
	}
}

// Services the host has no room for are booked all the same and the run goes back to its pool,
// where it waits for room for both; a pool that could never take both says so.
func TestServicesWithNoRoomSendTheRunBack(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("small", hostSpec{mem: 10 * gib}) // 8 GiB to give
	var launched []Placement
	f.s.Launch = func(_ context.Context, _ pgx.Tx, p Placement) error { launched = append(launched, p); return nil }
	run := f.enqueue("run", Request{Mem: 6 * gib}, 0)
	f.pass()
	why := f.bookServices(run, 4*gib)
	if !strings.Contains(why, "4.0 GiB") || !strings.Contains(why, "small only has 2.0 GiB free") {
		t.Fatalf("why %q", why)
	}
	requeue := func() error {
		return pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error { return Requeue(ctx, tx, run, f.now) })
	}
	if err := requeue(); !errors.Is(err, ErrNoEligibleHost) || !strings.Contains(err.Error(), "8.0 GiB") {
		t.Fatalf("a pool with no host big enough: %v", err)
	}
	f.host("large", hostSpec{mem: 32 * gib})
	if err := requeue(); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if got := f.str(`SELECT host FROM workflow_runs WHERE id = $1`, run); got != "large" {
		t.Fatalf("placed on %q", got)
	}
	if last := launched[len(launched)-1]; last.Mem != 6*gib {
		t.Fatalf("the container's own memory became %d", last.Mem)
	}
}

// An environment try books a container of the run's own size and its services on the run's host while
// it runs, for whatever its run waits, and one there is no room for is refused. A pass ends the tries
// nobody will report on.
func TestTriesAreBooked(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("host-a", hostSpec{mem: 16 * gib})
	run := f.enqueue("tries", Request{Mem: 4 * gib, CPUs: 2}, 0)
	f.pass()
	if got := f.placedOn(run); got != "host-a" {
		t.Fatalf("placed on %q", got)
	}
	room := func(services int64) (cpus float64, own int64, why string) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) (err error) {
			cpus, own, why, err = TryRoom(ctx, tx, run, Request{CPUs: 2, Mem: 4 * gib}, services, f.now)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return cpus, own, why
	}
	if cpus, own, why := room(1 * gib); cpus != 2 || own != 4*gib || why != "" {
		t.Fatalf("a try gets %v CPUs, %d bytes (%s)", cpus, own, why)
	}
	if _, _, why := room(8 * gib); !strings.Contains(why, "needs 12.0 GiB memory") {
		t.Fatalf("a try too large: %q", why)
	}
	begin := func(minutes int) {
		t.Helper()
		f.exec(`INSERT INTO run_environment_tries (run_id, account_id, host, container_id, generation, commit_sha, fingerprint, source, mem, started_at, expires_at)
			SELECT id, account_id, 'host-a', 'c', 0, repeat('a', 40), repeat('b', 64), '', 6::bigint << 30, $2, $2::timestamptz + $3 * interval '1 minute' FROM workflow_runs WHERE id = $1`,
			run, f.now, minutes)
	}
	begin(10)
	if _, _, why := room(1 * gib); why == "" {
		t.Fatal("a running try books nothing")
	}
	f.exec(`UPDATE workflow_runs SET status = 'waiting' WHERE id = $1`, run)
	if _, _, why := room(5 * gib); why == "" {
		t.Fatal("a waiting run's try books nothing")
	}
	f.pass()
	if got := f.str(`SELECT result FROM run_environment_tries`); got != "running" {
		t.Fatalf("a try in its time is %s", got)
	}
	f.now = f.now.Add(11 * time.Minute)
	f.exec(`UPDATE hosts SET last_seen = $1`, f.now)
	f.pass()
	if got := f.str(`SELECT result FROM run_environment_tries`); got != "interrupted" {
		t.Fatalf("a try past its time is %s", got)
	}
	begin(10)
	f.finish(run)
	f.pass()
	if n := f.num(`SELECT count(*) FROM run_environment_tries WHERE result = 'interrupted' AND finished_at IS NOT NULL`); n != 2 {
		t.Fatalf("%d tries are over once their run is", n)
	}
}
