package web

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// history records host's minutes from ago back to until back, with used of its 100 GiB in use.
func (f *placementFleet) history(t *testing.T, host string, ago, until time.Duration, used float64) {
	t.Helper()
	now := f.clock.Now()
	ownerExec(t, f.d, `INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		SELECT $1, m, 12, 8, 5, 1, 107374182400, (107374182400 * (1 - $4::float8))::bigint FROM generate_series($2::timestamptz, $3::timestamptz, interval '1 minute') m
		ON CONFLICT DO NOTHING`, host, now.Add(-ago), now.Add(-until), used)
}

// The queue moves a run by itself only to a host that has had room for it most of the last hours: the
// run comes back to that host's queue after each answer. A host whose memory is free for a minute is
// not chosen, unless a person chooses it; a host that is new, or a burst devbox, is judged by now.
func TestTheQueueMovesARunOnlyToAHostThatUsuallyHasRoom(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, f *placementFleet)
		want  string
	}{
		{"a brief peak of free memory", func(t *testing.T, f *placementFleet) {
			f.history(t, "host-b", 5*time.Hour, 3*time.Minute, 0.93)
		}, "host-a"},
		{"steady room", func(t *testing.T, f *placementFleet) {
			f.history(t, "host-b", 5*time.Hour, 3*time.Minute, 0.3)
		}, "host-b"},
		{"room for most of the time", func(t *testing.T, f *placementFleet) {
			f.history(t, "host-b", 5*time.Hour, 3*time.Hour, 0.93)
			f.history(t, "host-b", 3*time.Hour, 3*time.Minute, 0.3)
		}, "host-b"},
		{"too little history", func(t *testing.T, f *placementFleet) {
			f.history(t, "host-b", 30*time.Minute, 3*time.Minute, 0.93)
		}, "host-b"},
		{"full long ago", func(t *testing.T, f *placementFleet) {
			f.history(t, "host-b", 30*time.Hour, 20*time.Hour, 0.93)
			f.history(t, "host-b", 2*time.Hour, 3*time.Minute, 0.3)
		}, "host-b"},
		{"a burst devbox", func(t *testing.T, f *placementFleet) {
			f.history(t, "host-b", 5*time.Hour, 3*time.Minute, 0.93)
			ownerExec(t, f.d, `UPDATE hosts SET ephemeral = true WHERE name = 'host-b'`)
			ownerExec(t, f.d, `INSERT INTO devbox_instances (account_id, host_name, provider, state, hourly_usd, created_at, ready_at, hard_expires_at)
				SELECT account_id, 'host-b', 'hetzner_auction', 'ready', 0.18, $1::timestamptz, $1::timestamptz, $1::timestamptz + interval '8 hours' FROM host_keys WHERE host = 'host-b'`, f.clock.Now())
			allowOnBoxes(t, f.d, f.wf, "host-a", "/w/app")
		}, "host-b"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t)
			f.load(t, "host-a", 97, 0.5)
			f.load(t, "host-b", 5, 0.97)
			run := startRun(t, f.h, f.wf, "Fix the login page")
			if got := runField(t, f.h, run, "status"); got != "queued" {
				t.Fatalf("run on full host-a = %v, want queued", got)
			}
			f.clock.Add(time.Minute)
			f.load(t, "host-a", 97, 0.5)
			f.load(t, "host-b", 5, 0.97)
			c.setup(t, f)
			f.clock.Add(30 * time.Second)
			ownerExec(t, f.d, `UPDATE host_minutes SET mem_available_min = 70 * 1073741824::bigint WHERE host = 'host-b' AND minute = (SELECT max(minute) FROM host_minutes WHERE host = 'host-b')`)
			if err := f.h.(*testServer).srv.wf.StartQueued(t.Context()); err != nil { // host-b has room now
				t.Fatal(err)
			}
			if host, _ := runHost(t, f.h, run); host != c.want {
				t.Fatalf("the run is on %s, want %s", host, c.want)
			}
			if c.want == "host-b" {
				return
			}
			if code, body := moveHost(t, f.h, run, "host-b"); code != http.StatusOK && code != http.StatusNoContent {
				t.Fatalf("a move by hand = %d %s", code, body)
			}
			if host, _ := runHost(t, f.h, run); host != "host-b" {
				t.Fatalf("a run moved by hand is on %s, want host-b", host)
			}
		})
	}
}

// So it is for a start retry whose host went away: it goes to no host that only looks free now.
func TestAnAwayHostsRetryMovesOnlyToAHostThatUsuallyHasRoom(t *testing.T) {
	t.Parallel()
	for name, used := range map[string]float64{"a brief peak of free memory": 0.93, "steady room": 0.3} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAwayFleet(t, "/w/app", "host-a")
			(&placementFleet{d: f.d, clock: f.clock}).history(t, "host-b", 5*time.Hour, 3*time.Minute, used)
			run := startRun(t, f.h, f.wf, "Fix the login page")
			due := f.dropA(t, run)
			f.tick(t, due.Add(workflow.StartReplaceGrace+2*time.Minute))
			want := "host-b"
			if used > 0.5 {
				want = "host-a"
			}
			if host, _ := runHost(t, f.h, run); host != want {
				t.Fatalf("the run is on %s, want %s", host, want)
			}
		})
	}
}

