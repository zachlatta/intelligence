package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

func TestTrainLandRoutesAndLeaseCheck(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()

	// Seed a workflow run and a releasing container train on host-a.
	var runID, trainID string
	for _, q := range []string{
		`INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ('00000000-0000-4000-8000-0000000000e2', 1, 'task', 1, now(), now())`,
		`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ('00000000-0000-4000-8000-0000000000e2', 1, 1, '{"steps":[]}'::jsonb, now())`,
	} {
		if _, err := f.d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo)
		VALUES (1, '00000000-0000-4000-8000-0000000000e2', 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container', '/srv/src/widgets') RETURNING id::text`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO repo_merge_trains
		(account_id, repo, mode, state, position, host, runtime, release_phase, created_at)
		VALUES (1, 'github.com/acme/widgets', 'land', 'releasing', 1, 'host-a', 'container', 'pushing', now())
		RETURNING id::text`).Scan(&trainID); err != nil {
		t.Fatal(err)
	}

	store := &runcreds.Store{DB: f.d.Owner, Now: f.clk.now}
	trainRoot, _, err := store.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{TrainID: trainID}, ContainerID: "it-1-g0"})
	if err != nil {
		t.Fatal(err)
	}
	trainFetch, _, err := store.MintGateway(ctx, trainRoot.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: "it-1-g0"}, runcreds.GatewaySpec{Routes: []string{"git"}})
	if err != nil {
		t.Fatal(err)
	}
	trainPush, _, err := store.MintGateway(ctx, trainRoot.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: "it-1-g0"}, runcreds.GatewaySpec{Routes: []string{"git", "land"}})
	if err != nil {
		t.Fatal(err)
	}
	runRoot, _, err := store.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{RunID: runID}, ContainerID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	runPush, _, err := store.MintGateway(ctx, runRoot.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: "c1"}, runcreds.GatewaySpec{Routes: []string{"git", "land"}})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var seen []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = io.WriteString(w, "0000")
	}))
	defer upstream.Close()
	up, _ := url.Parse(upstream.URL)

	pool := f.pool(t)
	verifier := &gatewayauth.Verifier{DB: pool, Now: f.clk.now}
	var logs lockedBuffer
	runUntilCleanup(t, func(c context.Context) { _ = verifier.Run(c) })
	readTok, writeTok := newAccessToken(t), newAccessToken(t)
	source := &fakeSecrets{values: map[string]Secret{
		"git/acme/widgets":      {value: readTok},
		"git-push/acme/widgets": {value: writeTok},
	}}
	gw := httptest.NewServer(&SecretRoutes{
		Verifier:       verifier,
		WhoIs:          &fakeWhoIs{host: "host-a"},
		Source:         source,
		Leases:         &DBLandLeases{DB: pool, Now: f.clk.now},
		GitHubUpstream: up,
		Logf:           logs.logf,
		Now:            f.clk.now,
	})
	defer gw.Close()

	doGit := func(method, path, tok string) int {
		t.Helper()
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader("0000")
		}
		req, _ := http.NewRequest(method, gw.URL+path, body)
		req.SetBasicAuth("x", tok)
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Train fetch works without a land lease; push is refused without land route or lease.
	if s := doGit("GET", "/git/acme/widgets.git/info/refs?service=git-upload-pack", trainFetch.Reveal()); s != 200 {
		t.Fatalf("train fetch: %d", s)
	}
	if s := doGit("POST", "/git/acme/widgets.git/git-receive-pack", trainFetch.Reveal()); s != 403 {
		t.Fatalf("train push without land route: %d", s)
	}
	if s := doGit("POST", "/git/acme/widgets.git/git-receive-pack", trainPush.Reveal()); s != 403 {
		t.Fatalf("train push without lease: %d", s)
	}

	// A run's lease does NOT authorize a train push.
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO repo_land_leases (account_id, repo, run_id, acquired_at, expires_at)
		VALUES (1, 'github.com/acme/widgets', $1, $2, $3)`, runID, f.clk.now().Add(-time.Minute), f.clk.now().Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if s := doGit("POST", "/git/acme/widgets.git/git-receive-pack", trainPush.Reveal()); s != 403 {
		t.Fatalf("train push under run lease: %d", s)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE repo_land_leases SET released_at = $1`, f.clk.now()); err != nil {
		t.Fatal(err)
	}

	// A train's lease authorizes the train push, NOT a run's push.
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO repo_land_leases (account_id, repo, train_id, acquired_at, expires_at)
		VALUES (1, 'github.com/acme/widgets', $1, $2, $3)`, trainID, f.clk.now().Add(-time.Minute), f.clk.now().Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if s := doGit("POST", "/git/acme/widgets.git/git-receive-pack", runPush.Reveal()); s != 403 {
		t.Fatalf("run push under train lease: %d", s)
	}
	if s := doGit("POST", "/git/acme/widgets.git/git-receive-pack", trainPush.Reveal()); s != 200 {
		t.Fatalf("train push holding train lease: %d", s)
	}
	// A second push while lease is held must bypass cache and ask the broker live again!
	if s := doGit("POST", "/git/acme/widgets.git/git-receive-pack", trainPush.Reveal()); s != 200 {
		t.Fatalf("second train push: %d", s)
	}
	pushCalls := 0
	for _, r := range source.requests() {
		if r.Kind == SecretGit && r.Push {
			pushCalls++
		}
	}
	if pushCalls != 2 {
		t.Fatalf("broker push token requests = %d, want 2 (push must bypass in-memory cache)", pushCalls)
	}

	// The one switch holds a merge's push, and a landing's of a V2 run, at the very last moment. A tag is no landing.
	leases := &DBLandLeases{DB: pool, Now: f.clk.now}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	holds := func(want bool, what string) {
		t.Helper()
		got, err := leases.HoldsTrain(ctx, 1, trainID, "acme/widgets")
		if err != nil || got != want {
			t.Fatalf("%s: may push %v (%v), want %v", what, got, err, want)
		}
	}
	exec(`INSERT INTO merge_switch (account_id, stopped, at) VALUES (1, true, now())`)
	holds(true, "a release with no V2 change, switched off")
	exec(`UPDATE workflow_runs SET runtime = 'container' WHERE id = $1`, runID)
	exec(`INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, status, lease_id) SELECT 1, $1, repo, 0, repeat('a', 40), 'landing', id FROM repo_land_leases WHERE train_id = $2 AND released_at IS NULL`, runID, trainID)
	holds(false, "a release with a V2 change, switched off")
	if s := doGit("POST", "/git/acme/widgets.git/git-receive-pack", trainPush.Reveal()); s != 403 {
		t.Fatalf("its push: %d", s)
	}
	exec(`UPDATE merge_switch SET stopped = false`)
	holds(true, "switched on")
	exec(`UPDATE repo_land_leases SET released_at = $1 WHERE train_id = $2`, f.clk.now(), trainID)
	exec(`INSERT INTO repo_land_leases (account_id, repo, run_id, acquired_at, expires_at) VALUES (1, 'github.com/acme/widgets', $1, $2, $3)`, runID, f.clk.now(), f.clk.now().Add(time.Minute))
	run := func() bool {
		t.Helper()
		ok, err := leases.Holds(ctx, 1, runID, "acme/widgets")
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	exec(`UPDATE merge_switch SET stopped = true`)
	if !run() {
		t.Fatal("a lease with no landing, such as a tag's, is held by the switch")
	}
	exec(`UPDATE repo_land_requests SET lease_id = (SELECT id FROM repo_land_leases WHERE run_id = $1 AND released_at IS NULL)`, runID)
	if run() {
		t.Fatal("a V2 run's landing may push while merging is switched off")
	}
	exec(`UPDATE merge_switch SET stopped = false`)
	if !run() {
		t.Fatal("switched on, it may not")
	}
	exec(`UPDATE repo_land_leases SET released_at = $1`, f.clk.now())
	exec(`INSERT INTO repo_land_leases (account_id, repo, train_id, acquired_at, expires_at) VALUES (1, 'github.com/acme/widgets', $1, $2, $3)`, trainID, f.clk.now(), f.clk.now().Add(time.Minute))

	// Releasing the train lease stops pushes immediately.
	if _, err := f.d.Owner.Exec(ctx, `UPDATE repo_land_leases SET released_at = $1 WHERE train_id = $2`, f.clk.now(), trainID); err != nil {
		t.Fatal(err)
	}
	if s := doGit("POST", "/git/acme/widgets.git/git-receive-pack", trainPush.Reveal()); s != 403 {
		t.Fatalf("train push after lease released: %d", s)
	}
}

func TestGitPushBypassesSecretCacheWhileFetchUsesCache(t *testing.T) {
	t.Parallel()
	h, toks := newSecretHarness(t, nil, [][]string{{"git", "land"}})
	tok := toks[0]
	h.leases.hold(testRun, "acme/widgets")

	// Two fetches -> broker asked once (cached).
	for range 2 {
		resp, body := h.do(t, "GET", "", "/git/acme/widgets/info/refs?service=git-upload-pack", tok, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("fetch: %d %s", resp.StatusCode, body)
		}
	}
	// Two pushes -> broker asked twice (bypassed cache).
	for range 2 {
		resp, body := h.do(t, "POST", "", "/git/acme/widgets/git-receive-pack", tok, strings.NewReader("0000"))
		if resp.StatusCode != 200 {
			t.Fatalf("push: %d %s", resp.StatusCode, body)
		}
	}

	var fetchCalls, pushCalls int
	for _, r := range h.source.requests() {
		if r.Kind != SecretGit {
			continue
		}
		if r.Push {
			pushCalls++
		} else {
			fetchCalls++
		}
	}
	if fetchCalls != 1 {
		t.Fatalf("fetch broker calls = %d, want 1 (cached)", fetchCalls)
	}
	if pushCalls != 2 {
		t.Fatalf("push broker calls = %d, want 2 (never cached)", pushCalls)
	}
}
