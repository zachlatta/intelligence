package workflow

import (
	"strings"
	"testing"
	"time"
)

// told is what a run's orchestrator was sent about releases, in order.
func (g *releaseRig) told(id string) []string {
	g.t.Helper()
	all := g.one(`SELECT coalesce(string_agg(c.args->>'text', '§' ORDER BY d.event_id), '') FROM workflow_run_input_deliveries d
		JOIN commands c ON c.id = d.command_id WHERE c.kind = 'send_message' AND d.via = 'original' AND d.run_id = $1`, id)
	if all == "" {
		return nil
	}
	return strings.Split(all, "§")
}

// wantTold wants one message to id after the first skip, with each of parts in it.
func (g *releaseRig) wantTold(id string, skip int, parts ...string) {
	g.t.Helper()
	got := g.told(id)
	if len(got) != skip+1 {
		g.t.Fatalf("%d messages, want %d: %q", len(got), skip+1, got)
	}
	for _, part := range parts {
		if !strings.Contains(got[skip], part) {
			g.t.Errorf("no %q in %q", part, got[skip])
		}
	}
}

// TestTrainTellsOfALandedRelease: when its watch passes, each change's orchestrator hears once that it
// landed and with which others. A run elsewhere on the repository hears once that the branch moved.
func TestTrainTellsOfALandedRelease(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	first, second := g.add("first", "one", "a"), g.add("container", "two", "b")
	g.exec("UPDATE workflow_runs SET title='Change one' WHERE id=$1", first)
	g.exec("UPDATE workflow_runs SET title='Change two' WHERE id=$1", second)
	building := g.add("second", "three", "c")
	// The release fixture starts at sign-off. Give the building sibling a workflow with a step to build in.
	g.exec(`INSERT INTO workflow_versions(workflow_id,version,account_id,definition,created_at)
 VALUES($1,2,1,'{"steps":[{"id":"build","kind":"step"},{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}',now())`, g.wf)
	g.exec("UPDATE workflow_runs SET version=2,step=0 WHERE id=$1", building)
	g.hand(first)
	g.hand(second)
	g.until("watching")
	if n := len(g.told(first)) + len(g.told(second)); n != 0 {
		t.Fatalf("%d messages before the release is verified", n)
	}
	g.wantTold(building, 0, "landed")
	g.watchTicks()
	g.until("closed")
	for range 3 {
		g.tick()
	}
	g.wantTold(first, 0, "landed", shortSha(g.tip()), "Change two", "workflow next --run "+first)
	g.wantTold(second, 0, "landed", shortSha(g.tip()), "Change one")
	g.wantTold(building, 0)
}

// TestTrainTellsOfADroppedChange: the run of a change its release leaves out hears why, and those of the
// changes that go on hear that it is out. A paused run hears it and stays paused.
func TestTrainTellsOfADroppedChange(t *testing.T) {
	t.Parallel()
	for _, cause := range []string{"suite", "paused", "ended"} {
		t.Run(cause, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "test ! -f bad")
			name := "omit"
			if cause == "suite" {
				name = "bad"
			}
			good, bad := g.add("first", "keep", "a"), g.add("second", name, "b")
			g.exec("UPDATE workflow_runs SET title='Change out' WHERE id=$1", bad)
			g.hand(good)
			g.hand(bad)
			out := "suite"
			if cause != "suite" {
				g.until("ready")
				out = "paused"
				set := "paused_at=now()"
				if cause == "ended" {
					set = "status='canceled',finished_at=now()"
				}
				g.exec("UPDATE workflow_runs SET "+set+" WHERE id=$1", bad)
				g.tick()
			}
			g.until("watching")
			g.wantTold(good, 0, "Change out", "stays in line")
			if cause == "ended" {
				if got := g.told(bad); len(got) != 0 {
					t.Fatalf("told a run that ended: %q", got)
				}
			} else {
				g.wantTold(bad, 0, out, "pushed nothing", "workflow land --run "+bad)
			}
			if cause == "paused" && g.one("SELECT (paused_at IS NOT NULL)::text FROM workflow_runs WHERE id=$1", bad) != "true" {
				t.Fatal("the news set a paused run going")
			}
			g.watchTicks()
			g.until("closed")
			g.tick()
			g.wantTold(good, 1, "landed")
		})
	}
}

