package devbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

type pushRecord struct {
	AccountID int64
	Msg       webpush.Message
}

type fakePush struct {
	mu   sync.Mutex
	sent []pushRecord
}

func (f *fakePush) SendAccount(_ context.Context, accountID int64, msg webpush.Message) (int, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, pushRecord{AccountID: accountID, Msg: msg})
	return 1, 0, nil
}

func (f *fakePush) records() []pushRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pushRecord(nil), f.sent...)
}

var t0 = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

type fixture struct {
	t         *testing.T
	d         dbtest.DB
	accountID int64
	workflow  string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	d := dbtest.New(t)
	ctx := context.Background()
	f := &fixture{t: t, d: d}
	f.exec(`INSERT INTO hosts (name, last_seen) VALUES ('seed-host', $1)`, t0)
	dbtest.Reader(t, d, "seed-host")
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'seed-host'`).Scan(&f.accountID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES ($1, 'Task', 1, $2, $2) RETURNING id`, f.accountID, t0).Scan(&f.workflow); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		VALUES ($1, 1, $2, '{"trigger":"task"}', $3)`, f.workflow, f.accountID, t0)
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.d.Owner.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *fixture) markReady(hostName string, at time.Time) {
	f.t.Helper()
	f.exec(`UPDATE devbox_instances SET state = 'ready', ready_at = $2, last_active_at = $2 WHERE host_name = $1`, hostName, at)
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $2, connected = true WHERE name = $1`, hostName, at)
}

