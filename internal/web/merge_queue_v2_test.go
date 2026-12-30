package web

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// fakeRepoCheckerBroker satisfies both workflow.ReleaseBroker and GitHubRepoChecker,
// mirroring *secretbroker.Client in production when BROKER_SOCKET is set with zero RELEASE_* env vars.
type fakeRepoCheckerBroker struct {
	mu       sync.Mutex
	resp     secretbroker.GitHubRepoCheck
	err      error
	requests []secretbroker.GitHubCheckRepoRequest
}

func (f *fakeRepoCheckerBroker) GitHubCheckRepo(_ context.Context, req secretbroker.GitHubCheckRepoRequest) (secretbroker.GitHubRepoCheck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.err != nil {
		return secretbroker.GitHubRepoCheck{}, f.err
	}
	out := f.resp
	if out.Repo == "" {
		out.Repo = req.Repo
	}
	return out, nil
}

func (f *fakeRepoCheckerBroker) ReleaseCheck(context.Context, secretbroker.SignedReleaseCheck) (secretbroker.ReleaseAppCheck, error) {
	return secretbroker.ReleaseAppCheck{OK: false, Code: "unused", Reason: "legacy check not expected"}, nil
}

func (f *fakeRepoCheckerBroker) ReleaseBranch(context.Context, secretbroker.SignedReleaseQuery) (secretbroker.ReleaseBranch, error) {
	return secretbroker.ReleaseBranch{OK: false, Code: "unused", Reason: "legacy branch check not expected"}, nil
}

func (f *fakeRepoCheckerBroker) ReleasePush(context.Context, hostclient.SignedTrainGrant, io.Reader) (secretbroker.ReleaseResult, error) {
	return secretbroker.ReleaseResult{Outcome: secretbroker.ReleaseRefused, Code: "unused"}, nil
}

func (f *fakeRepoCheckerBroker) setResp(c secretbroker.GitHubRepoCheck) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resp = c
	f.err = nil
}

func v2SampleReleaseRules(watch, preflight string) runner.ReleaseRules {
	return runner.ReleaseRules{
		Branch:         "main",
		Lane:           "production",
		Watch:          watch,
		Schema:         []string{"internal/db/migrations/"},
		MigrationOrder: "timestamp-legacy",
		Migrations:     []string{"internal/db/migrations/"},
		Preflight:      preflight,
		Suite:          "make test",
		Health:         "app:healthz",
	}
}

func v2RepoCheck(repo, sha string, rules runner.ReleaseRules, releaseErr string) secretbroker.GitHubRepoCheck {
	var releaseFile secretbroker.GitHubRepoFile
	if releaseErr != "" {
		releaseFile = secretbroker.GitHubRepoFile{Found: false, Error: releaseErr}
	} else {
		raw, _ := json.MarshalIndent(rules, "", "  ")
		releaseFile = secretbroker.GitHubRepoFile{Found: true, Content: string(raw), SHA: sha}
	}
	return secretbroker.GitHubRepoCheck{
		OK:          true,
		AppID:       "123456",
		Repo:        repo,
		Branch:      "main",
		BaseSHA:     sha,
		Permissions: map[string]string{"contents": "write", "metadata": "read"},
		Bypass:      secretbroker.ReleaseBypassCan,
		QueueFile:   secretbroker.GitHubRepoFile{Found: true, Content: "mode land\n", SHA: sha},
		ReleaseFile: releaseFile,
		Revoked:     true,
	}
}

