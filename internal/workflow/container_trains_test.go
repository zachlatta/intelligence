package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/signoff"
)

type containerTrainRig struct {
	t      *testing.T
	p      *pgxpool.Pool
	now    time.Time
	k      queueRepo
	wf     string
	base   string
	image  string
	digest string
	rules  runner.ReleaseRules
	check  secretbroker.GitHubRepoCheck
	e      *Engine
	seq    int
}

func newContainerTrainRig(t *testing.T) *containerTrainRig {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	d := dbtest.New(t)
	r := &containerTrainRig{
		t:      t,
		p:      d.Owner,
		now:    now,
		k:      queueRepo{account: 1, repo: "github.com/acme/app"},
		base:   strings.Repeat("a", 40),
		digest: "sha256:" + strings.Repeat("1", 64),
		rules: runner.ReleaseRules{
			Branch:    "main",
			Lane:      "app-lane",
			Preflight: "make preflight",
			Suite:     "make test",
		},
	}
	r.image = "ghcr.io/acme/intelligence-runtime@" + r.digest
	rulesJSON, _ := json.Marshal(r.rules)
	r.check = secretbroker.GitHubRepoCheck{
		OK:          true,
		AppID:       "9001",
		Repo:        r.k.repo,
		Branch:      "main",
		BaseSHA:     r.base,
		Permissions: map[string]string{"contents": "write", "metadata": "read"},
		Rules:       []string{"deletion", "non_fast_forward"},
		Bypass:      secretbroker.ReleaseBypassNever,
		QueueFile:   secretbroker.GitHubRepoFile{Found: true, Content: "mode land\n"},
		ReleaseFile: secretbroker.GitHubRepoFile{Found: true, Content: string(rulesJSON)},
		Revoked:     true,
	}

	r.exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'owner', 'x', 'reader') ON CONFLICT DO NOTHING`)
	r.addHost("worker-a", false, 8, 16<<30, 8, 12<<30)
	r.exec(`INSERT INTO runtime_images (digest, image, image_ref, version, source_commit, platform, versions, gateway_ca_sha256, catalog, catalog_captured_at, manifest, published_by, published_at)
		VALUES ($1, 'ghcr.io/acme/intelligence-runtime', $2, 'v1', $3, 'linux/amd64', '{}'::jsonb, $4, '[]'::jsonb, $5, '{}'::jsonb, 'worker-a', $5)`,
		r.digest, r.image, strings.Repeat("c", 40), strings.Repeat("a", 64), now.Add(-time.Hour))
	r.wf = r.one(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'v2-task', 1, $1, $1) RETURNING id::text`, now)
	r.exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		VALUES ($1, 1, 1, '{"runtime":"v2","steps":[{"id":"build","kind":"step"},{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}', $2)`, r.wf, now)
	r.exec(`INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES (1, $1, 'shadow', 'shadow')`, r.k.repo)

	e := NewEngine(r.p, func() time.Time { return r.now })
	e.Version = "current"
	e.ContainerRuntime = true
	e.ContainerReleases = true
	e.SecretBox = releaseBox(t)
	e.RunCreds = &runcreds.Store{DB: r.p, Now: func() time.Time { return r.now }}
	e.GatewayURL = "https://gw.example.test"
	e.CheckRepo = func(_ context.Context, account int64, repo, branch string) (secretbroker.GitHubRepoCheck, error) {
		c := r.check
		c.Repo = repo
		if branch != "" {
			c.Branch = branch
		}
		return c, nil
	}
	r.e = e
	return r
}

func (r *containerTrainRig) exec(q string, args ...any) {
	r.t.Helper()
	if _, err := r.p.Exec(r.t.Context(), q, args...); err != nil {
		r.t.Fatalf("%s: %v", q, err)
	}
}

func (r *containerTrainRig) one(q string, args ...any) (s string) {
	r.t.Helper()
	if err := r.p.QueryRow(r.t.Context(), q, args...).Scan(&s); err != nil {
		r.t.Fatalf("%s: %v", q, err)
	}
	return s
}

func (r *containerTrainRig) addHost(name string, ephemeral bool, cpus float64, memTotal int64, freeCPUs float64, freeMem int64) {
	r.t.Helper()
	r.exec(`INSERT INTO hosts (stream_id, name, client_version, last_seen, connected, ephemeral, runtime, cpus, mem_total, disk_free, capacity_at, system_reserved)
		VALUES (gen_random_uuid(), $1, 'current', $2, true, $3, 'container', $4, $5, 100000000000, $2, '{"cpus":0,"mem":0,"disk":0}'::jsonb)
		ON CONFLICT (name) DO UPDATE SET last_seen = excluded.last_seen, connected = true, ephemeral = excluded.ephemeral, runtime = excluded.runtime, cpus = excluded.cpus, mem_total = excluded.mem_total, capacity_at = excluded.capacity_at`,
		name, r.now, ephemeral, cpus, memTotal)
	r.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, 1, 'hash-'||$1, $2) ON CONFLICT DO NOTHING`, name, r.now)
	cpuUsedPct := 0.0
	if cpus > 0 && freeCPUs < cpus {
		cpuUsedPct = (1 - freeCPUs/cpus) * 100
	}
	r.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, mem_total, mem_available_min, disk_total, disk_available_min)
		VALUES ($1, $2, 6, $3, $4, $5, $6, 100000000000, 90000000000)
		ON CONFLICT (host, minute) DO UPDATE SET cpu_avg_pct = excluded.cpu_avg_pct, mem_available_min = excluded.mem_available_min`,
		name, r.now.Truncate(time.Minute), cpus, cpuUsedPct, memTotal, freeMem)
}

func (r *containerTrainRig) ownerConfirmed() QueueActor {
	return QueueActor{Account: 1, Username: "owner", SessionID: "sess-1", Confirmed: true}
}

func (r *containerTrainRig) checkAndConfirmLand() ReleaseStatus {
	r.t.Helper()
	if _, err := r.e.CheckReleaseLogin(r.t.Context(), releaseOwner(), r.k.repo); err != nil {
		r.t.Fatalf("CheckReleaseLogin: %v", err)
	}
	st, err := r.e.ReleaseStatus(r.t.Context(), 1, r.k.repo)
	if err != nil {
		r.t.Fatalf("ReleaseStatus: %v", err)
	}
	if !st.CanConfirm() {
		r.t.Fatalf("want CanConfirm=true, got %+v", st)
	}
	mode := runner.QueueLand
	if err := r.e.SetQueue(r.t.Context(), r.ownerConfirmed(), QueueSettingsChange{
		Repo:        r.k.repo,
		Mode:        &mode,
		LandBinding: st.Binding,
	}); err != nil {
		r.t.Fatalf("SetQueue confirm land: %v", err)
	}
	st, err = r.e.ReleaseStatus(r.t.Context(), 1, r.k.repo)
	if err != nil {
		r.t.Fatalf("ReleaseStatus after confirm: %v", err)
	}
	return st
}

// addV2Run creates a signed-off V2 container run at its land step with an uploaded run_artifacts bundle.
func (r *containerTrainRig) addV2Run(host string, patch []string, soloWhy string) (runID, sha, bundleID, bundleSHA string) {
	r.t.Helper()
	r.seq++
	sha = fmt.Sprintf("%040x", r.seq+1000)
	bundleSHA = fmt.Sprintf("%064x", r.seq+5000)
	if len(patch) == 0 {
		patch = []string{fmt.Sprintf("%040x pkg/f%d.go", r.seq+2000, r.seq)}
	}
	at := r.now.Add(time.Duration(r.seq) * time.Second)
	repoURL := "https://" + r.k.repo
	runID = r.one(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, runtime, repo, repo_url, title, input, status, step, orchestrator_id, created_at, updated_at)
		VALUES (1, $1, 1, $2, 'container', $3, $4, $5, 'do task', 'running', 2, 'orch-1', $6, $6) RETURNING id::text`,
		r.wf, host, repoURL, repoURLColumn(repoURL), fmt.Sprintf("Change %d", r.seq), at)
	r.exec(`INSERT INTO run_containers (run_id, account_id, host, container_id, generation, image, phase, updated_at)
		VALUES ($1::uuid, 1, $2, $3, 1, $4, 'ready', $5)`, runID, host, "run-"+runID[:8], r.image, at)
	var askID, appID int64
	if err := r.p.QueryRow(r.t.Context(), `INSERT INTO workflow_run_events (account_id, run_id, step, kind, at, text)
		VALUES (1, $1, 1, 'ask', $2, 'sign off') RETURNING id`, runID, at).Scan(&askID); err != nil {
		r.t.Fatal(err)
	}
	if err := r.p.QueryRow(r.t.Context(), `INSERT INTO workflow_run_events (account_id, run_id, step, kind, at, text)
		VALUES (1, $1, 1, 'signoff_approved', $2, 'approved') RETURNING id`, runID, at).Scan(&appID); err != nil {
		r.t.Fatal(err)
	}
	r.exec(`INSERT INTO workflow_run_events (account_id, run_id, step, to_step, kind, at, text)
		VALUES (1, $1, 1, 2, 'next', $2, 'to land')`, runID, at)
	r.exec(`INSERT INTO signoff_changes (account_id, run_id, step, ask_event_id, approved_event_id, sha, base, patch, created_at, approved_at)
		VALUES (1, $1, 1, $2, $3, $4, $5, $6, $7, $7)`, runID, askID, appID, sha, r.base, patch, at)
	bundleID = r.one(`INSERT INTO run_artifacts (account_id, run_id, checkpoint_id, host, container_id, generation, kind, reason, head, base_commit, object_key, bytes, sha256, created_at, uploaded_at, expires_at)
		VALUES (1, $1, gen_random_uuid(), $2, $3, 1, 'bundle', 'next', $4, $5, $6, 2048, $7, $8, $8, $9) RETURNING id::text`,
		runID, host, "run-"+runID[:8], sha, r.base, "run-artifacts/1/"+runID+"/bundle.git", bundleSHA, at, r.now.Add(24*time.Hour))
	if soloWhy != "" {
		r.exec(`INSERT INTO repo_queue_items (run_id, account_id, repo, solo_why, updated_at) VALUES ($1, 1, $2, $3, $4)
			ON CONFLICT (run_id) DO UPDATE SET solo_why = $3`, runID, r.k.repo, soloWhy, at)
	}
	return runID, sha, bundleID, bundleSHA
}

func (r *containerTrainRig) handV2Land(host, runID, sha string, trainFlag bool) (string, error) {
	r.t.Helper()
	ctx := WithCallerAgentID(r.t.Context(), "orch-1")
	ctx = WithRunnerReport(ctx, RunnerReport{Head: sha, HasDelivery: true, Uncommitted: 0})
	return r.e.MoveRun(ctx, host, runID, Move{Move: "land", Train: trainFlag})
}