// TestTrainTellsOfAFailedRelease: a release whose deployment fails is on the branch: every change's run
// hears that, and what to do.
func TestTrainTellsOfAFailedRelease(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	first, second := g.add("first", "one", "a"), g.add("second", "two", "b")
	g.hand(first)
	g.hand(second)
	g.until("watching")
	g.probe = func(sha, name string) (string, string) {
		if name == "post:smoke" {
			return sha, "fail"
		}
		return sha, "pass"
	}
	g.until("stopped")
	for range 2 {
		g.tick()
	}
	for _, id := range []string{first, second} {
		g.wantTold(id, 0, "failed deployment check: post:smoke", shortSha(g.tip()), "is on the base branch", "workflow ask --run "+id)
	}
}

// hostReport has the host report now, with room for places runs and every orchestrator idle but busy's.
func (g *releaseRig) hostReport(places int, busy string) {
	g.t.Helper()
	g.exec("UPDATE hosts SET connected=true,status_error='',last_seen=$1,report_received_at=$1", g.now)
	g.exec(`INSERT INTO workspaces(host,id,name) VALUES('builder','w','w') ON CONFLICT DO NOTHING`)
	g.exec(`INSERT INTO agents(host,id,workspace_id,status)
		SELECT DISTINCT 'builder', orchestrator_id, 'w', CASE WHEN id::text=$1 THEN 'running' ELSE 'idle' END FROM workflow_runs
		ON CONFLICT(host,id) DO UPDATE SET status=excluded.status`, busy)
	g.exec(`INSERT INTO host_admission_overrides(host,max_concurrent_runs) VALUES('builder',$1)
		ON CONFLICT(host) DO UPDATE SET max_concurrent_runs=excluded.max_concurrent_runs`, places)
}

// own gives the run an orchestrator of its own.
func (g *releaseRig) own(id string) {
	g.exec("UPDATE workflow_runs SET orchestrator_id='o-'||id WHERE id=$1", id)
}

