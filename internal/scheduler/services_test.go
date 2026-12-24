package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"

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