func TestServerWiresContainerReleases(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	s3 := newFakeS3(t)
	box := testSecretBox(t)
	broker := &fakeRepoCheckerBroker{}

	// Full V2 container release prerequisites present via Releases.Broker (zero RELEASE_* env vars).
	srv := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.WorkflowContainerRuntime = true
		c.SecretBox = box
		c.RunCheckpoints = s3.store()
		c.Releases = ReleaseConfig{Broker: broker}
		c.GatewayURL = "https://gateway.test:8443"
	})
	if !srv.srv.wf.ContainerReleases {
		t.Fatal("expected wf.ContainerReleases=true when container runtime, SecretBox, RunCheckpoints, and broker are set")
	}
	if srv.srv.wf.CheckRepo == nil {
		t.Fatal("expected wf.CheckRepo to be wired")
	}
	if srv.srv.wf.RunCreds == nil || srv.srv.wf.RunCreds != srv.srv.runCreds {
		t.Fatal("expected wf.RunCreds to be wired to app.runCreds")
	}
	if srv.srv.wf.GatewayURL != "https://gateway.test:8443" {
		t.Fatalf("wf.GatewayURL = %q, want %q", srv.srv.wf.GatewayURL, "https://gateway.test:8443")
	}

	// Missing any prerequisite keeps ContainerReleases off.
	for name, mod := range map[string]func(*Config){
		"no container runtime": func(c *Config) {
			c.SecretBox = box
			c.RunCheckpoints = s3.store()
			c.Releases = ReleaseConfig{Broker: broker}
		},
		"no secret box": func(c *Config) {
			c.WorkflowContainerRuntime = true
			c.RunCheckpoints = s3.store()
			c.Releases = ReleaseConfig{Broker: broker}
		},
		"no checkpoints": func(c *Config) {
			c.WorkflowContainerRuntime = true
			c.SecretBox = box
			c.Releases = ReleaseConfig{Broker: broker}
		},
		"no broker": func(c *Config) {
			c.WorkflowContainerRuntime = true
			c.SecretBox = box
			c.RunCheckpoints = s3.store()
		},
	} {
		t.Run(name, func(t *testing.T) {
			other := newServer(t, d, d.Owner, "v", mod)
			if other.srv.wf.ContainerReleases {
				t.Fatalf("%s: expected wf.ContainerReleases=false", name)
			}
		})
	}
}

