package workflow

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

func TestWorkerReservationAfterRebase(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"host", "container"} {
		for _, scenario := range []string{"conflict", "delivered", "retry", "unchanged", "unreadable", "timeout",
			"back", "back delivered", "back unreadable", "back intermediate", "intermediate", "intermediate retry", "missing history"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				t.Parallel()
				g := &finishRig{releaseRig: releaseFixture(t, "true")}
				if kind == "container" {
					g.a.container = true
					g.a.policy = runner.TrainDigest(g.a.host.Rules)
					g.exec("UPDATE repo_queue_settings SET land_rules=$1,observed_release_rules=$1", g.a.host.Rules)
					g.confirm()
				}
				e := g.engine()
				e.Delivery.Branch = func(_ context.Context, repo, branch, base, commit string) (BranchReading, error) {
					if repo != g.k.repo || branch != "stable" {
						t.Fatal("wrong branch")
					}
					if strings.HasSuffix(scenario, "unreadable") {
						return BranchReading{}, context.DeadlineExceeded
					}
					return g.branch(base, commit), nil
				}
				id := g.add("first", "file", "edit")
				work := filepath.Dir(g.files[g.one("SELECT id::text FROM repo_change_bundles WHERE run_id=$1", id)])
				ctx := WithCallerAgentID(t.Context(), "operator")
				c := runner.LandCheck{Approved: g.heads[id], Head: g.heads[id], Base: g.base, From: g.base, Branch: "stable", Tested: true}
				intermediate := strings.Contains(scenario, "intermediate")
				if intermediate {
					g.git(work, "commit", "--allow-empty", "-qm", "finish")
					c.Head = g.git(work, "rev-parse", "HEAD")
				}
				if scenario != "missing history" {
					c.Commits = strings.Fields(g.git(work, "rev-list", c.Base+".."+c.Head))
				}
				land := func() (string, error) {
					return e.MoveRun(ctx, "builder", id, Move{Move: "land", Check: &c})
				}
				if _, err := land(); err != nil {
					t.Fatal(err)
				}
				lease := g.one("SELECT id::text FROM repo_land_leases WHERE released_at IS NULL")
				if strings.HasSuffix(scenario, "delivered") {
					g.git(work, "push", "-q", "origin", "HEAD:stable")
				}
				if intermediate {
					g.git(work, "push", "-q", "origin", g.heads[id]+":stable")
					c.Base, c.Moved = g.tip(), true
				} else if scenario != "unchanged" {
					file := "file"
					if scenario == "retry" {
						file = "other"
					}
					c.Base = g.later(g.commit(file, "another edit", "advance"))
					c.Moved = true
				}
				if strings.HasSuffix(scenario, "unreadable") && kind == "host" {
					g.silent()
					e = g.engine()
				}
				switch scenario {
				case "back", "back delivered", "back unreadable", "back intermediate":
					_, err := e.MoveRun(ctx, "builder", id, Move{Move: "back", Step: "sign", Why: "review again"})
					if err != nil || g.one("SELECT step::text FROM workflow_runs WHERE id=$1", id) != "0" {
						t.Fatal("direct back failed", err)
					}
				case "intermediate retry":
					g.git(work, "commit", "--allow-empty", "-qm", "another version")
					c.Head = g.git(work, "rev-parse", "HEAD")
					if _, err := land(); err == nil {
						t.Fatal("the previous push can still fast-forward")
					}
				case "timeout":
					g.silent()
					e = g.engine()
					c.Head = strings.Repeat("b", 40)
					if _, err := land(); err == nil {
						t.Fatal("changed reservation without a branch reading")
					}
					g.now = g.now.Add(sharedLeaseWait)
					e = g.engine()
					if _, err := land(); err == nil {
						t.Fatal("time alone invalidated the reservation")
					}
				case "retry", "unchanged":
					g.git(work, "pull", "--rebase", "-q", "origin", "stable")
					g.git(work, "commit", "--allow-empty", "-qm", "follow up")
					c.Head = g.git(work, "rev-parse", "HEAD")
					msg, err := land()
					if scenario == "retry" {
						if err != nil || !strings.Contains(msg, "Push now") || g.one("SELECT worker_head FROM repo_land_leases WHERE released_at IS NULL") != c.Head {
							t.Fatalf("new reservation: %s %v", msg, err)
						}
						return
					}
					if err == nil {
						t.Fatal("changed the reservation while the earlier push could still land")
					}
				default:
					c.Head, c.Conflict, c.Tested = "", "file", false
					if _, err := land(); err != nil || g.one("SELECT step::text FROM workflow_runs WHERE id=$1", id) != "0" {
						t.Fatal("did not go back", err)
					}
				}
				if scenario != "conflict" && scenario != "back" {
					if g.one("SELECT id::text FROM repo_land_leases WHERE released_at IS NULL") != lease {
						t.Fatal("lost the reservation")
					}
					return
				}
				for _, k := range []queueRepo{g.k, {g.k.account, "example.com/group/other"}} {
					if err := pgx.BeginFunc(ctx, g.p, func(tx pgx.Tx) error {
						busy, err := e.landBusy(ctx, tx, k, "shared")
						if busy {
							t.Errorf("train for %s still blocked", k.repo)
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

// leased puts a release in phase on g's lane, with its lease until expires.
func (g *releaseRig) leased(phase string, expires time.Time) {
	g.t.Helper()
	g.exec(`WITH t AS (INSERT INTO repo_merge_trains(account_id,repo,mode,state,release_phase,release_lane,created_at,release_lease)
		VALUES(1,$1,'land','releasing',$2,'shared',$3,gen_random_uuid()) RETURNING id,release_lease)
		INSERT INTO repo_land_leases(id,account_id,repo,train_id,release_lane,acquired_at,expires_at) SELECT release_lease,1,$1,id,'shared',$3,$4 FROM t`,
		g.k.repo, phase, g.now.Add(-2*landTTL), expires)
}

// landV2 asks for an ordinary land of a container run, and says where it stands.
func (g *releaseRig) landV2(id string) string {
	g.t.Helper()
	ctx := WithRunnerReport(WithCallerAgentID(g.t.Context(), "operator"), RunnerReport{Head: g.heads[id], HasDelivery: true})
	if _, err := g.engine().MoveRun(ctx, "builder", id, Move{Move: "land"}); err != nil {
		g.t.Fatal(err)
	}
	if err := g.engine().ReconcileLand(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
	return g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", id)
}

// An ordinary land waits for a release that goes on, and for nothing that one left behind. In every row
// the server's settings and the queue file still say land, as when a release stops the queue.
func TestOrdinaryLandAfterARelease(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		phase   string
		left    time.Duration // of its lease
		stopped bool          // the queue
		free    bool
	}{
		"stopped, the queue too":       {"stopped", time.Hour, true, true},
		"stopped, the queue on again":  {"stopped", time.Hour, false, true},
		"stopped and expired":          {"stopped", -time.Hour, true, true},
		"deploying past its lease":     {"deploying", -time.Second, true, true},
		"expires now":                  {"uncertain", 0, false, true},
		"expires in a second":          {"uncertain", time.Second, false, false},
		"deploying":                    {"deploying", time.Hour, false, false},
		"deploying, the queue stopped": {"deploying", time.Hour, true, false},
		"pushing":                      {"pushing", time.Hour, true, false},
		"watched":                      {"watching", time.Hour, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, folder := range []string{"first", "container"} {
				g := releaseFixture(t, "true")
				g.leased(tc.phase, g.now.Add(tc.left))
				if tc.stopped {
					g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now()")
				}
				id := g.add(folder, "one", "new")
				if folder == "container" {
					g.silent() // nobody looks at the release itself, which has no records but these
					if got := g.landV2(id); (got == landLanding) != tc.free {
						t.Errorf("a V2 land is %s", got)
					}
					continue
				}
				msg, err := g.landV1(id)
				if tc.free != (err == nil && strings.Contains(msg, "Push now")) {
					t.Errorf("a V1 land: %q %v", msg, err)
				}
				if tc.free && strings.Contains(msg, "It waited") {
					t.Errorf("it waited first: %q", msg)
				}
			}
		})
	}
}

// A stopped queue asks its release host nothing before an ordinary land, and takes the report of it.
func TestOrdinaryLandBesideAStoppedReleaseNeedsNoHost(t *testing.T) {
	t.Parallel()
	g, _, _ := stoppedRelease(t)
	g.base = g.tip()
	id := g.add("second", "two", "new")
	g.silent()
	if msg, err := g.landV1(id); err != nil || !strings.Contains(msg, "Push now") {
		t.Fatalf("%q %v", msg, err)
	}
	if err := g.landed(id, LandReport{Base: g.base, Landed: g.heads[id], Files: 1}); err != nil {
		t.Fatal(err)
	}
}

// A land that took over the lane of a stopped release leaves that release the owner's to clear.
func TestAStoppedReleaseIsClearedAfterAnOrdinaryLand(t *testing.T) {
	t.Parallel()
	g, lease, _ := stoppedRelease(t)
	id := g.add("container", "two", "new")
	if got := g.landV2(id); got != landLanding {
		t.Fatalf("the land is %s", got)
	}
	if n := g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL AND run_id=$1", id); n != "1" {
		t.Fatalf("%s leases of the land", n)
	}
	g.tick()
	if got := g.one("SELECT release_samples->'now:current'->>'Result' FROM repo_merge_trains"); got != "pass" {
		t.Errorf("the release is not looked at any more: %q", got)
	}
	c := g.clear(lease, g.tip())
	if err := g.engine().SetQueue(t.Context(), releaseOwner(), c); err != nil {
		t.Fatal(err)
	}
	clearedAlready(t, g.engine().SetQueue(t.Context(), releaseOwner(), c))
	if got := g.one("SELECT release_phase FROM repo_merge_trains"); got != "closed" {
		t.Errorf("it is %s", got)
	}
	if n := g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL AND run_id=$1", id); n != "1" {
		t.Error("clearing it ended the land's lease")
	}
}

// A reservation ends with its run, and one that outlived its time still takes its own push's report.
func TestAReservationThatEnded(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"canceled", "expired"} {
		g := releaseFixture(t, "true")
		first, second := g.add("first", "one", "new"), g.add("second", "two", "new")
		if _, err := g.landV1(first); err != nil {
			t.Fatal(err)
		}
		if _, err := g.landV1(second); err == nil {
			t.Fatal("two reservations at once")
		}
		if how == "canceled" {
			g.exec("UPDATE workflow_runs SET status='canceled',finished_at=now() WHERE id=$1", first)
		} else {
			g.exec("UPDATE repo_land_leases SET acquired_at=$1::timestamptz-interval '1 hour',expires_at=$1", g.now)
		}
		if msg, err := g.landV1(second); err != nil || strings.Contains(msg, "It waited") {
			t.Fatalf("%s: %q %v", how, msg, err)
		}
		if how == "canceled" {
			continue
		}
		if g.landed(first, LandReport{Base: g.base, Landed: g.heads[second], Files: 1}) == nil {
			t.Error("took the report of another push")
		}
		if err := g.landed(first, LandReport{Base: g.base, Landed: g.heads[first], Files: 1}); err != nil {
			t.Error(err)
		}
		if g.one(liveLeases) != "1" {
			t.Error("the late report ended the other reservation")
		}
	}
}

// A deploy that a V2 land's verification follows holds the next land, also beside a stopped release, until
// the verification's own command is over.
func TestOrdinaryLandWaitsForAVerification(t *testing.T) {
	t.Parallel()
	for _, stopped := range []bool{false, true} {
		g := releaseFixture(t, "true")
		if stopped {
			g.leased("stopped", g.now.Add(time.Hour))
			g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now()")
		}
		waitsForVerification(t, g)
	}
}

func waitsForVerification(t *testing.T, g *releaseRig) {
	t.Helper()
	old, expires := g.add("container", "one", "new"), g.now.Add(time.Hour)
	g.exec(`WITH q AS (INSERT INTO repo_land_requests(account_id,run_id,repo,step,sha,landed_sha,status,requested_at,finished_at) VALUES(1,$1,$2,1,$3,$3,'landed',now(),now()) RETURNING id),
		c AS (INSERT INTO commands(host,kind,args,created_at,expires_at,status) VALUES('builder','run_container_verify','{}',$4,$5,'sent') RETURNING id)
		INSERT INTO repo_deploy_verifications(account_id,run_id,land_request_id,repo,step,sha,base_sha,version_url,timeout_seconds,started_at,command_id)
		SELECT 1,$1,q.id,$2,1,$3,$6,'https://app.example.com/healthz',60,$4,c.id FROM q,c`,
		old, g.k.repo, g.heads[old], g.now, expires, g.base)
	id := g.add("first", "two", "new")
	g.neverLands(id)
	g.now = expires
	check := &runner.LandCheck{Head: g.heads[id], Approved: g.heads[id], Base: g.base, From: g.base, Branch: "stable", Tested: true}
	if _, err := g.engine().MoveRun(WithCallerAgentID(t.Context(), "operator"), "builder", id, Move{Move: "land", Check: check}); err != nil {
		t.Fatal("a verification that is over still holds the lane", err)
	}
}

// neverLands has the V1 run id refused however long it asks, with the release host there and without it.
func (g *releaseRig) neverLands(id string) {
	g.t.Helper()
	was, back := g.now, func() {}
	for try := range 6 {
		if try == 3 {
			back = g.silent()
		}
		if msg, err := g.landV1(id); err == nil || !strings.Contains(err.Error(), "Do not push") {
			g.t.Errorf("try %d, %s after the first: %q %v", try+1, g.now.Sub(was), msg, err)
		}
		g.now = g.now.Add(sharedLeaseWait)
	}
	back()
	g.now = was
}

// No wait is long enough to push over a release or a land that goes on, in any mode. Once it stopped, the
// branch is free, whether or not the release host answers.
func TestNoWaitLandsOverWhatGoesOn(t *testing.T) {
	t.Parallel()
	for mode, sql := range map[string]string{"land": "UPDATE repo_queue_settings SET stopped=false", "stopped": "UPDATE repo_queue_settings SET stopped=true,stopped_at=now()",
		"shadow": "UPDATE repo_queue_settings SET mode='shadow'", "file off": "UPDATE repo_queue_settings SET file_mode='off'"} {
		for _, phase := range []string{"pushing", "uncertain", "deploying", "watching"} {
			t.Run(mode+"/"+phase, func(t *testing.T) {
				t.Parallel()
				g := releaseFixture(t, "true")
				g.leased(phase, g.now.Add(4*time.Hour))
				g.exec(sql)
				id := g.add("first", "one", "new")
				g.neverLands(id)
				g.exec("UPDATE repo_merge_trains SET release_phase='stopped'")
				g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now()")
				g.silent()
				if msg, err := g.landV1(id); err != nil || !strings.Contains(msg, "Push now") {
					t.Errorf("after it stopped: %q %v", msg, err)
				}
			})
		}
	}
	t.Run("a V2 land", func(t *testing.T) {
		t.Parallel()
		g := releaseFixture(t, "true")
		if got := g.landV2(g.add("container", "one", "new")); got != landLanding {
			t.Fatalf("the V2 land is %s", got)
		}
		g.neverLands(g.add("first", "two", "new"))
	})
}

// A V2 land whose outcome nobody knows keeps the lane for the queue's releases alone: beside a stopped one
// it holds up no land after it.
func TestAnUnknownLandBesideAStoppedReleaseHoldsNothing(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.leased("stopped", g.now.Add(time.Hour))
	g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now()")
	if got := g.landV2(g.add("container", "one", "new")); got != landLanding {
		t.Fatalf("the V2 land is %s", got)
	}
	g.exec("UPDATE commands SET status='failed',error='the host went away',sent_at=now(),finished_at=now() WHERE kind=$1", hostclient.RunContainerLandKind)
	if err := g.engine().ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.one("SELECT status FROM repo_land_requests"); got != landUncertain {
		t.Fatalf("the V2 land is %s", got)
	}
	if msg, err := g.landV1(g.add("first", "two", "new")); err != nil || !strings.Contains(msg, "Push now") {
		t.Errorf("%q %v", msg, err)
	}
}
