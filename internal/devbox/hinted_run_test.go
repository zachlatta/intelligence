package devbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// hintedRun queues a run on host whose text names a repository the box is allowed. Its finder is still
// to choose its project. host_named is null in a run made before it was recorded.
func hintedRun(f *fixture, host string, at time.Time) string {
	f.t.Helper()
	id := f.insertRun(host, workflow.Queued, at)
	f.exec(`UPDATE workflow_runs SET input = E'Repo: /w/app\nfix it' WHERE id = $1`, id)
	return id
}

// permanentWithRoom adds permanent-2, with only /w/app and more room than seed-host but less than the box.
func permanentWithRoom(f *fixture, now time.Time) {
	f.t.Helper()
	f.exec(`INSERT INTO hosts (name, stream_id, connected, last_seen, projects, providers)
		VALUES ('permanent-2', gen_random_uuid(), true, $1, '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb, $2::jsonb)`, now, finderProviders)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('permanent-2', $1, 'hash-p-2', $2)`, f.accountID, now)
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('permanent-2', $1, 1, 8, 30, 1, 68719476736, 50000000000)`, now.Add(-time.Minute))
}

// movesOf is every move of run id, in order: a run that went to a box and came back shows both.
func (f *fixture) movesOf(id string) (moves string) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT coalesce(string_agg(kind || ' ' || to_host, ', ' ORDER BY id), '')
		FROM workflow_run_host_moves WHERE run_id = $1`, id).Scan(&moves); err != nil {
		f.t.Fatal(err)
	}
	return moves
}

// The ways the queue moves a run by itself: a run made before host_named, one nobody named a host for,
// and one on host auto.
var queueMoves = map[string]string{
	"not recorded who named its host": `UPDATE workflow_runs SET host_named = NULL WHERE id = $1`,
	"nobody named its host":           `UPDATE workflow_runs SET host_named = false WHERE id = $1`,
	"host auto":                       `UPDATE workflow_runs SET host_named = false, host_auto = true WHERE id = $1`,
}

// The queue does not send a run whose project is still to be chosen to a box, not even for as long as
// it takes to send it home again.
func TestTheQueueNeverTriesABoxForARepoLine(t *testing.T) {
	t.Parallel()
	for name, set := range queueMoves {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, now := context.Background(), t0
			f := finderFixture(t, now)
			run := hintedRun(f, "seed-host", now)
			f.exec(set, run)
			eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })
			for range 2 {
				if err := eng.StartQueued(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if h, moves := f.hostOf(run), f.movesOf(run); h != "seed-host" || moves != "" {
				t.Errorf("on %s after the moves %q, want it to stay on seed-host", h, moves)
			}
		})
	}
}

// A "Repo:" line still takes a queued run to a permanent machine that has the repository, also while a
// box has more room.
func TestARepoLineMovesAQueuedRunToAPermanentMachine(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, move func(f *fixture, eng *workflow.Engine, run string) error) {
		t.Parallel()
		now := t0
		f := finderFixture(t, now)
		permanentWithRoom(f, now)
		run := hintedRun(f, "seed-host", now)
		if err := move(f, workflow.NewEngine(f.d.Owner, func() time.Time { return now }), run); err != nil {
			t.Fatal(err)
		}
		if h, moves := f.hostOf(run), f.movesOf(run); h != "permanent-2" || moves != "auto permanent-2" {
			t.Errorf("on %s after the moves %q, want one move, to permanent-2", h, moves)
		}
	}
	t.Run("by hand", func(t *testing.T) {
		check(t, func(f *fixture, eng *workflow.Engine, run string) error {
			_, err := eng.MoveRunHost(context.Background(), f.accountID, run, workflow.HostAuto)
			return err
		})
	})
	for _, name := range []string{"nobody named its host", "host auto"} {
		t.Run(name, func(t *testing.T) {
			check(t, func(f *fixture, eng *workflow.Engine, run string) error {
				f.exec(queueMoves[name], run)
				return eng.StartQueued(context.Background())
			})
		})
	}
}

// Such a run that sits on a box already does not stay there: set to auto it goes to a permanent machine
// with room, and the queue sends it home. One a person put there, told what a box lacks, starts there.
func TestARunWithARepoLineLeavesTheBoxItIsOn(t *testing.T) {
	t.Parallel()
	auto := func(f *fixture, eng *workflow.Engine, run string) error {
		_, err := eng.MoveRunHost(context.Background(), f.accountID, run, workflow.HostAuto)
		return err
	}
	pass := func(_ *fixture, eng *workflow.Engine, _ string) error { return eng.StartQueued(context.Background()) }
	const accept = `UPDATE workflow_runs SET burst_accepted_at = now(), host_named = true WHERE id = $1`
	for _, tc := range []struct {
		name, set string
		homeFull  bool
		do        []func(f *fixture, eng *workflow.Engine, run string) error
		host      string
		moves     string
	}{
		{"set to auto, home has room", "", false, []func(*fixture, *workflow.Engine, string) error{auto}, "seed-host", "auto seed-host"},
		{"set to auto, home is full", "", true, []func(*fixture, *workflow.Engine, string) error{auto}, "devbox-f-1", ""},
		{"set to auto, home is full, then the queue", "", true, []func(*fixture, *workflow.Engine, string) error{auto, pass}, "seed-host", "home seed-host"},
		{"the queue", "", true, []func(*fixture, *workflow.Engine, string) error{pass}, "seed-host", "home seed-host"},
		{"the queue, nobody named its host", queueMoves["nobody named its host"], true, []func(*fixture, *workflow.Engine, string) error{pass}, "seed-host", "home seed-host"},
		{"a person put it there", accept, true, []func(*fixture, *workflow.Engine, string) error{pass}, "devbox-f-1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := t0
			f := finderFixture(t, now)
			if !tc.homeFull {
				f.exec(`UPDATE host_minutes SET cpu_avg_pct = 10, load1 = 0.5, mem_available_min = 60000000000 WHERE host = 'seed-host'`)
			}
			run := hintedRun(f, "devbox-f-1", now)
			if tc.set != "" {
				f.exec(tc.set, run)
			}
			eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })
			for _, do := range tc.do {
				if err := do(f, eng, run); err != nil {
					t.Fatal(err)
				}
			}
			if h, moves := f.hostOf(run), f.movesOf(run); h != tc.host || moves != tc.moves {
				t.Errorf("on %s after the moves %q, want %s after %q", h, moves, tc.host, tc.moves)
			}
		})
	}
}

// Once its project is chosen, the same run may go to a box that is allowed its repository.
func TestARunWithItsProjectChosenMayGoToABox(t *testing.T) {
	t.Parallel()
	for name, move := range map[string]func(f *fixture, eng *workflow.Engine, run string) error{
		"by hand": func(f *fixture, eng *workflow.Engine, run string) error {
			_, err := eng.MoveRunHost(context.Background(), f.accountID, run, workflow.HostAuto)
			return err
		},
		"the queue": func(_ *fixture, eng *workflow.Engine, _ string) error { return eng.StartQueued(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			now := t0
			f := finderFixture(t, now)
			run := hintedRun(f, "seed-host", now)
			f.exec(`UPDATE workflow_runs SET repo = '/w/app', project_selected = true WHERE id = $1`, run)
			if err := move(f, workflow.NewEngine(f.d.Owner, func() time.Time { return now }), run); err != nil {
				t.Fatal(err)
			}
			if h := f.hostOf(run); h != "devbox-f-1" {
				t.Errorf("on %s after the moves %q, want devbox-f-1", h, f.movesOf(run))
			}
		})
	}
}

// A line that names a repository only the box reports chooses nothing for such a run: it leaves the box
// for a permanent machine with room. With none it waits where it is, and one that a person put on the
// box, told what it lacks, starts there.
func TestARepoLineOnlyTheBoxReportsKeepsNoRunOnIt(t *testing.T) {
	t.Parallel()
	const (
		homeRoom = `UPDATE host_minutes SET cpu_avg_pct = 10, load1 = 0.5, mem_available_min = 60000000000 WHERE host = 'seed-host'`
		boxFull  = `UPDATE host_minutes SET cpu_avg_pct = 97, load1 = 7.9, mem_available_min = 1073741824 WHERE host = 'devbox-f-1'`
	)
	auto := func(f *fixture, eng *workflow.Engine, run string) error {
		_, err := eng.MoveRunHost(context.Background(), f.accountID, run, workflow.HostAuto)
		return err
	}
	pass := func(_ *fixture, eng *workflow.Engine, _ string) error { return eng.StartQueued(context.Background()) }
	type step = func(*fixture, *workflow.Engine, string) error
	for _, tc := range []struct {
		name         string
		load         []string
		onAuto       bool
		do           []step
		want         string // host, status and moves
		wantAccepted string // the same for a run a person put on the box ("": the same)
	}{
		{"set to auto, home has room", []string{homeRoom}, false, []step{auto}, "seed-host queued: auto seed-host", ""},
		{"set to auto, home is full", nil, false, []step{auto}, "devbox-f-1 queued: ", ""},
		{"set to auto, home is full, then the queue", nil, false, []step{auto, pass}, "seed-host queued: home seed-host", "devbox-f-1 finding_project: "},
		{"the queue, home has room", []string{homeRoom}, true, []step{pass}, "seed-host queued: home seed-host", "devbox-f-1 finding_project: "},
		{"the queue, home has room and the box none", []string{homeRoom, boxFull}, true, []step{pass}, "seed-host finding_project: auto seed-host", ""},
	} {
		for who, accepted := range map[string]bool{"moved there": false, "a person put it there": true} {
			t.Run(tc.name+", "+who, func(t *testing.T) {
				t.Parallel()
				now := t0
				f := finderFixture(t, now)
				f.exec(`UPDATE hosts SET projects = '[{"directory":"/w/other","name":"other","kind":"git"}]' WHERE name = 'seed-host'`)
				for _, sql := range tc.load {
					f.exec(sql)
				}
				run := hintedRun(f, "devbox-f-1", now)
				if tc.onAuto {
					f.exec(queueMoves["host auto"], run)
				}
				want := tc.want
				if accepted {
					f.exec(`UPDATE workflow_runs SET burst_accepted_at = now(), host_named = NOT host_auto WHERE id = $1`, run)
					if tc.wantAccepted != "" {
						want = tc.wantAccepted
					}
				}
				eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })
				for _, do := range tc.do {
					if err := do(f, eng, run); err != nil {
						t.Fatal(err)
					}
				}
				var status string
				if err := f.d.Owner.QueryRow(context.Background(), `SELECT status FROM workflow_runs WHERE id = $1`, run).Scan(&status); err != nil {
					t.Fatal(err)
				}
				if got := f.hostOf(run) + " " + status + ": " + f.movesOf(run); got != want {
					t.Errorf("%q, want %q", got, want)
				}
			})
		}
	}
}

// When its dependencies are done, or a person starts it anyway, a run nobody named a host for is not put
// on a box for its "Repo:" line. One on host auto is, as a new run is: its release settles its project.
func TestARepoLinePutsOnlyAHostAutoRunOnABoxAtItsRelease(t *testing.T) {
	t.Parallel()
	const (
		onlyBoxHasIt = `UPDATE hosts SET projects = '[{"directory":"/w/other","name":"other","kind":"git","originUrl":"https://github.com/example/other"}]' WHERE name = 'seed-host'`
		boxOrigin    = `UPDATE hosts SET projects = '[{"directory":"/w/app","name":"app","kind":"git","originUrl":"https://github.com/example/app"}]' WHERE name = 'devbox-f-1'`
	)
	release := func(_ *fixture, eng *workflow.Engine, _ string) error { return eng.StartQueued(context.Background()) }
	anyway := func(f *fixture, eng *workflow.Engine, run string) error {
		return eng.StartAnywayFromBrowser(context.Background(), f.accountID, run)
	}
	auto := func(f *fixture, eng *workflow.Engine, run string) error {
		_, err := eng.MoveRunHost(context.Background(), f.accountID, run, workflow.HostAuto)
		return err
	}
	for _, tc := range []struct {
		name, status, set string
		onlyBox           bool
		do                func(*fixture, *workflow.Engine, string) error
		host, moves       string
	}{
		{"released, nobody named its host, only the box has it", workflow.WaitingDependency, "nobody named its host", true, release, "seed-host", ""},
		{"started anyway, nobody named its host, only the box has it", workflow.DependencyBlocked, "nobody named its host", true, anyway, "seed-host", ""},
		{"started anyway, nobody named its host, both have it", workflow.DependencyBlocked, "nobody named its host", false, anyway, "seed-host", ""},
		{"released, host auto", workflow.WaitingDependency, "host auto", false, release, "devbox-f-1", "auto devbox-f-1"},
		{"started anyway, host auto", workflow.DependencyBlocked, "host auto", false, anyway, "devbox-f-1", "auto devbox-f-1"},
		{"waiting, set to host auto, both have it", workflow.WaitingDependency, "nobody named its host", false, auto, "seed-host", ""},
		{"waiting, set to host auto, only the box has it", workflow.WaitingDependency, "nobody named its host", true, auto, "devbox-f-1", "auto devbox-f-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := t0
			f := finderFixture(t, now)
			f.exec(boxOrigin)
			if tc.onlyBox {
				f.exec(onlyBoxHasIt)
			}
			run := hintedRun(f, "seed-host", now)
			f.exec(queueMoves[tc.set], run)
			f.exec(`UPDATE workflow_runs SET status = $2 WHERE id = $1`, run, tc.status)
			if err := tc.do(f, workflow.NewEngine(f.d.Owner, func() time.Time { return now }), run); err != nil {
				t.Fatal(err)
			}
			if h, moves := f.hostOf(run), f.movesOf(run); h != tc.host || moves != tc.moves {
				t.Errorf("on %s after the moves %q, want %s after %q", h, moves, tc.host, tc.moves)
			}
		})
	}
}
