package workflow

import (
	"strings"
	"testing"
)

// push puts one more commit on the base branch, as a person's push would, and returns it.
func (g *releaseRig) pushOther(name string) string {
	g.t.Helper()
	dir := g.t.TempDir()
	g.git(dir, "clone", "-q", g.a.host.Remote, ".")
	putReleaseFile(g.t, dir, name, "other")
	g.git(dir, "add", ".")
	g.git(dir, "commit", "-qm", "other")
	g.git(dir, "push", "-q", "origin", "HEAD:stable")
	return g.tip()
}

// TestTrainDeliveredBehindALaterCommit: the push landed, its receipt was lost, and main moved on before
// anyone looked. The release is recorded as delivered from the branch's history, nothing is sent again,
// and the queue stops saying that main moved. Where the branch does not have the release, moving on
// proves nothing, and the lease stays held.
func TestTrainDeliveredBehindALaterCommit(t *testing.T) {
	t.Parallel()
	for _, landed := range []bool{true, false} {
		t.Run(map[bool]string{true: "landed", false: "never arrived"}[landed], func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			run := g.add("first", "one", "a")
			g.hand(run)
			g.until("ready")
			id := g.reserve()
			tr, err := g.engine().beginTrainPush(t.Context(), g.k, g.a, id)
			if err != nil || tr.ID == "" {
				t.Fatal("no send", err)
			}
			if landed {
				if err := g.a.host.Push(t.Context(), tr.Build, tr.Proof); err != nil {
					t.Fatal(err)
				}
			}
			later := g.pushOther("later")
			g.exec("UPDATE repo_merge_trains SET release_until=now()-interval '1 minute'")
			g.tick()
			delivered := g.one("SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND kind='land_landed'", run)
			if !landed {
				g.tick()
				if delivered != "0" || g.one("SELECT release_phase FROM repo_merge_trains") != "uncertain" ||
					g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "1" || g.tip() != later {
					t.Fatal("a later commit counted as proof of delivery")
				}
				return
			}
			if delivered != "1" || g.one("SELECT landed_sha FROM repo_land_requests WHERE run_id=$1", run) != tr.Build.Train.Tip {
				t.Fatalf("not recognised as delivered: %s", g.one("SELECT release_phase||': '||why FROM repo_merge_trains"))
			}
			g.until("stopped")
			for range 3 {
				g.tick()
			}
			why := g.one("SELECT stopped_reason FROM repo_queue_settings")
			if !strings.Contains(why, "delivered") || !strings.Contains(why, "later commit") || strings.Contains(why, "rollback") {
				t.Fatalf("the reason does not say what happened: %q", why)
			}
			if g.tip() != later || g.one("SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND kind='land_landed'", run) != "1" ||
				g.one("SELECT count(*)::text FROM repo_land_leases") != "1" || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "1" {
				t.Fatal("sent twice, delivered twice or let the lane go")
			}
		})
	}
}
