package fleet

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// TestSettingAHostAsItIsAuditsNothing: the audit log lists changes, so archiving, unarchiving or
// marking a host as it already is adds no row, and each real change adds one.
func TestSettingAHostAsItIsAuditsNothing(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	ctx, now := t.Context(), time.Now().UTC()
	if err := r.Attach(ctx, "host-1", streamA, now); err != nil {
		t.Fatal(err)
	}
	archive := func(on bool) func() error { return func() error { return r.SetArchived(ctx, "host-1", on, now) } }
	intermittent := func(on bool) func() error { return func() error { return r.SetIntermittent(ctx, "host-1", on) } }
	want := 0
	for i, step := range []struct {
		do      func() error
		changes int
	}{
		{archive(false), 0}, {archive(true), 1}, {archive(true), 0}, {archive(false), 1}, {archive(false), 0},
		{intermittent(false), 0}, {intermittent(true), 1}, {intermittent(true), 0}, {intermittent(false), 1},
	} {
		if err := step.do(); err != nil {
			t.Fatal(err)
		}
		want += step.changes
		var got int
		if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE object_id = 'host-1'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("after step %d: %d audit rows, want %d", i, got, want)
		}
	}
}
