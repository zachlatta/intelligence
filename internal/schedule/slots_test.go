package schedule

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// slotRow is one expected slot as workflow_schedule_slots says it.
type slotRow struct {
	at                                time.Time
	outcome, cause, reason, by, endBy string
	from, until                       *time.Time
	late                              *int
	hasRun                            bool
	schedule                          string
}

const slotColumns = `slot, outcome, cause, reason, gap_by, gap_until_by, gap_from, gap_until, late_seconds, run_id IS NOT NULL, schedule_id::text`

func scanSlot(r pgx.CollectableRow) (slotRow, error) {
	var s slotRow
	return s, r.Scan(&s.at, &s.outcome, &s.cause, &s.reason, &s.by, &s.endBy, &s.from, &s.until, &s.late, &s.hasRun, &s.schedule)
}

// slots are schedule id's expected slots after from and up to the fixture's clock.
func (f *fixture) slots(id string, from time.Time) []slotRow {
	f.t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT `+slotColumns+` FROM workflow_schedule_slots_between($1, $2) WHERE schedule_id = $3 ORDER BY slot`, from, f.clock.Now(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, scanSlot)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// said is each slot as "15:04 outcome/cause", for a whole day's comparison.
func said(rows []slotRow) string {
	var out []string
	for _, r := range rows {
		s := r.at.UTC().Format("02T15:04") + " " + r.outcome
		if r.cause != "" {
			s += "/" + r.cause
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

func wantSlots(t *testing.T, rows []slotRow, want ...string) {
	t.Helper()
	if got := said(rows); got != strings.Join(want, ", ") {
		t.Fatalf("slots:\n got %s\nwant %s", got, strings.Join(want, ", "))
	}
}

// day is a time on 14 December 2026 (UTC), the fixture's day.
func day(hour, minute int) time.Time { return time.Date(2026, 12, 14, hour, minute, 0, 0, time.UTC) }

// to moves the clock to at, ticks and finishes what started.
func (f *fixture) to(id string, at time.Time) {
	f.t.Helper()
	f.clock.Set(at)
	f.tick()
	f.finishRuns(id)
}

func (f *fixture) ok(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) periods(id string) (n int) {
	f.t.Helper()
	f.ok(f.pool.QueryRow(f.ctx, `SELECT count(*) FROM workflow_schedule_periods WHERE schedule_id = $1`, id).Scan(&n))
	return n
}

func isAt(p *time.Time, want time.Time) bool { return p != nil && p.Equal(want) }

func TestAPauseSaysFromWhenToWhenAndByWhom(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 * * * *"})
	f.to(id, day(10, 0))
	f.clock.Set(day(10, 30))
	f.ok(f.svc.Pause(f.ctx, f.account, browser, id))
	f.to(id, day(14, 30))
	f.ok(f.svc.Resume(f.ctx, f.account, Actor{Browser: true, Name: "owner"}, id, nil))
	f.to(id, day(15, 0))

	rows := f.slots(id, day(9, 0))
	wantSlots(t, rows, "14T10:00 started", "14T11:00 not_run/paused", "14T12:00 not_run/paused", "14T13:00 not_run/paused", "14T14:00 not_run/paused", "14T15:00 started")
	for _, r := range rows[1:5] {
		if !isAt(r.from, day(10, 30)) || !isAt(r.until, day(14, 30)) || r.by != "browser:alice" || r.endBy != "browser:owner" {
			t.Errorf("%s: paused %v by %q to %v by %q", r.at, r.from, r.by, r.until, r.endBy)
		}
		for _, want := range []string{"paused", "2026-12-14T10:30:00Z", "browser:alice", "2026-12-14T14:30:00Z", "browser:owner"} {
			if !strings.Contains(r.reason, want) {
				t.Errorf("reason %q does not say %q", r.reason, want)
			}
		}
	}
	// One record for the pause, not one for each slot: before it, it, and after it.
	if n := f.periods(id); n != 3 {
		t.Errorf("%d periods, want 3", n)
	}
}

func TestAPauseThatNeverEnds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 9 * * *"})
	f.clock.Set(day(12, 0))
	f.ok(f.svc.Pause(f.ctx, f.account, browser, id))
	// Changed meanwhile, by somebody else: still the one pause, by who paused it.
	f.clock.Set(day(12, 0).AddDate(0, 0, 3))
	f.ok(f.svc.Update(f.ctx, f.account, browser, id, Patch{Cron: ptr("0 10 * * *")}))
	f.clock.Set(day(12, 0).AddDate(0, 0, 5))
	rows := f.slots(id, day(9, 0))
	wantSlots(t, rows, "15T09:00 not_run/paused", "16T09:00 not_run/paused", "17T09:00 not_run/paused", "18T10:00 not_run/paused", "19T10:00 not_run/paused")
	for _, r := range rows {
		if !isAt(r.from, day(12, 0)) || r.until != nil || r.by != "browser:alice" || r.endBy != "" || !strings.Contains(r.reason, "still paused") {
			t.Errorf("%+v", r)
		}
	}
}

// A slot that came due just before a pause, and that the server had not fired yet, is still listed,
// with the pause as its reason.
func TestASlotDueWhenPausedIsNotLost(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 * * * *"})
	f.clock.Set(day(10, 0).Add(5 * time.Second))
	wantSlots(t, f.slots(id, day(9, 0)), "14T10:00 due/not_fired_yet")
	f.ok(f.svc.Pause(f.ctx, f.account, browser, id))
	f.clock.Set(day(11, 30))
	f.ok(f.svc.Resume(f.ctx, f.account, browser, id, nil))
	rows := f.slots(id, day(9, 0))
	wantSlots(t, rows, "14T10:00 not_run/paused", "14T11:00 not_run/paused")
	if !strings.Contains(rows[0].reason, "not fired yet") || rows[0].by != "browser:alice" {
		t.Errorf("the slot due at the pause: %+v", rows[0])
	}
}

func TestAnEditThatDropsASlotSaysSo(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		patch Patch
		want  []string
	}{
		// 12:00 was next; the new cadence has no 12:00 that day.
		"cron":     {Patch{Cron: ptr("0 9 * * *")}, []string{"14T12:00 not_run/changed", "15T09:00 started"}},
		"timezone": {Patch{Timezone: ptr("America/New_York")}, []string{"14T12:00 not_run/changed", "14T17:00 started"}},
		"interval": {Patch{Every: ptr("7h")}, []string{"14T12:00 not_run/changed", "14T16:00 started", "14T23:00 started", "15T06:00 started"}},
		// It keeps the slot, so nothing was lost.
		"the same slot": {Patch{Cron: ptr("0 12,18 * * *")}, []string{"14T12:00 started", "14T18:00 started"}},
		"its input":     {Patch{Input: ptr("Something else.")}, []string{"14T12:00 started"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			id := f.create(browser, Spec{Cron: "0 12 * * *"})
			f.clock.Set(day(10, 0))
			f.ok(f.svc.Update(f.ctx, f.account, browser, id, tt.patch))
			for at := day(10, 0); !at.After(day(9, 0).AddDate(0, 0, 1)); at = at.Add(time.Hour) {
				f.to(id, at)
			}
			rows := f.slots(id, day(9, 0))
			wantSlots(t, rows, tt.want...)
			if r := rows[0]; r.cause == "changed" && (r.by != "browser:alice" || !isAt(r.from, day(10, 0)) || !strings.Contains(r.reason, "browser:alice changed")) {
				t.Errorf("the dropped slot: %+v", r)
			}
		})
	}
}

// An edit of anything works out the next slot again, so one that had come due and not fired is
// passed over. So does a write straight to the database that moves the next slot.
func TestAnEditThatMovesTheNextSlotSaysSo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 * * * *"})
	f.clock.Set(day(10, 0).Add(3 * time.Second))
	f.ok(f.svc.Update(f.ctx, f.account, browser, id, Patch{Name: ptr("Renamed")}))
	f.to(id, day(11, 0))
	wantSlots(t, f.slots(id, day(9, 0)), "14T10:00 not_run/changed", "14T11:00 started")

	if _, err := f.pool.Exec(f.ctx, `UPDATE workflow_schedules SET next_fire_at = $2, updated_at = $3, updated_by = 'browser:alice' WHERE id = $1`, id, day(15, 0), day(11, 30)); err != nil {
		t.Fatal(err)
	}
	f.to(id, day(15, 0))
	wantSlots(t, f.slots(id, day(11, 0)), "14T12:00 not_run/changed", "14T13:00 not_run/changed", "14T14:00 not_run/changed", "14T15:00 started")
}

func TestServerDownOverOneSlotAndOverSeveral(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 * * * *", CatchUp: "30m"})
	f.to(id, day(10, 20)) // down over one slot, which still ran, late
	rows := f.slots(id, day(9, 0))
	wantSlots(t, rows, "14T10:00 started/server_down")
	if rows[0].late == nil || *rows[0].late != 1200 || !rows[0].hasRun || !strings.Contains(rows[0].reason, "20m") {
		t.Fatalf("late start: %+v", rows[0])
	}
	f.to(id, day(11, 45)) // over one slot, too late to run
	f.to(id, day(15, 10)) // over four, of which the newest ran
	f.to(id, day(18, 40)) // over three, none of which ran
	rows = f.slots(id, day(10, 0))
	wantSlots(t, rows, "14T11:00 missed/server_down",
		"14T12:00 missed/server_down", "14T13:00 missed/server_down", "14T14:00 missed/server_down", "14T15:00 started/server_down",
		"14T16:00 missed/server_down", "14T17:00 missed/server_down", "14T18:00 missed/server_down")
	for _, r := range rows[1:4] {
		if !isAt(r.from, day(12, 0)) || !isAt(r.until, day(15, 10)) || !strings.Contains(r.reason, "2026-12-14T15:00:00Z") || r.hasRun {
			t.Errorf("an earlier slot of the outage: %+v", r)
		}
	}
	// The outage is one row of the firings, and none of the periods.
	if n, p := len(f.firings(id)), f.periods(id); n != 4 || p != 1 {
		t.Errorf("%d firings and %d periods, want 4 and 1", n, p)
	}
}

// On time, skipped and refused slots are as the firing says.
func TestSlotsThatFiredKeepTheirOutcome(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 * * * *"})
	f.clock.Set(day(10, 0).Add(14 * time.Second))
	f.tick()
	f.clock.Set(day(11, 0))
	f.tick() // the first run is still live
	if _, err := f.svc.RunNow(f.ctx, f.account, browser, id, nil); err == nil {
		t.Fatal("ran beside a live run")
	}
	rows := f.slots(id, day(9, 0))
	wantSlots(t, rows, "14T10:00 started", "14T11:00 skipped/overlap")
	if !strings.Contains(rows[1].reason, "overlap skip") {
		t.Errorf("reason %q", rows[1].reason)
	}
}

func TestWaitingForApprovalCountsAsNotRunning(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	made := f.create(agent, Spec{Cron: "0 * * * *"})
	staged := f.create(agent, Spec{Cron: "0 * * * *", Paused: true})
	changed := f.create(browser, Spec{Cron: "0 * * * *"})
	f.to(changed, day(10, 0))
	f.clock.Set(day(10, 30))
	f.ok(f.svc.Update(f.ctx, f.account, agent, changed, Patch{Input: ptr("More.")}))
	f.clock.Set(day(11, 30))
	for _, id := range []string{made, staged, changed} {
		f.ok(f.svc.Approve(f.ctx, f.account, browser, id))
	}
	f.to(made, day(12, 0))
	f.finishRuns(changed)

	rows := f.slots(made, day(9, 0))
	wantSlots(t, rows, "14T10:00 not_run/waiting_for_approval", "14T11:00 not_run/waiting_for_approval", "14T12:00 started")
	for _, want := range []string{"waiting for approval", "host:host-1", "2026-12-14T09:00:00Z", "2026-12-14T11:30:00Z", "browser:alice"} {
		if !strings.Contains(rows[0].reason, want) {
			t.Errorf("reason %q does not say %q", rows[0].reason, want)
		}
	}
	// Made paused by a host: it waits for approval, and once approved is paused as it was made.
	rows = f.slots(staged, day(9, 0))
	wantSlots(t, rows, "14T10:00 not_run/waiting_for_approval", "14T11:00 not_run/waiting_for_approval", "14T12:00 not_run/paused")
	if rows[2].by != "host:host-1" || !isAt(rows[2].from, day(9, 0)) {
		t.Errorf("paused by %q from %v", rows[2].by, rows[2].from)
	}
	wantSlots(t, f.slots(changed, day(9, 0)), "14T10:00 started", "14T11:00 not_run/waiting_for_approval", "14T12:00 started")
}

// While it waits for good, too: nobody approves it.
func TestStillWaitingForApproval(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(agent, Spec{Every: "3h"})
	f.to(id, day(16, 0))
	rows := f.slots(id, day(9, 0))
	wantSlots(t, rows, "14T12:00 not_run/waiting_for_approval", "14T15:00 not_run/waiting_for_approval")
	if rows[0].until != nil || !strings.Contains(rows[0].reason, "not approved yet") {
		t.Errorf("%+v", rows[0])
	}
}

// An ended schedule has no slots, unless it was started again: then those between are its end's.
func TestSlotsWhileEnded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 * * * *", MaxRuns: ptr(1)})
	f.to(id, day(10, 0))
	f.to(id, day(12, 30))
	wantSlots(t, f.slots(id, day(9, 0)), "14T10:00 started")
	f.ok(f.svc.Update(f.ctx, f.account, browser, id, Patch{MaxRuns: ptr(5)}))
	f.ok(f.svc.Resume(f.ctx, f.account, browser, id, nil))
	f.to(id, day(13, 0))
	rows := f.slots(id, day(9, 0))
	wantSlots(t, rows, "14T10:00 started", "14T11:00 not_run/ended", "14T12:00 not_run/ended", "14T13:00 started")
	if !strings.Contains(rows[1].reason, "ran its 1 runs") {
		t.Errorf("reason %q", rows[1].reason)
	}
}

func TestAOneShotPausedOverItsSlot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{At: ptr(day(10, 0))})
	f.clock.Set(day(9, 30))
	f.ok(f.svc.Pause(f.ctx, f.account, browser, id))
	f.clock.Set(day(10, 30))
	wantSlots(t, f.slots(id, day(9, 0)), "14T10:00 not_run/paused")
	f.ok(f.svc.Resume(f.ctx, f.account, browser, id, nil))
	f.tick() // it still runs, late because it was paused
	wantSlots(t, f.slots(id, day(9, 0)), "14T10:00 started/paused")
}

// A slot with neither a firing nor a period that explains it is said to be just that.
func TestAGapWithNoRecordIsNotExplained(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 * * * *"})
	f.to(id, day(10, 0))
	f.to(id, day(11, 0))
	f.to(id, day(12, 0))
	if _, err := f.pool.Exec(f.ctx, `DELETE FROM workflow_schedule_firings WHERE slot = $1`, day(11, 0)); err != nil {
		t.Fatal(err)
	}
	rows := f.slots(id, day(9, 0))
	wantSlots(t, rows, "14T10:00 started", "14T11:00 not_recorded/not_recorded", "14T12:00 started")
	if rows[1].by != "" || rows[1].from != nil || !strings.HasPrefix(rows[1].reason, "not recorded") {
		t.Errorf("%+v", rows[1])
	}
}

// Two servers that pause, resume and tick at once leave one unbroken line of periods, one open.
func TestTwoServersRecordOneGap(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 * * * *", CatchUp: "0s"})
	second := &Service{DB: f.pool, Engine: f.svc.Engine, Now: f.clock.Now}
	both := func(do func(s *Service) error) {
		t.Helper()
		var wg sync.WaitGroup
		for _, s := range []*Service{f.svc, second, f.svc, second} {
			wg.Go(func() {
				if err := do(s); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if t.Failed() {
			t.FailNow()
		}
	}
	tick := func(s *Service) error { return s.Tick(f.ctx) }
	f.clock.Set(day(12, 30)) // down over three slots
	both(tick)
	f.clock.Set(day(12, 40))
	both(func(s *Service) error { return s.Pause(f.ctx, f.account, browser, id) })
	both(tick)
	f.clock.Set(day(14, 30))
	both(func(s *Service) error { return s.Resume(f.ctx, f.account, browser, id, nil) })
	f.clock.Set(day(15, 0))
	both(tick)
	rows := f.slots(id, day(9, 0))
	wantSlots(t, rows, "14T10:00 missed/server_down", "14T11:00 missed/server_down", "14T12:00 missed/server_down",
		"14T13:00 not_run/paused", "14T14:00 not_run/paused", "14T15:00 started")
	if r := rows[3]; !isAt(r.from, day(12, 40)) || !isAt(r.until, day(14, 30)) {
		t.Errorf("paused from %v to %v", r.from, r.until)
	}
	if n, p := len(f.firings(id)), f.periods(id); n != 2 || p != 3 {
		t.Errorf("%d firings and %d periods, want 2 and 3", n, p)
	}

	// All at once, in any order: whatever won, the periods join and one is open.
	for i := range 6 {
		f.clock.Set(day(16+i%2, 0))
		var wg sync.WaitGroup
		for _, s := range []*Service{f.svc, second} {
			wg.Go(func() { _ = s.Pause(f.ctx, f.account, browser, id) })
			wg.Go(func() { _ = s.Resume(f.ctx, f.account, browser, id, nil) })
			wg.Go(func() { _ = s.Tick(f.ctx) })
		}
		wg.Wait()
	}
	var open, broken int
	f.ok(f.pool.QueryRow(f.ctx, `SELECT count(*) FILTER (WHERE ended_at IS NULL), count(*) FILTER (WHERE ended_at IS DISTINCT FROM next AND next IS NOT NULL)
		FROM (SELECT ended_at, lead(started_at) OVER (ORDER BY id) AS next FROM workflow_schedule_periods WHERE schedule_id = $1) p`, id).Scan(&open, &broken))
	if open != 1 || broken != 0 {
		t.Errorf("%d open periods and %d broken joins, want 1 and 0", open, broken)
	}
}

// The database lists the slots the scheduler fires at: the same instants, through clock changes in
// either direction, on both sides of Greenwich, whatever the zone of the session that asks.
func TestTheDatabaseFindsTheSchedulersSlots(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	zones := []string{"", "UTC", "America/New_York", "America/Los_Angeles", "Europe/Berlin", "Europe/London", "Australia/Lord_Howe", "Asia/Kolkata", "CET", "EST5EDT"}
	crons := []string{"0 5 * * *", "30 2 * * *", "30 1 * * *", "0 * * * *", "*/20 1-3 * * *", "15 0,6,7,8 * * 1-5", "0 9 1,15 * MON", "0 10 */3 * *",
		"5/25 */6 * mar,OCT,11 sun-tue", "@daily", "@Hourly", "0 0 * * 7", "0 0 13 * */2", "07 4 29 2 *"}
	starts := []time.Time{time.Date(2026, 3, 6, 7, 0, 0, 0, time.UTC), time.Date(2026, 3, 27, 12, 30, 0, 0, time.UTC), time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 23, 3, 0, 0, 0, time.UTC), time.Date(2026, 10, 30, 5, 0, 0, 0, time.UTC), time.Date(2028, 2, 27, 0, 0, 0, 0, time.UTC)}
	for i, zone := range zones {
		if _, err := tx.Exec(t.Context(), `SELECT set_config('timezone', $1, true)`, []string{"UTC", "America/New_York", "Asia/Tokyo"}[i%3]); err != nil {
			t.Fatal(err)
		}
		for _, cron := range crons {
			for _, from := range starts {
				compareSlots(t, tx, Schedule{Cron: cron, Timezone: zone, CreatedAt: from}, from, from.AddDate(0, 0, 6))
			}
		}
	}
	made := time.Date(2026, 3, 7, 10, 11, 12, 345678000, time.UTC)
	for _, every := range []int{60 * 7, 3600, 90061} {
		compareSlots(t, tx, Schedule{EverySeconds: &every, CreatedAt: made}, made.Add(-time.Hour), made.AddDate(0, 0, 3))
		compareSlots(t, tx, Schedule{EverySeconds: &every, CreatedAt: made}, made.Add(5*time.Hour), made.AddDate(0, 0, 3))
	}
	compareSlots(t, tx, Schedule{RunAt: &made}, made.Add(-time.Second), made)
	compareSlots(t, tx, Schedule{RunAt: &made}, made, made.Add(time.Hour))

	// What the scheduler could not read has no slots, and does not stop the view.
	for _, bad := range []Schedule{{Cron: "61 * * * *"}, {Cron: "* * *"}, {Cron: "@often"}, {Cron: "a * * * *"}, {Cron: "5-1 * * * *"}, {Cron: "*/0 * * * *"}, {Cron: "1,,2 * * * *"}, {Cron: "0 5 * * *", Timezone: "Mars/Olympus"}} {
		if got := databaseSlots(t, tx, bad, made, made.AddDate(0, 0, 3)); len(got) != 0 {
			t.Errorf("%q in %q: %d slots", bad.Cron, bad.Timezone, len(got))
		}
	}
}

func databaseSlots(t *testing.T, tx pgx.Tx, s Schedule, from, until time.Time) []string {
	t.Helper()
	rows, err := tx.Query(t.Context(), `SELECT slot FROM workflow_schedule_cadence_slots($1, $2, $3, $4, $5, $6, $7) slot ORDER BY slot`,
		s.Cron, s.Timezone, s.EverySeconds, s.CreatedAt, s.RunAt, from, until)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (string, error) {
		var at time.Time
		err := r.Scan(&at)
		return at.UTC().Format(time.RFC3339Nano), err
	})
	if err != nil {
		t.Fatalf("%q %q: %v", s.Cron, s.Timezone, err)
	}
	return got
}

func compareSlots(t *testing.T, tx pgx.Tx, s Schedule, from, until time.Time) {
	t.Helper()
	c, err := cadenceOf(s)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for at, ok := c.next(from); ok && !at.After(until); at, ok = c.next(at) {
		want = append(want, at.UTC().Format(time.RFC3339Nano))
	}
	if got := databaseSlots(t, tx, s, from, until); !slices.Equal(got, want) {
		t.Errorf("%q in %q after %s:\n got %v\nwant %v", s.Cron, s.Timezone, from, got, want)
	}
}

// Through both clock changes of a zone, every slot fired is one slot listed, and a pause over the
// change lists each lost slot once.
func TestSlotsThroughAClockChange(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		start time.Time
		pause bool
		want  []string
	}{
		"spring forward":        {time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC), false, []string{"08T07:30 started", "09T06:30 started"}},
		"spring forward paused": {time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC), true, []string{"08T07:30 not_run/paused", "09T06:30 not_run/paused"}},
	} {
		t.Run(name, func(t *testing.T) { t.Parallel(); throughChange(t, "30 2 * * *", tt.start, tt.pause, tt.want) })
	}
	for name, tt := range map[string]struct {
		start time.Time
		pause bool
		want  []string
	}{
		"fall back":        {time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC), false, []string{"01T05:30 started", "02T06:30 started"}},
		"fall back paused": {time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC), true, []string{"01T05:30 not_run/paused", "02T06:30 not_run/paused"}},
	} {
		t.Run(name, func(t *testing.T) { t.Parallel(); throughChange(t, "30 1 * * *", tt.start, tt.pause, tt.want) })
	}
}

func throughChange(t *testing.T, cron string, start time.Time, pause bool, want []string) {
	f := newFixture(t)
	f.clock.Set(start)
	id := f.create(browser, Spec{Cron: cron, Timezone: "America/New_York"})
	if pause {
		f.clock.Set(start.Add(time.Minute))
		f.ok(f.svc.Pause(f.ctx, f.account, browser, id))
	}
	for at := start; at.Before(start.Add(48 * time.Hour)); at = at.Add(30 * time.Minute) {
		f.to(id, at)
	}
	wantSlots(t, f.slots(id, start), want...)
}

// Recording changes nothing about when a schedule fires or what it starts: the same days with the
// recording off come to the same firings, runs and next slots.
func TestRecordingChangesNoFiring(t *testing.T) {
	t.Parallel()
	// Two schedules due at one instant fire in no set order, so firings are compared by slot and name.
	story := func(t *testing.T, recording bool) string {
		f := newFixture(t)
		if !recording {
			for _, q := range []string{`ALTER TABLE workflow_schedules DISABLE TRIGGER workflow_schedules_record_period`,
				`ALTER TABLE workflow_schedule_firings DISABLE TRIGGER workflow_schedule_firings_first_slot`} {
				if _, err := f.pool.Exec(f.ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() {
				for _, q := range []string{`ALTER TABLE workflow_schedules ENABLE TRIGGER workflow_schedules_record_period`,
					`ALTER TABLE workflow_schedule_firings ENABLE TRIGGER workflow_schedule_firings_first_slot`} {
					if _, err := f.pool.Exec(f.ctx, q); err != nil {
						t.Error(err)
					}
				}
			})
		}
		var out strings.Builder
		ids := []string{
			f.create(browser, Spec{Name: "hourly", Cron: "0 * * * *", Timezone: "America/New_York"}),
			f.create(browser, Spec{Name: "often", Every: "10m", CatchUp: "5m", Overlap: OverlapQueue}),
			f.create(browser, Spec{Name: "bounded", Every: "45m", MaxRuns: ptr(3), Overlap: OverlapAllow}),
			f.create(browser, Spec{Name: "once", At: ptr(day(11, 0))}),
			f.create(agent, Spec{Name: "staged", Cron: "30 * * * *"}),
		}
		note := func() {
			for _, id := range ids {
				s := f.get(id)
				fmt.Fprintf(&out, "%s %s %s next %v fired %d last %v ended %q rev %d\n", f.clock.Now().Format("15:04"), s.Name, s.Status, s.NextFireAt, s.FiredCount, s.LastFiredAt, s.EndReason, s.Revision)
			}
		}
		for i, at := range []time.Time{day(9, 10), day(10, 0), day(10, 7), day(12, 41), day(13, 0), day(15, 30), day(16, 0), day(20, 0), day(21, 0)} {
			f.clock.Set(at)
			switch i {
			case 2:
				f.ok(f.svc.Pause(f.ctx, f.account, browser, ids[0]))
				f.ok(f.svc.Approve(f.ctx, f.account, browser, ids[4]))
			case 5:
				f.ok(f.svc.Resume(f.ctx, f.account, browser, ids[0], nil))
				f.ok(f.svc.Update(f.ctx, f.account, browser, ids[1], Patch{Every: ptr("25m")}))
			}
			f.tick()
			note()
			if i%2 == 1 {
				f.finishRuns(ids[0])
			}
		}
		rows, err := f.pool.Query(f.ctx, `SELECT concat_ws(' ', s.name, f.slot AT TIME ZONE 'UTC', f.kind, f.outcome, regexp_replace(f.reason, '[0-9a-f-]{36}', 'RUN', 'g'), f.actor, f.schedule_revision, r.title, md5(replace(r.input, s.id::text, '')))
			FROM workflow_schedule_firings f JOIN workflow_schedules s ON s.id = f.schedule_id LEFT JOIN workflow_runs r ON r.id = f.run_id ORDER BY f.slot, s.name, f.id`)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out.String() + strings.Join(lines, "\n")
	}
	with, without := story(t, true), story(t, false)
	if with != without {
		t.Errorf("recording changed what fired.\nwith:\n%s\n\nwithout:\n%s", with, without)
	}
	if !strings.Contains(with, "missed") || !strings.Contains(with, "started") {
		t.Errorf("the story is too short to tell: %s", with)
	}
}

// The record of a schedule paused and resumed for ever is bounded: past the bound the oldest
// periods become one, whose unfired slots are still listed, as not recorded.
func TestThePeriodsKeptAreBounded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.create(browser, Spec{Cron: "0 * * * *"})
	at := day(9, 30)
	for range 260 { // 520 periods
		f.clock.Set(at)
		f.ok(f.svc.Pause(f.ctx, f.account, browser, id))
		f.clock.Set(at.Add(time.Hour))
		f.ok(f.svc.Resume(f.ctx, f.account, browser, id, nil))
		at = at.Add(2 * time.Hour)
	}
	if n := f.periods(id); n != 500 {
		t.Errorf("%d periods, want 500", n)
	}
	rows := f.slots(id, day(9, 0))
	// The clock stops at a resume, so the last pause's slot is the newest.
	if len(rows) != 519 {
		t.Fatalf("%d slots, want 519", len(rows))
	}
	if first := rows[0]; first.outcome != "not_recorded" || !first.at.Equal(day(10, 0)) {
		t.Errorf("the oldest slot: %+v", first)
	}
	if last := rows[len(rows)-1]; last.cause != "paused" {
		t.Errorf("the newest slot: %+v", last)
	}
	// Firing on for ever adds none.
	for range 30 {
		at = at.Add(time.Hour)
		f.to(id, at)
	}
	if n := f.periods(id); n != 500 {
		t.Errorf("%d periods after firing on, want 500", n)
	}
	// And they go with the schedule.
	f.ok(f.svc.Delete(f.ctx, f.account, browser, id))
	if n := f.periods(id); n != 0 {
		t.Errorf("%d periods outlive their schedule", n)
	}
}

// The check is one query of the view, through the account's own read-only role: the last 30 days
// of its schedules and no one else's.
func TestAnAccountReadsItsSlotsInOneQuery(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	f := newFixtureOn(t, d)
	if err := db.CheckContract(f.ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Hour).Add(30 * time.Minute)
	f.clock.Set(now.AddDate(0, 0, -40))
	id := f.create(browser, Spec{Cron: "0 * * * *"})
	f.clock.Set(f.clock.Now().Add(time.Minute))
	f.ok(f.svc.Pause(f.ctx, f.account, browser, id))
	count := func(account int64) (n int, causes []string) {
		t.Helper()
		pool, err := f.roles.Pool(f.ctx, f.reader[account])
		if err != nil {
			t.Fatal(err)
		}
		f.ok(pool.QueryRow(f.ctx, `SELECT count(*), coalesce(array_agg(DISTINCT cause), '{}') FROM workflow_schedule_slots`).Scan(&n, &causes))
		return n, causes
	}
	if n, causes := count(f.account); n < 30*24-1 || n > 30*24+1 || !slices.Equal(causes, []string{"paused"}) {
		t.Errorf("%d slots because of %v, want 30 days of hourly ones, paused", n, causes)
	}
	if n, _ := count(f.other); n != 0 {
		t.Errorf("another account reads %d of them", n)
	}
}