// And for a run on host auto that its dependencies release: it stays, and queues, on its own host.
func TestAReleasedRunMovesOnlyToAHostThatUsuallyHasRoom(t *testing.T) {
	t.Parallel()
	for name, used := range map[string]float64{"a brief peak of free memory": 0.93, "steady room": 0.3} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t)
			f.load(t, "host-a", 10, 0.2)
			upstream := startRun(t, f.h, f.wf, "Set things up")
			run := startDependent(t, f.h, f.wf, "Then fix the login page", "auto", "", upstream)
			f.clock.Add(time.Minute)
			f.load(t, "host-a", 97, 0.5)
			f.load(t, "host-b", 5, 0.3) // room now
			f.history(t, "host-b", 5*time.Hour, 3*time.Minute, used)
			ownerExec(t, f.d, `UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, upstream, f.clock.Now())
			if err := f.h.(*testServer).srv.wf.ReconcileDependencies(t.Context()); err != nil {
				t.Fatal(err)
			}
			want, status := "host-b", "starting"
			if used > 0.5 {
				want, status = "host-a", "queued"
			}
			if host, _ := runHost(t, f.h, run); host != want || runField(t, f.h, run, "status") != status {
				t.Fatalf("the run is %v on %s, want it %s on %s", runField(t, f.h, run, "status"), host, status, want)
			}
		})
	}
}

// pressedHistory has host's minutes of the last hours but the newest few under CPU pressure.
func (f *placementFleet) pressedHistory(t *testing.T, host string) {
	t.Helper()
	f.history(t, host, 5*time.Hour, 3*time.Minute, 0.3)
	ownerExec(t, f.d, `UPDATE host_minutes SET psi_mem_some = 0, psi_cpu_some = 40, cpu_max_pct = 90 WHERE host = $1 AND minute < $2`, host, f.clock.Now().Add(-2*time.Minute))
}

// The hours are judged by the check that decides on the host: with the dynamic check on, a host whose
// CPU pressure stopped starts for most of them did not have room, though its memory and load are low.
func TestUsualRoomIsJudgedByTheCheckThatDecides(t *testing.T) {
	t.Parallel()
	for _, dynamic := range []bool{false, true} {
		t.Run(fmt.Sprintf("dynamic %v", dynamic), func(t *testing.T) {
			t.Parallel()
			limits := workflow.DefaultLimits()
			limits.DynamicAdmission = dynamic
			f := newPlacementFleet(t, func(c *Config) { c.QueueLimits = &limits })
			f.load(t, "host-a", 97, 0.5)
			f.load(t, "host-b", 97, 0.5)
			run := startRun(t, f.h, f.wf, "Fix the login page")
			f.clock.Add(time.Minute)
			f.pressedHistory(t, "host-b")
			f.load(t, "host-a", 97, 0.5)
			f.load(t, "host-b", 5, 0.3)
			if err := f.h.(*testServer).srv.wf.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := "host-b"
			if dynamic {
				want = "host-a"
			}
			if host, _ := runHost(t, f.h, run); host != want {
				t.Fatalf("the run is on %s, want %s: %v", host, want, runField(t, f.h, run, "queue_reason"))
			}
		})
	}
}

// A host with a second folder of the run's project takes the run in the folder at the project's own
// path. Its usual room is judged for that folder: with room it still gets the run, without it does not.
func TestUsualRoomOnAHostWithASecondFolderOfTheProject(t *testing.T) {
	t.Parallel()
	for name, used := range map[string]float64{"steady room": 0.3, "a brief peak of free memory": 0.93} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCrossFleet(t)
			f.folders["host-2"] = map[string]string{linuxApp: httpsApp, "/srv/dev/example/app-copy": sshApp}
			f.loads(t, 97, 97, 97)
			run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "auto"})
			f.queued(t, run, true)
			(&placementFleet{d: f.d, clock: f.clock}).history(t, "host-2", 5*time.Hour, 3*time.Minute, used)
			f.clock.Add(time.Minute)
			f.loads(t, 97, 5, 97)
			want := "host-2"
			if used > 0.5 {
				want = "host-1"
			}
			f.in(t, run, want, linuxApp)
			f.queued(t, run, want == "host-1")
		})
	}
}

// A run whose own host is disconnected as its dependencies release it goes to a host that usually has
// room, though it may have to queue there, and with none it waits for its own. Only when its own host
// lacks the repository, where it would fail, does it go to a host without usual room.
func TestAReleasedRunWhoseHostIsAwayGoesOnlyToAHostThatUsuallyHasRoom(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		used       float64 // of host-b's memory, for hours
		third      bool    // host-c has the repository and usual room, but none now
		ownWithout bool    // host-a no longer has the repository
		want       string
	}{
		{"a brief peak of free memory", 0.93, false, false, "host-a"},
		{"steady room", 0.3, false, false, "host-b"},
		{"a full host with usual room", 0.93, true, false, "host-c"},
		{"its own host lacks the repository", 0.93, false, true, "host-b"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t, manualHeartbeats)
			f.load(t, "host-a", 10, 0.2)
			upstream := startRun(t, f.h, f.wf, "Set things up")
			run := startDependent(t, f.h, f.wf, "Then fix the login page", "auto", "", upstream)
			if host, _ := runHost(t, f.h, run); host != "host-a" {
				t.Fatalf("the run waits on %s, want host-a", host)
			}
			if c.ownWithout {
				f.roots["host-a"] = "/w/other"
				f.load(t, "host-a", 10, 0.2)
			}
			f.clock.Add(2 * time.Minute) // host-a is disconnected
			f.load(t, "host-b", 5, 0.3)
			f.history(t, "host-b", 5*time.Hour, 3*time.Minute, c.used)
			if c.third {
				f.roots["host-c"] = "/w/app"
				f.load(t, "host-c", 97, 0.5)
				f.history(t, "host-c", 5*time.Hour, 3*time.Minute, 0.3)
			}
			ownerExec(t, f.d, `UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, upstream, f.clock.Now())
			if err := f.h.(*testServer).srv.wf.ReconcileDependencies(t.Context()); err != nil {
				t.Fatal(err)
			}
			if host, _ := runHost(t, f.h, run); host != c.want {
				t.Fatalf("the run is %v on %s, want it on %s", runField(t, f.h, run, "status"), host, c.want)
			}
			if got := runField(t, f.h, run, "status"); got == "failed" {
				t.Fatalf("the run failed: %v", runField(t, f.h, run, "error"))
			}
		})
	}
}

