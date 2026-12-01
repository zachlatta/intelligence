package devbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

func newTestDetector(f *fixture, fake *devbox.FakeProvider, push *fakePush, now *time.Time) (*devbox.Reconciler, *devbox.Detector) {
	rec := &devbox.Reconciler{
		DB:        f.d.Owner,
		Providers: map[string]devbox.Provider{fake.Name(): fake},
		Push:      push,
		Now:       func() time.Time { return *now },
	}
	det := &devbox.Detector{
		DB:           f.d.Owner,
		Reconciler:   rec,
		ProviderName: fake.Name(),
		Push:         push,
		Now:          func() time.Time { return *now },
	}
	return rec, det
}

func TestDetectorDoesNotProposeBelowThreshold(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	push := &fakePush{}
	_, det := newTestDetector(f, fake, push, &now)

	// 1 run queued 9 min ago (< 10 min threshold) and 1 run queued 4 min ago (< 5 min threshold):
	// count(>=5m) = 1 (< 2) and count(>=10m) = 0 (< 1).
	f.insertRun("seed-host", "queued", now.Add(-9*time.Minute))
	f.insertRun("seed-host", "queued", now.Add(-4*time.Minute))
	// A running run and a launched run should never count toward queue pressure.
	f.insertRun("seed-host", "running", now.Add(-20*time.Minute))
	launchedID := f.insertRun("seed-host", "queued", now.Add(-20*time.Minute))
	f.exec(`UPDATE workflow_runs SET launched_at = $2 WHERE id = $1`, launchedID, now.Add(-15*time.Minute))

	// A run queued on an ephemeral host should not trigger primary-host detection.
	f.exec(`INSERT INTO hosts (name, last_seen, ephemeral) VALUES ('devbox-old', $1, true)`, now)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('devbox-old', $1, 'ephem-hash', $2)`, f.accountID, now)
	f.insertRun("devbox-old", "queued", now.Add(-15*time.Minute))

	props, err := det.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if len(props) != 0 {
		t.Fatalf("proposed %d boxes below threshold, want 0", len(props))
	}
	if len(push.records()) != 0 {
		t.Fatalf("sent %d pushes below threshold, want 0", len(push.records()))
	}
}

func TestDetectorProposesOnTwoRunsFiveMinAndPostsToGrimm(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	push := &fakePush{}
	_, det := newTestDetector(f, fake, push, &now)

	// Create an active Grimm session so Detector attaches the proposal inline.
	var sessID string
	if err := f.d.Owner.QueryRow(context.Background(), `INSERT INTO grimm_sessions
		(account_id, host, repo, title, branch, created_at)
		VALUES ($1, 'seed-host', '/srv/repos/app', 'main', 'grimm-main', $2) RETURNING id`, f.accountID, now).Scan(&sessID); err != nil {
		t.Fatalf("insert grimm_session: %v", err)
	}

	r1 := f.insertRun("seed-host", "queued", now.Add(-6*time.Minute))
	r2 := f.insertRun("seed-host", "queued", now.Add(-5*time.Minute))

	props, err := det.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if len(props) != 1 {
		t.Fatalf("proposed %d boxes, want 1", len(props))
	}
	p := props[0]
	if p.Provider != "hetzner_auction" {
		t.Errorf("provider = %q, want hetzner_auction", p.Provider)
	}
	if p.HourlyUSD != fake.DefaultSpec.HourlyUSD {
		t.Errorf("hourly_usd = %v, want %v", p.HourlyUSD, fake.DefaultSpec.HourlyUSD)
	}
	if p.IdleTimeoutMin != 60 || p.HardLifetimeMin != 480 || p.SpendCapUSD != 2.50 {
		t.Errorf("defaults = idle %dm hard %dm cap $%.2f, want 60m / 480m / $2.50", p.IdleTimeoutMin, p.HardLifetimeMin, p.SpendCapUSD)
	}
	if p.SessionID != sessID {
		t.Errorf("session_id = %q, want %q", p.SessionID, sessID)
	}
	if len(p.QueuedRunIDs) != 2 || p.QueuedRunIDs[0] != r1 || p.QueuedRunIDs[1] != r2 {
		t.Errorf("queued_run_ids = %v, want [%s %s]", p.QueuedRunIDs, r1, r2)
	}
	if !strings.Contains(p.TriggerReason, "2 runs queued") {
		t.Errorf("trigger_reason = %q, want mention of 2 runs queued", p.TriggerReason)
	}

	// Verify inline Grimm thread message was posted.
	var kind string
	var dataRaw []byte
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT kind, data FROM grimm_messages
		WHERE session_id = $1 AND kind = 'devbox_proposal'`, sessID).Scan(&kind, &dataRaw); err != nil {
		t.Fatalf("query grimm_messages: %v", err)
	}
	var data map[string]any
	if err := json.Unmarshal(dataRaw, &data); err != nil {
		t.Fatalf("unmarshal data: %v", err)
	}
	if data["proposalId"] != p.ID {
		t.Errorf("grimm message proposalId = %v, want %s", data["proposalId"], p.ID)
	}

	// Verify Web Push was sent.
	pushes := push.records()
	if len(pushes) != 1 || pushes[0].AccountID != f.accountID {
		t.Fatalf("pushes = %+v, want 1 for account %d", pushes, f.accountID)
	}
	if !strings.Contains(pushes[0].Msg.URL, sessID) {
		t.Errorf("push URL = %q, want session %s", pushes[0].Msg.URL, sessID)
	}

	// Second Detect while proposal is still pending must not create a duplicate.
	props2, err := det.Detect(context.Background())
	if err != nil {
		t.Fatalf("second Detect: %v", err)
	}
	if len(props2) != 0 {
		t.Fatalf("second Detect proposed %d boxes while pending exists, want 0", len(props2))
	}
}