func TestV2CheckReleaseLoginAndQueueConfirmFlow(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	s3 := newFakeS3(t)
	box := testSecretBox(t)
	const repo = "github.com/acme/v2app"
	const sha1 = "1111111111111111111111111111111111111111"
	const sha2 = "2222222222222222222222222222222222222222"
	rulesV1 := v2SampleReleaseRules("1m", "make preflight")
	rulesV2 := v2SampleReleaseRules("5m", "make preflight && make lint-go")

	broker := &fakeRepoCheckerBroker{resp: v2RepoCheck(repo, sha1, rulesV1, "")}
	now := time.Date(2026, 12, 29, 2, 0, 0, 0, time.UTC)
	srv := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now = func() time.Time { return now }
		c.WorkflowContainerRuntime = true
		c.SecretBox = box
		c.RunCheckpoints = s3.store()
		c.Releases = ReleaseConfig{Broker: broker}
	})
	acctID := srv.acct.ID

	// Seed an online V2 container host, published runtime image, and repo_queue_settings row (zero RELEASE_* env vars!).
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO hosts (stream_id, name, last_seen, connected, runtime, client_version, mem_total, cpus, disk_free, capacity_at, system_reserved)
		VALUES (gen_random_uuid(), 'devbox-1', $1, true, 'container', 'v', 17179869184, 8, 100000000000, $1, '{"cpus":0,"mem":0,"disk":0}'::jsonb)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('devbox-1', $1, 'h1', $2)`, acctID, now); err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform, versions, gateway_ca_sha256, catalog, catalog_captured_at, manifest, published_by, published_at)
		VALUES ($1, 'ghcr.io/acme/runtime', $2, 'v1', $3, 'linux/amd64', '{}'::jsonb, $4, '[]'::jsonb, $5, '{}'::jsonb, 'devbox-1', $5)`,
		digest, "ghcr.io/acme/runtime@"+digest, strings.Repeat("c", 40), strings.Repeat("a", 64), now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode)
		VALUES ($1, $2, 'shadow', 'shadow')`, acctID, repo); err != nil {
		t.Fatal(err)
	}

	// 1. POST /api/queue/check-login works for DB-sealed container repo with zero RELEASE_* env vars.
	rec := call(t, srv, http.MethodPost, "/api/queue/check-login", `{"repo":"`+repo+`"}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("check-login: %d %s", rec.Code, rec.Body.String())
	}
	var chk secretbroker.GitHubRepoCheck
	if err := json.Unmarshal(rec.Body.Bytes(), &chk); err != nil {
		t.Fatal(err)
	}
	if !chk.OK || chk.Branch != "main" {
		t.Fatalf("check-login response: %+v", chk)
	}

	// 2. GET /queue renders repo cleanly with first-time .intelligence/release.json preview inside [data-land-panel]
	// above the password input, and omits NoticeNoWall and unwalled_host_allowlist.
	page := html.UnescapeString(get(t, srv, "/queue/releases", nil).Body.String())
	panelRe := regexp.MustCompile(`(?s)<div data-land-panel[^>]*>(.*?)</div>\s*<p class="progress" data-result`)
	panel := panelRe.FindString(page)
	if panel == "" {
		t.Fatalf("missing [data-land-panel] on /queue")
	}
	previewIdx := strings.Index(panel, "data-rules-preview")
	passwordIdx := strings.Index(panel, `name="password"`)
	if previewIdx < 0 || passwordIdx < 0 || previewIdx >= passwordIdx {
		t.Fatalf("expected data-rules-preview above password input inside [data-land-panel]; preview=%d password=%d\npanel:\n%s", previewIdx, passwordIdx, panel)
	}
	if !strings.Contains(panel, `"Preflight": "make preflight"`) || !strings.Contains(panel, `"Watch": "1m"`) {
		t.Fatalf("expected pretty-printed release.json in preview:\n%s", panel)
	}
	if strings.Contains(panel, "data-rules-diff") {
		t.Fatalf("did not expect diff on first-time confirmation:\n%s", panel)
	}
	if strings.Contains(page, workflow.NoticeNoWall) || strings.Contains(page, "data-queue-hosts") {
		t.Fatalf("container mode must omit NoticeNoWall and unwalled_host_allowlist")
	}

	bindingRe := regexp.MustCompile(`data-binding="([^"]+)"`)
	m := bindingRe.FindStringSubmatch(panel)
	if len(m) != 2 || m[1] == "" {
		t.Fatalf("missing data-binding in [data-land-panel]:\n%s", panel)
	}
	token1 := m[1]

	// 3. Turn on landing with owner password + confirmToken.
	body, _ := json.Marshal(map[string]string{"repo": repo, "mode": "land", "password": testPassword, "landBinding": token1})
	rec = call(t, srv, http.MethodPost, "/api/queue/settings", string(body), sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("turn on land: %d %s", rec.Code, rec.Body.String())
	}
	page = html.UnescapeString(get(t, srv, "/queue/releases", nil).Body.String())
	if !strings.Contains(page, "Releases on") {
		t.Fatalf("expected Releases on badge after confirmation")
	}

	// 4. Rules change on base branch -> check-login observes rulesV2 -> /queue shows line-by-line diff above password!
	broker.setResp(v2RepoCheck(repo, sha2, rulesV2, ""))
	rec = call(t, srv, http.MethodPost, "/api/queue/check-login", `{"repo":"`+repo+`"}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("check-login v2: %d %s", rec.Code, rec.Body.String())
	}
	page = html.UnescapeString(get(t, srv, "/queue/releases", nil).Body.String())
	panel = panelRe.FindString(page)
	diffIdx := strings.Index(panel, "data-rules-diff")
	passwordIdx = strings.Index(panel, `name="password"`)
	if diffIdx < 0 || passwordIdx < 0 || diffIdx >= passwordIdx {
		t.Fatalf("expected data-rules-diff above password input on rules_changed; diff=%d password=%d\npanel:\n%s", diffIdx, passwordIdx, panel)
	}
	for _, want := range []string{`-   "Watch": "1m"`, `+   "Watch": "5m"`, `-   "Preflight": "make preflight"`, `+   "Preflight": "make preflight && make lint-go"`} {
		if !strings.Contains(panel, want) {
			t.Errorf("diff missing %q:\n%s", want, panel)
		}
	}
	m = bindingRe.FindStringSubmatch(panel)
	if len(m) != 2 || m[1] == "" || m[1] == token1 {
		t.Fatalf("expected new confirm token on rules_changed, got %v (old %q)", m, token1)
	}
	token2 := m[1]

	// Re-confirm with new token succeeds.
	body, _ = json.Marshal(map[string]string{"repo": repo, "mode": "land", "password": testPassword, "landBinding": token2})
	rec = call(t, srv, http.MethodPost, "/api/queue/settings", string(body), sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-confirm land: %d %s", rec.Code, rec.Body.String())
	}

	// 5. ObservedRulesError != "" -> shows error banner clearly and keeps Turn on landing unavailable.
	broker.setResp(v2RepoCheck(repo, sha2, rulesV2, "malformed JSON in .intelligence/release.json"))
	rec = call(t, srv, http.MethodPost, "/api/queue/check-login", `{"repo":"`+repo+`"}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("check-login error: %d %s", rec.Code, rec.Body.String())
	}
	page = html.UnescapeString(get(t, srv, "/queue/releases", nil).Body.String())
	panel = panelRe.FindString(page)
	if !strings.Contains(panel, "data-rules-error") || !strings.Contains(panel, "malformed JSON in .intelligence/release.json") {
		t.Fatalf("expected data-rules-error banner in [data-land-panel]:\n%s", panel)
	}
	if strings.Contains(panel, "Turn on landing") || strings.Contains(panel, `name="password"`) {
		t.Fatalf("Turn on landing must be unavailable while ObservedRulesError is set:\n%s", panel)
	}
}

