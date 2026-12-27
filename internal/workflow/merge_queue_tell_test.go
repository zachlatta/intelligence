package workflow

import (
	"strings"
	"testing"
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
	g.exec("UPDATE workflow_runs SET step=0 WHERE id=$1", building)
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