func TestDetectorProposesOnOneRunTenMin(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	push := &fakePush{}
	_, det := newTestDetector(f, fake, push, &now)

	f.insertRun("seed-host", "queued", now.Add(-10*time.Minute))

	props, err := det.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if len(props) != 1 {
		t.Fatalf("proposed %d boxes for 1 run queued 10m, want 1", len(props))
	}
	if !strings.Contains(props[0].TriggerReason, "1 run queued") {
		t.Errorf("trigger_reason = %q, want mention of 1 run queued", props[0].TriggerReason)
	}
}

func TestDetectorRespectsMaxActiveBoxesAndBudget(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	push := &fakePush{}
	rec, det := newTestDetector(f, fake, push, &now)

	f.insertRun("seed-host", "queued", now.Add(-12*time.Minute))

	// Provision 1 active box -> default MaxActiveBoxes=1 blocks proposing.
	if _, err := rec.Provision(context.Background(), f.accountID, "devbox-active-1", fake.DefaultSpec, devbox.ProvisionOpts{}); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	props, err := det.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect with 1 active box: %v", err)
	}
	if len(props) != 0 {
		t.Fatalf("proposed %d boxes when MaxActiveBoxes=1 already reached, want 0", len(props))
	}

	// Raising MaxActiveBoxes=2 allows proposing a second box.
	det.MaxActiveBoxes = 2
	props, err = det.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect with MaxActiveBoxes=2: %v", err)
	}
	if len(props) != 1 {
		t.Fatalf("proposed %d boxes with MaxActiveBoxes=2 and 1 active, want 1", len(props))
	}

	// Deny it and exhaust monthly budget -> blocks proposing.
	if err := det.DenyProposal(context.Background(), f.accountID, props[0].ID, "tester"); err != nil {
		t.Fatalf("DenyProposal: %v", err)
	}
	f.exec(`UPDATE devbox_instances SET accrued_usd = 50.0 WHERE host_name = 'devbox-active-1'`)
	props, err = det.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect at budget ceiling: %v", err)
	}
	if len(props) != 0 {
		t.Fatalf("proposed %d boxes at monthly budget ceiling, want 0", len(props))
	}
}