func (f *fixture) insertRun(hostName, status string, at time.Time) string {
	f.t.Helper()
	var id string
	err := f.d.Owner.QueryRow(context.Background(), `INSERT INTO workflow_runs
		(account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		VALUES ($1, $2, 1, $3, 'Run', 'do work', $4, $5, $5) RETURNING id`,
		f.accountID, f.workflow, hostName, status, at).Scan(&id)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

// allowOnBoxes records that the fixture's workflow works in dir without any login, so its runs there
// may use a burst devbox: dir's origin is slug on GitHub, as seed-host reports it.
func (f *fixture) allowOnBoxes(dir, slug string) {
	f.t.Helper()
	f.exec(`UPDATE hosts SET projects = coalesce((SELECT jsonb_agg(p) FROM jsonb_array_elements(projects) p WHERE p->>'directory' <> $1), '[]')
		|| jsonb_build_array(jsonb_build_object('directory', $1::text, 'name', 'app', 'kind', 'git', 'originUrl', 'https://github.com/' || $2::text))
		WHERE name = 'seed-host'`, dir, slug)
	f.exec(`INSERT INTO devbox_allowed_work (account_id, workflow_id, repository) VALUES ($1, $2, lower($3)) ON CONFLICT DO NOTHING`, f.accountID, f.workflow, slug)
}

// queueForBox inserts a run queued on seed-host since at that a burst devbox may take.
func (f *fixture) queueForBox(at time.Time) string {
	f.t.Helper()
	f.allowOnBoxes("/w/app", "example/app")
	id := f.insertRun("seed-host", workflow.Queued, at)
	f.exec(`UPDATE workflow_runs SET repo = '/w/app', project_selected = true WHERE id = $1`, id)
	return id
}

func (f *fixture) instanceRow(id string) (state, deleteReason, wipeMethod string, wipeVerifiedAt, deletedAt, idleSince *time.Time, accrued float64) {
	f.t.Helper()
	err := f.d.Owner.QueryRow(context.Background(), `SELECT state, delete_reason, wipe_method, wipe_verified_at, deleted_at, idle_since, accrued_usd
		FROM devbox_instances WHERE id = $1`, id).
		Scan(&state, &deleteReason, &wipeMethod, &wipeVerifiedAt, &deletedAt, &idleSince, &accrued)
	if err != nil {
		f.t.Fatal(err)
	}
	return
}

// passes runs two passes, each with its jobs done, as Run does 30 s apart: a job that keeps losing the
// lock to the others, or outlasts its pass's wait on a busy machine, is left for the next one.
func passes(t *testing.T, rec *devbox.Reconciler) {
	t.Helper()
	for range 2 {
		if err := rec.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		rec.WaitJobs()
	}
}

func TestFakeProviderLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }

	spec, err := fp.Quote(ctx, devbox.QuoteRequest{MinRAMGiB: 64, MinCPUs: 6})
	if err != nil {
		t.Fatalf("Quote: %v", err)
	}
	if spec.Provider != "hetzner_auction" || spec.RAMGiB < 64 || spec.HourlyUSD <= 0 {
		t.Fatalf("unexpected spec: %+v", spec)
	}

	ref, err := fp.Create(ctx, devbox.CreateReq{
		DevboxID:      "devbox-1",
		HostName:      "devbox-20261129-a1b2",
		Spec:          spec,
		HardExpiresAt: now.Add(8 * time.Hour),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if ref.ProviderInstanceID == "" || ref.IP == "" {
		t.Fatalf("empty ref: %+v", ref)
	}

	st, err := fp.Status(ctx, ref.ProviderInstanceID)
	if err != nil || st.State != "running" {
		t.Fatalf("Status = %+v, err = %v", st, err)
	}

	active, err := fp.ListActive(ctx)
	if err != nil || len(active) != 1 || active[0].ProviderInstanceID != ref.ProviderInstanceID {
		t.Fatalf("ListActive = %+v, err = %v", active, err)
	}

	wipe, err := fp.Wipe(ctx, ref.ProviderInstanceID)
	if err != nil || wipe.Method != devbox.WipeNVMeCrypto || wipe.VerifiedAt.IsZero() {
		t.Fatalf("Wipe = %+v, err = %v", wipe, err)
	}

	if err := fp.Delete(ctx, ref.ProviderInstanceID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	// Delete must be idempotent.
	if err := fp.Delete(ctx, ref.ProviderInstanceID); err != nil {
		t.Fatalf("second Delete should be idempotent: %v", err)
	}
	active, err = fp.ListActive(ctx)
	if err != nil || len(active) != 0 {
		t.Fatalf("ListActive after Delete = %+v, err = %v", active, err)
	}
}

func TestIdleTeardownAndDraining(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	push := &fakePush{}

	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Push:      push,
		Now:       func() time.Time { return now },
	}

	spec, err := fp.Quote(ctx, devbox.QuoteRequest{MinRAMGiB: 64, MinCPUs: 6})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-idle-1", spec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	f.markReady(inst.HostName, now)

	// Insert an active workflow run -> box stays ready and idle_since stays NULL.
	runID := f.insertRun(inst.HostName, "running", now)
	now = now.Add(30 * time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, _, _, _, _, idleSince, _ := f.instanceRow(inst.ID)
	if state != "ready" || idleSince != nil {
		t.Fatalf("active box should stay ready with nil idle_since; got state=%q idle_since=%v", state, idleSince)
	}

	// Finish the run -> idle clock begins on next tick.
	f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, runID, now)
	now = now.Add(30 * time.Second)
	idleStart := now
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, _, _, _, _, idleSince, _ = f.instanceRow(inst.ID)
	if state != "ready" || idleSince == nil || !idleSince.Equal(idleStart) {
		t.Fatalf("want ready with idle_since=%v; got state=%q idle_since=%v", idleStart, state, idleSince)
	}

	// At idle_since + 55 min (idle_timeout_min - 5 min), box enters draining and hosts.draining = true.
	now = idleStart.Add(55 * time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, _, _, _, _, _, _ = f.instanceRow(inst.ID)
	if state != "draining" {
		t.Fatalf("at 55m idle want state=draining, got %q", state)
	}
	var hostDraining, hostAvailable bool
	var hostAvail string
	if err := f.d.Owner.QueryRow(ctx, `SELECT draining, available, availability FROM host_status WHERE name = $1`, inst.HostName).
		Scan(&hostDraining, &hostAvailable, &hostAvail); err != nil {
		t.Fatal(err)
	}
	if !hostDraining || hostAvailable || hostAvail != "draining" {
		t.Fatalf("host_status want draining=true available=false availability=draining; got %v %v %q", hostDraining, hostAvailable, hostAvail)
	}

	// At idle_since + 60 min (1 h idle), box is wiped, wipe recorded, then deleted.
	now = idleStart.Add(60 * time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, reason, wipeMethod, wipeAt, deletedAt, _, _ := f.instanceRow(inst.ID)
	if state != "deleted" || reason != "idle" {
		t.Fatalf("want deleted/idle, got %q/%q", state, reason)
	}
	if wipeMethod != devbox.WipeNVMeCrypto || wipeAt == nil || deletedAt == nil {
		t.Fatalf("want wipe recorded before delete; method=%q wipeAt=%v deletedAt=%v", wipeMethod, wipeAt, deletedAt)
	}
	// Verify Wipe happened strictly before Delete at the provider.
	events := fp.Events()
	wipeIdx, delIdx := -1, -1
	for i, ev := range events {
		if ev.ProviderID == inst.ProviderInstanceID && ev.Op == "wipe" && wipeIdx == -1 {
			wipeIdx = i
		}
		if ev.ProviderID == inst.ProviderInstanceID && ev.Op == "delete" && delIdx == -1 {
			delIdx = i
		}
	}
	if wipeIdx == -1 || delIdx == -1 || wipeIdx >= delIdx {
		t.Fatalf("want wipe before delete, got events: %+v", events)
	}
	// Host key revoked on teardown.
	var keyCount int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM host_keys WHERE host = $1`, inst.HostName).Scan(&keyCount); err != nil {
		t.Fatal(err)
	}
	if keyCount != 0 {
		t.Fatalf("expected host_keys revoked on teardown, found %d", keyCount)
	}
	// The host's history says who made and ended its key: rows a removed host leaves behind.
	var history []string
	if err := f.d.Owner.QueryRow(ctx, `SELECT array_agg(action || ' by ' || actor_kind || coalesce(' because ' || (summary->>'reason'), '') ORDER BY id)
		FROM audit_events WHERE object_type = 'host_key' AND object_id = $1 AND account_id = $2`, inst.HostName, f.accountID).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if want := []string{"host_key.create by server", "host_key.revoke by server because devbox_deleted"}; !slices.Equal(history, want) {
		t.Fatalf("audited host key history = %q, want %q", history, want)
	}
	// Its host is archived once, however often the box is looked at again.
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT array_agg(action || ' by ' || actor_kind || ' because ' || (summary->>'reason'))
		FROM audit_events WHERE action = 'host.archive' AND object_id = $1 AND account_id = $2`, inst.HostName, f.accountID).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if want := []string{"host.archive by server because devbox_deleted"}; !slices.Equal(history, want) {
		t.Fatalf("audited archiving = %q, want %q", history, want)
	}
}

func TestHardLifetimeCapUnconditional(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	push := &fakePush{}

	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Runs:      workflow.NewEngine(f.d.Owner, func() time.Time { return now }),
		Push:      push,
		Now:       func() time.Time { return now },
	}

	spec := devbox.Spec{
		Provider:   "hetzner_auction",
		ProductID:  "auc-64",
		Location:   "fsn1",
		CPUs:       6,
		RAMGiB:     64,
		DiskGB:     1024,
		HourlyUSD:  0.18, // 8h = $1.44 < $2.50 spend cap, so 8h hard lifetime governs
		MonthlyUSD: 111.0,
	}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-hard-1", spec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	f.markReady(inst.HostName, now)
	runID := f.insertRun(inst.HostName, "running", now)
	f.exec(`UPDATE workflow_runs SET orchestrator_id = 'orch-hard-1', pending_command = gen_random_uuid(), queue_reason = 'stale' WHERE id = $1`, runID)
	queuedRunID := f.insertRun(inst.HostName, "queued", now)

	// Teardown starts one wipe budget (120 s) before the 8 h cap, at 7h58m; the warning comes 15
	// minutes before that, at 7h43m, and not a tick earlier.
	now = t0.Add(7*time.Hour + 42*time.Minute + 30*time.Second)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := push.records(); len(got) != 0 {
		t.Fatalf("warning before 7h43m: %+v", got)
	}
	now = t0.Add(7*time.Hour + 43*time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := push.records(); len(got) != 1 || !strings.Contains(got[0].Msg.Body, "hard cap in 15 min") {
		t.Fatalf("want 1 hard cap warning push saying 15 min, got %+v", got)
	}
	if got := push.records()[0].Msg.URL; got != "/hosts#devboxes" {
		t.Errorf("hard cap warning opens %q, want the Devboxes section", got)
	}
	// Next 30s tick must not duplicate the warning.
	now = now.Add(30 * time.Second)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := push.records(); len(got) != 1 {
		t.Fatalf("warning should not repeat; got %d pushes", len(got))
	}

	// At 8h, unconditionally tear down even though the workflow run is still running.
	now = t0.Add(8 * time.Hour)
	passes(t, rec)
	state, reason, wipeMethod, wipeAt, _, _, _ := f.instanceRow(inst.ID)
	if state != "deleted" || reason != "hard_lifetime" || wipeMethod == "" || wipeAt == nil {
		t.Fatalf("want deleted/hard_lifetime with wipe; got state=%q reason=%q wipe=%q/%v", state, reason, wipeMethod, wipeAt)
	}

	// Active V1 run was evacuated back to its home host (seed-host) rather than canceled:
	// status=queued, pending_command cleared, moved event recorded, cancel_agent queued (no branch).
	var runHost, runStatus, queueReason string
	var pendingCmd *string
	var finishedAt *time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT host, status, pending_command, queue_reason, finished_at FROM workflow_runs WHERE id = $1`, runID).
		Scan(&runHost, &runStatus, &pendingCmd, &queueReason, &finishedAt); err != nil {
		t.Fatal(err)
	}
	if runHost != "seed-host" || runStatus != workflow.Queued || pendingCmd != nil || queueReason != "" || finishedAt != nil {
		t.Fatalf("want active run evacuated to seed-host as queued; got host=%q status=%q pendingCmd=%v queueReason=%q finishedAt=%v",
			runHost, runStatus, pendingCmd, queueReason, finishedAt)
	}
	var eventKind, eventText string
	if err := f.d.Owner.QueryRow(ctx, `SELECT kind, text FROM workflow_run_events WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, runID).
		Scan(&eventKind, &eventText); err != nil {
		t.Fatalf("expected moved event on workflow_run_events: %v", err)
	}
	if eventKind != "moved" || !strings.Contains(eventText, "hard lifetime/spend cap") {
		t.Fatalf("want moved event with cap reason, got kind=%q text=%q", eventKind, eventText)
	}
	var cancelCmds int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM commands WHERE host = $1 AND kind = 'cancel_agent'`, inst.HostName).Scan(&cancelCmds); err != nil {
		t.Fatal(err)
	}
	if cancelCmds != 1 {
		t.Fatalf("want 1 cancel_agent command queued for orchestrator without branch, got %d", cancelCmds)
	}

	// A queued run that never started on this host must NOT be wrongly ended.
	var queuedStatus string
	if err := f.d.Owner.QueryRow(ctx, `SELECT status FROM workflow_runs WHERE id = $1`, queuedRunID).Scan(&queuedStatus); err != nil {
		t.Fatal(err)
	}
	if queuedStatus != "queued" {
		t.Fatalf("queued run should stay queued, got %q", queuedStatus)
	}
}

func TestPerBoxSpendCap(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }

	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Runs:      workflow.NewEngine(f.d.Owner, func() time.Time { return now }),
		Now:       func() time.Time { return now },
	}

	// Refuses a box whose single-hour price exceeds the $2.50/box spend cap.
	tooExpensive := devbox.Spec{Provider: "hetzner_auction", ProductID: "gpu-huge", HourlyUSD: 3.00}
	if _, err := rec.Provision(ctx, f.accountID, "devbox-too-expensive", tooExpensive, devbox.ProvisionOpts{}); !errors.Is(err, devbox.ErrBoxSpendCapExceeded) {
		t.Fatalf("want ErrBoxSpendCapExceeded, got %v", err)
	}

	// $0.50/h with $2.50 cap -> hard_expires_at = created_at + 5h (shorter than 8h lifetime).
	spec := devbox.Spec{Provider: "hetzner_auction", ProductID: "auc-128", HourlyUSD: 0.50, MonthlyUSD: 300}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-spend-1", spec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if !inst.HardExpiresAt.Equal(t0.Add(5 * time.Hour)) {
		t.Fatalf("HardExpiresAt = %v, want %v", inst.HardExpiresAt, t0.Add(5*time.Hour))
	}
	f.markReady(inst.HostName, now)
	runID := f.insertRun(inst.HostName, "running", now)
	f.exec(`UPDATE workflow_runs SET pending_command = gen_random_uuid() WHERE id = $1`, runID)
	queuedRunID := f.insertRun(inst.HostName, "queued", now)

	// At 4h 30m (5 billed hours = $2.50), spend cap is hit -> unconditional teardown with delete_reason='spend_cap'.
	now = t0.Add(4*time.Hour + 30*time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, reason, wipeMethod, wipeAt, _, _, accrued := f.instanceRow(inst.ID)
	if state != "deleted" || reason != "spend_cap" || wipeMethod == "" || wipeAt == nil {
		t.Fatalf("want deleted/spend_cap with wipe; got state=%q reason=%q wipe=%q/%v accrued=%.2f", state, reason, wipeMethod, wipeAt, accrued)
	}
	if accrued != 2.50 {
		t.Fatalf("accrued = %.2f, want 2.50", accrued)
	}

	// Started V1 run evacuated to its home host (seed-host); queued run stayed queued.
	var runHost, runStatus string
	var pendingCmd *string
	if err := f.d.Owner.QueryRow(ctx, `SELECT host, status, pending_command FROM workflow_runs WHERE id = $1`, runID).Scan(&runHost, &runStatus, &pendingCmd); err != nil {
		t.Fatal(err)
	}
	if runHost != "seed-host" || runStatus != workflow.Queued || pendingCmd != nil {
		t.Fatalf("want started run evacuated to seed-host as queued with nil pending_command; got host=%q status=%q pendingCmd=%v", runHost, runStatus, pendingCmd)
	}
	var events int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'moved'`, runID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("want 1 moved event for spend-cap run, got %d", events)
	}
	var queuedStatus string
	if err := f.d.Owner.QueryRow(ctx, `SELECT status FROM workflow_runs WHERE id = $1`, queuedRunID).Scan(&queuedStatus); err != nil {
		t.Fatal(err)
	}
	if queuedStatus != "queued" {
		t.Fatalf("queued run should stay queued, got %q", queuedStatus)
	}
}