// A connected host that stopped sending measurements takes any run now, but its last hours still say
// whether it usually has room.
func TestUsualRoomOfAHostThatStoppedSendingMeasurements(t *testing.T) {
	t.Parallel()
	for used, want := range map[float64]string{0.93: "host-a", 0.3: "host-b"} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t)
			f.load(t, "host-a", 97, 0.5)
			f.load(t, "host-b", 97, 0.5)
			run := startRun(t, f.h, f.wf, "Fix the login page")
			if got := runField(t, f.h, run, "status"); got != "queued" {
				t.Fatalf("run on full host-a = %v, want queued", got)
			}
			ownerExec(t, f.d, `DELETE FROM host_minutes WHERE host = 'host-b'`)
			f.history(t, "host-b", 5*time.Hour, 40*time.Minute, used)
			if err := f.h.(*testServer).srv.wf.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			if host, _ := runHost(t, f.h, run); host != want {
				t.Fatalf("the run is on %s, want %s", host, want)
			}
		})
	}
}

// Judging a host's last hours leaves its build alone. Only a move that
// admits the run into the build's booked memory ends it.
func TestJudgingUsualRoomLeavesTheMakingOfASavedSetupAlone(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		used         float64
		booked       int64
		host, result string
	}{
		"a host passed over": {0.93, 50, "host-a", "running"},
		"room for both":      {0.3, 12, "host-b", "running"},
		"needs the booking":  {0.3, 50, "host-b", "yielded"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t)
			f.load(t, "host-a", 97, 0.5)
			f.load(t, "host-b", 97, 0.5)
			run := startRun(t, f.h, f.wf, "Fix the login page")
			f.history(t, "host-b", 5*time.Hour, 3*time.Minute, c.used)
			ownerExec(t, f.d, `UPDATE host_minutes SET cpu_avg_pct = 5 WHERE host = 'host-b'`)
			ownerExec(t, f.d, `INSERT INTO containers (kind, status, account_id, host, repo, commit_sha, fingerprint, mem, created_at, expires_at)
				SELECT 'build', 'running', account_id, 'host-b', 'github.com/acme/app', repeat('a', 40), repeat('b', 64), $1, $2, $2::timestamptz + interval '1 hour'
				FROM host_keys WHERE host = 'host-b'`, c.booked*gib, f.clock.Now())
			if err := f.h.(*testServer).srv.wf.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			var result string
			if err := f.d.Owner.QueryRow(t.Context(), `SELECT status FROM containers WHERE host = 'host-b'`).Scan(&result); err != nil {
				t.Fatal(err)
			}
			if host, _ := runHost(t, f.h, run); host != c.host || result != c.result {
				t.Fatalf("the run is on %s and the saved setup %s, want %s and %s", host, result, c.host, c.result)
			}
		})
	}
}