func TestContainerReleaseAuthorityAndDrift(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)

	// Before CheckReleaseLogin: ReleasesOff, not confirmed, cannot confirm yet.
	gate, err := r.e.ReleaseGate(t.Context(), 1, r.k.repo)
	if err != nil {
		t.Fatalf("ReleaseGate before check: %v", err)
	}
	if gate != ReleasesOff {
		t.Fatalf("gate before check = %s, want off", gate)
	}
	st, err := r.e.ReleaseStatus(t.Context(), 1, r.k.repo)
	if err != nil {
		t.Fatalf("ReleaseStatus before check: %v", err)
	}
	if st.CanConfirm() || st.Confirmed {
		t.Fatalf("before check: want CanConfirm=false Confirmed=false, got %+v", st)
	}
	if slices.Contains(st.Notices, NoticeNoWall) {
		t.Fatalf("container release must be walled (no NoticeNoWall), got notices %v", st.Notices)
	}

	// CheckReleaseLogin persists land_check, file_mode, observed_release_rules*.
	chk, err := r.e.CheckReleaseLogin(t.Context(), releaseOwner(), r.k.repo)
	if err != nil {
		t.Fatalf("CheckReleaseLogin: %v", err)
	}
	if !chk.OK || chk.AppID != "9001" {
		t.Fatalf("unexpected check: %+v", chk)
	}
	if got := r.one(`SELECT file_mode FROM repo_queue_settings WHERE account_id=1 AND repo=$1`, r.k.repo); got != runner.QueueLand {
		t.Fatalf("file_mode = %q, want land", got)
	}
	if got := r.one(`SELECT observed_release_rules_sha FROM repo_queue_settings WHERE account_id=1 AND repo=$1`, r.k.repo); got != r.base {
		t.Fatalf("observed_release_rules_sha = %q, want %q", got, r.base)
	}

	st, err = r.e.ReleaseStatus(t.Context(), 1, r.k.repo)
	if err != nil {
		t.Fatalf("ReleaseStatus after check: %v", err)
	}
	wantBinding := runner.TrainDigest([]any{"v2 container release v1", int64(1), r.k.repo, "main", "9001"})
	wantPolicy := runner.TrainDigest(r.rules)
	wantToken := runner.TrainDigest([]any{wantBinding, wantPolicy})
	if st.Binding != wantToken {
		t.Fatalf("confirm token = %q, want %q", st.Binding, wantToken)
	}
	if st.ObservedRules == nil || runner.TrainDigest(*st.ObservedRules) != wantPolicy {
		t.Fatalf("ObservedRules = %+v, want %+v", st.ObservedRules, r.rules)
	}
	if !st.CanConfirm() {
		t.Fatalf("want CanConfirm=true, got %+v", st)
	}

	// Confirming mode: land seals land_rules + land_policy + land_binding + land_seal.
	mode := runner.QueueLand
	if err := r.e.SetQueue(t.Context(), r.ownerConfirmed(), QueueSettingsChange{
		Repo:        r.k.repo,
		Mode:        &mode,
		LandBinding: st.Binding,
	}); err != nil {
		t.Fatalf("SetQueue land: %v", err)
	}
	gate, err = r.e.ReleaseGate(t.Context(), 1, r.k.repo)
	if err != nil || gate != ReleasesLand {
		t.Fatalf("gate after confirm = %s (%v), want land", gate, err)
	}
	st, err = r.e.ReleaseStatus(t.Context(), 1, r.k.repo)
	if err != nil {
		t.Fatalf("ReleaseStatus after confirm: %v", err)
	}
	if !st.Confirmed || st.Gate != ReleasesLand || st.ConfirmedRules == nil || runner.TrainDigest(*st.ConfirmedRules) != wantPolicy {
		t.Fatalf("confirmed status mismatch: %+v", st)
	}

	// Tampering land_rules in DB breaks confirmation (fail-closed).
	tampered := r.rules
	tampered.Suite = "true"
	tamperedJSON, _ := json.Marshal(tampered)
	r.exec(`UPDATE repo_queue_settings SET land_rules = $2 WHERE account_id=1 AND repo=$1`, r.k.repo, tamperedJSON)
	if got, _ := r.e.ReleaseGate(t.Context(), 1, r.k.repo); got != ReleasesOff {
		t.Fatalf("tampered land_rules gate = %s, want off", got)
	}
	// Restore valid land_rules.
	origJSON, _ := json.Marshal(r.rules)
	r.exec(`UPDATE repo_queue_settings SET land_rules = $2 WHERE account_id=1 AND repo=$1`, r.k.repo, origJSON)
	if got, _ := r.e.ReleaseGate(t.Context(), 1, r.k.repo); got != ReleasesLand {
		t.Fatalf("restored land_rules gate = %s, want land", got)
	}

	// Drift detection via finishPlan returning new ReleaseRules!
	newRules := r.rules
	newRules.Suite = "make test-full"
	newBase := strings.Repeat("b", 40)
	planCmdID := r.one(`INSERT INTO commands (host, kind, args, status, result, created_at, expires_at, finished_at)
		VALUES ('worker-a', $1, $2, 'succeeded', $3, $4, $5, $4) RETURNING id::text`,
		hostclient.MergeQueuePlanKind,
		mustJSON(runner.PlanRequest{Remote: "https://" + r.k.repo}),
		mustJSON(hostclient.CommandResult{QueuePlan: &runner.PlanResult{
			Mode:         runner.QueueLand,
			Base:         newBase,
			ReleaseRules: &newRules,
		}}),
		r.now, r.now.Add(time.Hour))
	r.exec(`INSERT INTO repo_merge_trains (account_id, repo, mode, state, host, command_id, inputs, created_at)
		VALUES (1, $1, 'shadow', 'assembling', 'worker-a', $2, 'in', $3)`, r.k.repo, planCmdID, r.now)
	cmd, err := r.e.reg.Command(t.Context(), planCmdID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.e.finishPlan(t.Context(), cmd); err != nil {
		t.Fatalf("finishPlan: %v", err)
	}

	// Drift immediately closes gate (ReleasesOff when none in flight; ReleasesDraining when pushing).
	if got, _ := r.e.ReleaseGate(t.Context(), 1, r.k.repo); got != ReleasesOff {
		t.Fatalf("drifted gate = %s, want off", got)
	}
	st, err = r.e.ReleaseStatus(t.Context(), 1, r.k.repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.Confirmed || st.Gate != ReleasesOff {
		t.Fatalf("drifted status: %+v", st)
	}
	if !slices.ContainsFunc(st.Needs, func(n ReleaseNeed) bool { return n.Code == "rules_changed" && n.Who == NeedOwner }) {
		t.Fatalf("expected NeedOwner rules_changed, got %+v", st.Needs)
	}
	wantNewToken := runner.TrainDigest([]any{wantBinding, runner.TrainDigest(newRules)})
	if st.Binding != wantNewToken {
		t.Fatalf("drifted confirm token = %q, want %q", st.Binding, wantNewToken)
	}
	if !st.CanConfirm() {
		t.Fatalf("drifted status with fresh login should be CanConfirm=true for 1-password re-confirm, got %+v", st)
	}
	if st.ConfirmedRules == nil || st.ConfirmedRules.Suite != "make test" || st.ObservedRules == nil || st.ObservedRules.Suite != "make test-full" {
		t.Fatalf("expected diff rules Confirmed=%+v Observed=%+v", st.ConfirmedRules, st.ObservedRules)
	}

	// Re-confirm with one password entry re-seals land_rules and re-opens ReleasesLand.
	if err := r.e.SetQueue(t.Context(), r.ownerConfirmed(), QueueSettingsChange{
		Repo:        r.k.repo,
		Mode:        &mode,
		LandBinding: st.Binding,
	}); err != nil {
		t.Fatalf("re-confirm land: %v", err)
	}
	if got, _ := r.e.ReleaseGate(t.Context(), 1, r.k.repo); got != ReleasesLand {
		t.Fatalf("re-confirmed gate = %s, want land", got)
	}

	// With a pushing train in flight, observed_release_rules_error transitions gate to ReleasesDraining.
	r.exec(`INSERT INTO repo_merge_trains (account_id, repo, mode, state, host, runtime, release_phase, release_lane, created_at)
		VALUES (1, $1, 'land', 'releasing', 'worker-a', 'container', 'pushing', 'app-lane', $2)`, r.k.repo, r.now)
	r.exec(`UPDATE repo_queue_settings SET observed_release_rules = NULL, observed_release_rules_error = 'broken json' WHERE account_id=1 AND repo=$1`, r.k.repo)
	if got, _ := r.e.ReleaseGate(t.Context(), 1, r.k.repo); got != ReleasesDraining {
		t.Fatalf("drifted with in-flight pushing train gate = %s, want draining", got)
	}
	st, err = r.e.ReleaseStatus(t.Context(), 1, r.k.repo)
	if err != nil {
		t.Fatal(err)
	}
	if st.ObservedRulesError != "broken json" || st.CanConfirm() {
		t.Fatalf("expected broken rules error and CanConfirm=false, got %+v", st)
	}
}

func TestContainerRunAndDevboxAdmission(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()

	// Add an ephemeral burst devbox container host.
	r.addHost("devbox-1", true, 4, 8<<30, 4, 6<<30)

	// 1. V2 run on permanent host calling ordinary `land` enters merge queue handover.
	runPerm, shaPerm, _, _ := r.addV2Run("worker-a", nil, "")
	msg, err := r.handV2Land("worker-a", runPerm, shaPerm, false)
	if err != nil {
		t.Fatalf("permanent V2 land: %v", err)
	}
	if !strings.Contains(msg, "land service") {
		t.Fatalf("expected train handover message, got %q", msg)
	}
	if got := r.one(`SELECT (handover IS NOT NULL)::text || ':' || status FROM repo_land_requests WHERE run_id=$1`, runPerm); got != "true:landing" {
		t.Fatalf("permanent V2 request = %s, want true:landing", got)
	}

	// 2. V2 run on ephemeral burst devbox calling ordinary `land` ALSO enters merge queue handover.
	runBox, shaBox, _, _ := r.addV2Run("devbox-1", nil, "")
	msg, err = r.handV2Land("devbox-1", runBox, shaBox, false)
	if err != nil {
		t.Fatalf("devbox V2 land: %v", err)
	}
	if !strings.Contains(msg, "land service") {
		t.Fatalf("expected train handover message for devbox run, got %q", msg)
	}
	if got := r.one(`SELECT (handover IS NOT NULL)::text || ':' || status FROM repo_land_requests WHERE run_id=$1`, runBox); got != "true:landing" {
		t.Fatalf("devbox V2 request = %s, want true:landing", got)
	}

	// 3. V2 run touching .intelligence/environment.yaml stays on ordinary single-run land
	//    (handover IS NULL; MoveRun's reconcileLandBestEffort grants it a run_container_land lease).
	//    The release of the two above is past the time for which it keeps others waiting.
	r.exec("UPDATE repo_merge_trains SET created_at=$1", r.now.Add(-releaseHoldLimit))
	runEnv, shaEnv, _, _ := r.addV2Run("worker-a", []string{strings.Repeat("e", 40) + " " + runner.EnvironmentFile}, "")
	msg, err = r.handV2Land("worker-a", runEnv, shaEnv, false)
	if err != nil {
		t.Fatalf("env file V2 land: %v", err)
	}
	if strings.Contains(msg, "Queued for the land service") {
		t.Fatalf("environment.yaml must stay on ordinary land, got %q", msg)
	}
	if got := r.one(`SELECT (handover IS NULL)::text || ':' || status FROM repo_land_requests WHERE run_id=$1`, runEnv); got != "true:landing" && got != "true:waiting" {
		t.Fatalf("env file request = %s, want handover IS NULL", got)
	}
	if got := r.one(`SELECT c.kind FROM repo_land_requests q JOIN commands c ON c.id = q.command_id WHERE q.run_id=$1`, runEnv); got != hostclient.RunContainerLandKind {
		t.Fatalf("env file command kind = %q, want %q", got, hostclient.RunContainerLandKind)
	}

	// 4. V2 run touching .github/workflows/ci.yml stays on ordinary single-run land.
	runWF, shaWF, _, _ := r.addV2Run("worker-a", []string{strings.Repeat("f", 40) + " .github/workflows/ci.yml"}, "")
	msg, err = r.handV2Land("worker-a", runWF, shaWF, false)
	if err != nil {
		t.Fatalf("workflow file V2 land: %v", err)
	}
	if strings.Contains(msg, "Queued for the land service") {
		t.Fatalf(".github/workflows/ must stay on ordinary land, got %q", msg)
	}
	if got := r.one(`SELECT (handover IS NULL)::text || ':' || status FROM repo_land_requests WHERE run_id=$1`, runWF); got != "true:waiting" {
		t.Fatalf("workflow file request = %s, want true:waiting", got)
	}
}

func TestContainerTrainPlacementCoalesceAndHostSelection(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()

	// Add an ephemeral burst devbox with MORE free RAM/CPU than worker-a.
	r.addHost("devbox-big", true, 16, 32<<30, 16, 28<<30)

	// Enable coalescing (target=3, maxWait=20s).
	cfg := DefaultCoalesceConfig()
	r.e.TrainCoalesce = &cfg

	run1, sha1, _, _ := r.addV2Run("worker-a", nil, "")
	if _, err := r.handV2Land("worker-a", run1, sha1, false); err != nil {
		t.Fatal(err)
	}
	// With 1 waiting item and age < 20s, ReconcileLand defers starting a train.
	if err := r.e.ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := r.one(`SELECT count(*)::text FROM repo_merge_trains WHERE runtime='container'`); n != "0" {
		t.Fatalf("expected coalesce to defer train start, got %s trains", n)
	}

	// Advance clock past maxWait (25s) -> train starts on devbox-big (most free RAM/CPU)!
	r.now = r.now.Add(25 * time.Second)
	// Refresh host heartbeats for the advanced clock.
	r.addHost("worker-a", false, 8, 16<<30, 8, 12<<30)
	r.addHost("devbox-big", true, 16, 32<<30, 16, 28<<30)

	if err := r.e.ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	var trainID, host, phase, cmdID string
	if err := r.p.QueryRow(t.Context(), `SELECT id::text, host, release_phase, command_id::text
		FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`).Scan(&trainID, &host, &phase, &cmdID); err != nil {
		t.Fatalf("expected releasing container train: %v", err)
	}
	if host != "devbox-big" {
		t.Fatalf("chosen host = %q, want devbox-big (most free RAM/CPU)", host)
	}
	if phase != "checking" {
		t.Fatalf("phase = %q, want checking", phase)
	}
	cmd, err := r.e.reg.Command(t.Context(), cmdID)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Kind != hostclient.RunContainerTrainKind {
		t.Fatalf("command kind = %q, want %q", cmd.Kind, hostclient.RunContainerTrainKind)
	}
	var args runner.ContainerTrainArgs
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		t.Fatalf("unmarshal train args: %v", err)
	}
	if err := args.Validate(); err != nil {
		t.Fatalf("enqueued ContainerTrainArgs invalid: %v", err)
	}
	if args.TrainID != trainID || args.Image != r.image || args.Branch != "main" || len(args.Items) != 1 || args.Items[0].RunID != run1 {
		t.Fatalf("unexpected ContainerTrainArgs: %+v", args)
	}
	if runner.TrainDigest(args.Rules) != runner.TrainDigest(r.rules) {
		t.Fatalf("train args rules digest mismatch: got %+v, want %+v", args.Rules, r.rules)
	}
	if args.CPUs != containerTrainCPUs || args.MemoryMB != containerTrainMemoryMB {
		t.Fatalf("train resources on devbox-big = (%v CPUs, %d MiB), want (%v CPUs, %d MiB)",
			args.CPUs, args.MemoryMB, containerTrainCPUs, containerTrainMemoryMB)
	}
}

