package devbox_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// queueContainerRun inserts a V2 container workflow run waiting in run_placements (host IS NULL).
func (f *fixture) queueContainerRun(pool string, cpus float64, memGiB int64, gpus int, affinity string, at time.Time) string {
	f.t.Helper()
	var id string
	err := f.d.Owner.QueryRow(context.Background(), `INSERT INTO workflow_runs
		(account_id, workflow_id, version, host, pool, runtime, title, input, status, created_at, updated_at)
		VALUES ($1, $2, 1, '', $3, 'container', 'Container Run', 'do container work', $4, $5, $5) RETURNING id`,
		f.accountID, f.workflow, pool, workflow.Queued, at).Scan(&id)
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO run_placements (run_id, account_id, pool, affinity, req_cpus, req_mem, req_disk, gpus, queued_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		id, f.accountID, pool, affinity, cpus, memGiB<<30, int64(20)<<30, gpus, at)
	return id
}

func TestDetectorContainerPoolPressureAndProvision(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	fake.Now = func() time.Time { return now }
	push := &fakePush{}
	_, det := newTestDetector(f, fake, push, &now)

	// GPU-requiring runs and host-affinity-pinned runs must NOT trigger CPU burst devboxes.
	f.queueContainerRun("gpu-pool", 4, 16, 1, "", now.Add(-20*time.Minute))
	f.queueContainerRun("pinned-pool", 4, 16, 0, "seed-host", now.Add(-20*time.Minute))

	props, err := det.Detect(ctx)
	if err != nil {
		t.Fatalf("Detect (gpu/pinned): %v", err)
	}
	if len(props) != 0 {
		t.Fatalf("gpu/pinned runs proposed %d boxes, want 0", len(props))
	}

	// Single container run queued 4 minutes ago is below threshold.
	f.queueContainerRun("workers", 4, 16, 0, "", now.Add(-4*time.Minute))
	props, err = det.Detect(ctx)
	if err != nil || len(props) != 0 {
		t.Fatalf("below threshold: props=%d err=%v, want 0", len(props), err)
	}

	// Two container runs queued >= 5m in pool "workers" asking for 4+4=8 CPUs and 36+36=72 GiB RAM.
	r1 := f.queueContainerRun("workers", 4, 36, 0, "", now.Add(-6*time.Minute))
	r2 := f.queueContainerRun("workers", 4, 36, 0, "", now.Add(-5*time.Minute))

	props, err = det.Detect(ctx)
	if err != nil {
		t.Fatalf("Detect (container pressure): %v", err)
	}
	if len(props) != 1 {
		t.Fatalf("proposed %d boxes, want 1", len(props))
	}
	p := props[0]
	if p.Runtime != devbox.RuntimeContainer {
		t.Errorf("proposal.Runtime = %q, want %q", p.Runtime, devbox.RuntimeContainer)
	}
	if p.Pool != "workers" {
		t.Errorf("proposal.Pool = %q, want workers", p.Pool)
	}
	if p.AutoApproved {
		t.Errorf("proposal.AutoApproved = true by default, want false")
	}
	if p.Status != "pending" {
		t.Errorf("proposal.Status = %q, want pending", p.Status)
	}
	if len(p.Repos) != 0 {
		t.Errorf("container proposal repos = %+v, want empty (no V1 repo clones)", p.Repos)
	}
	if !strings.Contains(p.TriggerReason, `pool "workers"`) {
		t.Errorf("trigger_reason = %q, want mention of pool \"workers\"", p.TriggerReason)
	}
	if len(p.QueuedRunIDs) < 2 || p.QueuedRunIDs[0] != r1 || p.QueuedRunIDs[1] != r2 {
		t.Errorf("queued_run_ids = %v, want [%s %s ...]", p.QueuedRunIDs, r1, r2)
	}

	// Verify required pool capacity was computed and passed to Provider.Quote:
	// 3 runs in pool "workers" (4+4+4=12 CPUs + 1 reserve = 13 CPUs; 16+36+36=88 GiB + 2 reserve = 90 GiB).
	qreqs := fake.QuoteReqs()
	if len(qreqs) == 0 {
		t.Fatal("expected at least one Quote call")
	}
	if qreqs[0].MinCPUs < 13 || qreqs[0].MinRAMGiB < 90 {
		t.Errorf("QuoteRequest = %+v, want MinCPUs >= 13 and MinRAMGiB >= 90", qreqs[0])
	}

	// Read-only SQL view devbox_proposal_status exposes runtime, pool, auto_approved via RLS.
	ro := dbtest.Reader(t, f.d, "seed-host")
	var sqlRuntime, sqlPool string
	var sqlAuto bool
	if err := ro.QueryRow(ctx, `SELECT runtime, pool, auto_approved FROM devbox_proposal_status WHERE id = $1`, p.ID).
		Scan(&sqlRuntime, &sqlPool, &sqlAuto); err != nil {
		t.Fatalf("read devbox_proposal_status: %v", err)
	}
	if sqlRuntime != devbox.RuntimeContainer || sqlPool != "workers" || sqlAuto {
		t.Errorf("devbox_proposal_status = (%q, %q, %v), want (container, workers, false)", sqlRuntime, sqlPool, sqlAuto)
	}

	// Approve and verify provisioning populates runtime/pool on hosts, devbox_instances, devbox_status and CreateReq.
	inst, err := det.ApproveProposal(ctx, f.accountID, p.ID, "tester", devbox.ApprovalOpts{})
	if err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	det.Wait()
	if inst.Runtime != devbox.RuntimeContainer || inst.Pool != "workers" {
		t.Errorf("inst = runtime %q pool %q, want container/workers", inst.Runtime, inst.Pool)
	}
	var hostRuntime, hostPool string
	if err := f.d.Owner.QueryRow(ctx, `SELECT runtime, pool FROM hosts WHERE name = $1`, inst.HostName).Scan(&hostRuntime, &hostPool); err != nil {
		t.Fatal(err)
	}
	if hostRuntime != devbox.RuntimeContainer || hostPool != "workers" {
		t.Errorf("hosts row = runtime %q pool %q, want container/workers", hostRuntime, hostPool)
	}
	if err := ro.QueryRow(ctx, `SELECT runtime, pool FROM devbox_status WHERE id = $1`, inst.ID).Scan(&sqlRuntime, &sqlPool); err != nil {
		t.Fatalf("read devbox_status: %v", err)
	}
	if sqlRuntime != devbox.RuntimeContainer || sqlPool != "workers" {
		t.Errorf("devbox_status = (%q, %q), want (container, workers)", sqlRuntime, sqlPool)
	}
	creqs := fake.CreateReqs()
	if len(creqs) != 1 || creqs[0].Runtime != devbox.RuntimeContainer || creqs[0].Pool != "workers" {
		t.Errorf("CreateReqs = %+v, want runtime=container pool=workers", creqs)
	}
}

