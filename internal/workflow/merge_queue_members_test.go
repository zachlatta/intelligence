package workflow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
)

type expectedTrainRefusal struct {
	status, reason string
}

// Start listening after handover so a land_requested notification cannot
// stand in for the refusal that should wake the waiting orchestrator.
func (g *releaseRig) listenForRefusals() func(map[string]expectedTrainRefusal) {
	t := g.t
	t.Helper()
	conn, err := pgx.ConnectConfig(t.Context(), g.p.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(t.Context(), "LISTEN fleet"); err != nil {
		t.Fatal(err)
	}
	return func(reasons map[string]expectedTrainRefusal) {
		t.Helper()
		waiting := make(map[string]bool)
		for id, want := range reasons {
			detail := g.one("SELECT detail FROM repo_land_requests WHERE run_id=$1 AND status=$2 AND finished_at IS NOT NULL", id, want.status)
			if detail == "" || !strings.Contains(strings.ToLower(detail), want.reason) {
				t.Fatalf("wanted %s for %s, got %s", want.status, want.reason, detail)
			}
			if g.one("SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND step=1 AND kind='land_refused' AND text=$2", id, detail) != "1" {
				t.Fatalf("missing refusal event for %s", detail)
			}
			waiting[fleet.WorkflowRunTopic(id)] = true
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		for len(waiting) > 0 {
			n, err := conn.WaitForNotification(ctx)
			if err != nil || n == nil {
				t.Fatalf("missing run notifications: %v: %v", waiting, err)
			}
			delete(waiting, n.Payload)
		}
	}
}

func TestTrainMemberRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ when, cause string }{
		{"assembling", "denied"}, {"assembling", "paused"}, {"assembling", "edited"},
		{"assembling", "ended"}, {"testing", "paused"}, {"ready", "ended"}, {"reserved", "ended"},
		{"ready", "denied"}, {"reserved", "denied"},
		{"ready", "paused"}, {"reserved", "paused"},
		{"ready", "edited"}, {"reserved", "edited"},
		{"reserved", "review"}, {"reserved", "multiple"},
	} {
		t.Run(tc.when+"/"+tc.cause, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "git ls-tree --name-only HEAD -- keep omit other | tr '\\n' ' ' >> ../suites; echo >> ../suites")
			good := g.add("first", "keep", "keep")
			bad := g.add("second", "omit", "omit")
			g.hand(good)
			g.hand(bad)
			var other string
			if tc.cause == "multiple" {
				other = g.add("container", "other", "other")
				g.hand(other)
			}
			const saved = "SELECT id::text||handover::text FROM repo_land_requests WHERE run_id=$1"
			before := g.one(saved, good)
			var reserved string
			if tc.when == "reserved" {
				g.until("ready")
				if tc.cause == "review" {
					g.exec("UPDATE repo_merge_train_items SET needs_second_review=true WHERE run_id=$1", bad)
					g.exec("UPDATE repo_merge_trains SET release_build=jsonb_set(release_build,'{Train,items,1,secondReview}','true')")
				}
				reserved = g.reserve()
			} else {
				g.until(tc.when)
			}
			reasons := map[string]expectedTrainRefusal{bad: {landCanceled, tc.cause}}
			switch tc.cause {
			case "ended":
				g.exec("UPDATE workflow_runs SET status='canceled',finished_at=now() WHERE id=$1", bad)
			case "denied":
				g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,now(),'denied',0,'')", bad)
			case "edited":
				g.heads[bad] = g.base
			case "paused", "multiple":
				g.exec("UPDATE workflow_runs SET paused_at=now() WHERE id=$1", bad)
				reasons[bad] = expectedTrainRefusal{landCanceled, "paused"}
				if other != "" {
					g.heads[other] = g.base
					reasons[other] = expectedTrainRefusal{landCanceled, "edited"}
				}
			case "review":
				g.probe = func(sha, name string) (string, string) {
					if name == "review:"+bad {
						return sha, "withdrawn"
					}
					return sha, "pass"
				}
			}
			refused := g.listenForRefusals()
			if reserved == "" {
				g.tick()
			} else if err := g.engine().dispatchTrain(t.Context(), g.k, g.a, reserved); err != nil {
				t.Fatal(err)
			}
			if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "0" {
				t.Fatal("sent stale work or held its lease")
			}
			if g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", good) != "landing" {
				t.Fatal("canceled the eligible member")
			}
			refused(reasons)
			// Restoring the old checkout or unpausing cannot revive a canceled handover.
			g.exec("UPDATE workflow_runs SET paused_at=NULL WHERE id=$1", bad)
			g.heads[bad] = g.one("SELECT sha FROM repo_land_requests WHERE run_id=$1", bad)
			g.probe = func(sha, _ string) (string, string) { return sha, "pass" }
			g.until("watching")
			g.watchTicks()
			g.until("closed")
			g.tick()
			if g.one(saved, good) != before || g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", good) != "landed" ||
				g.one("SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND kind='land_refused'", good) != "0" {
				t.Fatal("survivor lost its handover or was refused")
			}
			if got := g.git(g.a.host.Remote, "ls-tree", "--name-only", "HEAD", "--", "keep", "omit", "other"); got != "keep" {
				t.Fatalf("delivered %q", got)
			}
			if g.one("SELECT count(*)::text FROM repo_land_requests WHERE status='canceled'") != fmt.Sprint(len(reasons)) ||
				g.one("SELECT count(*)::text FROM repo_land_requests WHERE status='landing'") != "0" {
				t.Fatal("revived a canceled handover")
			}
			want := "keep \n"
			attempts := 1
			if tc.when == "ready" || tc.when == "reserved" {
				first := "keep omit "
				if other != "" {
					first += "other "
				}
				want = first + "\n" + want
				attempts++
			}
			if got, err := os.ReadFile(filepath.Join(g.a.host.Dir, "suites")); err != nil || string(got) != want {
				t.Fatalf("suites ran on %q, want %q: %v", got, want, err)
			}
			g.wantCompleteChecks(attempts)
		})
	}
}