func TestContainerTrainResourcesSizing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		allocCPUs float64
		allocMem  int64
		wantCPUs  float64
		wantMemMB int
	}{
		{"large host", 43, 100 << 30, 4, 8192},
		{"medium host", 3, 6 << 30, 3, 6144},
		{"small host floors at default", 0.5, 2 << 30, 1, 4096},
		{"unknown capacity falls back to default", 0, 0, 1, 4096},
	}
	for _, tc := range cases {
		cpus, memMB := containerTrainResources(tc.allocCPUs, tc.allocMem)
		if cpus != tc.wantCPUs || memMB != tc.wantMemMB {
			t.Errorf("%s: got (%v, %d), want (%v, %d)", tc.name, cpus, memMB, tc.wantCPUs, tc.wantMemMB)
		}
	}
}

func TestContainerTrainBatchLimitAndSolo(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()

	// Hand over 8 items (--train queues without immediately dispatching), verify batch capped at DefaultMaxBatch (6).
	for range 8 {
		id, sha, _, _ := r.addV2Run("worker-a", nil, "")
		if _, err := r.handV2Land("worker-a", id, sha, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.e.ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := r.one(`SELECT count(*)::text FROM repo_merge_train_items`); n != fmt.Sprintf("%d", runner.DefaultMaxBatch) {
		t.Fatalf("batch size = %s, want %d", n, runner.DefaultMaxBatch)
	}

	// Clean up and verify a solo item goes alone even when another item waits behind it.
	r.exec(`DELETE FROM repo_merge_trains`)
	r.exec(`DELETE FROM repo_land_requests`)
	soloID, soloSha, _, _ := r.addV2Run("worker-a", nil, "schema migration")
	otherID, otherSha, _, _ := r.addV2Run("worker-a", nil, "")
	if _, err := r.handV2Land("worker-a", soloID, soloSha, true); err != nil {
		t.Fatal(err)
	}
	if _, err := r.handV2Land("worker-a", otherID, otherSha, true); err != nil {
		t.Fatal(err)
	}
	if err := r.e.ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := r.one(`SELECT count(*)::text FROM repo_merge_train_items`); n != "1" {
		t.Fatalf("solo train items = %s, want 1", n)
	}
	if got := r.one(`SELECT run_id::text FROM repo_merge_train_items`); got != soloID {
		t.Fatalf("solo train ran %s, want %s", got, soloID)
	}
}

func TestContainerTrainBusyLane(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"expired", "ended", "timeout", "idle", "container", "uncertain", "in flight"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			r := newContainerTrainRig(t)
			r.checkAndConfirmLand()
			id := r.queueChange()
			r.reconcile()
			train := r.one("SELECT train_id::text FROM repo_land_requests WHERE run_id=$1", id)
			cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", train, "test-container", r.image)
			if err != nil {
				t.Fatal(err)
			}
			worker, head, _, _ := r.addV2Run("worker-a", nil, "")
			switch scenario {
			case "container", "uncertain", "in flight":
				lease := r.one(`INSERT INTO repo_land_leases(account_id,repo,run_id,release_lane,acquired_at,expires_at)
 VALUES(1,$1,$2,$3,$4,$5) RETURNING id::text`, r.k.repo, worker, r.rules.Lane, r.now, r.now.Add(time.Hour))
				if scenario != "container" {
					r.exec(`WITH c AS (INSERT INTO commands(host,kind,args,created_at,expires_at,status,sent_at)
 VALUES('worker-a','run_container_land','{}',$5,$6,'sent',$5) RETURNING id)
 INSERT INTO repo_land_requests(account_id,run_id,repo,step,sha,status,lease_id,command_id,requested_at,started_at)
 SELECT 1,$1,$2,2,$3,'landing',$4,c.id,$5,$5 FROM c`, worker, r.k.repo, head, lease, r.now, r.now.Add(time.Hour))
					if scenario == "uncertain" {
						r.exec("UPDATE commands SET status='failed',finished_at=$1 WHERE kind='run_container_land'", r.now)
						r.exec("UPDATE repo_land_requests SET status='uncertain',finished_at=$2 WHERE run_id=$1", worker, r.now)
					}
				}
			default:
				if scenario == "idle" {
					r.now = r.now.Add(runcreds.DefaultIdleTimeout / 2)
				}
				r.exec(`INSERT INTO repo_land_leases(account_id,repo,worker_run_id,worker_base,worker_head,release_lane,acquired_at,expires_at)
 VALUES(1,$1,$2,$3,$4,$5,$6,$7)`, r.k.repo, worker, r.base, head, r.rules.Lane, r.now.Add(-time.Minute), r.now.Add(time.Minute))
			}
			req := runner.TrainLeaseRequest{ContainerID: "test-container", Base: r.base, Tip: strings.Repeat("d", 40),
				RulesDigest: runner.TrainDigest(r.rules), Items: []runner.ContainerTrainItemResult{{RunID: id, Status: "applied", RebasedSHA: strings.Repeat("d", 40)}}}
			acquire := func() runner.TrainLeaseResponse {
				resp, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", train, cred.RootToken, req)
				if err != nil {
					t.Fatal(err)
				}
				return resp
			}
			if busy := acquire(); busy.Acquired || !busy.LaneBusy || !strings.Contains(busy.RefusedReason, "busy") {
				t.Fatalf("expected a busy lane, got %q", busy.RefusedReason)
			}
			if scenario == "timeout" {
				cmd := r.finishCommand(train, 1, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeLaneTimeout, Detail: "lane still busy"})
				if err := r.e.CommandUpdated(t.Context(), cmd); err != nil {
					t.Fatal(err)
				}
				if got := r.one("SELECT status||':'||release_tries||':'||detail FROM repo_land_requests WHERE run_id=$1", id); got != "canceled:0:lane still busy" {
					t.Fatal(got)
				}
				return
			}
			if scenario == "idle" {
				r.now = r.now.Add(runcreds.DefaultIdleTimeout/2 + time.Second)
			} else if scenario == "expired" {
				r.now = r.now.Add(time.Minute)
			} else {
				r.exec("UPDATE workflow_runs SET status='canceled',finished_at=$2 WHERE id=$1", worker, r.now)
			}
			lease := acquire()
			if scenario == "uncertain" || scenario == "in flight" {
				if lease.Acquired || !lease.LaneBusy || r.one(liveLeases) != "1" {
					t.Fatal("released a possible push")
				}
				return
			}
			if !lease.Acquired {
				t.Fatal("still refused", lease.RefusedReason)
			}
			cmd := r.finishCommand(train, 1, runner.ContainerTrainResult{Outcome: runner.TrainOutcomePushed,
				Base: req.Base, Tip: req.Tip, Items: req.Items, LeaseID: lease.LeaseID})
			if err := r.e.CommandUpdated(t.Context(), cmd); err != nil {
				t.Fatal(err)
			}
			if got := r.one("SELECT status||':'||release_tries FROM repo_land_requests WHERE run_id=$1 AND train_id=$2", id, train); got != "landed:0" {
				t.Fatal(got)
			}
		})
	}
}

func TestContainerTrainServerEndpointsAndOutcomes(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()

	run1, sha1, bundle1, bsha1 := r.addV2Run("worker-a", nil, "")
	run2, sha2, bundle2, bsha2 := r.addV2Run("worker-a", nil, "")
	// Also test V1 repo_change_bundles authorization path alongside V2 run_artifacts.
	v1BundleID := r.one(`INSERT INTO repo_change_bundles (account_id, run_id, repo, host, head, base, object_key, size_bytes, sha256, created_at, upload_expires_at, uploaded_at, expires_at)
		VALUES (1, $1, $2, 'worker-a', $3, $4, 'change-bundles/1/v1.bundle', 1024, $5, $6, $7, $6, $7) RETURNING id::text`,
		run2, r.k.repo, sha2, r.base, bsha2, r.now, r.now.Add(24*time.Hour))
	if _, err := r.handV2Land("worker-a", run1, sha1, true); err != nil {
		t.Fatal(err)
	}
	if _, err := r.handV2Land("worker-a", run2, sha2, true); err != nil {
		t.Fatal(err)
	}
	if err := r.e.ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	var trainID, cmdID string
	if err := r.p.QueryRow(t.Context(), `SELECT id::text, command_id::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`).Scan(&trainID, &cmdID); err != nil {
		t.Fatal(err)
	}

	// 1. MintTrainCredentials rejects unpublished image and wrong host.
	if _, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", trainID, "it-test1", "ghcr.io/acme/evil@sha256:"+strings.Repeat("9", 64)); err == nil {
		t.Fatal("expected MintTrainCredentials to reject unpublished image")
	}
	if _, err := r.e.MintTrainCredentials(t.Context(), 1, "other-host", trainID, "it-test1", r.image); err == nil {
		t.Fatal("expected MintTrainCredentials to reject wrong host")
	}
	cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", trainID, "it-test1", r.image)
	if err != nil {
		t.Fatalf("MintTrainCredentials: %v", err)
	}
	if !strings.HasPrefix(cred.RootToken, "irt_") || !strings.HasPrefix(cred.GatewayToken, "igt_") || cred.GatewayURL != "https://gw.example.test" {
		t.Fatalf("unexpected train credential: %+v", cred)
	}
	if got := r.one(`SELECT container_id FROM repo_merge_trains WHERE id=$1`, trainID); got != "it-test1" {
		t.Fatalf("stored container_id = %q, want it-test1", got)
	}

	// 2. AuthorizeTrainBundle authorizes V2 run_artifacts and rejects unknown bundle/wrong host.
	blob, err := r.e.AuthorizeTrainBundle(t.Context(), 1, "worker-a", trainID, bundle1)
	if err != nil {
		t.Fatalf("AuthorizeTrainBundle: %v", err)
	}
	if blob.ExpectedSHA != bsha1 || blob.ExpectedBytes != 2048 || blob.ObjectKey == "" {
		t.Fatalf("unexpected blob ref: %+v", blob)
	}
	if _, err := r.e.AuthorizeTrainBundle(t.Context(), 1, "other-host", trainID, bundle1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong host, got %v", err)
	}
	if _, err := r.e.AuthorizeTrainBundle(t.Context(), 1, "worker-a", trainID, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown bundle, got %v", err)
	}
	// Verify V1 repo_change_bundles is also supported when named in command items.
	r.exec(`UPDATE commands SET args = jsonb_set(args, '{items,1,bundleId}', to_jsonb($2::text)) WHERE id = $1`, cmdID, v1BundleID)
	v1Blob, err := r.e.AuthorizeTrainBundle(t.Context(), 1, "worker-a", trainID, v1BundleID)
	if err != nil {
		t.Fatalf("AuthorizeTrainBundle V1: %v", err)
	}
	if v1Blob.ObjectKey != "change-bundles/1/v1.bundle" || v1Blob.ExpectedBytes != 1024 {
		t.Fatalf("unexpected V1 blob ref: %+v", v1Blob)
	}
	r.exec(`UPDATE commands SET args = jsonb_set(args, '{items,1,bundleId}', to_jsonb($2::text)) WHERE id = $1`, cmdID, bundle2)

	// 3. AcquireTrainLease rejects bad policy digest, stopped queue, and wrong container; acquires atomically when valid.
	tip := strings.Repeat("d", 40)
	rebased1 := strings.Repeat("1", 40)
	rebased2 := tip
	if _, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", trainID, cred.RootToken, runner.TrainLeaseRequest{
		ContainerID: "wrong-container",
		CommandID:   cmdID,
		Base:        r.base,
		Tip:         tip,
		RulesDigest: runner.TrainDigest(r.rules),
	}); err == nil {
		t.Fatal("expected AcquireTrainLease to reject wrong container id")
	}
	badLease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", trainID, cred.RootToken, runner.TrainLeaseRequest{
		ContainerID: "it-test1",
		CommandID:   cmdID,
		Base:        r.base,
		Tip:         tip,
		RulesDigest: strings.Repeat("0", 64),
	})
	if err != nil {
		t.Fatalf("bad digest AcquireTrainLease err: %v", err)
	}
	if badLease.Acquired {
		t.Fatalf("expected lease refused on policy digest mismatch, got %+v", badLease)
	}
	// Stopped queue refuses lease.
	r.exec(`UPDATE repo_queue_settings SET stopped = true, stopped_at = $2 WHERE account_id=1 AND repo=$1`, r.k.repo, r.now)
	stoppedLease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", trainID, cred.RootToken, runner.TrainLeaseRequest{
		ContainerID: "it-test1",
		CommandID:   cmdID,
		Base:        r.base,
		Tip:         tip,
		RulesDigest: runner.TrainDigest(r.rules),
	})
	if err != nil || stoppedLease.Acquired {
		t.Fatalf("expected lease refused while stopped, got %+v %v", stoppedLease, err)
	}
	r.exec(`UPDATE repo_queue_settings SET stopped = false, stopped_at = NULL WHERE account_id=1 AND repo=$1`, r.k.repo)

	leaseResp, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", trainID, cred.RootToken, runner.TrainLeaseRequest{
		ContainerID: "it-test1",
		CommandID:   cmdID,
		Base:        r.base,
		Tip:         tip,
		RulesDigest: runner.TrainDigest(r.rules),
		Items: []runner.ContainerTrainItemResult{
			{RunID: run1, Status: "applied", BaseSHA: r.base, HeadSHA: sha1, RebasedSHA: rebased1, Commits: 1},
			{RunID: run2, Status: "applied", BaseSHA: rebased1, HeadSHA: sha2, RebasedSHA: rebased2, Commits: 1},
		},
	})
	if err != nil {
		t.Fatalf("AcquireTrainLease: %v", err)
	}
	if !leaseResp.Acquired || leaseResp.LeaseID == "" || !strings.HasPrefix(leaseResp.PushGatewayToken, "igt_") {
		t.Fatalf("unexpected lease response: %+v", leaseResp)
	}
	if leaseResp.ExpiresAt.Sub(r.now) > 15*time.Minute+time.Second {
		t.Fatalf("push token TTL exceeds 15m: %v", leaseResp.ExpiresAt.Sub(r.now))
	}
	if got := r.one(`SELECT release_phase || ':' || base_sha || ':' || tip_sha || ':' || release_lease::text FROM repo_merge_trains WHERE id=$1`, trainID); got != "pushing:"+r.base+":"+tip+":"+leaseResp.LeaseID {
		t.Fatalf("train state after AcquireTrainLease = %q", got)
	}

	// 4. RevokeTrainCredentials revokes live credentials cleanly.
	if err := r.e.RevokeTrainCredentials(t.Context(), 1, "worker-a", trainID, "container_exit"); err != nil {
		t.Fatalf("RevokeTrainCredentials: %v", err)
	}
	if n := r.one(`SELECT count(*)::text FROM run_credentials WHERE train_id=$1 AND revoked_at IS NULL`, trainID); n != "0" {
		t.Fatalf("live train credentials after revoke = %s, want 0", n)
	}

	// 5. Complete command with Outcome: pushed.
	resBytes := mustJSON(hostclient.CommandResult{
		RunContainer: &hostclient.RunContainerResult{
			Train: &runner.ContainerTrainResult{
				Outcome: runner.TrainOutcomePushed,
				Base:    r.base,
				Tip:     tip,
				LeaseID: leaseResp.LeaseID,
				Items: []runner.ContainerTrainItemResult{
					{RunID: run1, Status: "pushed", BaseSHA: r.base, HeadSHA: sha1, RebasedSHA: rebased1, Commits: 1},
					{RunID: run2, Status: "pushed", BaseSHA: rebased1, HeadSHA: sha2, RebasedSHA: rebased2, Commits: 1},
				},
			},
		},
	})
	r.exec(`UPDATE commands SET status='succeeded', result=$2, finished_at=$3 WHERE id=$1`, cmdID, resBytes, r.now)
	if err := r.e.CommandUpdated(t.Context(), cmdID); err != nil {
		t.Fatalf("CommandUpdated pushed: %v", err)
	}
	if got := r.one(`SELECT state || ':' || release_phase FROM repo_merge_trains WHERE id=$1`, trainID); got != "superseded:closed" {
		t.Fatalf("train after pushed = %q, want superseded:closed", got)
	}
	if got := r.one(`SELECT (released_at IS NOT NULL)::text FROM repo_land_leases WHERE id=$1`, leaseResp.LeaseID); got != "true" {
		t.Fatalf("lease should be released after pushed")
	}
	if got := r.one(`SELECT status || ':' || landed_sha FROM repo_land_requests WHERE run_id=$1`, run1); got != "landed:"+rebased1 {
		t.Fatalf("run1 request after pushed = %q, want landed:%s", got, rebased1)
	}
	if got := r.one(`SELECT status || ':' || landed_sha FROM repo_land_requests WHERE run_id=$1`, run2); got != "landed:"+rebased2 {
		t.Fatalf("run2 request after pushed = %q, want landed:%s", got, rebased2)
	}
}