func TestMonthlyBudgetCeilingAndWebPushAlerts(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	push := &fakePush{}

	rec := &devbox.Reconciler{
		DB:               f.d.Owner,
		Providers:        map[string]devbox.Provider{"hetzner_auction": fp},
		Push:             push,
		MonthlyBudgetUSD: 50.0,
		Now:              func() time.Time { return now },
	}

	// Historical spend from previous month ($45) must not count toward this month.
	prevMonth := t0.AddDate(0, -1, 0)
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, provider_instance_id, hourly_usd, state, created_at, hard_expires_at, accrued_usd, deleted_at, delete_reason)
		VALUES ($1, 'devbox-last-month', 'hetzner_auction', 'old-1', 1.0, 'deleted', $2, $3, 45.0, $3, 'idle')`,
		f.accountID, prevMonth, prevMonth.Add(8*time.Hour))

	// Seed $25.00 spend this month -> 50% threshold.
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, provider_instance_id, hourly_usd, state, created_at, hard_expires_at, accrued_usd, deleted_at, delete_reason)
		VALUES ($1, 'devbox-m-50', 'hetzner_auction', 'm-50', 1.0, 'deleted', $2, $3, 25.0, $3, 'idle')`,
		f.accountID, t0.Add(-2*time.Hour), t0.Add(-time.Hour))
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	recs := push.records()
	if len(recs) != 1 || !strings.Contains(recs[0].Msg.Title, "50%") {
		t.Fatalf("want 50%% budget alert, got %+v", recs)
	}
	if recs[0].Msg.URL != "/hosts#devboxes" {
		t.Errorf("budget alert opens %q, want the Devboxes section", recs[0].Msg.URL)
	}

	// Restart reconciler and tick again -> 50% alert must NOT duplicate.
	rec2 := &devbox.Reconciler{
		DB:               f.d.Owner,
		Providers:        map[string]devbox.Provider{"hetzner_auction": fp},
		Push:             push,
		MonthlyBudgetUSD: 50.0,
		Now:              func() time.Time { return now },
	}
	if err := rec2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if len(push.records()) != 1 {
		t.Fatalf("50%% alert duplicated across restart: %+v", push.records())
	}

	// Add $15.00 more (total $40.00 = 80%) -> 80% alert fires.
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, provider_instance_id, hourly_usd, state, created_at, hard_expires_at, accrued_usd, deleted_at, delete_reason)
		VALUES ($1, 'devbox-m-80', 'hetzner_auction', 'm-80', 1.0, 'deleted', $2, $3, 15.0, $3, 'idle')`,
		f.accountID, t0.Add(-2*time.Hour), t0.Add(-time.Hour))
	if err := rec2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	recs = push.records()
	if len(recs) != 2 || !strings.Contains(recs[1].Msg.Title, "80%") {
		t.Fatalf("want 80%% budget alert, got %+v", recs)
	}

	// Still under ceiling: Provision is allowed.
	spec := devbox.Spec{Provider: "hetzner_auction", ProductID: "auc-64", HourlyUSD: 0.20}
	if err := rec2.CheckBudget(ctx, f.accountID, now); err != nil {
		t.Fatalf("expected budget headroom at $40/$50, got %v", err)
	}

	// Add $10.00 more (total $50.00 = 100%) -> 100% alert fires and new boxes are refused.
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, provider_instance_id, hourly_usd, state, created_at, hard_expires_at, accrued_usd, deleted_at, delete_reason)
		VALUES ($1, 'devbox-m-100', 'hetzner_auction', 'm-100', 1.0, 'deleted', $2, $3, 10.0, $3, 'idle')`,
		f.accountID, t0.Add(-2*time.Hour), t0.Add(-time.Hour))
	if err := rec2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	recs = push.records()
	if len(recs) != 3 || !strings.Contains(recs[2].Msg.Title, "100%") {
		t.Fatalf("want 100%% budget alert, got %+v", recs)
	}

	// Refuses new box at ceiling and never calls Provider.Create.
	beforeEvents := len(fp.Events())
	if _, err := rec2.Provision(ctx, f.accountID, "devbox-over-budget", spec, devbox.ProvisionOpts{}); !errors.Is(err, devbox.ErrMonthlyBudgetExceeded) {
		t.Fatalf("want ErrMonthlyBudgetExceeded at $50/$50, got %v", err)
	}
	if len(fp.Events()) != beforeEvents {
		t.Fatalf("Provider.Create should not be called when monthly budget is exceeded")
	}
}

func TestRestartMidTeardown(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }

	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Now:       func() time.Time { return now },
	}

	spec := devbox.Spec{Provider: "hetzner_auction", ProductID: "auc-64", HourlyUSD: 0.18}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-restart-1", spec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	f.markReady(inst.HostName, now)

	// Make Wipe fail first during an idle teardown (before hard cap and within 120s wipe budget) -> Delete must NOT be called.
	fp.SetWipeHook(func(id string) (devbox.WipeResult, error) {
		return devbox.WipeResult{}, errors.New("rescue ssh unreachable")
	})
	now = t0.Add(time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	now = t0.Add(61 * time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, _, wipeMethod, wipeAt, _, _, _ := f.instanceRow(inst.ID)
	if state != "wiping" || wipeMethod != "" || wipeAt != nil {
		t.Fatalf("while wipe fails, want state=wiping and no wipe recorded; got state=%q wipe=%q/%v", state, wipeMethod, wipeAt)
	}
	if fp.DeleteCount(inst.ProviderInstanceID) != 0 {
		t.Fatalf("Delete must not be called before Wipe succeeds")
	}

	// Simulate server restart: Wipe now succeeds, but Delete fails (crash mid-teardown!).
	fp.SetWipeHook(nil)
	fp.SetDeleteHook(func(id string) error {
		return errors.New("provider 503 during cancel")
	})
	recAfterRestart1 := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Now:       func() time.Time { return now },
	}
	now = now.Add(30 * time.Second)
	if err := recAfterRestart1.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, _, wipeMethod, wipeAt, deletedAt, _, _ := f.instanceRow(inst.ID)
	if state != "deleting" || wipeMethod != devbox.WipeNVMeCrypto || wipeAt == nil || deletedAt != nil {
		t.Fatalf("after wipe succeeded and delete failed, want state=deleting with wipe persisted; got state=%q wipe=%q/%v deletedAt=%v",
			state, wipeMethod, wipeAt, deletedAt)
	}
	wipesBefore := fp.WipeCount(inst.ProviderInstanceID)
	if wipesBefore != 1 {
		t.Fatalf("want 1 successful wipe, got %d", wipesBefore)
	}

	// Simulate second server restart: Delete now succeeds; Wipe must NOT be called again.
	fp.SetDeleteHook(nil)
	recAfterRestart2 := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Now:       func() time.Time { return now },
	}
	now = now.Add(30 * time.Second)
	if err := recAfterRestart2.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, _, wipeMethod2, wipeAt2, deletedAt2, _, _ := f.instanceRow(inst.ID)
	if state != "deleted" || deletedAt2 == nil || wipeMethod2 != wipeMethod || !wipeAt2.Equal(*wipeAt) {
		t.Fatalf("want deleted with preserved wipe; got state=%q wipe=%q/%v deletedAt=%v", state, wipeMethod2, wipeAt2, deletedAt2)
	}
	if got := fp.WipeCount(inst.ProviderInstanceID); got != wipesBefore {
		t.Fatalf("Wipe should not re-run after restart in state=deleting; got %d wipes, want %d", got, wipesBefore)
	}
	active, _ := fp.ListActive(ctx)
	if len(active) != 0 {
		t.Fatalf("provider should have 0 active instances, got %+v", active)
	}
}