func TestDetectorApproveAndDenyProposal(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	push := &fakePush{}
	_, det := newTestDetector(f, fake, push, &now)

	f.insertRun("seed-host", "queued", now.Add(-15*time.Minute))
	props, err := det.Detect(context.Background())
	if err != nil || len(props) != 1 {
		t.Fatalf("Detect: %v, len=%d", err, len(props))
	}
	p := props[0]

	// Invalid caps are rejected.
	badIdle := 600
	badHard := 120
	if _, err := det.ApproveProposal(context.Background(), f.accountID, p.ID, "tester", devbox.ApprovalOpts{
		IdleTimeoutMin:  &badIdle,
		HardLifetimeMin: &badHard,
	}); !errors.Is(err, devbox.ErrInvalidCaps) {
		t.Fatalf("ApproveProposal(idle > hard) = %v, want ErrInvalidCaps", err)
	}

	// Valid approval with edited caps calls Create and links devbox_id.
	idle := 30
	hard := 240
	capUSD := 2.00
	inst, err := det.ApproveProposal(context.Background(), f.accountID, p.ID, "tester", devbox.ApprovalOpts{
		IdleTimeoutMin:  &idle,
		HardLifetimeMin: &hard,
		SpendCapUSD:     &capUSD,
	})
	if err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	if inst.State != "provisioning" {
		t.Fatalf("state = %q, want provisioning", inst.State)
	}
	det.Wait() // Create runs in the background
	var providerID string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT provider_instance_id FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&providerID); err != nil || providerID == "" {
		t.Fatalf("provider instance id after Create = %q, %v", providerID, err)
	}
	if len(fake.CreateReqs()) != 1 {
		t.Fatalf("Create calls = %d, want 1", len(fake.CreateReqs()))
	}
	if inst.SpendCapUSD != 2.00 {
		t.Errorf("spend_cap_usd = %v, want 2.00", inst.SpendCapUSD)
	}
	// No prefix configured: the default devbox-YYYYMMDD-<6hex>.
	if got := fake.CreateReqs()[0].HostName; got != inst.HostName || !devbox.IsHostName("devbox", got) ||
		!strings.HasPrefix(got, "devbox-"+now.UTC().Format("20060102")+"-") {
		t.Errorf("host name = %q (instance %q), want devbox-%s-<6hex>", got, inst.HostName, now.UTC().Format("20060102"))
	}
	wantHard := now.Add(4 * time.Hour)
	if !inst.HardExpiresAt.Equal(wantHard) {
		t.Errorf("hard_expires_at = %v, want %v", inst.HardExpiresAt, wantHard)
	}

	var status, decidedBy string
	var linkedID *string
	var savedIdle, savedHard int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT status, decided_by, devbox_id::text, idle_timeout_min, hard_lifetime_min
		FROM devbox_proposals WHERE id = $1`, p.ID).Scan(&status, &decidedBy, &linkedID, &savedIdle, &savedHard); err != nil {
		t.Fatalf("query proposal: %v", err)
	}
	if status != "approved" || decidedBy != "tester" || linkedID == nil || *linkedID != inst.ID || savedIdle != 30 || savedHard != 240 {
		t.Errorf("proposal row = (%q, %q, %v, %d, %d)", status, decidedBy, linkedID, savedIdle, savedHard)
	}

	// Second approval must fail with ErrProposalNotPending.
	if _, err := det.ApproveProposal(context.Background(), f.accountID, p.ID, "tester", devbox.ApprovalOpts{}); !errors.Is(err, devbox.ErrProposalNotPending) {
		t.Fatalf("second ApproveProposal = %v, want ErrProposalNotPending", err)
	}

	// Expired proposal cannot be approved.
	f.exec(`DELETE FROM devbox_instances WHERE id = $1`, inst.ID)
	props2, err := det.Detect(context.Background())
	if err != nil || len(props2) != 1 {
		t.Fatalf("second Detect: %v, len=%d", err, len(props2))
	}
	now = now.Add(31 * time.Minute)
	if _, err := det.ApproveProposal(context.Background(), f.accountID, props2[0].ID, "tester", devbox.ApprovalOpts{}); !errors.Is(err, devbox.ErrProposalExpired) {
		t.Fatalf("ApproveProposal(expired) = %v, want ErrProposalExpired", err)
	}
}

func TestDetectorNamesTheBoxWithTheConfiguredPrefix(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	_, det := newTestDetector(f, fake, &fakePush{}, &now)
	det.HostNamePrefix = "zrl-devbox"

	f.insertRun("seed-host", "queued", now.Add(-15*time.Minute))
	props, err := det.Detect(context.Background())
	if err != nil || len(props) != 1 {
		t.Fatalf("Detect: %v, len=%d", err, len(props))
	}
	inst, err := det.ApproveProposal(context.Background(), f.accountID, props[0].ID, "tester", devbox.ApprovalOpts{})
	if err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	det.Wait()
	want := "zrl-devbox-" + now.UTC().Format("20060102") + "-"
	if !strings.HasPrefix(inst.HostName, want) || len(inst.HostName) != len(want)+6 || !devbox.IsHostName("zrl-devbox", inst.HostName) {
		t.Errorf("instance host name = %q, want %s<6hex>", inst.HostName, want)
	}
	if reqs := fake.CreateReqs(); len(reqs) != 1 || reqs[0].HostName != inst.HostName {
		t.Errorf("Create got %+v, want host name %q", reqs, inst.HostName)
	}
	var hostRow string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT host_name FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&hostRow); err != nil || hostRow != inst.HostName {
		t.Errorf("devbox_instances.host_name = %q, %v; want %q", hostRow, err, inst.HostName)
	}
}

func TestDetectorHonorsDenialUntilCooldownOrNewRuns(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	push := &fakePush{}
	_, det := newTestDetector(f, fake, push, &now)
	det.DenyCooldown = 30 * time.Minute

	f.insertRun("seed-host", "queued", now.Add(-12*time.Minute))
	props, err := det.Detect(context.Background())
	if err != nil || len(props) != 1 {
		t.Fatalf("initial Detect: err=%v len=%d", err, len(props))
	}
	if err := det.DenyProposal(context.Background(), f.accountID, props[0].ID, "tester"); err != nil {
		t.Fatalf("DenyProposal: %v", err)
	}

	// 1. Next 60s tick (and 10m later) with the same queued run must NOT re-propose.
	now = now.Add(time.Minute)
	if got, err := det.Detect(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("Detect 1m after deny: err=%v len=%d, want 0", err, len(got))
	}
	now = now.Add(10 * time.Minute)
	if got, err := det.Detect(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("Detect 11m after deny: err=%v len=%d, want 0", err, len(got))
	}

	// 2. A genuinely new queued run that itself meets the threshold (10m wait) DOES propose.
	f.insertRun("seed-host", "queued", now.Add(-10*time.Minute))
	props2, err := det.Detect(context.Background())
	if err != nil || len(props2) != 1 {
		t.Fatalf("Detect with new qualifying run: err=%v len=%d, want 1", err, len(props2))
	}
	if err := det.DenyProposal(context.Background(), f.accountID, props2[0].ID, "tester"); err != nil {
		t.Fatalf("second DenyProposal: %v", err)
	}

	// 3. After the full DenyCooldown elapses with the queue still backed up, it proposes again.
	now = now.Add(30 * time.Minute)
	props3, err := det.Detect(context.Background())
	if err != nil || len(props3) != 1 {
		t.Fatalf("Detect after cooldown: err=%v len=%d, want 1", err, len(props3))
	}
}