func TestContainerTrainTriageConflictPolicyMismatchAndUncertain(t *testing.T) {
	t.Parallel()

	t.Run("triage_ejected ejects culprit and retries clean item immediately", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		r.checkAndConfirmLand()
		run1, sha1, _, _ := r.addV2Run("worker-a", nil, "")
		run2, sha2, _, _ := r.addV2Run("worker-a", nil, "")
		if _, err := r.handV2Land("worker-a", run1, sha1, true); err != nil {
			t.Fatal(err)
		}
		if _, err := r.handV2Land("worker-a", run2, sha2, true); err != nil {
			t.Fatal(err)
		}
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		var trainID, cmdID string
		if err := r.p.QueryRow(t.Context(), `SELECT id::text, command_id::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`).Scan(&trainID, &cmdID); err != nil {
			t.Fatal(err)
		}
		resBytes := mustJSON(hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{
				Train: &runner.ContainerTrainResult{
					Outcome:      runner.TrainOutcomeTriageEjected,
					Base:         r.base,
					CulpritRunID: run1,
					Detail:       "unit test failed in pkg/f1.go",
					Items: []runner.ContainerTrainItemResult{
						{RunID: run1, Status: "ejected", Culprit: true, Why: "unit test failed"},
						{RunID: run2, Status: "applied"},
					},
				},
			},
		})
		r.exec(`UPDATE commands SET status='succeeded', result=$2, finished_at=$3 WHERE id=$1`, cmdID, resBytes, r.now)
		if err := r.e.CommandUpdated(t.Context(), cmdID); err != nil {
			t.Fatalf("CommandUpdated triage_ejected: %v", err)
		}
		if got := r.one(`SELECT status FROM repo_land_requests WHERE run_id=$1`, run1); got != "checks_failed" {
			t.Fatalf("culprit status = %q, want checks_failed", got)
		}
		if got := r.one(`SELECT stopped::text FROM repo_queue_settings WHERE account_id=1 AND repo=$1`, r.k.repo); got != "false" {
			t.Fatalf("queue must NOT stop on triage_ejected")
		}
		// Clean item run2 should already be picked up by a new container train!
		if got := r.one(`SELECT count(*)::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing' AND id<>$1`, trainID); got != "1" {
			t.Fatalf("expected clean item to start a retry train immediately, got %s", got)
		}
		if got := r.one(`SELECT status FROM repo_land_requests WHERE run_id=$1`, run2); got != "landing" {
			t.Fatalf("clean item status = %q, want landing", got)
		}
	})

	t.Run("conflict marks conflicted item and keeps clean item queued", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		r.checkAndConfirmLand()
		run1, sha1, _, _ := r.addV2Run("worker-a", nil, "")
		run2, sha2, _, _ := r.addV2Run("worker-a", nil, "")
		if _, err := r.handV2Land("worker-a", run1, sha1, true); err != nil {
			t.Fatal(err)
		}
		if _, err := r.handV2Land("worker-a", run2, sha2, true); err != nil {
			t.Fatal(err)
		}
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		cmdID := r.one(`SELECT command_id::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`)
		resBytes := mustJSON(hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{
				Train: &runner.ContainerTrainResult{
					Outcome: runner.TrainOutcomeConflict,
					Base:    r.base,
					Detail:  "merge conflict in pkg/f2.go",
					Items: []runner.ContainerTrainItemResult{
						{RunID: run1, Status: "applied"},
						{RunID: run2, Status: "conflict", ConflictFiles: []string{"pkg/f2.go"}, Why: "conflicts with main"},
					},
				},
			},
		})
		r.exec(`UPDATE commands SET status='succeeded', result=$2, finished_at=$3 WHERE id=$1`, cmdID, resBytes, r.now)
		if err := r.e.CommandUpdated(t.Context(), cmdID); err != nil {
			t.Fatalf("CommandUpdated conflict: %v", err)
		}
		if got := r.one(`SELECT status FROM repo_land_requests WHERE run_id=$1`, run2); got != "conflict" {
			t.Fatalf("conflicted item status = %q, want conflict", got)
		}
		if got := r.one(`SELECT detail FROM repo_land_requests WHERE run_id=$1`, run2); !strings.Contains(got, "pkg/f2.go") {
			t.Fatalf("conflict detail = %q, want pkg/f2.go", got)
		}
		if got := r.one(`SELECT status FROM repo_land_requests WHERE run_id=$1`, run1); got != "landing" {
			t.Fatalf("clean item status = %q, want landing", got)
		}
	})

	t.Run("policy_mismatch releases lease refreshes observed rules and stops new trains", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		r.checkAndConfirmLand()
		run1, sha1, _, _ := r.addV2Run("worker-a", nil, "")
		if _, err := r.handV2Land("worker-a", run1, sha1, false); err != nil {
			t.Fatal(err)
		}
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		cmdID := r.one(`SELECT command_id::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`)

		// Simulate .intelligence/release.json changed on GitHub!
		updated := r.rules
		updated.Suite = "make test-v2"
		updatedJSON, _ := json.Marshal(updated)
		r.check.ReleaseFile = secretbroker.GitHubRepoFile{Found: true, Content: string(updatedJSON)}
		r.check.BaseSHA = strings.Repeat("e", 40)

		resBytes := mustJSON(hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{
				Train: &runner.ContainerTrainResult{
					Outcome: runner.TrainOutcomePolicyMismatch,
					Base:    r.check.BaseSHA,
					Detail:  "base .intelligence/release.json differs from sealed rules",
				},
			},
		})
		r.exec(`UPDATE commands SET status='succeeded', result=$2, finished_at=$3 WHERE id=$1`, cmdID, resBytes, r.now)
		if err := r.e.CommandUpdated(t.Context(), cmdID); err != nil {
			t.Fatalf("CommandUpdated policy_mismatch: %v", err)
		}
		// Gate must be OFF (fail-closed) and observed_release_rules refreshed!
		if got, _ := r.e.ReleaseGate(t.Context(), 1, r.k.repo); got != ReleasesOff {
			t.Fatalf("gate after policy_mismatch = %s, want off", got)
		}
		st, err := r.e.ReleaseStatus(t.Context(), 1, r.k.repo)
		if err != nil {
			t.Fatal(err)
		}
		if st.ObservedRules == nil || st.ObservedRules.Suite != "make test-v2" {
			t.Fatalf("expected observed rules refreshed to make test-v2, got %+v", st.ObservedRules)
		}
	})

	t.Run("uncertain holds lease and never double pushes", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		r.checkAndConfirmLand()
		run1, sha1, _, _ := r.addV2Run("worker-a", nil, "")
		if _, err := r.handV2Land("worker-a", run1, sha1, false); err != nil {
			t.Fatal(err)
		}
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		var trainID, cmdID string
		if err := r.p.QueryRow(t.Context(), `SELECT id::text, command_id::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`).Scan(&trainID, &cmdID); err != nil {
			t.Fatal(err)
		}
		cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", trainID, "it-unc1", r.image)
		if err != nil {
			t.Fatal(err)
		}
		tip := strings.Repeat("f", 40)
		lease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", trainID, cred.RootToken, runner.TrainLeaseRequest{
			ContainerID: "it-unc1",
			CommandID:   cmdID,
			Base:        r.base,
			Tip:         tip,
			RulesDigest: runner.TrainDigest(r.rules),
			Items:       []runner.ContainerTrainItemResult{{RunID: run1, Status: "applied", BaseSHA: r.base, HeadSHA: sha1, RebasedSHA: tip, Commits: 1}},
		})
		if err != nil || !lease.Acquired {
			t.Fatalf("AcquireTrainLease: %+v %v", lease, err)
		}
		resBytes := mustJSON(hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{
				Train: &runner.ContainerTrainResult{
					Outcome: runner.TrainOutcomeUncertain,
					Base:    r.base,
					Tip:     tip,
					LeaseID: lease.LeaseID,
					Detail:  "push timed out before response",
				},
			},
		})
		r.exec(`UPDATE commands SET status='succeeded', result=$2, finished_at=$3 WHERE id=$1`, cmdID, resBytes, r.now)
		if err := r.e.CommandUpdated(t.Context(), cmdID); err != nil {
			t.Fatalf("CommandUpdated uncertain: %v", err)
		}
		if got := r.one(`SELECT state || ':' || release_phase FROM repo_merge_trains WHERE id=$1`, trainID); got != "releasing:uncertain" {
			t.Fatalf("train after uncertain = %q, want releasing:uncertain", got)
		}
		if got := r.one(`SELECT (released_at IS NULL)::text FROM repo_land_leases WHERE id=$1`, lease.LeaseID); got != "true" {
			t.Fatalf("lease MUST remain held on uncertain")
		}
		// Another ReconcileLand must NOT start a second train!
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := r.one(`SELECT count(*)::text FROM repo_merge_trains WHERE runtime='container'`); n != "1" {
			t.Fatalf("must not double-push / start new train while uncertain, got %s trains", n)
		}

		// Owner settles via ResolveStuckTrain + MainTip once push window passed.
		r.e.MainTip = func(_ context.Context, repo, branch, commit string) (bool, error) {
			return repo == r.k.repo && branch == "main" && commit == tip, nil
		}
		r.now = r.now.Add(containerTrainTTL + 5*time.Minute)
		if err := r.e.ResolveStuckTrain(t.Context(), releaseOwner(), trainID, "verified on main"); err != nil {
			t.Fatalf("ResolveStuckTrain: %v", err)
		}
		if got := r.one(`SELECT state || ':' || release_phase FROM repo_merge_trains WHERE id=$1`, trainID); got != "superseded:closed" {
			t.Fatalf("train after ResolveStuckTrain = %q, want superseded:closed", got)
		}
		if got := r.one(`SELECT (released_at IS NOT NULL)::text FROM repo_land_leases WHERE id=$1`, lease.LeaseID); got != "true" {
			t.Fatalf("lease should be released after ResolveStuckTrain")
		}
	})

	t.Run("base_moved after a push grant holds the lease", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		r.checkAndConfirmLand()
		run1, sha1, _, _ := r.addV2Run("worker-a", nil, "")
		if _, err := r.handV2Land("worker-a", run1, sha1, true); err != nil {
			t.Fatal(err)
		}
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		var trainID, cmdID string
		if err := r.p.QueryRow(t.Context(), `SELECT id::text, command_id::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`).Scan(&trainID, &cmdID); err != nil {
			t.Fatal(err)
		}
		cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", trainID, "it-bm1", r.image)
		if err != nil {
			t.Fatal(err)
		}
		tip := strings.Repeat("b", 40)
		lease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", trainID, cred.RootToken, runner.TrainLeaseRequest{
			ContainerID: "it-bm1",
			CommandID:   cmdID,
			Base:        r.base,
			Tip:         tip,
			RulesDigest: runner.TrainDigest(r.rules),
		})
		if err != nil || !lease.Acquired {
			t.Fatalf("AcquireTrainLease: %+v %v", lease, err)
		}
		resBytes := mustJSON(hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{
				Train: &runner.ContainerTrainResult{
					Outcome: runner.TrainOutcomeBaseMoved,
					Base:    r.base,
					Tip:     tip,
					LeaseID: lease.LeaseID,
					Detail:  "remote ref moved during force-with-lease",
				},
			},
		})
		r.exec(`UPDATE commands SET status='succeeded', result=$2, finished_at=$3 WHERE id=$1`, cmdID, resBytes, r.now)
		if err := r.e.CommandUpdated(t.Context(), cmdID); err != nil {
			t.Fatalf("CommandUpdated base_moved: %v", err)
		}
		r.reconcile()
		if got := r.one(`SELECT (released_at IS NULL)::text FROM repo_land_leases WHERE id=$1`, lease.LeaseID); got != "true" {
			t.Fatal("base_moved released a push lease")
		}
		r.wantUncertain(trainID, run1)
	})

	t.Run("pushed without lease fails closed to uncertain", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		r.checkAndConfirmLand()
		run1, sha1, _, _ := r.addV2Run("worker-a", nil, "")
		if _, err := r.handV2Land("worker-a", run1, sha1, true); err != nil {
			t.Fatal(err)
		}
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		var trainID, cmdID string
		if err := r.p.QueryRow(t.Context(), `SELECT id::text, command_id::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`).Scan(&trainID, &cmdID); err != nil {
			t.Fatal(err)
		}
		resBytes := mustJSON(hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{
				Train: &runner.ContainerTrainResult{
					Outcome: runner.TrainOutcomePushed,
					Base:    r.base,
					Tip:     strings.Repeat("9", 40),
				},
			},
		})
		r.exec(`UPDATE commands SET status='succeeded', result=$2, finished_at=$3 WHERE id=$1`, cmdID, resBytes, r.now)
		if err := r.e.CommandUpdated(t.Context(), cmdID); err != nil {
			t.Fatal(err)
		}
		if got := r.one(`SELECT state || ':' || release_phase FROM repo_merge_trains WHERE id=$1`, trainID); got != "releasing:uncertain" {
			t.Fatalf("pushed without lease = %q, want releasing:uncertain", got)
		}
		if got := r.one(`SELECT status FROM repo_land_requests WHERE run_id=$1`, run1); got != "landing" {
			t.Fatalf("request must not be marked landed without lease, got %q", got)
		}
	})

	t.Run("legacy BindReleases takes precedence when ContainerReleases is also enabled", func(t *testing.T) {
		t.Parallel()
		g := releaseFixture(t, "true")
		e := g.engine()
		e.ContainerReleases = true
		st, err := e.ReleaseStatus(t.Context(), g.k.account, g.k.repo)
		if err != nil {
			t.Fatal(err)
		}
		if st.ContainerMode {
			t.Fatalf("legacy BindReleases binding must take precedence over ContainerReleases: %+v", st)
		}
		if st.Gate != ReleasesLand || !st.Confirmed {
			t.Fatalf("legacy gate/confirmed broken when ContainerReleases=true: %+v", st)
		}
	})

	t.Run("policy_mismatch from queue.txt shadow drift updates file_mode and stays ReleasesOff", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		r.checkAndConfirmLand()
		run1, sha1, _, _ := r.addV2Run("worker-a", nil, "")
		if _, err := r.handV2Land("worker-a", run1, sha1, true); err != nil {
			t.Fatal(err)
		}
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		cmdID := r.one(`SELECT command_id::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`)

		// .intelligence/queue.txt changes to mode shadow while release.json stays identical.
		r.check.QueueFile = secretbroker.GitHubRepoFile{Found: true, Content: "mode shadow\n"}
		r.check.BaseSHA = strings.Repeat("d", 40)

		resBytes := mustJSON(hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{
				Train: &runner.ContainerTrainResult{
					Outcome: runner.TrainOutcomePolicyMismatch,
					Base:    r.check.BaseSHA,
					Detail:  ".intelligence/queue.txt mode is shadow, want land",
				},
			},
		})
		r.exec(`UPDATE commands SET status='succeeded', result=$2, finished_at=$3 WHERE id=$1`, cmdID, resBytes, r.now)
		if err := r.e.CommandUpdated(t.Context(), cmdID); err != nil {
			t.Fatalf("CommandUpdated queue.txt policy_mismatch: %v", err)
		}
		if got := r.one(`SELECT file_mode FROM repo_queue_settings WHERE account_id=1 AND repo=$1`, r.k.repo); got != runner.QueueShadow {
			t.Fatalf("file_mode after queue.txt drift = %q, want shadow", got)
		}
		if got, _ := r.e.ReleaseGate(t.Context(), 1, r.k.repo); got != ReleasesOff {
			t.Fatalf("gate after queue.txt drift = %s, want off", got)
		}
		// Another ReconcileLand must NOT dispatch a looping train.
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := r.one(`SELECT count(*)::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`); n != "0" {
			t.Fatalf("must not loop container trains after queue.txt drift, got %s releasing trains", n)
		}
	})

	t.Run("branch mismatch in release.json is rejected by finishPlan and readyToLand", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		if _, err := r.e.CheckReleaseLogin(t.Context(), releaseOwner(), r.k.repo); err != nil {
			t.Fatal(err)
		}
		// Simulate finishPlan reporting release.json with wrong branch ("other" vs checked "main").
		badRules := r.rules
		badRules.Branch = "other"
		planCmdID := r.one(`INSERT INTO commands (host, kind, args, status, result, created_at, expires_at, finished_at)
			VALUES ('worker-a', $1, $2, 'succeeded', $3, $4, $5, $4) RETURNING id::text`,
			hostclient.MergeQueuePlanKind,
			mustJSON(runner.PlanRequest{Remote: "https://" + r.k.repo}),
			mustJSON(hostclient.CommandResult{QueuePlan: &runner.PlanResult{
				Mode:         runner.QueueLand,
				Base:         strings.Repeat("b", 40),
				ReleaseRules: &badRules,
			}}),
			r.now, r.now.Add(time.Hour))
		r.exec(`INSERT INTO repo_merge_trains (account_id, repo, mode, state, host, command_id, inputs, created_at)
			VALUES (1, $1, 'shadow', 'assembling', 'worker-a', $2, 'in', $3)`, r.k.repo, planCmdID, r.now)
		cmd, err := r.e.reg.Command(t.Context(), planCmdID)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.e.finishPlan(t.Context(), cmd); err != nil {
			t.Fatalf("finishPlan branch mismatch: %v", err)
		}
		if got := r.one(`SELECT observed_release_rules_error FROM repo_queue_settings WHERE account_id=1 AND repo=$1`, r.k.repo); !strings.Contains(got, "does not match") {
			t.Fatalf("expected branch mismatch error from finishPlan, got %q", got)
		}

		// Even if a mismatched-branch rule were directly present in observed_release_rules, readyToLand refuses to seal it.
		badJSON, _ := json.Marshal(badRules)
		r.exec(`UPDATE repo_queue_settings SET observed_release_rules = $2::jsonb, observed_release_rules_error = '' WHERE account_id=1 AND repo=$1`, r.k.repo, string(badJSON))
		st, err := r.e.ReleaseStatus(t.Context(), 1, r.k.repo)
		if err != nil {
			t.Fatal(err)
		}
		if st.CanConfirm() || !strings.Contains(st.ObservedRulesError, "does not match") {
			t.Fatalf("expected branch mismatch to block CanConfirm, got %+v", st)
		}
		mode := runner.QueueLand
		wantBinding := ContainerReleaseBinding(1, r.k.repo, "main", "9001")
		forgedToken := runner.TrainDigest([]any{wantBinding, runner.TrainDigest(badRules)})
		if err := r.e.SetQueue(t.Context(), r.ownerConfirmed(), QueueSettingsChange{
			Repo:        r.k.repo,
			Mode:        &mode,
			LandBinding: forgedToken,
		}); err == nil {
			t.Fatal("expected SetQueue/readyToLand to refuse sealing mismatched branch rules")
		}
	})

	t.Run("MintTrainCredentials includes egress route for environment setup", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		r.checkAndConfirmLand()
		run1, sha1, _, _ := r.addV2Run("worker-a", nil, "")
		if _, err := r.handV2Land("worker-a", run1, sha1, true); err != nil {
			t.Fatal(err)
		}
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		trainID := r.one(`SELECT id::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`)
		cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", trainID, "it-egress", r.image)
		if err != nil {
			t.Fatalf("MintTrainCredentials: %v", err)
		}
		if !strings.HasPrefix(cred.GatewayToken, "igt_") {
			t.Fatalf("unexpected gateway token %q", cred.GatewayToken)
		}
		var routes []string
		if err := r.p.QueryRow(t.Context(), `SELECT d.routes FROM derived_credentials d
			JOIN run_credentials rc ON rc.id = d.run_credential_id
			WHERE rc.train_id = $1::uuid`, trainID).Scan(&routes); err != nil {
			t.Fatalf("reading derived_credentials routes: %v", err)
		}
		if !slices.Contains(routes, "git") || !slices.Contains(routes, "egress") {
			t.Fatalf("Phase 1 train gateway routes = %v, want both git and egress", routes)
		}
		if slices.Contains(routes, "land") {
			t.Fatalf("Phase 1 train gateway routes must not include land: %v", routes)
		}
	})

	t.Run("coalesce wakeup dispatches container train once MaxWait expires", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		r.now = time.Now().UTC()
		r.exec(`UPDATE hosts SET last_seen = $1, report_received_at = $1`, r.now)
		r.e.Now = time.Now
		r.checkAndConfirmLand()
		// Long enough that a busy machine gets to the look below before it is over.
		cfg := CoalesceConfig{TargetMinBatch: 3, MaxWait: 3 * time.Second}
		r.e.TrainCoalesce = &cfg
		run1, sha1, _, _ := r.addV2Run("worker-a", nil, "")
		if _, err := r.handV2Land("worker-a", run1, sha1, true); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{}, 4)
		r.e.Deferred = func(work func(context.Context)) {
			go func() {
				work(t.Context())
				select {
				case done <- struct{}{}:
				default:
				}
			}()
		}
		// Immediately after handover, coalesce defers and schedules a wakeup.
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := r.one(`SELECT count(*)::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`); n != "0" {
			t.Fatalf("expected coalesce to defer initial single handover, got %s releasing", n)
		}
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("expected coalesce wakeup timer to trigger advanceContainerTrain automatically")
		}
		if n := r.one(`SELECT count(*)::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`); n != "1" {
			t.Fatalf("expected coalesce wakeup to dispatch 1 container train, got %s", n)
		}
	})

	t.Run("tellContainerTrains does not claim deployment is verified when container train skipped watch", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		r.checkAndConfirmLand()
		run1, sha1, _, _ := r.addV2Run("worker-a", nil, "")
		if _, err := r.handV2Land("worker-a", run1, sha1, true); err != nil {
			t.Fatal(err)
		}
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		var trainID, cmdID string
		if err := r.p.QueryRow(t.Context(), `SELECT id::text, command_id::text FROM repo_merge_trains WHERE runtime='container' AND state='releasing'`).Scan(&trainID, &cmdID); err != nil {
			t.Fatal(err)
		}
		cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", trainID, "it-tell", r.image)
		if err != nil {
			t.Fatal(err)
		}
		tip := strings.Repeat("5", 40)
		lease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", trainID, cred.RootToken, runner.TrainLeaseRequest{
			ContainerID: "it-tell",
			CommandID:   cmdID,
			Base:        r.base,
			Tip:         tip,
			RulesDigest: runner.TrainDigest(r.rules),
			Items:       []runner.ContainerTrainItemResult{{RunID: run1, Status: "applied", BaseSHA: r.base, HeadSHA: sha1, RebasedSHA: tip, Commits: 1}},
		})
		if err != nil || !lease.Acquired {
			t.Fatalf("AcquireTrainLease: %+v %v", lease, err)
		}
		resBytes := mustJSON(hostclient.CommandResult{
			RunContainer: &hostclient.RunContainerResult{
				Train: &runner.ContainerTrainResult{
					Outcome: runner.TrainOutcomePushed,
					Base:    r.base,
					Tip:     tip,
					LeaseID: lease.LeaseID,
					Items:   []runner.ContainerTrainItemResult{{RunID: run1, Status: "pushed", BaseSHA: r.base, HeadSHA: sha1, RebasedSHA: tip, Commits: 1}},
				},
			},
		})
		r.exec(`UPDATE commands SET status='succeeded', result=$2, finished_at=$3 WHERE id=$1`, cmdID, resBytes, r.now)
		if err := r.e.CommandUpdated(t.Context(), cmdID); err != nil {
			t.Fatalf("CommandUpdated: %v", err)
		}
		msg := r.one(`SELECT coalesce(args::text, '') FROM commands WHERE kind <> 'run_container_train' ORDER BY created_at DESC LIMIT 1`)
		if !strings.Contains(msg, "landed in the release") {
			t.Fatalf("expected landed message to run, got %q", msg)
		}
		if strings.Contains(msg, "deployment is verified") {
			t.Fatalf("container train landed message must not falsely claim deployment is verified: %q", msg)
		}
	})

	t.Run("real V2 auto-signoff with empty signoff_changes.patch admits via signoff_reviews.files and still blocks environment/workflow files", func(t *testing.T) {
		t.Parallel()
		r := newContainerTrainRig(t)
		r.checkAndConfirmLand()

		insertReview := func(runID, sha, filesJSON, envState string) {
			r.exec(`UPDATE workflow_run_events SET kind = 'signoff_auto' WHERE run_id = $1 AND kind = 'signoff_approved'`, runID)
			r.exec(`UPDATE signoff_changes SET ask_event_id = NULL, patch = DEFAULT WHERE run_id = $1`, runID)
			r.exec(`INSERT INTO signoff_reviews (account_id, run_id, step, policy, decision, reasons, files, truncated, sha, environment_state, created_at, decided_at)
				VALUES (1, $1, 1, 'risk', 'auto', '["low risk"]'::jsonb, $2::jsonb, false, $3, $4, $5, $5)`,
				runID, filesJSON, sha, envState, r.now)
		}

		// Normal docs edit: ordinary `intelligence workflow land` (trainFlag=false) admits to container train.
		runOK, shaOK, _, _ := r.addV2Run("worker-a", nil, "")
		insertReview(runOK, shaOK, `[{"path":"docs/routes.md","status":"M","added":4,"deleted":0},{"path":"notes.md","status":"A","uncommitted":true}]`, "unchanged")
		if err := pgx.BeginFunc(t.Context(), r.p, func(tx pgx.Tx) error {
			line, err := r.e.queueLine(t.Context(), tx, r.k)
			if err != nil {
				return err
			}
			if len(line) != 1 || line[0].item.Patch != nil {
				t.Errorf("want one queue item with nil patch, got %+v", line)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		msg, err := r.handV2Land("worker-a", runOK, shaOK, false)
		if err != nil {
			t.Fatalf("handV2Land real V2 auto-signoff: %v", err)
		}
		if !strings.Contains(msg, "Queued for the land service") {
			t.Fatalf("expected container train handover for real V2 auto-signoff, got %q", msg)
		}
		if err := r.e.ReconcileLand(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := r.one(`SELECT CASE WHEN status = 'landing' AND handover IS NOT NULL AND train_id IS NOT NULL
			THEN 'assigned' ELSE status || ': ' || detail END FROM repo_land_requests WHERE run_id = $1`, runOK); got != "assigned" {
			t.Fatalf("expected container train assignment, got %q", got)
		}
		if got := r.one(`SELECT coalesce(c.args #>> '{items,0,reviewDigest}', '') FROM repo_land_requests q
			JOIN repo_merge_trains m ON m.id=q.train_id JOIN commands c ON c.id=m.command_id WHERE q.run_id=$1`, runOK); got != runner.TrainDigest([]string{"docs/routes.md"}) {
			t.Errorf("missing committed paths in train command: %q", got)
		}

		// Workflow file edit in signoff_reviews.files must still fall back to ordinary single-run land.
		runWF, shaWF, _, _ := r.addV2Run("worker-a", nil, "")
		insertReview(runWF, shaWF, `[{"path":".github/workflows/ci.yml","status":"M","added":1,"deleted":0}]`, "unchanged")
		if _, err := r.handV2Land("worker-a", runWF, shaWF, false); err != nil {
			t.Fatalf("handV2Land workflow file: %v", err)
		}
		if got := r.one(`SELECT (handover IS NOT NULL)::text FROM repo_land_requests WHERE run_id = $1`, runWF); got != "false" {
			t.Fatalf("expected workflow file edit to fall back to ordinary land (handover IS NULL), got %q", got)
		}

		// Environment file change (environment_state='changed') must still fall back to ordinary single-run land.
		runEnv, shaEnv, _, _ := r.addV2Run("worker-a", nil, "")
		insertReview(runEnv, shaEnv, `[{"path":".intelligence/environment.yaml","status":"M","added":1,"deleted":0}]`, "changed")
		if _, err := r.handV2Land("worker-a", runEnv, shaEnv, false); err != nil {
			t.Fatalf("handV2Land env file: %v", err)
		}
		if got := r.one(`SELECT (handover IS NOT NULL)::text FROM repo_land_requests WHERE run_id = $1`, runEnv); got != "false" {
			t.Fatalf("expected environment.yaml edit to fall back to ordinary land (handover IS NULL), got %q", got)
		}
	})
}

func (r *containerTrainRig) queueChange() string {
	r.t.Helper()
	id, sha, _, _ := r.addV2Run("worker-a", nil, "")
	if _, err := r.handV2Land("worker-a", id, sha, true); err != nil {
		r.t.Fatal(err)
	}
	return id
}

func (r *containerTrainRig) reconcile() {
	r.t.Helper()
	if err := r.e.ReconcileLand(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *containerTrainRig) finishCommand(train string, attempts int, result runner.ContainerTrainResult) string {
	r.t.Helper()
	raw := mustJSON(hostclient.CommandResult{RunContainer: &hostclient.RunContainerResult{Train: &result}})
	return r.one(`UPDATE commands SET status='succeeded', attempts=$2, result=$3, finished_at=$4
		WHERE id=(SELECT command_id FROM repo_merge_trains WHERE id=$1) RETURNING id::text`, train, attempts, raw, r.now)
}

func (r *containerTrainRig) wantRefusal(runID, reason string) {
	r.t.Helper()
	if got := r.one(`SELECT status || ':' || release_told || ':' || detail FROM repo_land_requests
		WHERE run_id=$1 AND finished_at IS NOT NULL AND lease_id IS NULL`, runID); !strings.HasPrefix(got, "failed:failed:") || !strings.Contains(got, reason) {
		r.t.Fatalf("want terminal refusal telling the run %q, got %q", reason, got)
	}
	if n := r.one(`SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND kind='land_refused'
		AND strpos(text, $2)>0`, runID, reason); n != "1" {
		r.t.Fatalf("got %s refusal events with reason, want one", n)
	}
	if n := r.one(`SELECT count(*)::text FROM workflow_run_input_deliveries d JOIN commands c ON c.id=d.command_id
		WHERE d.run_id=$1 AND d.via='original' AND strpos(c.args->>'text', $2)>0`, runID, reason); n != "1" {
		r.t.Fatalf("got %s messages to the run with reason, want one", n)
	}
}

func (r *containerTrainRig) wantUncertain(train, run string) {
	r.t.Helper()
	if got := r.one(`SELECT state || ':' || release_phase FROM repo_merge_trains WHERE id=$1`, train); got != "releasing:uncertain" {
		r.t.Fatalf("got %s, want releasing:uncertain", got)
	}
	if r.one(`SELECT count(*)::text FROM repo_merge_trains`) != "1" ||
		r.one(`SELECT status FROM repo_land_requests WHERE run_id=$1`, run) != "landing" {
		r.t.Fatal("possible push retried or refused")
	}
}

func (r *containerTrainRig) seedPushEvidence(train, evidence string) {
	r.t.Helper()
	switch evidence {
	case "pushing":
		r.exec(`UPDATE repo_merge_trains SET release_phase='pushing' WHERE id=$1`, train)
	case "reference":
		r.exec(`UPDATE repo_merge_trains SET release_lease=gen_random_uuid() WHERE id=$1`, train)
	case "tip":
		r.exec(`UPDATE repo_merge_trains SET tip_sha=$2 WHERE id=$1`, train, strings.Repeat("b", 40))
	case "live", "released", "replayed":
		expires := r.now.Add(time.Minute)
		if evidence != "live" {
			expires = r.now.Add(-time.Minute)
		}
		r.exec(`INSERT INTO repo_land_leases(account_id, repo, train_id, acquired_at, expires_at, released_at)
			SELECT account_id, repo, id, $2, $3, CASE WHEN $4 THEN $3::timestamptz END FROM repo_merge_trains WHERE id=$1`,
			train, r.now.Add(-time.Hour), expires, evidence != "live")
	}
}

func TestContainerTrainRedelivery(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{runner.TrainOutcomeNotRun, runner.TrainOutcomeBaseMoved} {
		for _, evidence := range []string{"none", "pushing", "reference", "tip", "live", "released", "replayed"} {
			t.Run(outcome+"/"+evidence, func(t *testing.T) {
				t.Parallel()
				r := newContainerTrainRig(t)
				r.checkAndConfirmLand()
				run := r.queueChange()
				r.reconcile()
				train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, run)
				r.seedPushEvidence(train, evidence)
				cmd := r.finishCommand(train, 2, runner.ContainerTrainResult{Outcome: outcome, Replayed: evidence == "replayed"})
				if err := r.e.CommandUpdated(t.Context(), cmd); err != nil {
					t.Fatal(err)
				}
				if evidence == "none" {
					if got := r.one(`SELECT count(*)::text FROM repo_merge_trains WHERE state='releasing' AND id<>$1`, train); got != "1" {
						t.Fatalf("got %s retry trains, want one", got)
					}
					return
				}
				r.wantUncertain(train, run)
				if evidence == "live" && r.one(`SELECT (released_at IS NULL)::text FROM repo_land_leases WHERE train_id=$1`, train) != "true" {
					t.Fatal("released a possible push lease")
				}
			})
		}
	}
}

func TestContainerTrainNotRunRefusals(t *testing.T) {
	t.Parallel()
	for _, status := range []string{runner.PlanSchema, runner.PlanChanged, runner.PlanEdited, runner.PlanNoCommits, runner.PlanOnMain} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			r := newContainerTrainRig(t)
			r.checkAndConfirmLand()
			run := r.queueChange()
			r.reconcile()
			train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, run)
			item := runner.ContainerTrainItemResult{RunID: run, Status: status, Why: "plan refused this change"}
			cmd := r.finishCommand(train, 1, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun,
				Detail: "nothing to assemble", Items: []runner.ContainerTrainItemResult{item}})
			if err := r.e.CommandUpdated(t.Context(), cmd); err != nil {
				t.Fatal(err)
			}
			r.reconcile()
			if n := r.one(`SELECT count(*)::text FROM repo_merge_trains`); n != "1" {
				t.Fatalf("got %s trains for a refused change, want one", n)
			}
			r.wantRefusal(run, item.Why)
		})
	}
}

