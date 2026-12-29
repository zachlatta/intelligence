package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
)

func TestSignedTrainRequiresLiveSigningEvidence(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	s.e.ReleaseSetup.Signs = nil
	if eligible, err := s.e.trainOnline(t.Context(), s.p, s.k, s.a); err != nil || eligible {
		t.Fatalf("scheduled without knowing whether the stream signs: %v, %v", eligible, err)
	}
}

func TestTrainChoosesSigningHost(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"builder", "second"} {
		t.Run(first, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			id := g.addOn("second", "change")
			g.exec("INSERT INTO host_keys(host,account_id,key_hash,created_at) VALUES('second',1,'other',now())")
			other := g.a.host
			other.Name = "second"
			g.a.others = []trainBinding{{host: other}}
			g.a.walled = false // only second may take its own run
			g.a, _ = g.a.on(first)
			e := g.engine()
			signed := ""
			e.ReleaseSetup.Signs = func(_ context.Context, _ RowQuerier, name string) (bool, error) { return name == signed, nil }
			ctx := WithCallerAgentID(t.Context(), "operator")
			hand := func() error {
				_, err := e.MoveRun(ctx, "second", id, Move{Move: "land", Train: true, Change: &SignoffChange{Head: g.heads[id]}})
				return err
			}
			var wait *Refusal
			if err := hand(); !errors.As(err, &wait) || !wait.HostNotReady {
				t.Fatalf("all unsigned at handover: %v", err)
			}
			signed = "second"
			if err := hand(); err != nil {
				t.Fatalf("handover to the host that signs: %v", err)
			}
			tick := func() {
				t.Helper()
				if err := e.scheduleTrains(ctx, g.k, g.a); err != nil {
					t.Fatal(err)
				}
				g.waitWorker()
			}
			signed = ""
			tick()
			if n := g.one("SELECT count(*)::text FROM repo_merge_trains WHERE state='releasing'"); n != "0" {
				t.Fatal("assigned to an unsigned host")
			}
			signed = "second"
			tick()
			const active = "SELECT host||' '||release_phase FROM repo_merge_trains WHERE state='releasing'"
			if got := g.one(active); got != "second assembling" {
				t.Fatal(got)
			}
			signed = ""
			tick()
			if got := g.one(active); got != "second assembling" {
				t.Fatalf("should wait without dispatch: %s", got)
			}
			signed = "builder"
			tick()
			if got := g.one(active); got != "builder assembling" {
				t.Fatalf("did not fail over: %s", got)
			}
			if g.one("SELECT status||' '||release_tries FROM repo_land_requests") != "landing 0" {
				t.Fatal("failover consumed the handover or a retry")
			}
		})
	}
}

func TestTrainSigningLossAfterReservation(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.hand(g.add("first", "change", "a"))
	g.until("ready")
	id := g.reserve()
	g.exec("INSERT INTO hosts(stream_id,name,client_version,last_seen,connected) VALUES(gen_random_uuid(),'other','current',now(),true)")
	g.exec("INSERT INTO host_keys(host,account_id,key_hash,created_at) VALUES('other',1,'other',now())")
	g.a.others = []trainBinding{{host: runner.TrainHost{Name: "other", Rules: g.a.host.Rules}}}
	e := g.engine()
	e.ReleaseSetup.Signs = func(_ context.Context, _ RowQuerier, host string) (bool, error) { return host == "other", nil }
	for _, phase := range []string{"pushing", "uncertain"} {
		g.exec("UPDATE repo_merge_trains SET release_phase=$2 WHERE id=$1", id, phase)
		if err := e.leaveLostHost(t.Context(), g.k, g.a); err != nil {
			t.Fatal(err)
		}
		if got := g.one("SELECT host||' '||state||' '||release_phase FROM repo_merge_trains WHERE id=$1", id); got != "builder releasing "+phase {
			t.Fatal(got)
		}
	}
	// The reservation alone has not authorized the push. Only that earlier
	// state may release its lease and return the change for a fresh build.
	g.exec("UPDATE repo_merge_trains SET release_phase='reserved' WHERE id=$1", id)
	if err := e.leaveLostHost(t.Context(), g.k, g.a); err != nil {
		t.Fatal(err)
	}
	if got := g.one(`SELECT t.release_phase||' '||(l.released_at IS NOT NULL) FROM repo_merge_trains t
		JOIN repo_land_leases l ON l.id=t.release_lease WHERE t.id=$1`, id); got != "restarted true" {
		t.Fatal(got)
	}
	if g.one("SELECT count(*)::text FROM repo_land_requests WHERE status='landing' AND lease_id IS NULL AND train_id IS NULL") != "1" {
		t.Fatal("the change was not returned for a fresh build")
	}
}