func TestOrphanSweep(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	push := &fakePush{}

	rec := &devbox.Reconciler{
		DB:             f.d.Owner,
		Providers:      map[string]devbox.Provider{"hetzner_auction": fp},
		Push:           push,
		AlertAccountID: f.accountID,
		Now:            func() time.Time { return now },
	}

	// 1) Managed orphan with NO DB row.
	fp.InjectOrphan(devbox.ProviderInstance{
		ProviderInstanceID: "orphan-no-row",
		HostName:           "devbox-ghost-1",
		IP:                 "192.0.2.10",
		CreatedAt:          t0.Add(-20 * time.Minute),
		Managed:            true,
	})
	// 2) Managed orphan whose DB row is already deleted.
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, provider_instance_id, hourly_usd, state, created_at, hard_expires_at, deleted_at, delete_reason)
		VALUES ($1, 'devbox-already-deleted', 'hetzner_auction', 'orphan-deleted-row', 0.18, 'deleted', $2, $3, $4, 'idle')`,
		f.accountID, t0.Add(-2*time.Hour), t0.Add(6*time.Hour), t0.Add(-1*time.Hour))
	fp.InjectOrphan(devbox.ProviderInstance{
		ProviderInstanceID: "orphan-deleted-row",
		HostName:           "devbox-already-deleted",
		IP:                 "192.0.2.11",
		CreatedAt:          t0.Add(-2 * time.Hour),
		Managed:            true,
	})
	// 3) Managed instance stuck in bootstrapping past hard_expires_at + 10 min (not yet past
	// the 45m provisioning timeout, so only the orphan sweep catches it) when Wipe fails:
	// orphan sweep must still cancel it with crypto_erase_only so billing never leaks.
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, provider_instance_id, hourly_usd, state, created_at, hard_expires_at)
		VALUES ($1, 'devbox-past-hard', 'hetzner_auction', 'orphan-past-hard', 0.18, 'bootstrapping', $2, $3)`,
		f.accountID, t0.Add(-5*time.Minute), t0.Add(-15*time.Minute))
	fp.InjectOrphan(devbox.ProviderInstance{
		ProviderInstanceID: "orphan-past-hard",
		HostName:           "devbox-past-hard",
		IP:                 "192.0.2.12",
		CreatedAt:          t0.Add(-9 * time.Hour),
		Managed:            true,
	})
	fp.SetWipeHook(func(id string) (devbox.WipeResult, error) {
		if id == "orphan-past-hard" {
			return devbox.WipeResult{}, errors.New("rescue unreachable")
		}
		return devbox.WipeResult{Method: devbox.WipeNVMeCrypto, VerifiedAt: now}, nil
	})
	// 4) Unmanaged server (e.g. gpubox) -> MUST NOT be touched!
	fp.InjectOrphan(devbox.ProviderInstance{
		ProviderInstanceID: "unmanaged-gpubox",
		HostName:           "gpubox",
		IP:                 "192.0.2.99",
		CreatedAt:          t0.Add(-24 * time.Hour),
		Managed:            false,
	})
	// 5) Provisioning timeout (>45 min for auction) -> auto-canceled and deleted.
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, provider_instance_id, hourly_usd, state, created_at, hard_expires_at)
		VALUES ($1, 'devbox-stuck-prov', 'hetzner_auction', 'stuck-prov-1', 0.18, 'provisioning', $2, $3)`,
		f.accountID, t0.Add(-50*time.Minute), t0.Add(8*time.Hour))
	fp.InjectOrphan(devbox.ProviderInstance{
		ProviderInstanceID: "stuck-prov-1",
		HostName:           "devbox-stuck-prov",
		IP:                 "192.0.2.13",
		CreatedAt:          t0.Add(-50 * time.Minute),
		Managed:            true,
	})

	passes(t, rec)

	active, err := fp.ListActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].ProviderInstanceID != "unmanaged-gpubox" {
		t.Fatalf("only unmanaged server should remain active; got %+v", active)
	}

	// Verify orphan-past-hard was force-deleted with delete_reason='orphan' and crypto_erase_only fallback.
	var pastState, pastReason, pastWipe string
	if err := f.d.Owner.QueryRow(ctx, `SELECT state, delete_reason, wipe_method FROM devbox_instances WHERE host_name = 'devbox-past-hard'`).
		Scan(&pastState, &pastReason, &pastWipe); err != nil {
		t.Fatal(err)
	}
	if pastState != "deleted" || pastReason != "orphan" || pastWipe != devbox.WipeCryptoEraseOnly {
		t.Fatalf("want orphan-past-hard deleted/orphan/crypto_erase_only, got %q/%q/%q", pastState, pastReason, pastWipe)
	}

	// Verify stuck-prov-1 was marked deleted with delete_reason='provision_failed'.
	var stuckState, stuckReason string
	if err := f.d.Owner.QueryRow(ctx, `SELECT state, delete_reason FROM devbox_instances WHERE host_name = 'devbox-stuck-prov'`).
		Scan(&stuckState, &stuckReason); err != nil {
		t.Fatal(err)
	}
	if stuckState != "deleted" || stuckReason != "provision_failed" {
		t.Fatalf("want stuck-prov deleted/provision_failed, got %q/%q", stuckState, stuckReason)
	}

	// Verify Web Push alerts were sent for swept orphans.
	if got := push.records(); len(got) == 0 {
		t.Fatalf("expected Web Push alerts for orphan sweep, got none")
	}

	// Verify 10 min cadence: injecting a new orphan 1 min later does NOT sweep until 10 min pass.
	fp.InjectOrphan(devbox.ProviderInstance{
		ProviderInstanceID: "orphan-later",
		HostName:           "devbox-ghost-2",
		IP:                 "192.0.2.14",
		CreatedAt:          now,
		Managed:            true,
	})
	now = now.Add(5 * time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	active, _ = fp.ListActive(ctx)
	if len(active) != 2 {
		t.Fatalf("orphan should wait for 10m sweep interval; active=%+v", active)
	}
	now = now.Add(5 * time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	active, _ = fp.ListActive(ctx)
	if len(active) != 1 || active[0].ProviderInstanceID != "unmanaged-gpubox" {
		t.Fatalf("after 10m interval orphan should be swept; active=%+v", active)
	}
}

// A sweep's job that finds the lock taken, by another server's tick or another box's teardown, waits
// for it. Giving up would leave the server on, and billed, until the next sweep 10 minutes later.
func TestOrphanSweepWaitsForTheLock(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"deleted", "ready"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			ctx := t.Context()
			fp := devbox.NewFakeProvider("hetzner_auction")
			fp.Now = func() time.Time { return t0 }
			rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": fp}, AlertAccountID: f.accountID, Now: fp.Now}
			var orphanID string
			if err := f.d.Owner.QueryRow(ctx, `INSERT INTO devbox_instances (account_id, host_name, provider, provider_instance_id, hourly_usd, state, created_at, ready_at, hard_expires_at)
				VALUES ($1, 'devbox-orphan', 'hetzner_auction', 'orphan', 0.18, $2, $3, $3, $4) RETURNING id::text`, f.accountID, state, t0.Add(-9*time.Hour), t0.Add(-time.Hour)).Scan(&orphanID); err != nil {
				t.Fatal(err)
			}
			fp.InjectOrphan(devbox.ProviderInstance{ProviderInstanceID: "orphan", HostName: "devbox-orphan", IP: "192.0.2.21", CreatedAt: t0.Add(-9 * time.Hour), Managed: true})

			// The box lock is taken while the server is wiped, before the job records that.
			other, err := f.d.Owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = other.Rollback(context.WithoutCancel(ctx)) }()
			fp.SetWipeHook(func(string) (devbox.WipeResult, error) {
				_, err := other.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, devbox.BoxLockKey(orphanID))
				return devbox.WipeResult{Method: devbox.WipeNVMeCrypto, VerifiedAt: t0}, err
			})
			swept := make(chan error, 1)
			go func() {
				err := rec.SweepOrphansNow(ctx)
				rec.WaitJobs()
				swept <- err
			}()
			for waiting := 0; waiting == 0; time.Sleep(5 * time.Millisecond) {
				select {
				case err := <-swept:
					active, _ := fp.ListActive(ctx)
					t.Fatalf("the sweep ended (%v) while the lock was held, and left %+v", err, active)
				default:
				}
				if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event = 'advisory'`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
			}
			if active, _ := fp.ListActive(ctx); len(active) != 1 {
				t.Fatalf("the server was cancelled before its wipe was recorded; active %+v", active)
			}
			if err := other.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-swept; err != nil {
				t.Fatal(err)
			}
			if active, _ := fp.ListActive(ctx); len(active) != 0 {
				t.Errorf("still active: %+v", active)
			}
			var got, method string
			if err := f.d.Owner.QueryRow(ctx, `SELECT state, wipe_method FROM devbox_instances WHERE host_name = 'devbox-orphan'`).Scan(&got, &method); err != nil || got != "deleted" || method != devbox.WipeNVMeCrypto {
				t.Errorf("the row is %s, wiped by %q (%v)", got, method, err)
			}
		})
	}
}

func TestAdvisoryLockPreventsConcurrentReconcile(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }

	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Now:       func() time.Time { return now },
	}

	// Hold the orphan-sweep advisory lock in another transaction.
	tx, err := f.d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, devbox.OrphanSweepLockKey).Scan(&locked); err != nil || !locked {
		t.Fatalf("failed to acquire lock in test: locked=%v err=%v", locked, err)
	}

	fp.InjectOrphan(devbox.ProviderInstance{
		ProviderInstanceID: "orphan-locked",
		HostName:           "devbox-locked",
		IP:                 "192.0.2.20",
		CreatedAt:          t0,
		Managed:            true,
	})

	if err := rec.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile under held lock should return nil, got %v", err)
	}
	active, _ := fp.ListActive(ctx)
	if len(active) != 1 {
		t.Fatalf("Reconcile should have skipped work while lock was held; active=%+v", active)
	}
}

func TestAccountIsolationRLS(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := context.Background()

	for _, h := range []string{"ann-box", "bob-box"} {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen) VALUES ($1, $2)`, h, t0); err != nil {
			t.Fatal(err)
		}
	}
	annRO := dbtest.Reader(t, d, "ann-box")
	bobRO := dbtest.Reader(t, d, "bob-box")

	var annID, bobID int64
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'ann-box'`).Scan(&annID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'bob-box'`).Scan(&bobID); err != nil {
		t.Fatal(err)
	}

	for _, pair := range []struct {
		id   int64
		host string
	}{{annID, "devbox-ann"}, {bobID, "devbox-bob"}} {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO devbox_proposals (account_id, provider, hourly_usd, expires_at)
			VALUES ($1, 'hetzner_auction', 0.18, $2)`, pair.id, t0.Add(30*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, `INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, hard_expires_at)
			VALUES ($1, $2, 'hetzner_auction', 0.18, $3)`, pair.id, pair.host, t0.Add(8*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, `INSERT INTO devbox_budget_alerts (account_id, month, threshold_pct, spent_usd, ceiling_usd)
			VALUES ($1, '2026-11', 50, 25.0, 50.0)`, pair.id); err != nil {
			t.Fatal(err)
		}
	}

	for _, table := range []string{"devbox_proposals", "devbox_instances", "devbox_budget_alerts"} {
		var annCount, bobCount int
		if err := annRO.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&annCount); err != nil {
			t.Fatalf("ann read %s: %v", table, err)
		}
		if err := bobRO.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&bobCount); err != nil {
			t.Fatalf("bob read %s: %v", table, err)
		}
		if annCount != 1 || bobCount != 1 {
			t.Fatalf("%s RLS failed: ann=%d bob=%d, want 1 each", table, annCount, bobCount)
		}
	}
}