func TestContainerDevboxSkipsV1RepoClonesAndVerifiesDocker(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	fake.Now = func() time.Time { return now }
	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{fake.Name(): fake},
		Now:       func() time.Time { return now },
	}

	// Even if repos are passed in ProvisionOpts, container-only boxes must skip V1 repo clones.
	inst, err := rec.Provision(ctx, f.accountID, "devbox-v2-only", fake.DefaultSpec, devbox.ProvisionOpts{
		Runtime: devbox.RuntimeContainer,
		Pool:    "workers",
		Repos:   []devbox.RepoSpec{{Repo: "example/app"}},
	})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}

	// Queue a V1 paseo run to ensure cloneQueuedRepos never clones V1 repos onto a container-only box.
	f.queueForBox(now.Add(-15 * time.Minute))

	// Host stream connects (Paseo connected=false is fine for container-only), before capacity frame arrives.
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $2, connected = false WHERE name = $1`, inst.HostName, now)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile 1: %v", err)
	}
	state, _, _, _, _, _, _ := f.instanceRow(inst.ID)
	if state != "verifying" {
		t.Fatalf("after stream online without docker capacity: state = %q, want verifying", state)
	}
	// Must NOT enable V1 subbroker lease host for container-only devboxes.
	var brokerHosts int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM broker_lease_hosts WHERE host = $1`, inst.HostName).Scan(&brokerHosts); err != nil {
		t.Fatal(err)
	}
	if brokerHosts != 0 {
		t.Errorf("container-only devbox enabled %d broker_lease_hosts rows, want 0", brokerHosts)
	}

	// Now host reports Docker engine + capacity frame for pool "workers".
	f.exec(`UPDATE hosts SET docker_version = '27.3.1', runtimes = ARRAY['runc'], capacity_at = $2, pool = 'workers', cpus = 16, mem_total = $3, last_seen = $2 WHERE name = $1`,
		inst.HostName, now, int64(64)<<30)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile 2: %v", err)
	}
	state, _, _, _, _, _, _ = f.instanceRow(inst.ID)
	if state != "ready" {
		var lastErr string
		_ = f.d.Owner.QueryRow(ctx, `SELECT last_error FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&lastErr)
		t.Fatalf("after docker capacity reported: state = %q (last_error=%q), want ready", state, lastErr)
	}

	// Another Reconcile with the queued V1 paseo run still waiting: still zero V1 repo clone commands!
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile 3: %v", err)
	}
	var cloneCmds, paseoReadinessCmds int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM commands WHERE host = $1 AND kind = $2`,
		inst.HostName, hostclient.DevboxEnsureRepoKind).Scan(&cloneCmds); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM commands WHERE host = $1 AND kind = $2`,
		inst.HostName, hostclient.DevboxCheckReadinessKind).Scan(&paseoReadinessCmds); err != nil {
		t.Fatal(err)
	}
	if cloneCmds != 0 {
		t.Errorf("container-only devbox received %d devbox_ensure_repo commands, want 0", cloneCmds)
	}
	if paseoReadinessCmds != 0 {
		t.Errorf("container-only devbox received %d Paseo devbox_check_readiness commands, want 0", paseoReadinessCmds)
	}
}

func TestGuardedAutoApprove(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	fake.Now = func() time.Time { return now }
	push := &fakePush{}
	rec, det := newTestDetector(f, fake, push, &now)
	ro := dbtest.Reader(t, f.d, "seed-host")

	// Default is OFF in Go and SQL.
	limits, err := rec.SpendLimits(ctx, f.accountID)
	if err != nil {
		t.Fatal(err)
	}
	if limits.AutoApprove {
		t.Fatal("AutoApprove should default to false")
	}
	var sqlAuto bool
	if err := ro.QueryRow(ctx, `SELECT coalesce(bool_or(auto_approve), false) FROM devbox_spend_limits WHERE account_id = $1`, f.accountID).Scan(&sqlAuto); err != nil {
		t.Fatal(err)
	}
	if sqlAuto {
		t.Fatal("devbox_spend_limits.auto_approve should default to false")
	}

	// Enable guarded auto-approve and check audit + SQL.
	limits, err = rec.SaveAutoApprove(ctx, f.accountID, "owner", true)
	if err != nil {
		t.Fatalf("SaveAutoApprove(true): %v", err)
	}
	if !limits.AutoApprove {
		t.Fatal("limits.AutoApprove = false after enabling")
	}
	if err := ro.QueryRow(ctx, `SELECT auto_approve FROM devbox_spend_limits WHERE account_id = $1`, f.accountID).Scan(&sqlAuto); err != nil || !sqlAuto {
		t.Fatalf("SQL auto_approve = %v (%v), want true", sqlAuto, err)
	}

	// Trigger container pool pressure within spend limits ($50/mo, $2.50/box, max_active=1).
	f.queueContainerRun("default", 2, 8, 0, "", now.Add(-12*time.Minute))
	props, err := det.Detect(ctx)
	if err != nil {
		t.Fatalf("Detect (auto-approve): %v", err)
	}
	det.Wait()
	if len(props) != 1 {
		t.Fatalf("Detect returned %d proposals, want 1", len(props))
	}
	p := props[0]
	if p.Status != "approved" || !p.AutoApproved {
		t.Fatalf("proposal = status %q autoApproved=%v, want approved/true", p.Status, p.AutoApproved)
	}

	// Verify DB proposal, linked instance, audit_events, and devbox_instance_events.
	var decidedBy, devboxID string
	var autoApproved bool
	if err := f.d.Owner.QueryRow(ctx, `SELECT decided_by, auto_approved, coalesce(devbox_id::text, '') FROM devbox_proposals WHERE id = $1`, p.ID).
		Scan(&decidedBy, &autoApproved, &devboxID); err != nil {
		t.Fatal(err)
	}
	if decidedBy != "auto" || !autoApproved || devboxID == "" {
		t.Fatalf("db proposal = decidedBy=%q autoApproved=%v devboxID=%q", decidedBy, autoApproved, devboxID)
	}
	var auditCount, eventCount int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE account_id = $1 AND action = 'devbox_proposal.auto_approve' AND object_id = $2 AND actor_kind = 'server'`,
		f.accountID, p.ID).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 {
		t.Errorf("audit_events count for auto_approve = %d, want 1", auditCount)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM devbox_instance_events WHERE instance_id = $1 AND detail LIKE '%auto-approved%'`,
		devboxID).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Errorf("devbox_instance_events auto-approved count = %d, want 1", eventCount)
	}

	// Guardrail: when remaining monthly budget cannot cover the box's full spend cap ($49 spent of $50,
	// box cap $2.50), Detect must NOT auto-approve even with AutoApprove=true (stays pending for human).
	rec.MaxActiveBoxes = 2
	f.exec(`UPDATE devbox_instances SET accrued_usd = 49.0 WHERE id = $1`, devboxID)
	props2, err := det.Detect(ctx)
	if err != nil {
		t.Fatalf("Detect (insufficient monthly headroom): %v", err)
	}
	if len(props2) != 1 {
		t.Fatalf("expected 1 pending proposal when monthly headroom < spendCap, got %d", len(props2))
	}
	if props2[0].Status != "pending" || props2[0].AutoApproved {
		t.Fatalf("proposal with insufficient monthly headroom was auto-approved: status=%q auto=%v", props2[0].Status, props2[0].AutoApproved)
	}
}

func TestEnrollmentContainerRuntimeWritesHostRunnerEnv(t *testing.T) {
	t.Parallel()
	e, err := devbox.NewEnrollment("https://intelligence.example.com", "tskey-"+"auth-test-notreal")
	if err != nil {
		t.Fatal(err)
	}
	e.RunnerGatewayURL = "https://gateway.example.com:8443"
	e.RunnerGatewayAddrs = "192.0.2.10"
	e.RunnerGatewayProxy = "gateway.example.com:3128"

	files, err := e.Files(devbox.CreateReq{
		HostName: "devbox-20261228-abc123",
		HostKey:  "ibk_testkey",
		Runtime:  devbox.RuntimeContainer,
		Pool:     "workers",
	})
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	var hostEnv string
	for _, f := range files {
		if strings.HasSuffix(f.Path, "/host.env") {
			hostEnv = string(f.Data)
		}
	}
	for _, want := range []string{
		"HOST_RUNNER=on\n",
		"HOST_POOL=workers\n",
		"HOST_RUNNER_NFT=sudo -n nft\n",
		"HOST_RUNNER_GATEWAY_URL=https://gateway.example.com:8443\n",
		"HOST_RUNNER_GATEWAY_ADDRS=192.0.2.10\n",
		"HOST_RUNNER_GATEWAY_PROXY=gateway.example.com:3128\n",
	} {
		if !strings.Contains(hostEnv, want) {
			t.Errorf("host.env missing %q:\n%s", want, hostEnv)
		}
	}

	// Paseo-only boxes must NOT enable HOST_RUNNER.
	paseoFiles, err := e.Files(devbox.CreateReq{
		HostName: "devbox-20261228-def456",
		HostKey:  "ibk_testkey",
		Runtime:  devbox.RuntimePaseo,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range paseoFiles {
		if strings.HasSuffix(f.Path, "/host.env") && strings.Contains(string(f.Data), "HOST_RUNNER=") {
			t.Errorf("paseo-only host.env unexpectedly contains HOST_RUNNER:\n%s", string(f.Data))
		}
	}
}

func TestRobotProviderPassesRuntimeAndPoolToInstaller(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	env := robotEnv()
	env["DEVBOXES_RUNNER_GATEWAY_URL"] = "https://gateway.example.com:8443"
	env["DEVBOXES_RUNNER_GATEWAY_ADDRS"] = "192.0.2.10"
	p, err := devbox.RobotProviderFromEnv(func(k string) string { return env[k] }, box)
	if err != nil {
		t.Fatal(err)
	}
	p.Robot = robot.client()
	p.PollEvery, p.Now, p.Logf = time.Millisecond, func() time.Time { return testNow }, func(string, ...any) {}
	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{p.Name(): p},
		Now:       func() time.Time { return testNow },
	}
	const host = "devbox-20261228-v2pool"
	if _, err := rec.Provision(ctx, f.accountID, host, approved(t, p), devbox.ProvisionOpts{
		Runtime: devbox.RuntimeContainer,
		Pool:    "workers",
	}); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if !strings.Contains(box.installCmd, "--runtime 'container'") || !strings.Contains(box.installCmd, "--pool 'workers'") {
		t.Errorf("installCmd missing runtime/pool flags: %s", box.installCmd)
	}
	hostEnv := string(box.overlay["home/zrl/.config/intelligence/host.env"])
	for _, want := range []string{
		"HOST_RUNNER=on\n",
		"HOST_POOL=workers\n",
		"HOST_RUNNER_GATEWAY_URL=https://gateway.example.com:8443\n",
		"HOST_RUNNER_GATEWAY_ADDRS=192.0.2.10\n",
	} {
		if !strings.Contains(hostEnv, want) {
			t.Errorf("overlay host.env missing %q:\n%s", want, hostEnv)
		}
	}
}
