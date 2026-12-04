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

// TestSecretRoutesEndToEnd runs the secret routes against Postgres: gateway tokens minted from a
// run credential with their routes, checked by the real verifier; the land lease read from
// repo_land_leases; and gateway_requests rows written as secret:<name>, with no value anywhere.
func TestSecretRoutesEndToEnd(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	var run string
	for _, q := range []string{
		`INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ('00000000-0000-4000-8000-0000000000e1', 1, 'task', 1, now(), now())`,
		`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ('00000000-0000-4000-8000-0000000000e1', 1, 1, '{"steps":[]}'::jsonb, now())`,
	} {
		if _, err := f.d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, runtime, repo)
		VALUES (1, '00000000-0000-4000-8000-0000000000e1', 1, 'host-a', 'Run', 'in', 'running', now(), now(), 'container', '/srv/src/widgets') RETURNING id::text`).Scan(&run); err != nil {
		t.Fatal(err)
	}
	store := &runcreds.Store{DB: f.d.Owner, Now: f.clk.now}
	root, _, err := store.Mint(ctx, runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{RunID: run}, ContainerID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	mint := func(routes ...string) string {
		t.Helper()
		tok, _, err := store.MintGateway(ctx, root.Reveal(), runcreds.Binding{Host: "host-a", ContainerID: "c1"}, runcreds.GatewaySpec{Routes: routes})
		if err != nil {
			t.Fatal(err)
		}
		return tok.Reveal()
	}
	fetcher, lander, pdwOnly := mint("git"), mint("git", "land"), mint("pdw")

	var (
		mu   sync.Mutex
		seen []string
	)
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
	recorder := &Recorder{Store: &DBStore{DB: pool}, SpoolDir: t.TempDir(), FlushEvery: 20 * time.Millisecond, Logf: logs.logf}
	runUntilCleanup(t, func(c context.Context) { _ = verifier.Run(c) })
	runUntilCleanup(t, func(c context.Context) { recorder.Run(c) })
	read, write := newAccessToken(t), newAccessToken(t)
	source := &fakeSecrets{values: map[string]Secret{"git/acme/widgets": {value: read}, "git-push/acme/widgets": {value: write}}}
	gw := httptest.NewServer(&SecretRoutes{Verifier: verifier, WhoIs: &fakeWhoIs{host: "host-a"}, Source: source,
		Leases: &DBLandLeases{DB: pool, Now: f.clk.now}, Recorder: recorder, GitHubUpstream: up, Logf: logs.logf, Now: f.clk.now})
	defer gw.Close()

	push := func(tok string) int {
		t.Helper()
		req, _ := http.NewRequest("POST", gw.URL+"/git/acme/widgets.git/git-receive-pack", strings.NewReader("0000"))
		req.SetBasicAuth("x", tok)
		resp, err := rawClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if s := push(fetcher); s != 403 {
		t.Fatalf("push without land: %d", s)
	}
	if s := push(lander); s != 403 {
		t.Fatalf("push without the lease: %d", s)
	}
	if s := push(pdwOnly); s != 403 {
		t.Fatalf("push with neither git nor land: %d", s)
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO repo_land_leases (account_id, repo, run_id, acquired_at, expires_at) VALUES (1, 'github.com/acme/widgets', $1, $2, $3)`,
		run, f.clk.now().Add(-time.Minute), f.clk.now().Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if s := push(lander); s != 200 {
		t.Fatalf("push holding the lease: %d", s)
	}
	if _, err := f.d.Owner.Exec(ctx, `UPDATE repo_land_leases SET released_at = $1`, f.clk.now()); err != nil {
		t.Fatal(err)
	}
	if s := push(lander); s != 403 {
		t.Fatalf("push after the lease ended: %d", s)
	}
	mu.Lock()
	if len(seen) != 1 || seen[0] != "POST /acme/widgets.git/git-receive-pack Basic "+basicValue("x-access-token", write) {
		t.Fatalf("GitHub saw %d requests, or not the write token", len(seen))
	}
	mu.Unlock()

	eventually(t, "the recorded rows", func() bool { return countRows(t, f) >= 5 })
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_requests WHERE provider = 'secret:git' AND run_id = $1
		AND path = '/acme/widgets/git-receive-pack' AND host = 'host-a' AND login_id IS NULL`, run).Scan(&n); err != nil || n != 5 {
		t.Fatalf("%d secret:git rows %v", n, err)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_requests WHERE status = 200 AND bytes_up = 4 AND bytes_down = 4`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d pushed rows %v", n, err)
	}
	var dump string
	if err := f.d.Owner.QueryRow(ctx, `SELECT string_agg(row_to_json(g)::text, ' ') FROM gateway_requests g`).Scan(&dump); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{read, write, fetcher, lander, pdwOnly, basicValue("x-access-token", write)} {
		if strings.Contains(dump, v) || strings.Contains(logs.String(), v) {
			t.Error("a value or token reached a row or a log")
		}
	}
	// A lease past its expiry is over even before it is released; one for another run is not this run's.
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO repo_land_leases (account_id, repo, run_id, acquired_at, expires_at) VALUES (1, 'github.com/acme/widgets', $1, $2, $3)`,
		run, f.clk.now().Add(-time.Hour), f.clk.now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	leases := &DBLandLeases{DB: pool, Now: f.clk.now}
	for _, tc := range []struct {
		run, repo string
		want      bool
	}{{run, "ACME/widgets", false}, {"", "acme/widgets", false}} {
		if held, err := leases.Holds(ctx, 1, tc.run, tc.repo); err != nil || held != tc.want {
			t.Fatalf("%q %s: held %v %v", tc.run, tc.repo, held, err)
		}
	}
}

func basicValue(user, pass string) string { return strings.TrimPrefix(basicAuth(user, pass), "Basic ") }