func TestV2TrainHostRoutesEndToEnd(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	s3 := newFakeS3(t)
	box := testSecretBox(t)
	const (
		repo  = "github.com/acme/v2train"
		host  = "devbox-train-1"
		other = "devbox-other"
		base  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		head1 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		head2 = "cccccccccccccccccccccccccccccccccccccccc"
		tip   = "dddddddddddddddddddddddddddddddddddddddd"
		sha1  = "1111111111111111111111111111111111111111"
		cid   = "container-train-01"
	)
	rules := v2SampleReleaseRules("1m", "make preflight")
	rulesDigest := runner.TrainDigest(rules)
	broker := &fakeRepoCheckerBroker{resp: v2RepoCheck(repo, base, rules, "")}
	now := time.Date(2026, 12, 29, 2, 30, 0, 0, time.UTC)

	configure := func(c *Config) {
		c.Now = func() time.Time { return now }
		c.WorkflowContainerRuntime = true
		c.SecretBox = box
		c.RunCheckpoints = s3.store()
		c.Releases = ReleaseConfig{Broker: broker}
		c.GatewayURL = "https://gateway.test:8443"
	}
	srv := newServer(t, d, d.Owner, "v", configure)
	httpSrv := httptest.NewServer(anon(srv))
	t.Cleanup(httpSrv.Close)

	acctID := srv.acct.ID
	hostKey := keyOf(t, srv, host)
	otherKey := keyOf(t, srv, other)

	// Mark host online as V2 container host and publish runtime image.
	digest := "sha256:" + strings.Repeat("b", 64)
	imageRef := "ghcr.io/acme/intelligence-runtime@" + digest
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO hosts (stream_id, name, last_seen, connected, runtime, client_version, mem_total, cpus, disk_free, capacity_at, system_reserved)
		VALUES (gen_random_uuid(), $2, $1, true, 'container', 'v', 17179869184, 8, 100000000000, $1, '{"cpus":0,"mem":0,"disk":0}'::jsonb)
		ON CONFLICT (name) DO UPDATE SET stream_id = excluded.stream_id, last_seen = excluded.last_seen, connected = true, runtime = 'container', client_version = 'v', mem_total = excluded.mem_total, cpus = excluded.cpus, disk_free = excluded.disk_free, capacity_at = excluded.capacity_at, system_reserved = excluded.system_reserved`, now, host); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform, versions, gateway_ca_sha256, catalog, catalog_captured_at, manifest, published_by, published_at)
		VALUES ($1, 'ghcr.io/acme/intelligence-runtime', $2, 'v1', $3, 'linux/amd64', '{}'::jsonb, $4, '[]'::jsonb, $5, '{}'::jsonb, $6, $5)`,
		digest, imageRef, strings.Repeat("c", 40), strings.Repeat("a", 64), now, host); err != nil {
		t.Fatal(err)
	}

	// Seed repo_queue_settings, check login, and confirm Land so gate == ReleasesLand.
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES ($1, $2, 'shadow', 'shadow')`, acctID, repo); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, srv, http.MethodPost, "/api/queue/check-login", `{"repo":"`+repo+`"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("check-login: %d %s", rec.Code, rec.Body.String())
	}
	st, err := srv.srv.wf.ReleaseStatus(t.Context(), acctID, repo)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"repo": repo, "mode": "land", "password": testPassword, "landBinding": st.Binding})
	if rec := call(t, srv, http.MethodPost, "/api/queue/settings", string(body), sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("confirm land: %d %s", rec.Code, rec.Body.String())
	}

	// Create a V2 workflow and two signed-off V2 container runs with bundles stored in fake S3.
	var wfID string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES ($1, 'v2-task', 1, $2, $2) RETURNING id::text`, acctID, now).Scan(&wfID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		VALUES ($1::uuid, 1, $2, '{"runtime":"v2","steps":[{"id":"build","kind":"step"},{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}', $3)`, wfID, acctID, now); err != nil {
		t.Fatal(err)
	}

	bundle1Bytes := []byte("v2-run-artifact-bundle-payload-1234567890")
	bundle1SHA := sha256Hex(bundle1Bytes)
	bundle2Bytes := []byte("v1-repo-change-bundle-payload-abcdef")
	bundle2SHA := sha256Hex(bundle2Bytes)

	addRun := func(seq int, head string, payload []byte, payloadSHA string) (runID, bundleID, objKey string) {
		t.Helper()
		at := now.Add(time.Duration(seq) * time.Second)
		repoURL := "https://" + repo
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, runtime, repo, repo_url, title, input, status, step, orchestrator_id, created_at, updated_at)
			VALUES ($1, $2::uuid, 1, $3, 'container', $4, $5, $6, 'do task', 'running', 2, 'orch-1', $7, $7) RETURNING id::text`,
			acctID, wfID, host, repoURL, repo, "Change "+itoa(seq), at).Scan(&runID); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO run_containers (run_id, account_id, host, container_id, generation, image, phase, updated_at)
			VALUES ($1::uuid, $2, $3, $4, 1, $5, 'ready', $6)`, runID, acctID, host, "run-"+runID[:8], imageRef, at); err != nil {
			t.Fatal(err)
		}
		var askID, appID int64
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_run_events (account_id, run_id, step, kind, at, text)
			VALUES ($1, $2::uuid, 1, 'ask', $3, 'sign off') RETURNING id`, acctID, runID, at).Scan(&askID); err != nil {
			t.Fatal(err)
		}
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_run_events (account_id, run_id, step, kind, at, text)
			VALUES ($1, $2::uuid, 1, 'signoff_approved', $3, 'approved') RETURNING id`, acctID, runID, at).Scan(&appID); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (account_id, run_id, step, to_step, kind, at, text)
			VALUES ($1, $2::uuid, 1, 2, 'next', $3, 'to land')`, acctID, runID, at); err != nil {
			t.Fatal(err)
		}
		patch := []string{strings.Repeat(itoa(seq), 40) + " pkg/f" + itoa(seq) + ".go"}
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO signoff_changes (account_id, run_id, step, ask_event_id, approved_event_id, sha, base, patch, created_at, approved_at)
			VALUES ($1, $2::uuid, 1, $3, $4, $5, $6, $7, $8, $8)`, acctID, runID, askID, appID, head, base, patch, at); err != nil {
			t.Fatal(err)
		}
		objKey = "run-artifacts/" + runID + "/bundle.git"
		s3.mu.Lock()
		s3.objects["/checkpoints/"+objKey] = payload
		s3.mu.Unlock()
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO run_artifacts (account_id, run_id, checkpoint_id, host, container_id, generation, kind, reason, head, base_commit, object_key, bytes, sha256, created_at, uploaded_at, expires_at)
			VALUES ($1, $2::uuid, gen_random_uuid(), $3, $4, 1, 'bundle', 'next', $5, $6, $7, $8, $9, $10, $10, $11) RETURNING id::text`,
			acctID, runID, host, "run-"+runID[:8], head, base, objKey, len(payload), payloadSHA, at, now.Add(24*time.Hour)).Scan(&bundleID); err != nil {
			t.Fatal(err)
		}
		ctx := workflow.WithCallerAgentID(t.Context(), "orch-1")
		ctx = workflow.WithRunnerReport(ctx, workflow.RunnerReport{Head: head, HasDelivery: true, Uncommitted: 0})
		if _, err := srv.srv.wf.MoveRun(ctx, host, runID, workflow.Move{Move: "land", Train: true}); err != nil {
			t.Fatalf("MoveRun land: %v", err)
		}
		return runID, bundleID, objKey
	}

	run1ID, bundle1ID, bundle1Key := addRun(1, head1, bundle1Bytes, bundle1SHA)
	run2ID, _, _ := addRun(2, head2, bundle2Bytes, bundle2SHA)

	t.Run("retiring server leaves both handovers for its successor", func(t *testing.T) {
		lifetime, end := context.WithCancel(t.Context())
		defer end()
		clock := now
		old := newServer(t, d, d.Owner, "v", configure, func(c *Config) {
			c.Now = func() time.Time { return clock }
			c.Releases.Lifetime = lifetime
			c.Releases.Coalesce = &workflow.CoalesceConfig{TargetMinBatch: 3, MaxWait: time.Millisecond}
		}).srv

		// Hold the timer's work until releases stop, while requests still have a live context.
		wake := make(chan func(context.Context), 1)
		old.wf.Deferred = func(work func(context.Context)) { wake <- work }
		if err := old.wf.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case work := <-wake:
			end()
			clock = now.Add(time.Second)
			work(old.cfg.Context)
		case <-time.After(5 * time.Second):
			t.Fatal("no coalescing wakeup")
		}
		if err := old.wf.ReconcileLand(old.cfg.Context); err != nil {
			t.Fatal(err)
		}
		var pending int
		if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM repo_land_requests
			WHERE status = 'landing' AND handover IS NOT NULL AND train_id IS NULL`).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if pending != 2 {
			t.Fatalf("retiring server left %d pending handovers, want both", pending)
		}
	})

	// The next server places both handovers in one train and enqueues hostclient.RunContainerTrainKind.
	if err := srv.srv.wf.ReconcileLand(t.Context()); err != nil {
		t.Fatalf("ReconcileLand: %v", err)
	}
	var trainID, cmdID string
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text, command_id::text FROM repo_merge_trains WHERE runtime = 'container' AND state = 'releasing'`).Scan(&trainID, &cmdID); err != nil {
		t.Fatal(err)
	}

	// Also seed a V1 repo_change_bundles row for run2 and point item 1 in command args at it so we
	// verify POST /api/queue/trains/{id}/bundles/{bundle} streams BOTH V2 run_artifacts and V1 repo_change_bundles.
	v1Key := "change-bundles/" + run2ID + "/v1.bundle"
	s3.mu.Lock()
	s3.objects["/checkpoints/"+v1Key] = bundle2Bytes
	s3.mu.Unlock()
	var bundle2ID string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO repo_change_bundles (account_id, run_id, repo, host, head, base, object_key, size_bytes, sha256, created_at, upload_expires_at, uploaded_at, expires_at)
		VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11, $10, $11) RETURNING id::text`,
		acctID, run2ID, repo, host, head2, base, v1Key, len(bundle2Bytes), bundle2SHA, now, now.Add(24*time.Hour)).Scan(&bundle2ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE commands SET args = jsonb_set(args, '{items,1,bundleId}', to_jsonb($2::text)) WHERE id = $1::uuid`, cmdID, bundle2ID); err != nil {
		t.Fatal(err)
	}

	api := runner.NewAPI(httpSrv.URL, func() (string, error) { return hostKey, nil }, httpSrv.Client())
	otherAPI := runner.NewAPI(httpSrv.URL, func() (string, error) { return otherKey, nil }, httpSrv.Client())

	// 1. POST /api/v2/trains/{id}/credentials
	if _, err := otherAPI.MintTrainCredentials(t.Context(), trainID, other, cid, imageRef); err == nil {
		t.Fatal("other host should not be allowed to mint train credentials")
	}
	cred, err := api.MintTrainCredentials(t.Context(), trainID, host, cid, imageRef)
	if err != nil {
		t.Fatalf("MintTrainCredentials: %v", err)
	}
	if !strings.HasPrefix(cred.RootToken, "irt_") || !strings.HasPrefix(cred.GatewayToken, "igt_") || cred.GatewayURL != "https://gateway.test:8443" || cred.AccountID != acctID {
		t.Fatalf("unexpected train credential: %+v", cred)
	}

	// 2. POST /api/queue/trains/{id}/bundles/{bundle} (V2 run_artifacts AND V1 repo_change_bundles)
	tmpDir := t.TempDir()
	dst1 := filepath.Join(tmpDir, "b1.bundle")
	if err := api.DownloadTrainBundle(t.Context(), trainID, bundle1ID, bundle1SHA, int64(len(bundle1Bytes)), dst1); err != nil {
		t.Fatalf("DownloadTrainBundle V2 run_artifacts: %v", err)
	}
	got1, _ := os.ReadFile(dst1)
	if !bytes.Equal(got1, bundle1Bytes) {
		t.Fatalf("bundle1 mismatch: got %q, want %q", got1, bundle1Bytes)
	}

	dst2 := filepath.Join(tmpDir, "b2.bundle")
	if err := api.DownloadTrainBundle(t.Context(), trainID, bundle2ID, bundle2SHA, int64(len(bundle2Bytes)), dst2); err != nil {
		t.Fatalf("DownloadTrainBundle V1 repo_change_bundles: %v", err)
	}
	got2, _ := os.ReadFile(dst2)
	if !bytes.Equal(got2, bundle2Bytes) {
		t.Fatalf("bundle2 mismatch: got %q, want %q", got2, bundle2Bytes)
	}

	// Unauthorized host gets 404.
	if err := otherAPI.DownloadTrainBundle(t.Context(), trainID, bundle1ID, bundle1SHA, int64(len(bundle1Bytes)), filepath.Join(tmpDir, "unauth.bundle")); err == nil {
		t.Fatal("other host should be refused bundle download")
	}

	// Corrupted object in S3 fails SHA-256 verification on the server with 502!
	s3.mu.Lock()
	s3.objects["/checkpoints/"+bundle1Key] = bytes.Repeat([]byte("X"), len(bundle1Bytes))
	s3.mu.Unlock()
	rec := call(t, anon(srv), http.MethodPost, "/api/queue/trains/"+trainID+"/bundles/"+bundle1ID, "{}", hostJSON(hostKey))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("corrupt bundle: got status %d (%s), want 502", rec.Code, rec.Body.String())
	}

	// 3. POST /api/v2/trains/{id}/acquire-lease
	broker.setResp(v2RepoCheck(repo, base, rules, "")) // the branch is still where the train was built
	// Missing X-Intelligence-Run-Token -> 403.
	leaseReq := runner.TrainLeaseRequest{
		ContainerID: cid,
		CommandID:   cmdID,
		Base:        base,
		Tip:         tip,
		RulesDigest: rulesDigest,
		Items: []runner.ContainerTrainItemResult{
			{RunID: run1ID, HeadSHA: head1, BaseSHA: base, RebasedSHA: tip, Commits: 1, Status: "applied"},
			{RunID: run2ID, HeadSHA: head2, BaseSHA: base, RebasedSHA: tip, Commits: 1, Status: "applied"},
		},
	}
	if _, err := api.AcquireTrainLease(t.Context(), trainID, leaseReq); err == nil {
		t.Fatal("AcquireTrainLease without RootToken should fail")
	}

	// Wrong rules digest, with main at the train's base -> refused because of the digest.
	badReq := leaseReq
	badReq.RootToken = cred.RootToken
	badReq.RulesDigest = "wrong-digest"
	refusedResp, err := api.AcquireTrainLease(t.Context(), trainID, badReq)
	if err != nil {
		t.Fatalf("AcquireTrainLease wrong digest: %v", err)
	}
	if refusedResp.Acquired || !strings.Contains(refusedResp.RefusedReason, "digest mismatch") {
		t.Fatalf("expected refused lease on wrong digest, got %+v", refusedResp)
	}

	// GitHub says main moved to sha1 -> refused, and no lease is left behind.
	broker.setResp(v2RepoCheck(repo, sha1, rules, ""))
	leaseReq.RootToken = cred.RootToken
	movedResp, err := api.AcquireTrainLease(t.Context(), trainID, leaseReq)
	if err != nil {
		t.Fatalf("AcquireTrainLease with main moved: %v", err)
	}
	if movedResp.Acquired || movedResp.PushGatewayToken != "" || !strings.HasPrefix(movedResp.RefusedReason, "base moved: ") {
		t.Fatalf("expected a refusal because main moved, got %+v", movedResp)
	}
	var leases int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM repo_land_leases WHERE train_id = $1::uuid`, trainID).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if leases != 0 {
		t.Fatalf("a refused request left %d leases", leases)
	}

	// Valid acquire-lease request, with main at the train's base again -> acquired: true with push igt_.
	broker.setResp(v2RepoCheck(repo, base, rules, ""))
	leaseResp, err := api.AcquireTrainLease(t.Context(), trainID, leaseReq)
	if err != nil {
		t.Fatalf("AcquireTrainLease: %v", err)
	}
	if !leaseResp.Acquired || leaseResp.LeaseID == "" || !strings.HasPrefix(leaseResp.PushGatewayToken, "igt_") {
		t.Fatalf("expected acquired lease with push gateway token, got %+v", leaseResp)
	}

	// 4. POST /api/v2/trains/{id}/revoke-credentials
	if err := otherAPI.RevokeTrainCredentials(t.Context(), trainID); err == nil {
		t.Fatal("other host should be refused revoke-credentials")
	}
	if err := api.RevokeTrainCredentials(t.Context(), trainID); err != nil {
		t.Fatalf("RevokeTrainCredentials: %v", err)
	}
	var liveCount int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM run_credentials WHERE train_id = $1::uuid AND revoked_at IS NULL`, trainID).Scan(&liveCount); err != nil {
		t.Fatal(err)
	}
	if liveCount != 0 {
		t.Fatalf("expected 0 live run_credentials after revoke, got %d", liveCount)
	}
}

// Regression test: when takePlan writes observed_release_rules (or observed_release_rules_error)
// onto a legacy unwalled RELEASE_* repo, /queue must keep legacy mode — preserving NoticeNoWall,
// data-queue-hosts (unwalled_host_allowlist), and CanConfirm — even when ContainerReleases is also
// enabled on the server for other repos.
func TestLegacyUnwalledReleaseRepoKeepsNoWallWhenObservedRulesPresent(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	s3 := newFakeS3(t)
	box := testSecretBox(t)
	fix := fixtureFor(t, d)
	const repo = "github.com/acme/legacy-unwalled"
	rules := v2SampleReleaseRules("1m", "make preflight")
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer := &fleet.TrainSigner{
		Key: priv,
		Target: runner.TrainTarget{
			Account: fix.acct.ID, GitHubRepoID: 42, Repo: repo, Host: "host-1",
			Branch: "main", Lane: "production", Version: "v", Authority: "pin",
			PolicyDigest: runner.TrainDigest(rules),
		},
	}
	legacySettings := workflow.ReleaseSettings{
		Account: fix.acct.ID, Repo: repo, Branch: "main", AppID: "999",
		Rules:  rules,
		Hosts:  []workflow.ReleaseHost{{Name: "host-1", Signer: signer}},
		Walled: false,
	}
	broker := &fakeRepoCheckerBroker{}
	now := time.Date(2026, 12, 29, 2, 15, 0, 0, time.UTC)
	srv := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now = func() time.Time { return now }
		c.WorkflowContainerRuntime = true
		c.SecretBox = box
		c.RunCheckpoints = s3.store()
		c.Releases = ReleaseConfig{Settings: &legacySettings, Broker: broker}
	})
	if !srv.srv.wf.ContainerReleases {
		t.Fatal("expected ContainerReleases=true alongside legacy RELEASE_* repo")
	}

	rulesJSON, _ := json.Marshal(rules)
	loginJSON, _ := json.Marshal(secretbroker.ReleaseAppCheck{
		OK:          true,
		Binding:     legacySettings.Binding(),
		Permissions: map[string]string{"contents": "write", "metadata": "read"},
	})
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO repo_queue_settings
		(account_id, repo, mode, file_mode, land_check, land_checked_at, observed_release_rules, observed_release_rules_sha, observed_release_rules_error, observed_release_rules_at)
		VALUES ($1, $2, 'shadow', 'land', $3::jsonb, $4, $5::jsonb, '1111111111111111111111111111111111111111', 'stale parse error', $4)`,
		fix.acct.ID, repo, loginJSON, now, rulesJSON); err != nil {
		t.Fatal(err)
	}
	confirmToken := runner.TrainDigest([]string{legacySettings.Binding(), legacySettings.Policy()})
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO merge_queue_release_status
		(account_id, repository, effective_mode, confirmed, can_confirm, confirm_token, requirements_json, notices_json, signing_host_ready, rules_mismatch, rules_mismatch_reason, login_check_matches, login_check_fresh, observed_at)
		VALUES ($1, $2, 'off', false, true, $3, '[{"code":"confirm","who":"owner","message":"You have not turned landing on."}]'::jsonb, $4::jsonb, true, false, '', true, true, now())
		ON CONFLICT (account_id, repository) DO UPDATE SET
		 effective_mode = excluded.effective_mode, confirmed = excluded.confirmed, can_confirm = excluded.can_confirm,
		 confirm_token = excluded.confirm_token, requirements_json = excluded.requirements_json, notices_json = excluded.notices_json,
		 signing_host_ready = excluded.signing_host_ready, login_check_matches = excluded.login_check_matches,
		 login_check_fresh = excluded.login_check_fresh, observed_at = excluded.observed_at`,
		fix.acct.ID, repo, confirmToken, `["`+workflow.NoticeNoWall+`"]`); err != nil {
		t.Fatal(err)
	}

	page := html.UnescapeString(get(t, srv, "/queue/releases", nil).Body.String())
	if !strings.Contains(page, workflow.NoticeNoWall) {
		t.Fatalf("legacy unwalled repo lost NoticeNoWall on /queue")
	}
	if !strings.Contains(page, `data-queue-hosts="`+repo+`"`) {
		t.Fatalf("legacy unwalled repo lost data-queue-hosts (unwalled_host_allowlist) on /queue")
	}
	if !strings.Contains(page, `data-binding="`+confirmToken+`"`) || !strings.Contains(page, `name="password"`) {
		t.Fatalf("legacy unwalled repo lost CanConfirm / password form despite valid legacy status")
	}
	for _, forbidden := range []string{"data-rules-preview", "data-rules-diff", "data-rules-error"} {
		if strings.Contains(page, forbidden) {
			t.Errorf("legacy unwalled repo should not render container rules UI %q", forbidden)
		}
	}
}