func (g *releaseRig) wantCompleteChecks(n int) {
	g.t.Helper()
	for _, name := range []string{"preflight", "suite", "docker"} {
		if got := g.one("SELECT count(DISTINCT train_id)::text FROM repo_merge_train_steps WHERE kind=$1 AND ok", name); got != fmt.Sprint(n) {
			g.t.Errorf("%s ran on %s trains, want %d", name, got, n)
		}
	}
}

func TestTrainSharedHolds(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"setup", "host", "checkout", "stop", "mismatch"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			first, second := g.add("first", "one", "a"), g.add("second", "two", "b")
			g.hand(first)
			g.hand(second)
			g.until("ready")
			id := g.reserve()
			switch kind {
			case "setup":
				g.probe = func(sha, _ string) (string, string) { return sha, "waiting" }
			case "host":
				g.exec("UPDATE hosts SET client_version='old'")
			case "checkout":
				g.heads[first] = ""
			case "stop":
				g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now()")
			case "mismatch":
				g.exec("UPDATE repo_merge_trains SET tip_sha=base_sha")
			}
			refused := g.listenForRefusals()
			if err := g.engine().dispatchTrain(t.Context(), g.k, g.a, id); err != nil {
				t.Fatal(err)
			}
			if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "0" {
				t.Fatal("sent or retained reservation")
			}
			if kind == "stop" || kind == "mismatch" {
				reason := "stopped"
				if kind == "mismatch" {
					reason = "stored"
				}
				refused(map[string]expectedTrainRefusal{first: {landCanceled, reason}, second: {landCanceled, reason}})
				return
			}
			g.tick()
			if g.one("SELECT count(*)::text FROM repo_land_requests WHERE status='landing' AND handover IS NOT NULL AND lease_id IS NULL") != "2" ||
				g.one("SELECT count(*)::text FROM workflow_run_events WHERE kind='land_refused'") != "0" {
				t.Fatal("shared hold canceled a handover")
			}
			g.exec("UPDATE hosts SET client_version='current'")
			g.heads[first] = g.one("SELECT sha FROM repo_land_requests WHERE run_id=$1", first)
			g.probe = func(sha, _ string) (string, string) { return sha, "pass" }
			g.until("watching")
			g.watchTicks()
			g.until("closed")
			if g.one("SELECT count(*)::text FROM repo_land_requests WHERE status='landed'") != "2" {
				t.Fatal("lost a handover during hold")
			}
			g.wantCompleteChecks(2)
		})
	}
}