func TestContainerTrainNotRunMixed(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()
	bad := r.queueChange()
	items := []runner.ContainerTrainItemResult{{RunID: bad, Status: runner.PlanSchema, Why: "incompatible migration"}}
	for _, status := range []string{"applied", "queued", runner.PlanLater} {
		items = append(items, runner.ContainerTrainItemResult{RunID: r.queueChange(), Status: status})
	}
	r.reconcile()
	train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, bad)
	r.finishCommand(train, 1, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun, Items: items})
	r.reconcile()
	r.wantRefusal(bad, items[0].Why)
	for _, it := range items[1:] {
		if got := r.one(`SELECT count(*)::text FROM repo_land_requests q JOIN repo_merge_trains t ON t.id=q.train_id
			WHERE q.run_id=$1 AND t.id<>$2 AND t.state='releasing' AND q.status='landing' AND q.release_tries=0`, it.RunID, train); got != "1" {
			t.Fatalf("%s change did not continue on a fresh train", it.Status)
		}
	}
}

func TestContainerTrainNotRunRetryLimit(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()
	run := r.queueChange()
	r.reconcile()
	const reason = "could not prepare checkout"
	for range maxTrainRetries {
		train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1 AND status='landing'`, run)
		r.finishCommand(train, 1, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun, Detail: reason})
		r.reconcile()
	}
	r.reconcile()
	if got := r.one(`SELECT count(*)::text FROM repo_merge_trains`); got != fmt.Sprint(maxTrainRetries) {
		t.Fatalf("got %s trains, limit is %d", got, maxTrainRetries)
	}
	r.wantRefusal(run, reason)
}

func TestContainerTrainNotRunRecovery(t *testing.T) {
	t.Parallel()
	for _, evidence := range []string{"none", "reference", "tip", "live", "released"} {
		t.Run(evidence, func(t *testing.T) {
			t.Parallel()
			r := newContainerTrainRig(t)
			r.checkAndConfirmLand()
			run := r.queueChange()
			r.reconcile()
			train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, run)
			next := r.queueChange()
			r.exec(`UPDATE repo_merge_trains SET release_phase='uncertain', release_until=$2, tip_sha='', release_lease=NULL WHERE id=$1`,
				train, r.now.Add(time.Hour))
			r.seedPushEvidence(train, evidence)
			item := runner.ContainerTrainItemResult{RunID: run, Status: runner.PlanSchema, Why: "migration drops a required column"}
			r.finishCommand(train, 2, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun, Base: r.base, Items: []runner.ContainerTrainItemResult{item}})
			r.reconcile()
			r.reconcile()
			if evidence != "none" {
				r.wantUncertain(train, run)
				return
			}
			if got := r.one(`SELECT state || ':' || release_phase FROM repo_merge_trains WHERE id=$1`, train); got != "failed:restarted" {
				t.Fatalf("unleased train still stuck: %s", got)
			}
			r.wantRefusal(run, item.Why)
			if got := r.one(`SELECT count(*)::text FROM repo_land_requests q JOIN repo_merge_trains t ON t.id=q.train_id
				WHERE q.run_id=$1 AND t.id<>$2 AND t.state='releasing'`, next, train); got != "1" {
				t.Fatal("waiting change did not get a train")
			}
		})
	}
}

func TestContainerTrainUncertainOtherOutcomes(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{runner.TrainOutcomeBaseMoved, runner.TrainOutcomeChecksFailed, runner.TrainOutcomeConflict} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			r := newContainerTrainRig(t)
			r.checkAndConfirmLand()
			run := r.queueChange()
			r.reconcile()
			train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, run)
			r.exec(`UPDATE repo_merge_trains SET release_phase='uncertain' WHERE id=$1`, train)
			r.finishCommand(train, 2, runner.ContainerTrainResult{Outcome: outcome,
				Items: []runner.ContainerTrainItemResult{{RunID: run, Status: outcome}}})
			r.reconcile()
			r.wantUncertain(train, run)
		})
	}
}

func TestRiskReviewRecordsCommittedRange(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	id, sha, _, _ := r.addV2Run("worker-a", nil, "")
	r.exec(`UPDATE workflow_runs SET step=1 WHERE id=$1`, id)
	r.exec(`INSERT INTO workflow_run_events(account_id,run_id,step,to_step,kind,at,text)
		VALUES(1,$1,2,1,'back',$2,'review')`, id, r.now)
	cmd := r.one(`INSERT INTO commands(host,kind,args,status,created_at,expires_at)
		VALUES('worker-a',$1,'{}','succeeded',$2,$3) RETURNING id::text`, hostclient.RunContainerCheckpointKind, r.now, r.now.Add(time.Hour))
	r.exec(`INSERT INTO signoff_reviews(account_id,run_id,step,policy,decision,command_id,created_at)
		VALUES(1,$1,1,'risk','pending',$2,$3)`, id, cmd, r.now)
	change := &signoff.Diff{Base: r.base, Head: sha, Files: []signoff.File{
		{Path: "guide.md", OldPath: "overview.md", Status: "R"},
		{Path: "guide.md", Status: "M", Uncommitted: true},
	}}
	ok, err := r.e.signoffChangeRead(t.Context(), fleet.Command{ID: cmd, Host: "worker-a", Status: hostclient.CommandSucceeded},
		hostclient.CommandResult{RunContainer: &hostclient.RunContainerResult{Checkpoint: &runner.CheckpointResult{Head: sha, Change: change}}})
	if err != nil || !ok {
		t.Fatalf("review handled=%v error=%v", ok, err)
	}
	if got := r.one(`SELECT base FROM land_approvals WHERE run_id=$1 AND sha=$2`, id, sha); got != r.base {
		t.Fatalf("recorded base = %q", got)
	}
	if _, err := r.handV2Land("worker-a", id, sha, false); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT coalesce(c.args #>> '{approval,reviewDigest}','') FROM repo_land_requests q JOIN commands c ON c.id=q.command_id WHERE q.run_id=$1`, id); got != runner.TrainDigest([]string{"guide.md", "overview.md"}) {
		t.Fatalf("ordinary land must verify both names of the committed rename, got %q", got)
	}
}

