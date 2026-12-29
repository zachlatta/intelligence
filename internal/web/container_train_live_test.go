package web

import (
	"strings"
	"testing"
	"time"
)

// A container train closes at its push. The server that then leads with its last commit, or with a later
// landing, says that it runs in deployment; only for the server's own repository, and for recent ones.
func TestServerRecordsWhenAContainerTrainIsLive(t *testing.T) {
	t.Parallel()
	g := newLandingRig(t)
	tip, later, other := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	run := g.atLand("later")
	train := func(repo, health, runtime, tip string, ended time.Duration) string {
		t.Helper()
		var id string
		if err := g.d.Owner.QueryRow(t.Context(), `INSERT INTO repo_merge_trains (account_id, repo, mode, runtime, state, release_phase, tip_sha, release_build, created_at, ended_at)
			SELECT account_id, $2, 'land', $3, 'superseded', 'closed', $4, jsonb_build_object('Rules', jsonb_build_object('Health', $5::text)), $6, $6 FROM workflow_runs WHERE id = $1 RETURNING id::text`,
			run, repo, runtime, tip, health, g.now.Add(-ended)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	const own, self = "github.com/acme/server", "intelligence:healthz"
	first := train(own, self, "container", tip, 10*time.Minute)
	elsewhere := train("github.com/acme/app", "https://app.test/healthz", "container", tip, 10*time.Minute)
	watched := train(own, self, "", tip, 10*time.Minute) // a host train is watched by the release service
	old := train(own, self, "container", other, 48*time.Hour)
	live := func(version string) {
		t.Helper()
		g.eng.Version = version
		if err := g.eng.NoteLiveTrains(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	since := func(id string) *time.Time {
		t.Helper()
		var at *time.Time
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT healthy_at FROM repo_merge_trains WHERE id = $1`, id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}

	for _, v := range []string{"dev", "", other} {
		if live(v); since(first) != nil {
			t.Fatalf("version %q is not the train's, but it counts as live", v)
		}
	}
	live(tip)
	at := since(first)
	if at == nil || at.Sub(g.now).Abs() > time.Second {
		t.Fatalf("live since %v, want %v", at, g.now)
	}
	if since(elsewhere) != nil || since(watched) != nil || since(old) != nil {
		t.Fatal("a train of another repository, a host's, or an old one is recorded")
	}

	// A second push came before the first one's deploy: the next version has both.
	second := train(own, self, "container", other, 5*time.Minute)
	g.exec(`INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, landed_sha, status, finished_at)
		SELECT account_id, id, $2, 1, $3, $3, 'landed', $4 FROM workflow_runs WHERE id = $1`, run, own, later, g.now.Add(-time.Minute))
	third := train(own, self, "container", strings.Repeat("d", 40), 0) // pushed after that landing
	g.now = g.now.Add(time.Minute)
	live(later)
	if since(second) == nil || since(third) != nil {
		t.Fatalf("the earlier train %v, the later one %v", since(second), since(third))
	}
	if again := since(first); !again.Equal(*at) {
		t.Fatalf("the first time changed from %v to %v", at, again)
	}
}