func TestFailingWipeRespectsSpendCapAndHardCap(t *testing.T) {
	t.Parallel()
	t.Run("spend_cap", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		ctx := context.Background()
		now := t0
		fp := devbox.NewFakeProvider("hetzner_auction")
		fp.Now = func() time.Time { return now }
		rec := &devbox.Reconciler{
			DB:        f.d.Owner,
			Providers: map[string]devbox.Provider{"hetzner_auction": fp},
			Now:       func() time.Time { return now },
		}
		inst, err := rec.Provision(ctx, f.accountID, "devbox-wipefail-spend", devbox.Spec{Provider: "hetzner_auction", HourlyUSD: 0.50}, devbox.ProvisionOpts{})
		if err != nil {
			t.Fatal(err)
		}
		f.markReady(inst.HostName, now)
		f.insertRun(inst.HostName, "running", now)
		fp.SetWipeHook(func(string) (devbox.WipeResult, error) {
			return devbox.WipeResult{}, context.DeadlineExceeded
		})

		var deletedAt time.Time
		for now = t0.Add(4*time.Hour + time.Minute); now.Before(t0.Add(6 * time.Hour)); now = now.Add(30 * time.Second) {
			if err := rec.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			if fp.DeleteCount(inst.ProviderInstanceID) > 0 && deletedAt.IsZero() {
				deletedAt = now
				// Once deleted, the 30s steps change nothing; one pass at the old loop's last step
				// (+5h59m30s) still shows that nothing accrues after the delete.
				now = t0.Add(6*time.Hour - 30*time.Second)
				if err := rec.Reconcile(ctx); err != nil {
					t.Fatal(err)
				}
				break
			}
		}
		state, reason, wipeMethod, wipeAt, _, _, accrued := f.instanceRow(inst.ID)
		if state != "deleted" || reason != "spend_cap" || wipeMethod != devbox.WipeCryptoEraseOnly || wipeAt == nil {
			t.Fatalf("want deleted/spend_cap/crypto_erase_only; got state=%q reason=%q wipe=%q/%v", state, reason, wipeMethod, wipeAt)
		}
		if accrued > 2.50 {
			t.Fatalf("accrued $%.2f exceeded $2.50 cap (deleted at +%v)", accrued, deletedAt.Sub(t0))
		}
		if deletedAt.Sub(t0) > 4*time.Hour+4*time.Minute {
			t.Fatalf("expected crypto_erase_only fallback within 120s wipe budget, deleted at +%v", deletedAt.Sub(t0))
		}
	})

	t.Run("hard_cap", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		ctx := context.Background()
		now := t0
		fp := devbox.NewFakeProvider("hetzner_auction")
		fp.Now = func() time.Time { return now }
		rec := &devbox.Reconciler{
			DB:        f.d.Owner,
			Providers: map[string]devbox.Provider{"hetzner_auction": fp},
			Now:       func() time.Time { return now },
		}
		inst, err := rec.Provision(ctx, f.accountID, "devbox-wipefail-hard", devbox.Spec{Provider: "hetzner_auction", HourlyUSD: 0.18}, devbox.ProvisionOpts{})
		if err != nil {
			t.Fatal(err)
		}
		f.markReady(inst.HostName, now)
		f.insertRun(inst.HostName, "running", now)
		fp.SetWipeHook(func(string) (devbox.WipeResult, error) {
			return devbox.WipeResult{}, context.DeadlineExceeded
		})

		now = t0.Add(8 * time.Hour)
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		state, reason, wipeMethod, wipeAt, deletedAt, _, _ := f.instanceRow(inst.ID)
		if state != "deleted" || reason != "hard_lifetime" || wipeMethod != devbox.WipeCryptoEraseOnly || wipeAt == nil || deletedAt == nil {
			t.Fatalf("at 8h hard cap with failing wipe, want immediate crypto_erase_only delete; got state=%q reason=%q wipe=%q/%v deletedAt=%v",
				state, reason, wipeMethod, wipeAt, deletedAt)
		}
		if !deletedAt.Equal(t0.Add(8 * time.Hour)) {
			t.Fatalf("deletedAt = %v, want exact hard_expires_at %v", deletedAt, t0.Add(8*time.Hour))
		}
	})
}

func TestDeleteNeverRunsWithoutCommittedWipeRecord(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Now:       func() time.Time { return now },
	}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-concurrent-1", devbox.Spec{Provider: "hetzner_auction", HourlyUSD: 0.18}, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	f.markReady(inst.HostName, now)

	var holder pgx.Tx
	fp.SetWipeHook(func(id string) (devbox.WipeResult, error) {
		tx, err := f.d.Owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, devbox.BoxLockKey(inst.ID)); err != nil {
			t.Fatal(err)
		}
		holder = tx
		return devbox.WipeResult{Method: devbox.WipeNVMeCrypto, VerifiedAt: now}, nil
	})
	var wipeMethodAtDelete string
	var wipeAtDelete *time.Time
	fp.SetDeleteHook(func(id string) error {
		_ = f.d.Owner.QueryRow(ctx, `SELECT wipe_method, wipe_verified_at FROM devbox_instances WHERE id = $1`, inst.ID).
			Scan(&wipeMethodAtDelete, &wipeAtDelete)
		return nil
	})

	// The hard-cap teardown starts one wipe budget (120 s here) before the cap.
	now = t0.Add(8*time.Hour - time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if holder != nil {
		_ = holder.Rollback(ctx)
	}
	if fp.DeleteCount(inst.ProviderInstanceID) != 0 {
		t.Fatalf("Provider.Delete ran while lock was held and wipe record was not committed (at Delete: wipe_method=%q wipe_verified_at=%v)",
			wipeMethodAtDelete, wipeAtDelete)
	}

	// Next tick after lock is released: wipe commits first, then Delete sees committed wipe record.
	fp.SetWipeHook(nil)
	now = now.Add(30 * time.Second)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if fp.DeleteCount(inst.ProviderInstanceID) != 1 || wipeMethodAtDelete != devbox.WipeNVMeCrypto || wipeAtDelete == nil {
		t.Fatalf("want Delete to run after wipe committed; deletes=%d wipeAtDelete=%q/%v",
			fp.DeleteCount(inst.ProviderInstanceID), wipeMethodAtDelete, wipeAtDelete)
	}
	state, _, wm, wa, _, _, _ := f.instanceRow(inst.ID)
	if state != "deleted" || wm != devbox.WipeNVMeCrypto || wa == nil {
		t.Fatalf("want deleted with wipe recorded; got state=%q wipe=%q/%v", state, wm, wa)
	}
}

func TestProvisionPassesTheSpendCapAndHardExpiryToCreate(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	fp := devbox.NewFakeProvider("hetzner_auction")
	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Now:       func() time.Time { return t0 },
	}
	spec, err := fp.Quote(ctx, devbox.QuoteRequest{MinRAMGiB: 64, MinCPUs: 6})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-cap-pass-1", spec, devbox.ProvisionOpts{SpendCapUSD: 1.25})
	if err != nil {
		t.Fatal(err)
	}
	reqs := fp.CreateReqs()
	if len(reqs) != 1 || reqs[0].SpendCapUSD != 1.25 || !reqs[0].HardExpiresAt.Equal(inst.HardExpiresAt) ||
		reqs[0].DevboxID != inst.ID || reqs[0].HostName != "devbox-cap-pass-1" {
		t.Errorf("create requests = %+v (instance %+v)", reqs, inst)
	}
}

// A Robot Create takes minutes. While it installs, the orphan sweep must neither wipe nor cancel
// the server it ordered: Provision records the server as soon as the order is ready.
func TestOrphanSweepLeavesAnInFlightRobotCreateAlone(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	box := newFakeBox(t)
	started, gate := make(chan struct{}), make(chan struct{})
	box.installStarted, box.installGate = started, gate
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	var clock sync.Mutex
	now := t0
	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": p},
		Now:       func() time.Time { clock.Lock(); defer clock.Unlock(); return now },
	}
	spec := approved(t, p)
	type result struct {
		inst devbox.Instance
		err  error
	}
	done := make(chan result, 1)
	go func() {
		inst, err := rec.Provision(ctx, f.accountID, "devbox-inflight-1", spec, devbox.ProvisionOpts{})
		done <- result{inst, err}
	}()
	<-started

	var pid, state string
	if err := f.d.Owner.QueryRow(ctx, `SELECT provider_instance_id, state FROM devbox_instances WHERE host_name = 'devbox-inflight-1'`).
		Scan(&pid, &state); err != nil {
		t.Fatal(err)
	}
	if pid != "2300101" || state != "bootstrapping" {
		t.Fatalf("during install: provider_instance_id = %q, state = %q, want bootstrapping once ordered", pid, state)
	}
	clock.Lock()
	now = t0.Add(11 * time.Minute) // an orphan sweep is due
	clock.Unlock()
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	close(gate)
	res := <-done
	if res.err != nil {
		t.Fatal(res.err)
	}
	for _, r := range robot.requests() {
		if strings.HasSuffix(r.Path, "/cancellation") {
			t.Errorf("sweep cancelled the in-flight server: %s %s", r.Method, r.Path)
		}
	}
	if box.wipeCmd != "" || robot.cancelled(2300101) {
		t.Errorf("in-flight box wiped (%q) or cancelled (%v)", box.wipeCmd, robot.cancelled(2300101))
	}
	if res.inst.ProviderInstanceID != "2300101" {
		t.Errorf("instance = %+v", res.inst)
	}
}

