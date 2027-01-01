package scheduler

import (
	"cmp"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// build books the making of a saved setup that run asked for, with services beside its container, and says
// why not.
func (f *fixture) build(run string, services int64) string {
	f.t.Helper()
	var why string
	if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
		size, _, _, err := request(ctx, tx, run)
		if err != nil {
			return err
		}
		r, noRoom, err := SetupBuildRoom(ctx, tx, run, size, services, f.now)
		if why = noRoom; err != nil || why != "" {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO containers (kind, status, account_id, host, run_id, repo, commit_sha, fingerprint, mem, created_at, expires_at)
			SELECT 'build', 'running', account_id, host, id, repo, repeat('a', 40), repeat('b', 64), $2, $3, $3::timestamptz + interval '1 hour' FROM workflow_runs WHERE id = $1`,
			run, r.Mem+services, f.now)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return why
}

func (f *fixture) builds() string {
	f.t.Helper()
	return f.str(`SELECT coalesce(string_agg(status, ',' ORDER BY created_at, status), '') FROM containers WHERE kind = 'build'`)
}

// The making of a saved setup takes only room that is to spare, once: another finds that much less.
func TestASavedSetupIsMadeInSpareRoom(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("a", hostSpec{mem: 16 * gib}) // 14 GiB to give
	run := f.enqueue("run", Request{Mem: 6 * gib}, 0)
	f.pass()
	if why := f.build(run, 3*gib); !strings.Contains(why, "needs 9.0 GiB") || !strings.Contains(why, "8.0 GiB to spare") {
		t.Fatalf("too large: %q", why)
	}
	if why := f.build(run, 1*gib); why != "" {
		t.Fatalf("with room: %q", why)
	}
	if why := f.build(run, 0); !strings.Contains(why, "1.0 GiB to spare") {
		t.Fatalf("a second one: %q", why)
	}
	f.pass()
	if got := f.builds(); got != "running" {
		t.Fatalf("with nobody waiting it is %s", got)
	}
}

// No run waits for it: one that fits beside it leaves it alone, and one that needs its room is placed in the
// same pass and ends it. So are a run's services and its try.
func TestARunTakesTheRoomOfASavedSetup(t *testing.T) {
	t.Parallel()
	for what, c := range map[string]struct {
		take func(f *fixture, run string)
		want string
	}{
		"a run beside it": {func(f *fixture, _ string) {
			r := f.enqueue("small", Request{Mem: 4 * gib}, 0)
			f.pass()
			if f.placedOn(r) != "a" {
				f.t.Error("the small run waits")
			}
		}, "running"},
		"a run that needs its room": {func(f *fixture, _ string) {
			r := f.enqueue("large", Request{Mem: 8 * gib}, 0)
			f.pass()
			if f.placedOn(r) != "a" {
				f.t.Errorf("the run waits: %s", f.str(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, r))
			}
		}, "yielded"},
		"a run's services": {func(f *fixture, run string) {
			if why := f.bookServices(run, 6*gib); why != "" {
				f.t.Errorf("no room for them: %s", why)
			}
		}, "yielded"},
		"a run's try": {func(f *fixture, run string) {
			if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
				_, _, why, err := TryRoom(ctx, tx, run, Request{CPUs: 1, Mem: 4 * gib}, 2*gib, f.now)
				if why != "" {
					f.t.Errorf("no room for it: %s", why)
				}
				return err
			}); err != nil {
				f.t.Fatal(err)
			}
		}, "yielded"},
		"a V1 run waiting for a model": {func(f *fixture, _ string) {
			id := f.run("paseo", "a", "v1", 0)
			f.exec(`UPDATE workflow_runs SET queue_reason = 'waiting for a model' WHERE id = $1`, id)
			f.pass()
		}, "running"},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.t = t
			f.host("a", hostSpec{mem: 16 * gib}) // 14 GiB to give
			run := f.enqueue("run", Request{Mem: 4 * gib}, 0)
			f.pass()
			if why := f.build(run, 1*gib); why != "" {
				t.Fatal(why)
			}
			c.take(f, run)
			if got := f.builds(); got != c.want {
				t.Errorf("it is %s, want %s", got, c.want)
			}
		})
	}
}

// The memory it uses, which the host's newest minute has as taken, does not count against a run either.
func TestTheMeasuredMemoryOfASavedSetupIsNoRunsLoss(t *testing.T) {
	t.Parallel()
	h := &host{allocMem: 14 * gib, bookedMem: 4 * gib, buildMem: 5 * gib, measuredBuildMem: 5 * gib, measured: true, measuredMem: 5 * gib}
	if got, want := h.freeMem(), 9*gib; got > 10*gib || got < want {
		t.Errorf("a run finds %s", gibs(got))
	}
	if got, want := h.spareMem(), 5*gib-h.memoryMargin(); got != want {
		t.Errorf("fully measured build leaves %s, want %s", gibs(got), gibs(want))
	}
	h.measuredBuildMem = 2 * gib
	if got, want := h.spareMem(), 2*gib-h.memoryMargin(); got != want {
		t.Errorf("partly measured build leaves %s, want %s", gibs(got), gibs(want))
	}
	h.measuredBuildMem = 0 // begun since: what it will take is still free
	h.measuredMem = 10 * gib
	if got := h.freeMem(); got > 10*gib || got < 9*gib {
		t.Errorf("a run finds %s beside one that began just now", gibs(got))
	}
}

func TestPlacementBesideMeasuredSetup(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("a", hostSpec{mem: 16 * gib})
	run := f.enqueue("run", Request{Mem: 4 * gib}, 0)
	f.pass()
	f.exec(`UPDATE workflow_runs SET status = 'running' WHERE id = $1`, run)
	if why := f.build(run, 0); why != "" {
		t.Fatal(why)
	}
	minute := f.now.Truncate(time.Minute)
	f.uses(minute, 4*gib)
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('a', $1, 12, 16, 10, 1, $2, $3)`, minute, 16*gib, 8*gib)
	next := f.enqueue("next", Request{Mem: 4 * gib}, 0)
	f.pass()
	if got := f.placedOn(next); got != "a" {
		t.Fatalf("placed on %q", got)
	}
	if got := f.builds(); got != "running" {
		t.Errorf("build = %s, want running", got)
	}
}

// None starts while a run waits, and one whose host never says how it ended is over at its time.
func TestSavedSetupsGiveWay(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("a", hostSpec{mem: 16 * gib})
	run := f.enqueue("run", Request{Mem: 4 * gib}, 0)
	f.pass()
	waits := f.enqueue("waits", Request{Mem: 12 * gib}, 0)
	f.pass()
	if why := f.build(run, 0); why != "a run waits for room" {
		t.Fatalf("beside a waiting run: %q", why)
	}
	f.finish(waits)
	if why := f.build(run, 0); why != "" {
		t.Fatal(why)
	}
	f.now = f.now.Add(2 * time.Hour)
	f.exec(`UPDATE hosts SET last_seen = $1`, f.now)
	f.pass()
	if got := f.builds(); got != "interrupted" {
		t.Errorf("past its time it is %s", got)
	}
}

// The host's newest minute was measured with what the makings on it used then, and a run finds the host as if they
// had not been there: it has no more room than that, and no less. Each case is run with a making and
// without one, whose host then has that much more available.
func TestARunFindsTheHostAsWithoutASavedSetup(t *testing.T) {
	t.Parallel()
	const sec = time.Second
	for what, c := range map[string]struct {
		uses, avail int64         // halves of a GiB: what it used in the newest minute, and what that had available
		later       int64         // what it used since, if not that
		age         time.Duration // of the making; the newest minute began a minute ago
		over        string        // its result, for one that is over
		removed     time.Duration // how long ago its container went; 0: it is there
		gone        bool          // the newest minute began after that
		mem         []int64       // of the runs queued, GiB
		want        string
	}{
		"it uses little of what it booked":        {uses: 1, avail: 12, age: 240 * sec, mem: []int64{6}, want: "waits"},
		"two runs in one pass":                    {uses: 10, avail: 14, age: 240 * sec, mem: []int64{4, 4}, want: "a a"},
		"two minutes old":                         {uses: 10, avail: 14, age: 120 * sec, mem: []int64{8}, want: "a"},
		"begun in the newest minute":              {uses: 10, avail: 14, age: 50 * sec, mem: []int64{8}, want: "a"},
		"begun since":                             {uses: 0, later: 10, avail: 24, age: 0, mem: []int64{8}, want: "a"},
		"over 20 seconds ago":                     {uses: 10, avail: 14, age: 360 * sec, over: "saved", removed: 20 * sec, mem: []int64{8}, want: "a"},
		"yielded, its container still there":      {uses: 10, avail: 14, age: 360 * sec, over: "yielded", mem: []int64{8}, want: "a"},
		"gone before the newest minute began":     {uses: 10, avail: 14, age: 360 * sec, over: "saved", removed: 70 * sec, gone: true, mem: []int64{8}, want: "waits"},
		"it uses more now than in the minute":     {uses: 1, later: 10, avail: 12, age: 240 * sec, mem: []int64{6}, want: "waits"},
		"it says it uses more than it has booked": {uses: 40, avail: 6, age: 240 * sec, mem: []int64{8}, want: "waits"},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			place := func(build bool) string {
				f := setup(t)
				f.now = f.now.Truncate(time.Minute).Add(10 * sec)
				f.exec(`UPDATE hosts SET last_seen = $1`, f.now)
				f.host("a", hostSpec{mem: 16 * gib}) // 14 GiB to give
				run := f.enqueue("run", Request{CPUs: 1, Mem: 4 * gib}, 0)
				f.pass()
				f.exec(`UPDATE workflow_runs SET status = 'running' WHERE id = $1`, run)
				minute, avail := f.now.Truncate(time.Minute).Add(-time.Minute), c.avail
				if build {
					if why := f.build(run, 1*gib); why != "" {
						t.Fatal(why)
					}
					f.exec(`UPDATE containers SET created_at = $1`, f.now.Add(-c.age))
					if c.over != "" {
						f.exec(`UPDATE containers SET status = $1, finished_at = $2`, c.over, f.now.Add(-max(c.removed, 20*sec)))
					}
					if c.removed > 0 {
						f.exec(`UPDATE containers SET removed_at = $1`, f.now.Add(-c.removed))
					}
					at := minute
					if c.gone {
						at = minute.Add(-time.Minute)
						f.exec(`UPDATE containers SET removed_at = $1`, minute)
					}
					f.uses(at, c.uses*gib/2)
					if c.later > 0 {
						f.uses(minute.Add(time.Minute), c.later*gib/2)
					}
				} else if !c.gone && c.uses <= 10 {
					avail += c.uses
				} else if !c.gone {
					avail += 10 // what it booked
				}
				f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
					VALUES ('a', $1, 12, 16, 10, 1, $2, $3)`, minute, 16*gib, avail*gib/2)
				var ids, out []string
				for i, m := range c.mem {
					ids = append(ids, f.enqueue("next", Request{CPUs: 1, Mem: m * gib}, time.Duration(len(c.mem)-i)*time.Second))
				}
				f.pass()
				for _, id := range ids {
					out = append(out, cmp.Or(f.placedOn(id), "waits"))
				}
				return strings.Join(out, " ")
			}
			if got := place(false); got != c.want {
				t.Errorf("without one: %s, want %s", got, c.want)
			}
			if got := place(true); got != c.want {
				t.Errorf("with one: %s, want %s", got, c.want)
			}
		})
	}
}

// uses says that the makings there are used mem in minute.
func (f *fixture) uses(minute time.Time, mem int64) {
	f.t.Helper()
	f.exec(`UPDATE containers SET state = jsonb_build_object('mem_minutes', jsonb_build_array(jsonb_build_array($1::timestamptz, $2::bigint)) || coalesce(state -> 'mem_minutes', '[]'))`, minute, mem)
}

// A making that another transaction has is not waited for.
func TestYieldingWaitsForNobody(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("a", hostSpec{mem: 16 * gib})
	run := f.enqueue("run", Request{Mem: 4 * gib}, 0)
	f.pass()
	if why := f.build(run, 0); why != "" {
		t.Fatal(why)
	}
	yield := func() {
		t.Helper()
		if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
				return err
			}
			return YieldBuild(ctx, tx, "a", f.now)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT FROM containers FOR UPDATE`); err != nil {
			return err
		}
		yield()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.builds(); got != "running" {
		t.Fatalf("held by another it is %s", got)
	}
	if yield(); f.builds() != "yielded" {
		t.Errorf("it is %s", f.builds())
	}
}

// Nor does a pass wait for one, as it goes over those that are to end.
func TestEndingMakingsWaitsForNobody(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("a", hostSpec{mem: 16 * gib})
	run := f.enqueue("run", Request{Mem: 4 * gib}, 0)
	f.pass()
	if why := f.build(run, 0); why != "" {
		t.Fatal(why)
	}
	f.exec(`UPDATE containers SET expires_at = $1`, f.now)
	if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT FROM containers FOR UPDATE`); err != nil {
			return err
		}
		held, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return f.s.endBuilds(held)
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.builds(); got != "running" {
		t.Fatalf("held by another it is %s", got)
	}
	if f.pass(); f.builds() != "interrupted" {
		t.Errorf("it is %s", f.builds())
	}
}
