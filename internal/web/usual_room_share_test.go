package web

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// share gives host 298 minutes of the last hours, all full but the newest n.
func (f *placementFleet) share(t *testing.T, host string, n int) {
	t.Helper()
	const newest = 3 * time.Minute
	if n > 0 {
		f.history(t, host, newest+time.Duration(n-1)*time.Minute, newest, 0.3)
	}
	f.history(t, host, 5*time.Hour, newest, 0.93)
}

const anyMachine = "goes to the one with the most room once any can start it"

// A host that is usually full still takes a waiting run it has room for now, when it had room at least
// as often as the host the run waits on. Else the run stays, and says why with both hosts' numbers.
func TestAWaitingRunGoesToAHostThatHadRoomAsOftenAsItsOwn(t *testing.T) {
	t.Parallel()
	const stays = "; nobody named a machine for it, but it stays on host-a, its workflow's own: host-b has room now, but had room for it in only "
	for _, c := range []struct {
		name     string
		own      int // minutes with room of host-a's 300, or -1 for 2 full minutes only
		other    int // of host-b's 300, with the one of now
		full     bool
		sql      string
		want     string
		contains string
	}{
		{name: "a larger share", own: 20, other: 41, want: "host-b"},
		{name: "an equal share", own: 31, other: 31, want: "host-b"},
		{name: "a smaller share", own: 32, other: 31, want: "host-a",
			contains: stays + "31 of its last 300 minutes (10%): under half, and a smaller share than host-a's 32 of 300 (11%)"},
		{name: "its own host usually has room", own: 200, other: 31, want: "host-a",
			contains: "and a smaller share than host-a's 200 of 300 (67%)"},
		{name: "a host that usually has room", own: 200, other: 160, want: "host-b"},
		{name: "a larger share without room now", own: 20, other: 41, full: true, want: "host-a", contains: anyMachine},
		{name: "usual room without room now", own: 20, other: 200, full: true, want: "host-a", contains: anyMachine},
		{name: "too little history of its own host", own: -1, other: 31, want: "host-a",
			contains: stays + "31 of its last 300 minutes (10%): under half, and host-a has only 2 measured minutes to compare with (it takes 60)"},
		{name: "its own host is a laptop", own: 20, other: 41, want: "host-a",
			sql: `UPDATE hosts SET intermittent = true WHERE name = 'host-a'`, contains: stays + "41 of its last 300 minutes (14%): under half"},
		{name: "a run that may move only after a long wait", own: 32, other: 31, want: "host-a",
			sql:      `UPDATE workflow_runs SET host_named = NULL, host_chosen = false, created_at = created_at - interval '1 hour', moved_at = NULL`,
			contains: "; it stays on host-a, its workflow's own: host-b has room now, but had room for it in only 31 of"},
	} {
		for _, host := range []string{"", "auto"} {
			if host == "auto" && strings.Contains(c.sql, "host_named") {
				continue
			}
			t.Run(c.name+" "+host, func(t *testing.T) {
				t.Parallel()
				f := newPlacementFleet(t)
				f.load(t, "host-a", 97, 0.5)
				f.load(t, "host-b", 97, 0.5)
				_, run := startRunOn(t, f.h, f.wf, "Fix the login page", host)
				if got := runField(t, f.h, run, "status"); got != "queued" {
					t.Fatalf("the run is %v, want it queued", got)
				}
				f.clock.Add(time.Minute)
				if c.own >= 0 {
					f.share(t, "host-a", c.own)
				}
				cpu, shown := 5.0, c.other-1
				if c.full {
					cpu, shown = 97, c.other
				}
				f.share(t, "host-b", shown)
				f.load(t, "host-a", 97, 0.5)
				if c.sql != "" {
					ownerExec(t, f.d, c.sql)
				}
				f.load(t, "host-b", cpu, 0.3)
				if err := f.h.(*testServer).srv.wf.StartQueued(t.Context()); err != nil {
					t.Fatal(err)
				}
				why, _ := runField(t, f.h, run, "queue_reason").(string)
				if on, _ := runHost(t, f.h, run); on != c.want {
					t.Fatalf("the run is on %s, want %s: %s", on, c.want, why)
				}
				if !strings.Contains(why, c.contains) || strings.Contains(why, anyMachine) != (c.contains == anyMachine) {
					t.Fatalf("queue_reason = %q, want %q in it", why, c.contains)
				}
			})
		}
	}
}