// Before the order is ready the server number is unknown: an untracked server is left alone while
// an order of that provider is in flight, and swept once no order is.
func TestOrphanSweepWaitsForAnOrderStillInFlight(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	fp := devbox.NewFakeProvider("hetzner_auction")
	now := t0
	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Now:       func() time.Time { return now },
	}
	if _, err := f.d.Owner.Exec(ctx, `INSERT INTO devbox_instances
		(account_id, host_name, provider, hourly_usd, monthly_usd, state, created_at, idle_timeout_min, hard_expires_at, spend_cap_usd, accrued_usd)
		VALUES ($1, 'devbox-ordering-1', 'hetzner_auction', 0.2, 100, 'provisioning', $2, 60, $3, 2.5, 0.2)`,
		f.accountID, t0, t0.Add(8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	fp.InjectOrphan(devbox.ProviderInstance{ProviderInstanceID: "2300999", Managed: true})
	now = t0.Add(5 * time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if fp.WipeCount("2300999") != 0 || fp.DeleteCount("2300999") != 0 {
		t.Fatal("swept a server while an order was in flight")
	}

	// Past the provisioning timeout the row is torn down and the next sweep takes the server.
	now = t0.Add(devbox.AuctionProvisionTimeout + devbox.OrphanEvery)
	for i := 0; i < 3; i++ {
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if fp.DeleteCount("2300999") == 0 {
		t.Error("orphan never swept once the order was over")
	}
}

// A provisioning box turns ready once its host is connected and seen in the last minute, and not
// before: a host that never joined, or whose last report is stale, leaves it provisioning.
func TestReconcilePromotesProvisioningOnceTheHostConnects(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	fp := devbox.NewFakeProvider("hetzner_auction")
	now := t0.Add(2 * time.Minute)
	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Now:       func() time.Time { return now },
	}
	var id string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO devbox_instances
		(account_id, host_name, provider, hourly_usd, monthly_usd, state, created_at, idle_timeout_min, hard_expires_at, spend_cap_usd, accrued_usd)
		VALUES ($1, 'devbox-join-1', 'hetzner_auction', 0.2, 100, 'provisioning', $2, 60, $3, 2.5, 0)
		RETURNING id::text`, f.accountID, t0, t0.Add(8*time.Hour)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	stateOf := func() (string, *time.Time) {
		t.Helper()
		var state string
		var readyAt *time.Time
		if err := f.d.Owner.QueryRow(ctx, `SELECT state, ready_at FROM devbox_instances WHERE id = $1`, id).Scan(&state, &readyAt); err != nil {
			t.Fatal(err)
		}
		return state, readyAt
	}

	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if state, _ := stateOf(); state != "provisioning" {
		t.Fatalf("state = %s before the host joined, want provisioning", state)
	}

	f.exec(`INSERT INTO hosts (name, last_seen, stream_id, connected) VALUES ('devbox-join-1', $1, gen_random_uuid(), true)`,
		now.Add(-2*time.Minute))
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if state, _ := stateOf(); state != "provisioning" {
		t.Fatalf("state = %s with a stale host report, want provisioning", state)
	}

	f.exec(`UPDATE hosts SET last_seen = $2 WHERE name = $1`, "devbox-join-1", now)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, readyAt := stateOf()
	if state != "verifying" || readyAt != nil {
		t.Fatalf("state = %s ready_at = %v once the host connected, want verifying before readiness gate passes", state, readyAt)
	}
}

// A devbox that turns ready is one the subscription broker leases every provider to on its own;
// its teardown, as it starts, revokes those leases and stops the leasing, so the box's next sync
// wipes its RAM credentials before the disk is wiped.
func TestDevboxBrokerLeasesFollowTheBox(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": fp}, Now: func() time.Time { return now }}
	spec, err := fp.Quote(ctx, devbox.QuoteRequest{MinRAMGiB: 64, MinCPUs: 6})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-lease-1", spec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $2, connected = true WHERE name = $1`, inst.HostName, now)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var kind string
	var providers []string
	if err := f.d.Owner.QueryRow(ctx, `SELECT kind, providers FROM broker_lease_hosts WHERE host = $1 AND account_id = $2`, inst.HostName, f.accountID).
		Scan(&kind, &providers); err != nil || kind != "devbox" || len(providers) != 3 {
		t.Fatalf("ready devbox lease host %q %v %v", kind, providers, err)
	}
	// a lease the broker issued it
	var login string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO broker_provider_logins (account_id, provider, login, sealed, access_expires_at, enrolled_at, updated_at)
		VALUES ($1, 'claude', 'a@example.com', '\x00', $2, $2, $2) RETURNING id::text`, f.accountID, now).Scan(&login); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO devbox_credential_leases (account_id, host, login_id, provider, login, slot, issued_at, expires_at)
		VALUES ($1, $2, $3, 'claude', 'a@example.com', 1, $4, $5)`, f.accountID, inst.HostName, login, now, now.Add(24*time.Hour))
	// past its hard lifetime: teardown starts
	now = now.Add(9 * time.Hour)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	rec.WaitJobs()
	var live, hosts int
	var reason string
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE revoked_at IS NULL), max(revoke_reason) FROM devbox_credential_leases WHERE host = $1`, inst.HostName).
		Scan(&live, &reason); err != nil {
		t.Fatal(err)
	}
	_ = f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM broker_lease_hosts WHERE host = $1`, inst.HostName).Scan(&hosts)
	if live != 0 || reason != "teardown" || hosts != 0 {
		t.Fatalf("after teardown: %d live leases (%q), %d lease hosts", live, reason, hosts)
	}
}

