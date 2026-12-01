package devbox_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// A person can propose a box with no queue pressure at all: the same quote, budget, active-box and
// one-pending checks as the detector, with only the queue threshold skipped.
func TestProposeByHandSkipsOnlyTheQueueThreshold(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	push := &fakePush{}
	rec, det := newTestDetector(f, fake, push, &now)

	var sessID string
	if err := f.d.Owner.QueryRow(context.Background(), `INSERT INTO grimm_sessions
		(account_id, host, repo, title, branch, created_at)
		VALUES ($1, 'seed-host', '/srv/repos/app', 'main', 'grimm-main', $2) RETURNING id`, f.accountID, now).Scan(&sessID); err != nil {
		t.Fatalf("insert grimm_session: %v", err)
	}

	// No queued runs at all: the detector proposes nothing, a person still can.
	if props, err := det.Detect(context.Background()); err != nil || len(props) != 0 {
		t.Fatalf("Detect with an empty queue: %v, len=%d", err, len(props))
	}
	p, err := det.Propose(context.Background(), f.accountID, "zach", sessID)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if p.Status != "pending" || p.HourlyUSD != fake.DefaultSpec.HourlyUSD || p.SessionID != sessID {
		t.Fatalf("proposal = %+v", p)
	}
	if !strings.Contains(p.TriggerReason, "Proposed by zach") {
		t.Errorf("trigger_reason = %q, want it to name who proposed it", p.TriggerReason)
	}
	var kind string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT kind FROM grimm_messages
		WHERE session_id = $1 AND data->>'proposalId' = $2`, sessID, p.ID).Scan(&kind); err != nil || kind != "devbox_proposal" {
		t.Fatalf("inline card: kind=%q err=%v", kind, err)
	}
	if n := len(push.records()); n != 0 {
		t.Errorf("a proposal made by hand pushed %d notifications, want 0", n)
	}

	// One pending proposal at a time.
	if _, err := det.Propose(context.Background(), f.accountID, "zach", ""); !errors.Is(err, devbox.ErrProposalPending) {
		t.Fatalf("second Propose = %v, want ErrProposalPending", err)
	}
	if err := det.DenyProposal(context.Background(), f.accountID, p.ID, "zach"); err != nil {
		t.Fatal(err)
	}

	// A denial's cooldown is about queued runs, so it does not block a proposal by hand.
	p2, err := det.Propose(context.Background(), f.accountID, "zach", "")
	if err != nil {
		t.Fatalf("Propose after a denial: %v", err)
	}
	if err := det.DenyProposal(context.Background(), f.accountID, p2.ID, "zach"); err != nil {
		t.Fatal(err)
	}

	// The quote must fit the per-box spend cap.
	fake.DefaultSpec.HourlyUSD = 3.00
	if _, err := det.Propose(context.Background(), f.accountID, "zach", ""); !errors.Is(err, devbox.ErrBoxSpendCapExceeded) {
		t.Fatalf("Propose over the spend cap = %v, want ErrBoxSpendCapExceeded", err)
	}
	fake.DefaultSpec.HourlyUSD = 0.18

	// A quote that fails is an error, not a silent no.
	fake.QuoteErr = errors.New("robot is down")
	if _, err := det.Propose(context.Background(), f.accountID, "zach", ""); err == nil || !strings.Contains(err.Error(), "robot is down") {
		t.Fatalf("Propose with a failing quote = %v", err)
	}
	fake.QuoteErr = nil

	// The active-box limit.
	if _, err := rec.Provision(context.Background(), f.accountID, "devbox-active-1", fake.DefaultSpec, devbox.ProvisionOpts{}); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if _, err := det.Propose(context.Background(), f.accountID, "zach", ""); !errors.Is(err, devbox.ErrMaxActiveBoxes) {
		t.Fatalf("Propose with a box running = %v, want ErrMaxActiveBoxes", err)
	}

	// The monthly budget.
	det.MaxActiveBoxes = 2
	f.exec(`UPDATE devbox_instances SET accrued_usd = 50.0 WHERE host_name = 'devbox-active-1'`)
	if _, err := det.Propose(context.Background(), f.accountID, "zach", ""); !errors.Is(err, devbox.ErrMonthlyBudgetExceeded) {
		t.Fatalf("Propose at the budget ceiling = %v, want ErrMonthlyBudgetExceeded", err)
	}
}

// A session id that is not the account's active session falls back to its latest active one.
func TestProposeByHandIgnoresAnotherAccountsSession(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	_, det := newTestDetector(f, fake, &fakePush{}, &now)

	p, err := det.Propose(context.Background(), f.accountID, "zach", "00000000-0000-0000-0000-000000000000")
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if p.SessionID != "" {
		t.Errorf("session_id = %q, want none", p.SessionID)
	}
	if _, err := det.Propose(context.Background(), f.accountID, "zach", "not-a-uuid"); !errors.Is(err, devbox.ErrProposalPending) {
		t.Fatalf("Propose with a malformed session id = %v, want ErrProposalPending", err)
	}
}

// Approval returns as soon as the box is recorded; Create runs on without the caller's context, so
// a browser tab that closes mid-provision never cancels the box.
func TestApproveProvisionsInTheBackground(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	_, det := newTestDetector(f, fake, &fakePush{}, &now)

	release := make(chan struct{})
	started := make(chan struct{})
	var createCtxErr error
	fake.SetCreateHook(func(ctx context.Context, _ devbox.CreateReq) error {
		close(started)
		<-release
		createCtxErr = ctx.Err()
		return nil
	})

	p, err := det.Propose(context.Background(), f.accountID, "zach", "")
	if err != nil {
		t.Fatal(err)
	}
	reqCtx, cancelReq := context.WithCancel(context.Background())
	inst, err := det.ApproveProposal(reqCtx, f.accountID, p.ID, "zach", devbox.ApprovalOpts{})
	if err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	if inst.State != "provisioning" || inst.ID == "" || inst.HostName == "" {
		t.Fatalf("instance = %+v, want a provisioning row", inst)
	}
	var linked string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT devbox_id::text FROM devbox_proposals WHERE id = $1`, p.ID).Scan(&linked); err != nil || linked != inst.ID {
		t.Fatalf("proposal devbox_id = %q, %v; want %s before Create finishes", linked, err, inst.ID)
	}

	// The tab closes while Create runs.
	<-started
	cancelReq()
	close(release)
	det.Wait()

	if createCtxErr != nil {
		t.Fatalf("Create's context ended with the request: %v", createCtxErr)
	}
	var providerID, state string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT provider_instance_id, state FROM devbox_instances WHERE id = $1`, inst.ID).
		Scan(&providerID, &state); err != nil {
		t.Fatal(err)
	}
	if providerID == "" || state != "provisioning" {
		t.Fatalf("after Create: provider_instance_id=%q state=%q", providerID, state)
	}
}

// A Create that fails leaves no ephemeral host or host key behind, in the background path too.
func TestCreateFailureRemovesTheEphemeralHostAndKey(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	rec, det := newTestDetector(f, fake, &fakePush{}, &now)
	fake.CreateErr = errors.New("no listing left")

	if _, err := rec.Provision(context.Background(), f.accountID, "devbox-fails-1", fake.DefaultSpec, devbox.ProvisionOpts{}); err == nil {
		t.Fatal("Provision succeeded with a failing Create")
	}
	assertNoHostRows(t, f, "devbox-fails-1")
	var state, reason, lastErr string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT state, delete_reason, last_error FROM devbox_instances WHERE host_name = 'devbox-fails-1'`).
		Scan(&state, &reason, &lastErr); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || reason != "provision_failed" || !strings.Contains(lastErr, "no listing left") {
		t.Fatalf("instance = %q/%q/%q", state, reason, lastErr)
	}

	p, err := det.Propose(context.Background(), f.accountID, "zach", "")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := det.ApproveProposal(context.Background(), f.accountID, p.ID, "zach", devbox.ApprovalOpts{})
	if err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	det.Wait()
	assertNoHostRows(t, f, inst.HostName)
	var effective, devboxState, devboxErr string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT effective_status, devbox_state, devbox_error FROM devbox_proposal_status WHERE id = $1`, p.ID).
		Scan(&effective, &devboxState, &devboxErr); err != nil {
		t.Fatal(err)
	}
	if effective != "approved" || devboxState != "failed" || !strings.Contains(devboxErr, "no listing left") {
		t.Fatalf("proposal status = %q/%q/%q", effective, devboxState, devboxErr)
	}
}

func assertNoHostRows(t *testing.T, f *fixture, host string) {
	t.Helper()
	var hosts, keys int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM hosts WHERE name = $1)::int,
		(SELECT count(*) FROM host_keys WHERE host = $1)::int`, host).Scan(&hosts, &keys); err != nil {
		t.Fatal(err)
	}
	if hosts != 0 || keys != 0 {
		t.Fatalf("%s left %d hosts and %d host_keys rows after a failed Create", host, hosts, keys)
	}
}
