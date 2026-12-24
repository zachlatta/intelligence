package devbox_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

func genPubKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(spub)))
}

func TestReadinessGateBlocksUntilProvidersGitAndReposPass(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	fleetKey := genPubKey(t)
	rec := &devbox.Reconciler{
		DB:                f.d.Owner,
		Providers:         map[string]devbox.Provider{"hetzner_auction": fp},
		SSHAuthorizedKeys: []string{fleetKey},
		Now:               func() time.Time { return now },
	}
	spec, err := fp.Quote(ctx, devbox.QuoteRequest{MinRAMGiB: 64, MinCPUs: 6})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-gate-1", spec, devbox.ProvisionOpts{
		Repos: []devbox.RepoSpec{{Repo: "org/app", Directory: "/home/someone/dev/alias/app"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Host connects with Paseo online, but no repos reported and antigravity unavailable.
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $2, connected = true,
		providers = '[{"name":"claude","available":true,"models":[{"id":"claude-opus-5-5"}]},{"name":"antigravity","available":false}]'::jsonb
		WHERE name = $1`, inst.HostName, now)

	// Reconcile 1: moves provisioning -> verifying, queues devbox_ensure_repo (ssh already synced at provision).
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var state, step string
	if err := f.d.Owner.QueryRow(ctx, `SELECT state, step FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&state, &step); err != nil {
		t.Fatal(err)
	}
	if state != "verifying" || step != devbox.StepRepos {
		t.Fatalf("after connect: state=%q step=%q, want verifying repos", state, step)
	}
	// host_status must report provisioning (not available) while verifying.
	var avail bool
	var availability string
	if err := f.d.Owner.QueryRow(ctx, `SELECT available, availability FROM host_status WHERE name = $1`, inst.HostName).Scan(&avail, &availability); err != nil {
		t.Fatal(err)
	}
	if avail || availability != "provisioning" {
		t.Fatalf("host_status while verifying: available=%v availability=%q, want false provisioning", avail, availability)
	}

	// Simulate devbox_ensure_repo succeeding and host reporting the project in hosts.projects.
	var repoCmdID string
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM commands WHERE host = $1 AND kind = $2`, inst.HostName, hostclient.DevboxEnsureRepoKind).Scan(&repoCmdID); err != nil {
		t.Fatalf("expected devbox_ensure_repo command: %v", err)
	}
	f.exec(`UPDATE commands SET status = 'succeeded', finished_at = $2 WHERE id = $1`, repoCmdID, now)
	f.exec(`UPDATE hosts SET projects = '[{"id":"p1","name":"app","kind":"git","directory":"/home/someone/dev/alias/app"}]'::jsonb WHERE name = $1`, inst.HostName)

	// Reconcile 2: repo is now in host_repositories -> queues devbox_check_readiness.
	now = now.Add(20 * time.Second)
	f.exec(`UPDATE hosts SET last_seen = $2 WHERE name = $1`, inst.HostName, now)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var chkCmdID string
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM commands WHERE host = $1 AND kind = $2`, inst.HostName, hostclient.DevboxCheckReadinessKind).Scan(&chkCmdID); err != nil {
		t.Fatalf("expected devbox_check_readiness command: %v", err)
	}

	// Simulate readiness command failing because antigravity is missing gemini-4-neon.
	failRes, _ := json.Marshal(hostclient.CommandResult{
		Readiness: &hostclient.ReadinessReport{
			OK:        false,
			CheckedAt: now,
			Checks: []hostclient.ReadinessCheck{
				{Name: "paseo", OK: true},
				{Name: "providers", OK: false, Error: "antigravity missing required model gemini-4-neon"},
				{Name: "repositories", OK: true},
				{Name: "git", OK: true},
			},
			Summary: "providers: antigravity missing required model gemini-4-neon",
		},
	})
	f.exec(`UPDATE commands SET status = 'succeeded', result = $2, finished_at = $3 WHERE id = $1`, chkCmdID, failRes, now)

	// Reconcile 3: evaluates failure -> stays verifying, records readiness_json and last_error.
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var lastErr string
	if err := f.d.Owner.QueryRow(ctx, `SELECT state, last_error FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&state, &lastErr); err != nil {
		t.Fatal(err)
	}
	if state != "verifying" || !strings.Contains(lastErr, "gemini-4-neon") {
		t.Fatalf("after failed check: state=%q last_error=%q", state, lastErr)
	}

	// Now fix antigravity on host and advance 35s -> queues a fresh readiness check.
	now = now.Add(35 * time.Second)
	f.exec(`UPDATE hosts SET last_seen = $2,
		providers = '[{"name":"claude","available":true,"models":[{"id":"claude-opus-5-5"}]},{"name":"antigravity","available":true,"models":[{"id":"gemini-4-neon","thinking":["medium","high"]}]}]'::jsonb
		WHERE name = $1`, inst.HostName, now)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var chkCmdID2 string
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM commands WHERE host = $1 AND kind = $2 ORDER BY created_at DESC LIMIT 1`, inst.HostName, hostclient.DevboxCheckReadinessKind).Scan(&chkCmdID2); err != nil {
		t.Fatal(err)
	}
	if chkCmdID2 == chkCmdID {
		t.Fatal("expected a second readiness check command after 35s")
	}
	okRes, _ := json.Marshal(hostclient.CommandResult{
		Readiness: &hostclient.ReadinessReport{
			OK:        true,
			CheckedAt: now,
			Checks: []hostclient.ReadinessCheck{
				{Name: "paseo", OK: true},
				{Name: "providers", OK: true},
				{Name: "repositories", OK: true},
				{Name: "git", OK: true},
			},
		},
	})
	f.exec(`UPDATE commands SET status = 'succeeded', result = $2, finished_at = $3 WHERE id = $1`, chkCmdID2, okRes, now)

	// Reconcile 4: all checks pass -> promotes to ready!
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var readyAt *time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT state, ready_at, last_error FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&state, &readyAt, &lastErr); err != nil {
		t.Fatal(err)
	}
	if state != "ready" || readyAt == nil || lastErr != "" {
		t.Fatalf("after passing check: state=%q ready_at=%v last_error=%q", state, readyAt, lastErr)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT available, availability FROM host_status WHERE name = $1`, inst.HostName).Scan(&avail, &availability); err != nil {
		t.Fatal(err)
	}
	if !avail || availability != "available" {
		t.Fatalf("host_status once ready: available=%v availability=%q, want true available", avail, availability)
	}

	// AddRepo on a running box appends to repos and queues devbox_ensure_repo.
	addRes, err := rec.AddRepo(ctx, f.accountID, inst.HostName, devbox.RepoSpec{Repo: "org/extra", Directory: "/home/someone/dev/org/extra"})
	if err != nil {
		t.Fatalf("AddRepo: %v", err)
	}
	if addRes.CommandID == "" || len(addRes.Repos) != 2 {
		t.Fatalf("AddRepo result = %+v, want commandId and 2 repos", addRes)
	}
	var audited string
	if err := f.d.Owner.QueryRow(ctx, `SELECT summary->>'repository' FROM audit_events WHERE action = 'devbox.add_repo' AND object_id = $1`, inst.ID).Scan(&audited); err != nil || audited != "org/extra" {
		t.Fatalf("audited repository %q (%v), want org/extra", audited, err)
	}
}

func TestDetectorDefaultReposFromQueuedRunsAndApprovalOverride(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": fp}, Now: func() time.Time { return now }}
	det := &devbox.Detector{DB: f.d.Owner, Reconciler: rec, Now: func() time.Time { return now }}

	// Seed a queued run with requested_repo on primary host.
	f.exec(`INSERT INTO hosts (name, last_seen, ephemeral) VALUES ('primary-1', $1, false)`, now)
	var wfID string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES ($1, 'Factory Task', 1, $2, $2) RETURNING id::text`, f.accountID, now).Scan(&wfID); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
		VALUES ($1, $2, 1, '{}'::jsonb, $3)`, wfID, f.accountID, now)
	f.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, requested_repo, created_at, updated_at)
		VALUES ($1, $2, 1, 'primary-1', 'Fix bug', 'Repo: /home/someone/dev/org/service', 'queued', '/home/someone/dev/org/service', $3, $3)`,
		f.accountID, wfID, now.Add(-15*time.Minute))

	f.allowOnBoxes("/home/someone/dev/org/service", "org/service")
	f.exec(`UPDATE devbox_allowed_work SET workflow_id = $1`, wfID)
	props, err := det.Detect(ctx)
	if err != nil || len(props) != 1 {
		t.Fatalf("Detect = %v, %v; want 1 proposal", len(props), err)
	}
	if len(props[0].Repos) != 1 || props[0].Repos[0].Repo != "org/service" || props[0].Repos[0].Directory != "/home/someone/dev/org/service" {
		t.Fatalf("default proposal repos = %+v, want org/service at /home/someone/dev/org/service", props[0].Repos)
	}

	// Approve with overridden repo list.
	override := []devbox.RepoSpec{{Repo: "owner/custom", Directory: "/home/someone/dev/alias/custom"}}
	inst, err := det.ApproveProposal(ctx, f.accountID, props[0].ID, "tester", devbox.ApprovalOpts{Repos: override})
	if err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	det.Wait()
	var rawRepos []byte
	if err := f.d.Owner.QueryRow(ctx, `SELECT repos FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&rawRepos); err != nil {
		t.Fatal(err)
	}
	var gotRepos []devbox.RepoSpec
	if err := json.Unmarshal(rawRepos, &gotRepos); err != nil || len(gotRepos) != 1 || gotRepos[0].Repo != "owner/custom" || gotRepos[0].Directory != "/home/someone/dev/alias/custom" {
		t.Fatalf("instance repos = %s, want owner/custom at /home/someone/dev/alias/custom", rawRepos)
	}
}

func TestDetectorDefaultReposResolvesGitHubOriginWhenLocalFolderOwnerDiffers(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": fp}, Now: func() time.Time { return now }}
	det := &devbox.Detector{DB: f.d.Owner, Reconciler: rec, Now: func() time.Time { return now }}

	// Host primary-1 reports local folders whose parent directory names differ from their GitHub
	// origin owners (one SCP SSH remote, one HTTPS remote) plus one checkout with no originUrl.
	sshOrigin := "git@" + "github.com:org-b/my-repo.git"
	httpsOrigin := "https://github.com/org-d/other-repo.git"
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('primary-1', $1, 'hk-primary-1', $2)`, f.accountID, now)
	f.exec(`INSERT INTO hosts (name, last_seen, ephemeral, projects) VALUES (
		'primary-1', $1, false,
		jsonb_build_array(
			jsonb_build_object('id', 'p1', 'name', 'my-repo', 'kind', 'git', 'directory', '/home/someone/dev/org-a/my-repo', 'originUrl', $2::text),
			jsonb_build_object('id', 'p2', 'name', 'other-repo', 'kind', 'git', 'directory', '/home/someone/dev/org-c/other-repo', 'originUrl', $3::text),
			jsonb_build_object('id', 'p3', 'name', 'fallback-repo', 'kind', 'git', 'directory', '/home/someone/dev/org-e/fallback-repo')
		)
	)`, now, sshOrigin, httpsOrigin)

	var wfID string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES ($1, 'Factory Task', 1, $2, $2) RETURNING id::text`, f.accountID, now).Scan(&wfID); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
		VALUES ($1, $2, 1, '{"host":"primary-1"}'::jsonb, $3)`, wfID, f.accountID, now)

	// Queued run on /home/someone/dev/org-a/my-repo (local folder owner org-a, GitHub origin org-b).
	f.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, requested_repo, created_at, updated_at)
		VALUES ($1, $2, 1, 'primary-1', 'Work on my-repo', 'Task', 'queued', '/home/someone/dev/org-a/my-repo', $3, $3)`,
		f.accountID, wfID, now.Add(-15*time.Minute))

	// Pending run proposals on /home/someone/dev/org-c/other-repo (HTTPS origin org-d) and
	// /home/someone/dev/org-e/fallback-repo (no originUrl -> not known to work on a box, so left out).
	f.exec(`INSERT INTO workflow_proposals (account_id, workflow_id, operation, status, proposer, host, repo, input, summary, created_at, expires_at)
		VALUES ($1, $2, 'run', 'pending', 'mcp', 'primary-1', '/home/someone/dev/org-c/other-repo', 'Task 2', 'Work on other-repo', $3, $4),
		       ($1, $2, 'run', 'pending', 'mcp', 'primary-1', '/home/someone/dev/org-e/fallback-repo', 'Task 3', 'Work on fallback-repo', $5, $4)`,
		f.accountID, wfID, now.Add(-5*time.Minute), now.Add(30*time.Minute), now.Add(-4*time.Minute))

	f.exec(`INSERT INTO devbox_allowed_work (account_id, workflow_id, repository)
		VALUES ($1, $2, 'org-b/my-repo'), ($1, $2, 'org-d/other-repo'), ($1, $2, 'org-e/fallback-repo')`, f.accountID, wfID)
	props, err := det.Detect(ctx)
	if err != nil || len(props) != 1 {
		t.Fatalf("Detect = %d proposals, err=%v; want 1", len(props), err)
	}
	want := []devbox.RepoSpec{
		{Repo: "org-b/my-repo", Directory: "/home/someone/dev/org-a/my-repo"},
		{Repo: "org-d/other-repo", Directory: "/home/someone/dev/org-c/other-repo"},
	}
	if len(props[0].Repos) != len(want) {
		t.Fatalf("default repos = %+v, want %+v", props[0].Repos, want)
	}
	for i := range want {
		if props[0].Repos[i] != want[i] {
			t.Errorf("repo[%d] = %+v, want %+v", i, props[0].Repos[i], want[i])
		}
	}
}

// TestReadinessGateCatchesModelCatalogDrift: a box whose host check passes, but whose Paseo is
// older than the devbox minimum and whose Antigravity catalog lacks a (model, thinking) pair that
// an enabled plan member names and a permanent host of the account offers, stays verifying with
// the drift named; hires there would fail with "Model or thinking unavailable". Once the box
// offers the same pairs on a current Paseo, it becomes ready.
func TestReadinessGateCatchesModelCatalogDrift(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Now:       func() time.Time { return now },
	}
	spec, err := fp.Quote(ctx, devbox.QuoteRequest{MinRAMGiB: 64, MinCPUs: 6})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-drift-1", spec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}

	// The account's permanent host runs a current Paseo with structured Antigravity thinking, and is
	// online (connected to Paseo, seen this minute).
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1 WHERE name = 'seed-host'`, now)
	f.exec(`UPDATE hosts SET paseo_version = '0.18.2', providers =
		'[{"name":"claude","available":true,"models":[{"id":"claude-opus-5-5","thinking":["high"]}]},
		  {"name":"antigravity","available":true,"models":[{"id":"gemini-4-neon","thinking":["medium","high"]},{"id":"gemini-4-neon-medium"}]}]'::jsonb
		WHERE name = 'seed-host'`)
	// Plans name gemini-4-neon at high and the flat gemini-4-neon-medium; a disabled member and a
	// pair no permanent host offers are not drift.
	f.exec(`INSERT INTO usage_accounts (provider, account, first_seen, last_seen)
		VALUES ('antigravity', 'default', now(), now()), ('claude', 'default', now(), now()) ON CONFLICT DO NOTHING`)
	f.exec(`INSERT INTO model_groups (account_id, name, token) VALUES ($1, 'Frontier', 'frontier_drift_model')`, f.accountID)
	f.exec(`INSERT INTO model_group_members (account_id, group_id, position, provider, model, thinking, login, long_window, enabled)
		SELECT account_id, id, p, prov, model, th, 'default', 'w', en FROM model_groups,
		(VALUES (1, 'antigravity', 'gemini-4-neon', 'high', true),
		        (6, 'antigravity', 'gemini-5-stale', '', true),
		        (2, 'antigravity', 'gemini-4-neon-medium', '', true),
		        (3, 'antigravity', 'gemini-4-neon', 'low', false),
		        (4, 'antigravity', 'gemini-9-imaginary', '', true),
		        (5, 'claude', 'claude-opus-5-5', 'high', true)) AS v(p, prov, model, th, en)
		WHERE token = 'frontier_drift_model'`)
	// This group's only model is missing on the box, so the box could do none of its work.
	f.exec(`INSERT INTO model_groups (account_id, name, token) VALUES ($1, 'Neon only', 'neon_only_model')`, f.accountID)
	f.exec(`INSERT INTO model_group_members (account_id, group_id, position, provider, model, thinking, login, long_window, enabled)
		SELECT account_id, id, 1, 'antigravity', 'gemini-4-neon', 'medium', 'default', 'w', true FROM model_groups WHERE token = 'neon_only_model'`)

	// An offline permanent host's last catalog offers gemini-5-stale; hires cannot go there, so a
	// box without it is not drifted. One host offline because its stream is gone, one connected but
	// not seen for two minutes.
	for _, h := range []struct{ name, set string }{
		{"offline-host", `stream_id = NULL, connected = false, last_seen = $2`},
		{"stale-host", `stream_id = gen_random_uuid(), connected = true, last_seen = $2::timestamptz - interval '2 minutes'`},
	} {
		f.exec(`INSERT INTO hosts (name, last_seen) VALUES ($1, $2)`, h.name, now)
		dbtest.Reader(t, f.d, h.name)
		f.exec(`UPDATE hosts SET `+h.set+`, paseo_version = '0.18.2', providers =
			'[{"name":"antigravity","available":true,"models":[{"id":"gemini-5-stale"}]}]'::jsonb WHERE name = $1`, h.name, now)
	}
	// dbtest.Reader made each a host of its own account; move them into this one.
	f.exec(`UPDATE host_keys SET account_id = $1 WHERE host IN ('offline-host', 'stale-host')`, f.accountID)

	// The devbox runs Paseo 0.15.4: a flat-only Antigravity catalog.
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $2, connected = true, paseo_version = '0.15.4',
		providers = '[{"name":"claude","available":true,"models":[{"id":"claude-opus-5-5","thinking":["high"]}]},
		  {"name":"antigravity","available":true,"models":[{"id":"gemini-4-neon-medium"},{"id":"gemini-4-neon-high"}]}]'::jsonb,
		projects = '[{"id":"p1","name":"app","kind":"git","directory":"/home/someone/dev/org/app"}]'::jsonb
		WHERE name = $1`, inst.HostName, now)

	okRes, _ := json.Marshal(hostclient.CommandResult{Readiness: &hostclient.ReadinessReport{
		OK: true, CheckedAt: now,
		Checks: []hostclient.ReadinessCheck{{Name: "paseo", OK: true}, {Name: "providers", OK: true}, {Name: "repositories", OK: true}, {Name: "git", OK: true}},
	}})
	// passCheck reconciles until a readiness command is queued, answers it with okRes, and
	// reconciles once more so the server evaluates it.
	passCheck := func() {
		t.Helper()
		for range 3 {
			if err := rec.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
		}
		var cmdID string
		if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM commands WHERE host = $1 AND kind = $2 AND status = 'queued'
			ORDER BY created_at DESC LIMIT 1`, inst.HostName, hostclient.DevboxCheckReadinessKind).Scan(&cmdID); err != nil {
			t.Fatalf("expected a queued readiness check: %v", err)
		}
		f.exec(`UPDATE commands SET status = 'succeeded', result = $2, finished_at = $3 WHERE id = $1`, cmdID, okRes, now)
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	passCheck()
	var state, lastErr string
	if err := f.d.Owner.QueryRow(ctx, `SELECT state, last_error FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&state, &lastErr); err != nil {
		t.Fatal(err)
	}
	if state != "verifying" {
		t.Fatalf("state = %q, want verifying on a drifted catalog (last_error %q)", state, lastErr)
	}
	for _, want := range []string{"paseo 0.15.4", "0.17.0", "model group Neon only"} {
		if !strings.Contains(lastErr, want) {
			t.Errorf("last_error %q missing %q", lastErr, want)
		}
	}
	for _, notWant := range []string{"gemini-4-neon-medium", "gemini-9-imaginary", "(low)", "claude-opus-5-5", "gemini-5-stale", "Frontier"} {
		if strings.Contains(lastErr, notWant) {
			t.Errorf("last_error %q names %q, which is not drift", lastErr, notWant)
		}
	}

	// The box moves to the same catalog on a current Paseo -> ready.
	now = now.Add(35 * time.Second)
	f.exec(`UPDATE hosts SET last_seen = $2, paseo_version = '0.18.2', providers = (SELECT providers FROM hosts WHERE name = 'seed-host')
		WHERE name = $1`, inst.HostName, now)
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'seed-host'`, now)
	passCheck()
	if err := f.d.Owner.QueryRow(ctx, `SELECT state, last_error FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&state, &lastErr); err != nil {
		t.Fatal(err)
	}
	if state != "ready" || lastErr != "" {
		t.Fatalf("after matching catalog: state=%q last_error=%q, want ready", state, lastErr)
	}
}

// One model the fleet has and the box lacks does not make the box useless: its queue skips runs
// that need it. The box turns ready and its report names the model.
func TestReadinessOnlyNotesAModelItsGroupsCanDoWithout(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": devbox.NewFakeProvider("hetzner_auction")},
		Now: func() time.Time { return now }}
	id := f.interrupted("devbox-partial-1", "verify", "", "srv-1")
	f.exec(`UPDATE devbox_instances SET state = 'verifying', create_lease_until = NULL WHERE id = $1`, id)
	const neon = `{"name":"antigravity","available":true,"models":[{"id":"gemini-4-neon","thinking":["high"]}]}`
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1, paseo_version = '0.18.2',
		providers = '[{"name":"claude","available":true,"models":[{"id":"claude-old"},{"id":"claude-new"}]},`+neon+`]'::jsonb WHERE name = 'seed-host'`, now)
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1, paseo_version = '0.18.2',
		providers = '[{"name":"claude","available":true,"models":[{"id":"claude-old"}]},`+neon+`]'::jsonb,
		projects = '[{"id":"p1","name":"app","kind":"git","directory":"/home/someone/dev/org/app"}]'::jsonb WHERE name = 'devbox-partial-1'`, now)
	f.exec(`INSERT INTO usage_accounts (provider, account, first_seen, last_seen) VALUES ('claude', 'default', now(), now()) ON CONFLICT DO NOTHING`)
	f.exec(`INSERT INTO model_groups (account_id, name, token) VALUES ($1, 'Any claude', 'any_claude_model')`, f.accountID)
	f.exec(`INSERT INTO model_group_members (account_id, group_id, position, provider, model, thinking, login, long_window, enabled)
		SELECT account_id, id, p, 'claude', m, '', 'default', 'w', true FROM model_groups, (VALUES (1, 'claude-new'), (2, 'claude-old')) AS v(p, m)
		WHERE token = 'any_claude_model'`)
	// Codex is not a provider every box must have: a group of it alone holds no box back.
	f.exec(`UPDATE hosts SET providers = providers || '[{"name":"codex","available":true,"models":[{"id":"gpt-x"}]}]'::jsonb WHERE name = 'seed-host'`)
	f.exec(`INSERT INTO usage_accounts (provider, account, first_seen, last_seen) VALUES ('codex', 'default', now(), now()) ON CONFLICT DO NOTHING`)
	f.exec(`INSERT INTO model_groups (account_id, name, token) VALUES ($1, 'Codex only', 'codex_only_model')`, f.accountID)
	f.exec(`INSERT INTO model_group_members (account_id, group_id, position, provider, model, thinking, login, long_window, enabled)
		SELECT account_id, id, 1, 'codex', 'gpt-x', '', 'default', 'w', true FROM model_groups WHERE token = 'codex_only_model'`)
	raw, _ := json.Marshal(hostclient.CommandResult{Readiness: &hostclient.ReadinessReport{OK: true, CheckedAt: now,
		Checks: []hostclient.ReadinessCheck{{Name: "providers", OK: true}, {Name: "repositories", OK: true}}}})
	f.exec(`INSERT INTO commands (host, kind, args, status, result, created_at, expires_at, finished_at)
		VALUES ('devbox-partial-1', $1, '{}', 'succeeded', $2, $3, $3::timestamptz + interval '5 minutes', $3)`, hostclient.DevboxCheckReadinessKind, raw, now)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var state, detail string
	if err := f.d.Owner.QueryRow(ctx, `SELECT state, coalesce((SELECT c->>'detail' FROM jsonb_array_elements(readiness_json->'checks') c WHERE c->>'name' = 'providers'), '')
		FROM devbox_instances WHERE id = $1`, id).Scan(&state, &detail); err != nil {
		t.Fatal(err)
	}
	if state != "ready" || !strings.Contains(detail, "claude claude-new") {
		t.Errorf("state = %s, providers detail = %q (box %+v)", state, detail, f.box(id))
	}
}