func TestHardLifetimeEvacuatesStartedRunToHomeHost(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }

	providersJSON := `[{"name":"claude","models":[{"id":"claude-sonnet-4-6"}]}]`
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1,
		projects = '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb,
		providers = $2::jsonb
		WHERE name = 'seed-host'`, now, providersJSON)
	f.exec(`UPDATE workflow_versions SET definition = $2 WHERE workflow_id = $1`, f.workflow,
		`{"trigger":"task","host":"seed-host","project":{"mode":"fixed","directory":"/w/app"},"orchestrator":{"provider":"claude","model":"claude-sonnet-4-6"},"steps":[{"id":"build","title":"Build","kind":"work","prompt":"build it"},{"id":"review","title":"Review","kind":"check","prompt":"check it"},{"id":"land","title":"Land","kind":"work","prompt":"land it"}]}`)

	eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })
	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Runs:      eng,
		Now:       func() time.Time { return now },
	}

	spec := devbox.Spec{
		Provider:   "hetzner_auction",
		ProductID:  "auc-64",
		Location:   "fsn1",
		CPUs:       6,
		RAMGiB:     64,
		DiskGB:     1024,
		HourlyUSD:  0.18,
		MonthlyUSD: 111.0,
	}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-evac-1", spec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	f.markReady(inst.HostName, now)

	// Give the devbox an active broker lease so we can verify leases are NOT revoked until the push finishes.
	var loginID string
	if err := f.d.Owner.QueryRow(ctx, `INSERT INTO broker_provider_logins (account_id, provider, login, sealed, access_expires_at, enrolled_at, updated_at)
		VALUES ($1, 'claude', 'evac@example.com', '\x00', $2, $2, $2) RETURNING id::text`, f.accountID, now.Add(24*time.Hour)).Scan(&loginID); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO devbox_credential_leases (account_id, host, login_id, provider, login, slot, issued_at, expires_at)
		VALUES ($1, $2, $3, 'claude', 'evac@example.com', 1, $4, $5)`, f.accountID, inst.HostName, loginID, now, now.Add(24*time.Hour))

	runID := f.insertRun(inst.HostName, "running", now)
	f.exec(`UPDATE workflow_runs
		SET step = 2, repo = '/w/app', project_selected = true, branch = 'wf-task-work-branch',
		    workspace_id = 'ws-devbox-1', orchestrator_id = 'orch-evac-1', launched_at = $2,
		    resume_prompt = 'Ship it with the extra check'
		WHERE id = $1`, runID, now)

	// Tick 1 at teardownAt (hard_expires_at - 2m wipe budget = 7h58m):
	// must queue devbox_push_branch and hold both lease revocation and wipe.
	now = t0.Add(7*time.Hour + 58*time.Minute)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, _, _, _, _, _, _ := f.instanceRow(inst.ID)
	if state != "draining" {
		t.Fatalf("state at teardownAt with branch push pending = %q, want draining (wipe must wait)", state)
	}
	var liveLeases int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM devbox_credential_leases WHERE host = $1 AND revoked_at IS NULL`, inst.HostName).Scan(&liveLeases); err != nil {
		t.Fatal(err)
	}
	if liveLeases != 1 {
		t.Fatalf("live leases while push is pending = %d, want 1", liveLeases)
	}
	var pushCmdID string
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM commands WHERE host = $1 AND kind = $2`, inst.HostName, hostclient.DevboxPushBranchKind).Scan(&pushCmdID); err != nil {
		t.Fatalf("expected devbox_push_branch command queued: %v", err)
	}

	// Host confirms branch push succeeded.
	now = t0.Add(7*time.Hour + 58*time.Minute + 30*time.Second)
	f.exec(`UPDATE commands SET status = 'succeeded', finished_at = $2 WHERE id = $1`, pushCmdID, now)

	// Tick 2: push confirmed -> run evacuated to seed-host, leases revoked, box wiped & deleted.
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, reason, wipeMethod, wipeAt, _, _, _ := f.instanceRow(inst.ID)
	if state != "deleted" || reason != "hard_lifetime" || wipeMethod == "" || wipeAt == nil {
		t.Fatalf("want deleted/hard_lifetime after push; got state=%q reason=%q wipe=%q/%v", state, reason, wipeMethod, wipeAt)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM devbox_credential_leases WHERE host = $1 AND revoked_at IS NULL`, inst.HostName).Scan(&liveLeases); err != nil {
		t.Fatal(err)
	}
	if liveLeases != 0 {
		t.Fatalf("live leases after teardown = %d, want 0", liveLeases)
	}

	var host, status, branch, wsID, orchID, resumePrompt string
	var step int
	var finishedAt *time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT host, status, step, branch, workspace_id, orchestrator_id, resume_prompt, finished_at
		FROM workflow_runs WHERE id = $1`, runID).
		Scan(&host, &status, &step, &branch, &wsID, &orchID, &resumePrompt, &finishedAt); err != nil {
		t.Fatal(err)
	}
	if status != workflow.Queued || host != "seed-host" {
		t.Fatalf("want run re-queued on home host seed-host; got status=%q host=%q", status, host)
	}
	if step != 2 || branch != "wf-task-work-branch" || resumePrompt != "Ship it with the extra check" {
		t.Fatalf("want step=2, branch, and resume_prompt preserved; got step=%d branch=%q resumePrompt=%q", step, branch, resumePrompt)
	}
	if wsID != "" || orchID != "" || finishedAt != nil {
		t.Fatalf("want devbox handles cleared and finished_at nil; got ws=%q orch=%q finished=%v", wsID, orchID, finishedAt)
	}

	var cancelEvents int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'cancel'`, runID).Scan(&cancelEvents); err != nil {
		t.Fatal(err)
	}
	if cancelEvents != 0 {
		t.Fatalf("want 0 cancel events, got %d", cancelEvents)
	}

	var eventKind, eventText string
	if err := f.d.Owner.QueryRow(ctx, `SELECT kind, text FROM workflow_run_events WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, runID).
		Scan(&eventKind, &eventText); err != nil {
		t.Fatalf("expected moved event on workflow_run_events: %v", err)
	}
	if eventKind != "moved" || !strings.Contains(eventText, "hard lifetime/spend cap") {
		t.Fatalf("want moved event explaining cap teardown, got kind=%q text=%q", eventKind, eventText)
	}

	// Drive restart on home host (seed-host): create_workspace command must use origin/<branch>,
	// include resumed step/branch/reply in the orchestrator prompt, and keep step=2 on CommandUpdated.
	f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'seed-host'`, now)
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	var createCmdID string
	var rawArgs []byte
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text, args FROM commands WHERE host = 'seed-host' AND kind = $1 ORDER BY created_at DESC LIMIT 1`,
		hostclient.CreateWorkspaceKind).Scan(&createCmdID, &rawArgs); err != nil {
		t.Fatalf("expected create_workspace command on seed-host: %v", err)
	}
	var wsArgs hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(rawArgs, &wsArgs); err != nil {
		t.Fatal(err)
	}
	if wsArgs.Branch != "wf-task-work-branch" || wsArgs.Base != "origin/wf-task-work-branch" {
		t.Fatalf("create_workspace branch=%q base=%q, want wf-task-work-branch / origin/wf-task-work-branch", wsArgs.Branch, wsArgs.Base)
	}
	if wsArgs.Agent == nil {
		t.Fatal("create_workspace missing orchestrator agent args")
	}
	for _, want := range []string{"Resumed after host move", "Step 3 of 3: Land", "wf-task-work-branch", "Ship it with the extra check"} {
		if !strings.Contains(wsArgs.Agent.Prompt, want) {
			t.Errorf("resumed orchestrator prompt missing %q", want)
		}
	}

	// Complete create_workspace on seed-host and verify step stays 2 (not reset to 0) and resume_prompt is cleared.
	resJSON, _ := json.Marshal(hostclient.CommandResult{WorkspaceID: "ws-home-1", AgentID: "orch-home-1"})
	f.exec(`UPDATE commands SET status = 'succeeded', result = $2, finished_at = $3 WHERE id = $1`, createCmdID, resJSON, now)
	if err := eng.CommandUpdated(ctx, createCmdID); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT status, step, workspace_id, orchestrator_id, resume_prompt FROM workflow_runs WHERE id = $1`, runID).
		Scan(&status, &step, &wsID, &orchID, &resumePrompt); err != nil {
		t.Fatal(err)
	}
	if status != workflow.Running || step != 2 || wsID != "ws-home-1" || orchID != "orch-home-1" || resumePrompt != "" {
		t.Fatalf("after restart on home host: status=%q step=%d ws=%q orch=%q resumePrompt=%q; want running/2/ws-home-1/orch-home-1/''",
			status, step, wsID, orchID, resumePrompt)
	}
}

func TestHardLifetimeCancelsOnPushFailureAndTimeout(t *testing.T) {
	t.Parallel()
	t.Run("push_failed", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		ctx := context.Background()
		now := t0
		fp := devbox.NewFakeProvider("hetzner_auction")
		fp.Now = func() time.Time { return now }

		rec := &devbox.Reconciler{
			DB:        f.d.Owner,
			Providers: map[string]devbox.Provider{"hetzner_auction": fp},
			Runs:      workflow.NewEngine(f.d.Owner, func() time.Time { return now }),
			Now:       func() time.Time { return now },
		}
		spec := devbox.Spec{Provider: "hetzner_auction", ProductID: "auc-64", Location: "fsn1", CPUs: 6, RAMGiB: 64, DiskGB: 1024, HourlyUSD: 0.18, MonthlyUSD: 111.0}
		inst, err := rec.Provision(ctx, f.accountID, "devbox-pushfail-1", spec, devbox.ProvisionOpts{})
		if err != nil {
			t.Fatal(err)
		}
		f.markReady(inst.HostName, now)
		runID := f.insertRun(inst.HostName, "running", now)
		f.exec(`UPDATE workflow_runs SET repo = '/w/app', branch = 'wf-fail-branch', workspace_id = 'ws-1', orchestrator_id = 'orch-1' WHERE id = $1`, runID)

		// Tick 1 at teardownAt (7h58m): push queued, wipe held.
		now = t0.Add(7*time.Hour + 58*time.Minute)
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		var pushCmdID string
		if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM commands WHERE host = $1 AND kind = $2`, inst.HostName, hostclient.DevboxPushBranchKind).Scan(&pushCmdID); err != nil {
			t.Fatalf("expected devbox_push_branch command: %v", err)
		}

		// Push fails.
		now = t0.Add(7*time.Hour + 58*time.Minute + 30*time.Second)
		f.exec(`UPDATE commands SET status = 'failed', error = 'remote rejected', finished_at = $2 WHERE id = $1`, pushCmdID, now)

		// Tick 2: run canceled with push failure reason, box wiped & deleted.
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		state, _, _, _, _, _, _ := f.instanceRow(inst.ID)
		if state != "deleted" {
			t.Fatalf("state = %q, want deleted after push failure", state)
		}
		var status string
		if err := f.d.Owner.QueryRow(ctx, `SELECT status FROM workflow_runs WHERE id = $1`, runID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != workflow.Canceled {
			t.Fatalf("run status = %q, want canceled on push failure", status)
		}
		var kind, text string
		if err := f.d.Owner.QueryRow(ctx, `SELECT kind, text FROM workflow_run_events WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, runID).Scan(&kind, &text); err != nil {
			t.Fatal(err)
		}
		if kind != "cancel" || !strings.Contains(text, "branch push failed") || !strings.Contains(text, "remote rejected") {
			t.Fatalf("cancel event = (%q, %q), want branch push failed / remote rejected", kind, text)
		}
	})

	t.Run("wipe_budget_timeout", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		ctx := context.Background()
		now := t0
		fp := devbox.NewFakeProvider("hetzner_auction")
		fp.Now = func() time.Time { return now }

		rec := &devbox.Reconciler{
			DB:        f.d.Owner,
			Providers: map[string]devbox.Provider{"hetzner_auction": fp},
			Runs:      workflow.NewEngine(f.d.Owner, func() time.Time { return now }),
			Now:       func() time.Time { return now },
		}
		spec := devbox.Spec{Provider: "hetzner_auction", ProductID: "auc-64", Location: "fsn1", CPUs: 6, RAMGiB: 64, DiskGB: 1024, HourlyUSD: 0.18, MonthlyUSD: 111.0}
		inst, err := rec.Provision(ctx, f.accountID, "devbox-timeout-1", spec, devbox.ProvisionOpts{})
		if err != nil {
			t.Fatal(err)
		}
		f.markReady(inst.HostName, now)
		runID := f.insertRun(inst.HostName, "running", now)
		f.exec(`UPDATE workflow_runs SET repo = '/w/app', branch = 'wf-timeout-branch', workspace_id = 'ws-1', orchestrator_id = 'orch-1' WHERE id = $1`, runID)

		// Tick 1 at teardownAt (7h58m): push queued, wipe held.
		now = t0.Add(7*time.Hour + 58*time.Minute)
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		state, _, _, _, _, _, _ := f.instanceRow(inst.ID)
		if state != "draining" {
			t.Fatalf("state = %q, want draining while push pending", state)
		}

		// Tick 2 at hard_expires_at (8h00m): wipe budget exhausted without push finishing -> cancel & wipe.
		now = t0.Add(8 * time.Hour)
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		state, _, _, _, _, _, _ = f.instanceRow(inst.ID)
		if state != "deleted" {
			t.Fatalf("state = %q, want deleted after wipe budget timeout", state)
		}
		var status string
		if err := f.d.Owner.QueryRow(ctx, `SELECT status FROM workflow_runs WHERE id = $1`, runID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != workflow.Canceled {
			t.Fatalf("run status = %q, want canceled on wipe budget timeout", status)
		}
		var kind, text string
		if err := f.d.Owner.QueryRow(ctx, `SELECT kind, text FROM workflow_run_events WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, runID).Scan(&kind, &text); err != nil {
			t.Fatal(err)
		}
		if kind != "cancel" || !strings.Contains(text, "timed out within wipe budget") {
			t.Fatalf("cancel event = (%q, %q), want evacuation timed out within wipe budget", kind, text)
		}
	})
}