// So it is for a run that its dependencies release, whether its own host is connected or not. It goes
// to such a host only to start there: it does not leave its own to queue on one that is usually full.
func TestAReleasedRunGoesToAHostThatHadRoomAsOftenAsItsOwn(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		own, other int
		away, full bool
		want       string
	}{
		{"a larger share", 20, 41, false, false, "host-b"},
		{"an equal share", 31, 31, false, false, "host-b"},
		{"a smaller share", 60, 31, false, false, "host-a"},
		{"no room now", 20, 41, false, true, "host-a"},
		{"a larger share, its own host away", 20, 41, true, false, "host-b"},
		{"a smaller share, its own host away", 60, 31, true, false, "host-a"},
		{"no room now, its own host away", 20, 41, true, true, "host-a"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t, manualHeartbeats)
			f.load(t, "host-a", 10, 0.2)
			upstream := startRun(t, f.h, f.wf, "Set things up")
			run := startDependent(t, f.h, f.wf, "Then fix the login page", "auto", "", upstream)
			ownerExec(t, f.d, `DELETE FROM host_minutes`)
			f.clock.Add(2 * time.Minute) // host-a is disconnected, until it sends its load
			f.share(t, "host-a", c.own)
			f.share(t, "host-b", c.other-1)
			if !c.away {
				f.load(t, "host-a", 97, 0.5)
			}
			cpu := 5.0
			if c.full {
				cpu = 97
			}
			f.load(t, "host-b", cpu, 0.3)
			ownerExec(t, f.d, `UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, upstream, f.clock.Now())
			e := f.h.(*testServer).srv.wf
			if err := e.ReconcileDependencies(t.Context()); err != nil {
				t.Fatal(err)
			}
			if host, _ := runHost(t, f.h, run); host != c.want {
				t.Fatalf("the run is %v on %s, want it on %s", runField(t, f.h, run, "status"), host, c.want)
			}
			if c.want == "host-b" {
				if got := runField(t, f.h, run, "status"); got == "queued" {
					t.Fatal("the run queued on host-b, which has room now")
				}
				return
			}
			if c.away {
				return // its start is sent, for when host-a is back: it is in no queue
			}
			if err := e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			why, _ := runField(t, f.h, run, "queue_reason").(string)
			if passed := strings.Contains(why, "host-b has room now, but had room for it in only 31 of"); passed == c.full {
				t.Fatalf("queue_reason = %q", why)
			}
		})
	}
}

// And for a start retry whose host went away.
func TestAnAwayHostsRetryGoesToAHostThatHadRoomAsOftenAsItsOwn(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		own, other int
		want       string
	}{
		"a larger share":  {10, 60, "host-b"},
		"a smaller share": {140, 30, "host-a"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAwayFleet(t, "/w/app", "host-a")
			p := &placementFleet{d: f.d, clock: f.clock}
			p.share(t, "host-a", c.own)
			p.share(t, "host-b", c.other)
			run := startRun(t, f.h, f.wf, "Fix the login page")
			due := f.dropA(t, run)
			f.tick(t, due.Add(workflow.StartReplaceGrace+2*time.Minute))
			why, _ := runField(t, f.h, run, "queue_reason").(string)
			if host, _ := runHost(t, f.h, run); host != c.want {
				t.Fatalf("the run is on %s, want %s: %s", host, c.want, why)
			}
			if c.want == "host-b" {
				return
			}
			for _, want := range []string{"waiting for host-a to reconnect; it stays there: host-b has room now, but had room for it in only ", ": under half, and a smaller share than host-a's 14"} {
				if !strings.Contains(why, want) {
					t.Fatalf("queue_reason = %q, want %q in it", why, want)
				}
			}
			rep := f.reports["host-a"] // back again: it no longer says that it waits for it
			rep.Paseo.Connected = true
			f.reports["host-a"] = rep
			f.tick(t, f.clock.Now().Add(time.Minute))
			if why, _ := runField(t, f.h, run, "queue_reason").(string); strings.Contains(why, "reconnect") {
				t.Fatalf("queue_reason of a retry whose host is back = %q", why)
			}
		})
	}
}