func (g *releaseRig) startQueued() {
	g.t.Helper()
	if err := g.engine().StartQueued(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
}

func (g *releaseRig) status(id string) string {
	return g.one("SELECT status FROM workflow_runs WHERE id=$1", id)
}

// wantHeld wants id to wait for a place, with nothing on its way to it.
func (g *releaseRig) wantHeld(id string) {
	g.t.Helper()
	why := g.one("SELECT status||': '||queue_reason FROM workflow_runs WHERE id=$1", id)
	if !strings.HasPrefix(why, Queued+": ") || !strings.Contains(why, "concurrency") && !strings.Contains(why, "ahead of it") {
		g.t.Fatalf("the run does not wait for a place: %s", why)
	}
	if n := g.one("SELECT count(*)::text FROM commands WHERE kind='send_message' AND args->>'agentId'='o-'||$1", id); n != "0" {
		g.t.Fatalf("%s messages sent past the queue", n)
	}
}

// TestTrainTellsWhenTheHostHasRoom: runs that gave up their places on a host that is full now are told
// what became of their changes once, each when it has a place again, in the order of the queue.
func TestTrainTellsWhenTheHostHasRoom(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, outcome, gaveUp, text string }{
		{"landed, stalled", "landed", "status='stalled'", "deployment is verified"},
		{"landed, waiting on a run", "landed", "activity_waiting_on=$2", "deployment is verified"},
		{"landed, paused", "landed", "paused_at=now()", "deployment is verified"},
		{"failed, stalled", "failed", "status='stalled'", "failed deployment check: post:smoke"},
		{"left out, paused", "left out", "paused_at=now()", "pushed nothing"},
		{"left out, stalled", "left out", "status='stalled'", "pushed nothing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			ids := []string{g.add("first", "one", "a"), g.add("second", "two", "b")}
			taker := g.add("first", "taker", "c")
			g.exec("UPDATE workflow_runs SET repo='',step=0 WHERE id=$1", taker)
			g.own(taker)
			for _, id := range ids {
				g.own(id)
				g.hand(id)
			}
			giveUp := func() {
				for _, id := range ids {
					if strings.Contains(tc.gaveUp, "$2") {
						g.exec("UPDATE workflow_runs SET "+tc.gaveUp+" WHERE id=$1", id, taker)
					} else {
						g.exec("UPDATE workflow_runs SET "+tc.gaveUp+" WHERE id=$1", id)
					}
				}
				g.hostReport(1, taker)
			}
			if tc.outcome == "left out" {
				g.until("ready")
				giveUp()
				g.tick()
			} else {
				g.until("watching")
				if tc.outcome == "failed" {
					g.probe = func(sha, name string) (string, string) {
						if name == "post:smoke" {
							return sha, "fail"
						}
						return sha, "pass"
					}
				}
				giveUp()
				for range 2 {
					g.now = g.now.Add(time.Minute)
					g.hostReport(1, taker)
					g.tick()
				}
			}
			for range 3 {
				g.tick()
				g.startQueued()
			}
			for _, id := range ids {
				g.wantHeld(id)
			}
			// One place opens: the first in the queue takes it, and the other goes on waiting.
			first, second := ids[0], ids[1]
			if g.one("SELECT id::text FROM workflow_runs WHERE status='queued' ORDER BY resume_queued_at, id LIMIT 1") != first {
				first, second = second, first
			}
			g.now = g.now.Add(time.Second)
			g.hostReport(2, taker)
			g.startQueued()
			if g.status(first) != Running {
				t.Fatalf("the first in the queue did not take the free place: %s", g.status(first))
			}
			g.wantTold(first, 0, tc.text)
			g.wantHeld(second)
			g.hostReport(3, taker)
			for range 3 {
				g.startQueued()
				g.tick()
			}
			for _, id := range ids {
				if g.status(id) != Running {
					t.Errorf("the run is %s", g.status(id))
				}
				g.wantTold(id, 0, tc.text)
				if n := strings.Count(g.told(id)[0], tc.text); n != 1 {
					t.Errorf("the message says it %d times: %q", n, g.told(id)[0])
				}
			}
		})
	}
}

// TestTrainKeepsAHandoverHeldForRoom: a run told that another change is out may have to wait for a place
// to hear it. Its own change leaves the release with its handover open, goes in a later one, and lands.
func TestTrainKeepsAHandoverHeldForRoom(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "test ! -f bad")
	good, bad, taker := g.add("first", "keep", "a"), g.add("second", "bad", "b"), g.add("first", "taker", "c")
	g.exec("UPDATE workflow_runs SET repo='',step=0 WHERE id=$1", taker)
	for _, id := range []string{good, bad, taker} {
		g.own(id)
	}
	g.exec("UPDATE workflow_runs SET title='Change out' WHERE id=$1", bad)
	g.hand(good)
	g.hand(bad)
	g.exec("UPDATE workflow_runs SET activity_waiting_on=$2 WHERE id=$1", good, taker)
	g.hostReport(1, taker)
	for range 12 {
		g.tick()
		if g.status(good) == Queued {
			break
		}
	}
	g.wantHeld(good)
	for range 4 {
		g.tick()
	}
	g.wantHeld(good)
	if got := g.one("SELECT status||': '||detail FROM repo_land_requests WHERE run_id=$1", good); got != "landing: Waiting for room on the run's host." {
		t.Fatalf("the handover did not stay open: %s", got)
	}
	if g.tip() != g.base {
		t.Fatal("landed the change of a run that waits for a place")
	}
	g.now = g.now.Add(time.Second)
	g.hostReport(3, taker)
	g.startQueued()
	g.wantTold(good, 0, "Change out", "stays in line")
	g.until("watching")
	g.watchTicks()
	g.until("closed")
	g.wantTold(good, 1, "landed")
}