func TestContainerTrainLeaseRequiresReadyRun(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()
	id := r.queueChange()
	r.reconcile()
	train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, id)
	cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", train, "container-1", r.image)
	if err != nil {
		t.Fatal(err)
	}
	r.exec(`UPDATE workflow_runs SET status=$2 WHERE id=$1`, id, WaitingQuota)
	lease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", train, cred.RootToken, runner.TrainLeaseRequest{
		ContainerID: "container-1", Base: r.base, Tip: strings.Repeat("b", 40), RulesDigest: runner.TrainDigest(r.rules),
	})
	if err != nil || lease.Acquired || !strings.Contains(lease.RefusedReason, "Waiting") {
		t.Fatalf("want wait, acquired=%v refusal=%q err=%v", lease.Acquired, lease.RefusedReason, err)
	}
}

func TestContainerTrainWaitsForLatestGate(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()
	r.exec(`UPDATE workflow_versions SET definition=jsonb_set(definition,'{steps,0,kind}','"gate"') WHERE workflow_id=$1`, r.wf)
	id, sha, _, _ := r.addV2Run("worker-a", nil, "")
	r.exec(`INSERT INTO signoff_reviews(account_id,run_id,step,policy,decision,sha,created_at,decided_at)
		VALUES(1,$1,1,'risk','human',$2,$3,$3)`, id, sha, r.now)
	r.exec(`INSERT INTO gate_attestations(account_id,run_id,step,sha,kind,check_name,result,agent_id)
		VALUES(1,$1,0,$2,'review','review','pass','checker')`, id, sha)
	start := func(at time.Time) string {
		return r.one(`INSERT INTO commands(host,kind,args,status,created_at,expires_at)
			VALUES('worker-a',$1,jsonb_build_object('runId',$2::text,'sha',$3::text),'sent',$4,$5) RETURNING id::text`,
			hostclient.RunContainerGateKind, id, sha, at, at.Add(time.Hour))
	}
	pass := func(cmd string) {
		r.exec(`UPDATE commands SET status='succeeded',finished_at=$2 WHERE id=$1`, cmd, r.now)
		r.exec(`INSERT INTO gate_attestations(account_id,run_id,step,sha,kind,check_name,result,command_id)
			VALUES(1,$1,0,$2,'check','test','pass',$3)`, id, sha, cmd)
	}
	pass(start(r.now.Add(-time.Minute)))
	if _, err := r.handV2Land("worker-a", id, sha, false); err != nil {
		t.Fatal(err)
	}
	r.reconcile()
	train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, id)
	cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", train, "container-1", r.image)
	if err != nil {
		t.Fatal(err)
	}
	cmd := start(r.now)
	// A pending check must preserve the handover even on its last retry.
	r.exec(`UPDATE repo_land_requests SET release_tries=$2 WHERE run_id=$1`, id, maxTrainRetries-1)
	lease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", train, cred.RootToken, runner.TrainLeaseRequest{
		ContainerID: "container-1", Base: r.base, Tip: strings.Repeat("b", 40), RulesDigest: runner.TrainDigest(r.rules),
	})
	if err != nil || lease.Acquired || lease.PushGatewayToken != "" || lease.LeaseID != "" {
		t.Fatalf("pending gate must wait, acquired=%v err=%v", lease.Acquired, err)
	}
	if !lease.Waiting || !strings.Contains(strings.ToLower(lease.RefusedReason), "waiting") {
		t.Errorf("want a retryable wait, got %q", lease.RefusedReason)
	}
	r.finishCommand(train, 1, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun, Detail: lease.RefusedReason, LeaseWaiting: lease.Waiting,
		Items: []runner.ContainerTrainItemResult{{RunID: id, Status: "applied"}}})
	r.reconcile()
	if got := r.one(`SELECT status FROM repo_land_requests WHERE run_id=$1 AND lease_id IS NULL AND train_id IS NULL`, id); got != "landing" {
		t.Fatalf("want open handover while waiting, got %s", got)
	}
	pass(cmd)
	r.reconcile()
	if got := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1 AND status='landing'`, id); got == "" || got == train {
		t.Fatal("expected another train after the gate passed")
	}
}

func TestContainerTrainMintFailure(t *testing.T) {
	t.Parallel()
	for _, duringMint := range []string{"unchanged", "reconcile", "different lease"} {
		t.Run(duringMint, func(t *testing.T) {
			t.Parallel()
			r := newContainerTrainRig(t)
			r.checkAndConfirmLand()
			run := r.queueChange()
			r.reconcile()
			train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, run)
			cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", train, "container-1", r.image)
			if err != nil {
				t.Fatal(err)
			}
			// Interleave a second transaction after the grant commits, at the
			// credential check inside MintGateway. Then expire the credential.
			var lease string
			r.e.RunCreds.Now = func() time.Time {
				if lease != "" {
					return r.now.Add(containerTrainTTL + time.Minute)
				}
				lease = r.one(`SELECT coalesce(release_lease::text,'') FROM repo_merge_trains WHERE id=$1`, train)
				if lease == "" {
					return r.now
				}
				switch duringMint {
				case "reconcile":
					r.finishCommand(train, 2, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun})
					r.reconcile()
					r.wantUncertain(train, run)
				case "different lease":
					r.exec(`UPDATE repo_merge_trains SET release_lease=gen_random_uuid() WHERE id=$1`, train)
				}
				return r.now.Add(containerTrainTTL + time.Minute)
			}
			_, err = r.e.AcquireTrainLease(t.Context(), 1, "worker-a", train, cred.RootToken, runner.TrainLeaseRequest{
				ContainerID: "container-1", Base: r.base, Tip: strings.Repeat("b", 40), RulesDigest: runner.TrainDigest(r.rules),
			})
			if !errors.Is(err, runcreds.ErrExpired) || lease == "" {
				t.Fatalf("expected mint failure after a grant, got %v", err)
			}
			if duringMint == "unchanged" {
				if r.one(`SELECT (released_at IS NOT NULL)::text FROM repo_land_leases WHERE id=$1`, lease) != "true" {
					t.Fatal("expected retained, released lease")
				}
				r.finishCommand(train, 1, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun})
				r.reconcile()
				r.wantUncertain(train, run)
				return
			}
			if duringMint == "reconcile" {
				r.wantUncertain(train, run)
			}
			if r.one(`SELECT (released_at IS NULL)::text FROM repo_land_leases WHERE id=$1`, lease) != "true" ||
				r.one(`SELECT coalesce(lease_id::text,'') FROM repo_land_requests WHERE run_id=$1`, run) != lease {
				t.Fatal("stale mint cleanup changed the lease or request")
			}
		})
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func TestContainerTrainBaseMovedSelfSettle(t *testing.T) {
	t.Parallel()
	newLeasedTrain := func(t *testing.T, revoke bool) (*containerTrainRig, string, string, string, string, string) {
		t.Helper()
		r := newContainerTrainRig(t)
		r.checkAndConfirmLand()
		run := r.queueChange()
		r.reconcile()
		train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, run)
		cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", train, "container-1", r.image)
		if err != nil {
			t.Fatal(err)
		}
		tip := strings.Repeat("d", 40)
		sha := r.one(`SELECT sha FROM repo_land_requests WHERE run_id=$1`, run)
		lease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", train, cred.RootToken, runner.TrainLeaseRequest{
			ContainerID: "container-1",
			Base:        r.base,
			Tip:         tip,
			RulesDigest: runner.TrainDigest(r.rules),
			Items: []runner.ContainerTrainItemResult{{
				RunID:      run,
				Status:     "applied",
				BaseSHA:    r.base,
				HeadSHA:    sha,
				RebasedSHA: tip,
				Commits:    1,
			}},
		})
		if err != nil || !lease.Acquired {
			t.Fatalf("AcquireTrainLease: acquired=%v refused=%q err=%v", lease.Acquired, lease.RefusedReason, err)
		}
		if revoke {
			if err := r.e.RevokeTrainCredentials(t.Context(), 1, "worker-a", train, "container_exit"); err != nil {
				t.Fatal(err)
			}
		}
		return r, run, train, tip, lease.LeaseID, sha
	}

	t.Run("fresh_refused_push_settles_and_retries", func(t *testing.T) {
		t.Parallel()
		r, run, train, tip, leaseID, sha := newLeasedTrain(t, true)
		var checked int
		r.e.MainTip = func(_ context.Context, repo, branch, commit string) (bool, error) {
			checked++
			if repo != r.k.repo || branch != "main" || commit != tip {
				t.Errorf("MainTip(%q, %q, %q), want (%q, main, %q)", repo, branch, commit, r.k.repo, tip)
			}
			return false, nil
		}
		cmd := r.finishCommand(train, 1, runner.ContainerTrainResult{
			Outcome: runner.TrainOutcomeBaseMoved,
			Base:    r.base,
			Tip:     tip,
			LeaseID: leaseID,
			Detail:  "branch moved before push: [rejected] (stale info)",
			Items:   []runner.ContainerTrainItemResult{{RunID: run, Status: "applied", BaseSHA: r.base, HeadSHA: sha, RebasedSHA: tip}},
		})
		if err := r.e.CommandUpdated(t.Context(), cmd); err != nil {
			t.Fatal(err)
		}
		if checked != 1 {
			t.Fatalf("MainTip called %d times, want 1", checked)
		}
		if got := r.one(`SELECT state || ':' || release_phase FROM repo_merge_trains WHERE id=$1`, train); got != "failed:restarted" {
			t.Fatalf("train = %q, want failed:restarted", got)
		}
		if got := r.one(`SELECT (released_at IS NOT NULL)::text FROM repo_land_leases WHERE id=$1`, leaseID); got != "true" {
			t.Fatalf("lease %s was not released", leaseID)
		}
		if got := r.one(`SELECT count(*)::text FROM repo_land_requests q JOIN repo_merge_trains t ON t.id=q.train_id
			WHERE q.run_id=$1 AND t.id<>$2 AND t.state='releasing' AND q.status='landing' AND q.release_tries=0`, run, train); got != "1" {
			t.Fatalf("expected run requeued on a fresh train with release_tries=0, got %s", got)
		}
	})

	t.Run("already_uncertain_settles_on_reconcile", func(t *testing.T) {
		t.Parallel()
		r, run, train, tip, leaseID, sha := newLeasedTrain(t, true)
		nextRun := r.queueChange()
		// Simulate the live c32553c9 wedge: train already marked releasing:uncertain with stored base_moved command result.
		r.exec(`UPDATE repo_merge_trains SET release_phase='uncertain', why='base_moved after possible push' WHERE id=$1`, train)
		r.finishCommand(train, 1, runner.ContainerTrainResult{
			Outcome: runner.TrainOutcomeBaseMoved,
			Base:    r.base,
			Tip:     tip,
			LeaseID: leaseID,
			Detail:  "branch moved before push: [rejected] (stale info)",
			Items:   []runner.ContainerTrainItemResult{{RunID: run, Status: "applied", BaseSHA: r.base, HeadSHA: sha, RebasedSHA: tip}},
		})
		r.e.MainTip = func(_ context.Context, repo, branch, commit string) (bool, error) {
			return false, nil
		}
		r.reconcile()
		if got := r.one(`SELECT state || ':' || release_phase FROM repo_merge_trains WHERE id=$1`, train); got != "failed:restarted" {
			t.Fatalf("already-uncertain train = %q, want failed:restarted", got)
		}
		if got := r.one(`SELECT (released_at IS NOT NULL)::text FROM repo_land_leases WHERE id=$1`, leaseID); got != "true" {
			t.Fatalf("lease %s was not released", leaseID)
		}
		for _, id := range []string{run, nextRun} {
			if got := r.one(`SELECT count(*)::text FROM repo_land_requests q JOIN repo_merge_trains t ON t.id=q.train_id
				WHERE q.run_id=$1 AND t.id<>$2 AND t.state='releasing' AND q.status='landing' AND q.release_tries=0`, id, train); got != "1" {
				t.Fatalf("run %s did not move onto fresh train with release_tries=0", id)
			}
		}
	})

	for _, tc := range []struct {
		name     string
		revoke   bool
		contains bool
		tipErr   error
		outcome  string
		badTip   bool
		badLease bool
	}{
		{name: "tip_on_branch", revoke: true, contains: true, outcome: runner.TrainOutcomeBaseMoved},
		{name: "branch_unreadable", revoke: true, tipErr: errors.New("github 502"), outcome: runner.TrainOutcomeBaseMoved},
		{name: "live_push_creds", revoke: false, outcome: runner.TrainOutcomeBaseMoved},
		{name: "mismatched_tip", revoke: true, outcome: runner.TrainOutcomeBaseMoved, badTip: true},
		{name: "mismatched_lease", revoke: true, outcome: runner.TrainOutcomeBaseMoved, badLease: true},
		{name: "uncertain_outcome", revoke: true, outcome: runner.TrainOutcomeUncertain},
	} {
		t.Run("fail_closed/"+tc.name, func(t *testing.T) {
			t.Parallel()
			r, run, train, tip, leaseID, sha := newLeasedTrain(t, tc.revoke)
			r.e.MainTip = func(_ context.Context, _, _, _ string) (bool, error) {
				return tc.contains, tc.tipErr
			}
			resTip, resLease := tip, leaseID
			if tc.badTip {
				resTip = strings.Repeat("e", 40)
			}
			if tc.badLease {
				resLease = "00000000-0000-0000-0000-000000000001"
			}
			cmd := r.finishCommand(train, 1, runner.ContainerTrainResult{
				Outcome: tc.outcome,
				Base:    r.base,
				Tip:     resTip,
				LeaseID: resLease,
				Detail:  "refused",
				Items:   []runner.ContainerTrainItemResult{{RunID: run, Status: "applied", BaseSHA: r.base, HeadSHA: sha, RebasedSHA: resTip}},
			})
			if err := r.e.CommandUpdated(t.Context(), cmd); err != nil {
				t.Fatal(err)
			}
			r.wantUncertain(train, run)
			if got := r.one(`SELECT (released_at IS NULL)::text FROM repo_land_leases WHERE id=$1`, leaseID); got != "true" {
				t.Fatalf("fail-closed case %s released lease %s", tc.name, leaseID)
			}
		})
	}
}

func TestContainerTrainAcquireLeaseRejectsMovedBase(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()
	run := r.queueChange()
	r.reconcile()
	train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, run)
	cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", train, "container-1", r.image)
	if err != nil {
		t.Fatal(err)
	}
	sha := r.one(`SELECT sha FROM repo_land_requests WHERE run_id=$1`, run)
	tip := strings.Repeat("c", 40)
	movedBase := strings.Repeat("9", 40)
	r.e.CheckRepo = func(_ context.Context, _ int64, _, _ string) (secretbroker.GitHubRepoCheck, error) {
		return secretbroker.GitHubRepoCheck{BaseSHA: movedBase}, nil
	}
	lease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", train, cred.RootToken, runner.TrainLeaseRequest{
		ContainerID: "container-1",
		Base:        r.base,
		Tip:         tip,
		RulesDigest: runner.TrainDigest(r.rules),
		Items:       []runner.ContainerTrainItemResult{{RunID: run, Status: "applied", BaseSHA: r.base, HeadSHA: sha, RebasedSHA: tip}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if lease.Acquired || !strings.Contains(strings.ToLower(lease.RefusedReason), "base moved") {
		t.Fatalf("expected base moved refusal, got acquired=%v reason=%q", lease.Acquired, lease.RefusedReason)
	}
	if n := r.one(`SELECT count(*)::text FROM repo_land_leases WHERE train_id=$1`, train); n != "0" {
		t.Fatalf("must not create lease when base moved, got %s", n)
	}
	if got := r.one(`SELECT release_phase FROM repo_merge_trains WHERE id=$1`, train); got != "checking" {
		t.Fatalf("train phase = %q, want checking", got)
	}
}

func TestContainerTrainPartialBatchSurvivors(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()
	badRun := r.queueChange()
	goodRun := r.queueChange()
	r.reconcile()

	train := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, goodRun)
	if other := r.one(`SELECT train_id::text FROM repo_land_requests WHERE run_id=$1`, badRun); other != train {
		t.Fatalf("expected both runs in same train, got %s vs %s", other, train)
	}
	cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", train, "container-1", r.image)
	if err != nil {
		t.Fatal(err)
	}
	badSHA := r.one(`SELECT sha FROM repo_land_requests WHERE run_id=$1`, badRun)
	goodSHA := r.one(`SELECT sha FROM repo_land_requests WHERE run_id=$1`, goodRun)
	tip := strings.Repeat("f", 40)

	// Zero applied survivors must still be refused.
	zeroLease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", train, cred.RootToken, runner.TrainLeaseRequest{
		ContainerID: "container-1",
		Base:        r.base,
		Tip:         tip,
		RulesDigest: runner.TrainDigest(r.rules),
		Items: []runner.ContainerTrainItemResult{
			{RunID: badRun, Status: runner.PlanSchema, HeadSHA: badSHA, Why: "migration precedes an applied version"},
			{RunID: goodRun, Status: "conflict", HeadSHA: goodSHA, Why: "merge conflict"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if zeroLease.Acquired {
		t.Fatalf("expected lease refusal with zero applied items, got acquired")
	}

	// Partial batch with 1 schema-excluded item + 1 applied survivor must succeed!
	items := []runner.ContainerTrainItemResult{
		{RunID: badRun, Status: runner.PlanSchema, HeadSHA: badSHA, Why: "migration precedes an applied version"},
		{RunID: goodRun, Status: "applied", BaseSHA: r.base, HeadSHA: goodSHA, RebasedSHA: tip, Commits: 1},
	}
	lease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", train, cred.RootToken, runner.TrainLeaseRequest{
		ContainerID: "container-1",
		Base:        r.base,
		Tip:         tip,
		RulesDigest: runner.TrainDigest(r.rules),
		Items:       items,
	})
	if err != nil || !lease.Acquired {
		t.Fatalf("AcquireTrainLease partial batch: acquired=%v refused=%q err=%v", lease.Acquired, lease.RefusedReason, err)
	}

	pushedItems := []runner.ContainerTrainItemResult{
		{RunID: badRun, Status: runner.PlanSchema, HeadSHA: badSHA, Why: "migration precedes an applied version"},
		{RunID: goodRun, Status: "pushed", BaseSHA: r.base, HeadSHA: goodSHA, RebasedSHA: tip, Commits: 1},
	}
	cmd := r.finishCommand(train, 1, runner.ContainerTrainResult{
		Outcome: runner.TrainOutcomePushed,
		Base:    r.base,
		Tip:     tip,
		LeaseID: lease.LeaseID,
		Items:   pushedItems,
	})
	if err := r.e.CommandUpdated(t.Context(), cmd); err != nil {
		t.Fatal(err)
	}
	if got := r.one(`SELECT state || ':' || release_phase FROM repo_merge_trains WHERE id=$1`, train); got != "superseded:closed" {
		t.Fatalf("train = %q, want superseded:closed", got)
	}
	if got := r.one(`SELECT status || ':' || landed_sha FROM repo_land_requests WHERE run_id=$1`, goodRun); got != "landed:"+tip {
		t.Fatalf("goodRun request = %q, want landed:%s", got, tip)
	}
	r.wantRefusal(badRun, "migration precedes an applied version")
}