func TestRescheduledRunFallbackEventWhenOriginBranchMissing(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0

	providersJSON := `[{"name":"claude","models":[{"id":"claude-sonnet-4-6"}]}]`
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1,
		projects = '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb,
		providers = $2::jsonb
		WHERE name = 'seed-host'`, now, providersJSON)
	f.exec(`UPDATE workflow_versions SET definition = $2 WHERE workflow_id = $1`, f.workflow,
		`{"trigger":"task","host":"seed-host","project":{"mode":"fixed","directory":"/w/app"},"orchestrator":{"provider":"claude","model":"claude-sonnet-4-6"},"steps":[{"id":"build","title":"Build","kind":"work","prompt":"build it"},{"id":"land","title":"Land","kind":"work","prompt":"land it"}]}`)

	runID := f.insertRun("seed-host", workflow.Queued, now)
	f.exec(`UPDATE workflow_runs SET step = 1, repo = '/w/app', project_selected = true, branch = 'wf-missing-branch' WHERE id = $1`, runID)
	f.exec(`INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind, reason)
		VALUES ($1, $2, $3, 'devbox-old-1', 'seed-host', 'reschedule', 'devbox hit hard lifetime/spend cap')`, runID, f.accountID, now)

	eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	var createCmdID string
	if err := f.d.Owner.QueryRow(ctx, `SELECT id::text FROM commands WHERE host = 'seed-host' AND kind = $1 ORDER BY created_at DESC LIMIT 1`,
		hostclient.CreateWorkspaceKind).Scan(&createCmdID); err != nil {
		t.Fatal(err)
	}
	resJSON, _ := json.Marshal(hostclient.CommandResult{WorkspaceID: "ws-home-fb", AgentID: "orch-home-fb", WorktreeBaseFallback: true})
	f.exec(`UPDATE commands SET status = 'succeeded', result = $2, finished_at = $3 WHERE id = $1`, createCmdID, resJSON, now)
	if err := eng.CommandUpdated(ctx, createCmdID); err != nil {
		t.Fatal(err)
	}

	var fallbackText string
	if err := f.d.Owner.QueryRow(ctx, `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'worktree_base_fallback'`, runID).Scan(&fallbackText); err != nil {
		t.Fatalf("expected worktree_base_fallback event: %v", err)
	}
	if !strings.Contains(fallbackText, "origin/wf-missing-branch") {
		t.Fatalf("fallback event = %q, want mention of origin/wf-missing-branch", fallbackText)
	}
}

func TestPlacementRefusesShortRemainingLifetimeDevbox(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0

	providersJSON := `[{"name":"claude","models":[{"id":"claude-sonnet-4-6"}]}]`
	// Make seed-host online with /w/app, but at full memory so queued runs look for a burst devbox.
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1,
		projects = '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb,
		providers = $2::jsonb
		WHERE name = 'seed-host'`, now, providersJSON)
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('seed-host', $1, 1, 8, 95, 7.5, 68719476736, 1073741824)`, now.Add(-time.Minute))

	f.exec(`UPDATE workflow_versions SET definition = $2 WHERE workflow_id = $1`, f.workflow,
		`{"trigger":"task","host":"seed-host","project":{"mode":"fixed","directory":"/w/app"},"orchestrator":{"provider":"claude","model":"claude-sonnet-4-6"},"steps":[{"id":"do","title":"Do","prompt":"go"}]}`)

	// Ready devbox with only 2h until hard_expires_at (1h40m left after 20m Robot wipe budget < 2h floor).
	f.exec(`INSERT INTO hosts (name, stream_id, connected, last_seen, ephemeral, draining, projects, providers)
		VALUES ('devbox-old-1', gen_random_uuid(), true, $1, true, false, '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb, $2::jsonb)`, now, providersJSON)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at)
		VALUES ('devbox-old-1', $1, 'hash-old-1', $2)`, f.accountID, now)
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('devbox-old-1', $1, 1, 8, 5, 0.2, 68719476736, 60000000000)`, now.Add(-time.Minute))
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, state, hourly_usd, created_at, ready_at, hard_expires_at)
		VALUES ($1, 'devbox-old-1', 'hetzner_auction', 'ready', 0.18, $2, $2, $3)`,
		f.accountID, now.Add(-6*time.Hour), now.Add(2*time.Hour))

	runID := f.insertRun("seed-host", workflow.Queued, now)
	f.exec(`UPDATE workflow_runs SET repo = '/w/app', project_selected = true WHERE id = $1`, runID)

	f.allowOnBoxes("/w/app", "example/app")
	eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}

	var host string
	if err := f.d.Owner.QueryRow(ctx, `SELECT host FROM workflow_runs WHERE id = $1`, runID).Scan(&host); err != nil {
		t.Fatal(err)
	}
	if host != "seed-host" {
		t.Fatalf("run moved to %q despite insufficient remaining lifetime, want seed-host", host)
	}

	// 2h25m left would do (2h05m after the wipe budget), but not less the 15 minutes its last session upload may need.
	f.exec(`UPDATE devbox_instances SET hard_expires_at = $1, final_upload_lead_min = 15 WHERE host_name = 'devbox-old-1'`, now.Add(145*time.Minute))
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT host FROM workflow_runs WHERE id = $1`, runID).Scan(&host); err != nil {
		t.Fatal(err)
	}
	if host != "seed-host" {
		t.Fatalf("run moved to %q, whose teardown begins in 1h50m, want seed-host", host)
	}

	// Add a newer ready devbox with 8h left (7h40m after wipe budget > 2h floor): run should move there.
	f.exec(`INSERT INTO hosts (name, stream_id, connected, last_seen, ephemeral, draining, projects, providers)
		VALUES ('devbox-new-1', gen_random_uuid(), true, $1, true, false, '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb, $2::jsonb)`, now, providersJSON)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at)
		VALUES ('devbox-new-1', $1, 'hash-new-1', $2)`, f.accountID, now)
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('devbox-new-1', $1, 1, 8, 5, 0.2, 68719476736, 60000000000)`, now.Add(-time.Minute))
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, state, hourly_usd, created_at, ready_at, hard_expires_at)
		VALUES ($1, 'devbox-new-1', 'hetzner_auction', 'ready', 0.18, $2, $2, $3)`,
		f.accountID, now, now.Add(8*time.Hour))

	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT host FROM workflow_runs WHERE id = $1`, runID).Scan(&host); err != nil {
		t.Fatal(err)
	}
	if host != "devbox-new-1" {
		t.Fatalf("run host = %q, want devbox-new-1", host)
	}
}

func TestHardLifetimeCancelsOnlyWhenEvacuationFails(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }

	// Archive the only non-ephemeral host so no home host is available for evacuation.
	f.exec(`UPDATE hosts SET archived_at = $1 WHERE name = 'seed-host'`, now)

	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{"hetzner_auction": fp},
		Runs:      workflow.NewEngine(f.d.Owner, func() time.Time { return now }),
		Now:       func() time.Time { return now },
	}
	spec := devbox.Spec{Provider: "hetzner_auction", ProductID: "auc-64", Location: "fsn1", CPUs: 6, RAMGiB: 64, DiskGB: 1024, HourlyUSD: 0.18, MonthlyUSD: 111.0}
	inst, err := rec.Provision(ctx, f.accountID, "devbox-nohome-1", spec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	f.markReady(inst.HostName, now)
	runID := f.insertRun(inst.HostName, "running", now)
	f.exec(`UPDATE workflow_runs SET orchestrator_id = 'orch-nohome-1' WHERE id = $1`, runID)

	now = t0.Add(8 * time.Hour)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	var status string
	if err := f.d.Owner.QueryRow(ctx, `SELECT status FROM workflow_runs WHERE id = $1`, runID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != workflow.Canceled {
		t.Fatalf("status = %q, want canceled when evacuation fails", status)
	}
	var cancelEvents int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'cancel'`, runID).Scan(&cancelEvents); err != nil {
		t.Fatal(err)
	}
	if cancelEvents != 1 {
		t.Fatalf("want 1 cancel event on fallback, got %d", cancelEvents)
	}
}

func TestPlacementUsesWorkflowP75AndPrefersNewerBox(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0

	providersJSON := `[{"name":"claude","models":[{"id":"claude-sonnet-4-6"}]}]`
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1,
		projects = '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb,
		providers = $2::jsonb
		WHERE name = 'seed-host'`, now, providersJSON)
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('seed-host', $1, 1, 8, 95, 7.5, 68719476736, 1073741824)`, now.Add(-time.Minute))
	f.exec(`UPDATE workflow_versions SET definition = $2 WHERE workflow_id = $1`, f.workflow,
		`{"trigger":"task","host":"seed-host","project":{"mode":"fixed","directory":"/w/app"},"orchestrator":{"provider":"claude","model":"claude-sonnet-4-6"},"steps":[{"id":"do","title":"Do","prompt":"go"}]}`)

	// Seed 4 succeeded runs with durations 2h, 3h, 4h, 4h -> p75 = 4h (above the 2h floor).
	for _, dur := range []time.Duration{2 * time.Hour, 3 * time.Hour, 4 * time.Hour, 4 * time.Hour} {
		end := now.Add(-24 * time.Hour)
		start := end.Add(-dur)
		f.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, launched_at, finished_at, updated_at)
			VALUES ($1, $2, 1, 'seed-host', 'Past', 'done', 'succeeded', $3, $3, $4, $4)`,
			f.accountID, f.workflow, start, end)
	}

	addBox := func(name string, hardExpiresAt time.Time) {
		f.exec(`INSERT INTO hosts (name, stream_id, connected, last_seen, ephemeral, draining, projects, providers)
			VALUES ($1, gen_random_uuid(), true, $2, true, false, '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb, $3::jsonb)`,
			name, now, providersJSON)
		f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, 'hash-'||$1, $3)`, name, f.accountID, now)
		f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
			VALUES ($1, $2, 1, 8, 5, 0.2, 68719476736, 60000000000)`, name, now.Add(-time.Minute))
		f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, state, hourly_usd, created_at, ready_at, hard_expires_at)
			VALUES ($1, $2, 'hetzner_auction', 'ready', 0.18, $3, $3, $4)`, f.accountID, name, now.Add(-2*time.Hour), hardExpiresAt)
	}

	// Box with 3h30m before hard_expires_at (3h10m before teardown < 4h p75): must be refused.
	addBox("devbox-a-short", now.Add(3*time.Hour+30*time.Minute))

	runID := f.insertRun("seed-host", workflow.Queued, now)
	f.exec(`UPDATE workflow_runs SET repo = '/w/app', project_selected = true WHERE id = $1`, runID)

	f.allowOnBoxes("/w/app", "example/app")
	eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	var host string
	if err := f.d.Owner.QueryRow(ctx, `SELECT host FROM workflow_runs WHERE id = $1`, runID).Scan(&host); err != nil {
		t.Fatal(err)
	}
	if host != "seed-host" {
		t.Fatalf("run moved to %q with 3h10m left despite 4h workflow p75, want seed-host", host)
	}

	// Add two boxes that both exceed the 4h p75: devbox-b-older (5h) and devbox-c-newer (8h).
	// Placement must prefer the newer box (devbox-c-newer) despite alphabetical order.
	addBox("devbox-b-older", now.Add(5*time.Hour))
	addBox("devbox-c-newer", now.Add(8*time.Hour))

	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(ctx, `SELECT host FROM workflow_runs WHERE id = $1`, runID).Scan(&host); err != nil {
		t.Fatal(err)
	}
	if host != "devbox-c-newer" {
		t.Fatalf("run host = %q, want newer box devbox-c-newer", host)
	}
}

// The workflow package mirrors the reconciler's wipe budgets (it cannot import devbox) to place
// runs and show teardown deadlines; they must not drift from the budgets teardown actually uses.
func TestWorkflowWipeBudgetMirrorsReconciler(t *testing.T) {
	t.Parallel()
	if got, want := workflow.DevboxWipeBudget(devbox.ProviderHetznerAuction), (&devbox.RobotProvider{}).WipeBudget(); got != want {
		t.Errorf("workflow.DevboxWipeBudget(%q) = %v, want the Robot provider's %v", devbox.ProviderHetznerAuction, got, want)
	}
	if got, want := workflow.DevboxWipeBudget("hetzner_cloud"), devbox.DefaultWipeTimeout; got != want {
		t.Errorf("workflow.DevboxWipeBudget(hetzner_cloud) = %v, want devbox.DefaultWipeTimeout %v", got, want)
	}
}
