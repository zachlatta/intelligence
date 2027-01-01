package devbox_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// saveLimit saves one spend limit as its owner would, past any large-raise question.
func saveLimit(t *testing.T, rec *devbox.Reconciler, f *fixture, name devbox.LimitName, usd *float64) {
	t.Helper()
	if _, err := rec.SaveSpendLimit(context.Background(), f.accountID, "zach", name, usd, true); err != nil {
		t.Fatalf("SaveSpendLimit(%s): %v", name, err)
	}
}

// spend records a finished box that cost usd this month.
func (f *fixture) spend(host string, usd float64) {
	f.t.Helper()
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, provider_instance_id, hourly_usd, state, created_at, hard_expires_at, accrued_usd, deleted_at, delete_reason)
		VALUES ($1, $2, 'hetzner_auction', $2, 1.0, 'deleted', $3, $4, $5, $4, 'idle')`,
		f.accountID, host, t0.Add(-2*time.Hour), t0.Add(-time.Hour), usd)
}

// With nothing saved the server's values apply; a saved value replaces its own and clearing it
// brings the server's back, each at once, with a history row for every real change.
func TestSpendLimitsSaveClearAndHistory(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	rec.MonthlyBudgetUSD, rec.BoxSpendCapUSD = 75, 5
	ctx := context.Background()

	l, err := rec.SpendLimits(ctx, f.accountID)
	if err != nil || l.MonthlyUSD != 75 || l.BoxUSD != 5 || l.SavedMonthlyUSD != nil || l.SavedBoxUSD != nil {
		t.Fatalf("limits with nothing saved = %+v, %v; want the server's $75 and $5", l, err)
	}

	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(45.5))
	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(45.5)) // the same again is no change
	saveLimit(t, rec, f, devbox.LimitBox, ptr(1.25))
	l, err = rec.SpendLimits(ctx, f.accountID)
	if err != nil || l.MonthlyUSD != 45.5 || l.BoxUSD != 1.25 || l.ServerMonthlyUSD != 75 || l.ServerBoxUSD != 5 {
		t.Fatalf("saved limits = %+v, %v", l, err)
	}
	saveLimit(t, rec, f, devbox.LimitMonthly, nil)
	l, err = rec.SpendLimits(ctx, f.accountID)
	if err != nil || l.MonthlyUSD != 75 || l.SavedMonthlyUSD != nil || l.BoxUSD != 1.25 {
		t.Fatalf("limits after clearing the monthly one = %+v, %v; want $75 and $1.25", l, err)
	}

	rows, err := f.d.Owner.Query(ctx, `SELECT limit_name || ' ' || coalesce(old_usd::text, '-') || ' ' || coalesce(new_usd::text, '-')
		|| ' ' || server_usd || ' ' || changed_by FROM devbox_spend_limit_changes WHERE account_id = $1 AND changed_at = $2 ORDER BY id`, f.accountID, t0)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	want := []string{"monthly - 45.5 75 zach", "box - 1.25 5 zach", "monthly 45.5 - 75 zach"}
	if !slices.Equal(got, want) {
		t.Errorf("history = %q, want %q", got, want)
	}
}

func TestSaveSpendLimitRefusesBadAmounts(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	for _, usd := range []float64{0, -1, 0.004, 10.005, math.NaN(), math.Inf(1), math.Inf(-1), 1e7} {
		if _, err := rec.SaveSpendLimit(context.Background(), f.accountID, "zach", devbox.LimitMonthly, &usd, true); !errors.Is(err, devbox.ErrInvalidLimit) {
			t.Errorf("saving %v: %v, want ErrInvalidLimit", usd, err)
		}
	}
	if _, err := rec.SaveSpendLimit(context.Background(), f.accountID, "zach", "weekly", ptr(5.0), true); !errors.Is(err, devbox.ErrInvalidLimit) {
		t.Errorf("an unknown limit: %v, want ErrInvalidLimit", err)
	}
	// The table refuses them too, whatever writes it.
	for _, v := range []string{"0", "-1", "'NaN'", "'Infinity'"} {
		if _, err := f.d.Owner.Exec(context.Background(), `INSERT INTO devbox_spend_limits (account_id, monthly_usd) VALUES ($1, `+v+`)`, f.accountID); err == nil {
			t.Errorf("devbox_spend_limits took monthly_usd = %s", v)
		}
	}
}

// Five times the limit in force or $500 above it is asked about once more; anything less, and
// lowering, is not. The limit in force counts, so clearing a low limit can be a large raise too.
func TestLargeRaisesNeedConfirming(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	rec.MonthlyBudgetUSD = 20
	ctx := context.Background()
	for _, tc := range []struct {
		from  float64
		to    *float64
		large bool
	}{
		{20, ptr(1000.0), true},
		{20, ptr(100.0), true},
		{20, ptr(99.99), false},
		{1000, ptr(1500.0), true},
		{1000, ptr(1499.99), false},
		{1000, ptr(1.0), false},
		{2, nil, true}, // back to the server's $20
		{5, nil, false},
	} {
		saveLimit(t, rec, f, devbox.LimitMonthly, &tc.from)
		_, err := rec.SaveSpendLimit(ctx, f.accountID, "zach", devbox.LimitMonthly, tc.to, false)
		var raise *devbox.LargeRaiseError
		if errors.As(err, &raise) != tc.large || (!tc.large && err != nil) {
			t.Errorf("$%v to %v: %v, want large = %v", tc.from, tc.to, err, tc.large)
			continue
		}
		if l, err := rec.SpendLimits(ctx, f.accountID); err != nil || (l.MonthlyUSD == tc.from) != tc.large {
			t.Errorf("$%v: limit now $%v, %v; a raise not confirmed changes nothing", tc.from, l.MonthlyUSD, err)
		}
		if tc.large && raise.FromUSD != tc.from {
			t.Errorf("large raise = %+v, want from $%v", raise, tc.from)
		}
	}
}

// One account's limits never apply to another.
func TestSpendLimitsArePerAccount(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(1.0))
	l, err := rec.SpendLimits(context.Background(), f.accountID+1000)
	if err != nil || l.MonthlyUSD != devbox.DefaultMonthlyBudgetUSD || l.SavedMonthlyUSD != nil {
		t.Fatalf("another account's limits = %+v, %v", l, err)
	}
}

// The saved monthly limit is what the running server's next proposal, approval and order go by.
func TestSavedMonthlyLimitGatesProposingApprovingAndOrdering(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	rec, det := newTestDetector(f, fake, &fakePush{}, &now) // the server allows $50
	ctx := context.Background()
	f.spend("devbox-spent", 20)

	p, err := det.Propose(ctx, f.accountID, "zach", "a test")
	if err != nil {
		t.Fatalf("Propose at $20 of $50: %v", err)
	}
	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(15.0)) // below what is spent
	if _, err := det.ApproveProposal(ctx, f.accountID, p.ID, "zach", devbox.ApprovalOpts{}); !errors.Is(err, devbox.ErrMonthlyBudgetExceeded) || !strings.Contains(err.Error(), "$15.00") {
		t.Errorf("approving over the lowered limit: %v, want ErrMonthlyBudgetExceeded naming $15.00", err)
	}
	if _, err := rec.Provision(ctx, f.accountID, "devbox-over", fake.DefaultSpec, devbox.ProvisionOpts{}); !errors.Is(err, devbox.ErrMonthlyBudgetExceeded) {
		t.Errorf("ordering over the lowered limit: %v, want ErrMonthlyBudgetExceeded", err)
	}
	if err := det.DenyProposal(ctx, f.accountID, p.ID, "zach"); err != nil {
		t.Fatal(err)
	}
	if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); !errors.Is(err, devbox.ErrMonthlyBudgetExceeded) {
		t.Errorf("proposing over the lowered limit: %v, want ErrMonthlyBudgetExceeded", err)
	}
	now = now.Add(devbox.DefaultDenyCooldown)
	f.queueForBox(now.Add(-15 * time.Minute))
	if props, err := det.Detect(ctx); err != nil || len(props) != 0 {
		t.Errorf("Detect over the lowered limit = %d proposals, %v; want none", len(props), err)
	}
	if n := len(fake.CreateReqs()); n != 0 {
		t.Fatalf("%d boxes ordered over the limit", n)
	}

	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(60.0))
	props, err := det.Detect(ctx)
	if err != nil || len(props) != 1 {
		t.Fatalf("Detect after raising the limit = %d proposals, %v; want 1", len(props), err)
	}
	if _, err := det.ApproveProposal(ctx, f.accountID, props[0].ID, "zach", devbox.ApprovalOpts{}); err != nil {
		t.Fatalf("approving after raising the limit: %v", err)
	}
	det.Wait()
	if n := len(fake.CreateReqs()); n != 1 {
		t.Fatalf("%d boxes ordered after raising the limit, want 1", n)
	}
}

// The saved limit per box is a ceiling: it caps new proposals, proposals made before it was
// lowered and orders, and a hand-typed cap or a dearer quote does not get past it.
func TestSavedBoxLimitCapsEveryNewBox(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	fake.DefaultSpec.HourlyUSD = 0.25
	rec, det := newTestDetector(f, fake, &fakePush{}, &now)
	ctx := context.Background()

	before, err := det.Propose(ctx, f.accountID, "zach", "a test")
	if err != nil || before.SpendCapUSD != devbox.DefaultBoxSpendCapUSD {
		t.Fatalf("proposal under the server's limit: cap $%v, %v", before.SpendCapUSD, err)
	}
	saveLimit(t, rec, f, devbox.LimitBox, ptr(1.0))
	if _, err := det.ApproveProposal(ctx, f.accountID, before.ID, "zach", devbox.ApprovalOpts{SpendCapUSD: ptr(2.0)}); !errors.Is(err, devbox.ErrInvalidCaps) || !strings.Contains(err.Error(), "$1.00") {
		t.Errorf("approving with a cap over the limit per box: %v, want ErrInvalidCaps naming $1.00", err)
	}
	inst, err := det.ApproveProposal(ctx, f.accountID, before.ID, "zach", devbox.ApprovalOpts{})
	if err != nil {
		t.Fatal(err)
	}
	det.Wait()
	if inst.SpendCapUSD != 1 || !inst.HardExpiresAt.Equal(t0.Add(4*time.Hour)) || fake.CreateReqs()[0].SpendCapUSD != 1 {
		t.Errorf("box from an older proposal: cap $%v until %v (order cap $%v), want $1 for 4 h", inst.SpendCapUSD, inst.HardExpiresAt, fake.CreateReqs()[0].SpendCapUSD)
	}
	f.exec(`UPDATE devbox_instances SET state = 'deleted'`)

	p, err := det.ProposeWithOpts(ctx, f.accountID, "zach", devbox.ProposeOpts{Reason: "a test", Quote: devbox.QuoteOverrides{MaxHourlyUSD: ptr(0.90)}})
	if err != nil || p.SpendCapUSD != 1 {
		t.Errorf("proposal with a dearer ceiling: cap $%v, %v; want the saved $1", p.SpendCapUSD, err)
	}
	if err := det.DenyProposal(ctx, f.accountID, p.ID, "zach"); err != nil {
		t.Fatal(err)
	}
	if inst, err := rec.Provision(ctx, f.accountID, "devbox-asks-more", fake.DefaultSpec, devbox.ProvisionOpts{SpendCapUSD: 2}); err != nil || inst.SpendCapUSD != 1 {
		t.Errorf("order asking for a $2 cap: $%v, %v; want $1", inst.SpendCapUSD, err)
	}
	f.exec(`UPDATE devbox_instances SET state = 'deleted'`)

	// A box whose first hour costs more than the limit is not proposed or ordered at all.
	saveLimit(t, rec, f, devbox.LimitBox, ptr(0.20))
	if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); !errors.Is(err, devbox.ErrBoxSpendCapExceeded) {
		t.Errorf("proposing a $0.25/h box under $0.20: %v, want ErrBoxSpendCapExceeded", err)
	}
	if _, err := rec.Provision(ctx, f.accountID, "devbox-dear", fake.DefaultSpec, devbox.ProvisionOpts{}); !errors.Is(err, devbox.ErrBoxSpendCapExceeded) {
		t.Errorf("ordering a $0.25/h box under $0.20: %v, want ErrBoxSpendCapExceeded", err)
	}

	// The monthly limit bounds a box too.
	saveLimit(t, rec, f, devbox.LimitBox, ptr(40.0))
	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(6.0))
	if p, err := det.Propose(ctx, f.accountID, "zach", "a test"); err != nil || p.SpendCapUSD != 6 {
		t.Errorf("cap with $40 per box and $6 a month: $%v, %v; want $6", p.SpendCapUSD, err)
	}
}

// Lowering either limit leaves a running box alone: it keeps the cap it was ordered with.
func TestLoweringLimitsDoesNotStopARunningBox(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	rec, _ := newTestDetector(f, fake, &fakePush{}, &now)
	ctx := context.Background()
	inst, err := rec.Provision(ctx, f.accountID, "devbox-running", fake.DefaultSpec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	f.markReady(inst.HostName, now)
	f.insertRun(inst.HostName, "running", now) // busy, so not idle
	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(0.01))
	saveLimit(t, rec, f, devbox.LimitBox, ptr(0.01))
	now = t0.Add(90 * time.Minute)
	f.exec(`UPDATE hosts SET last_seen = $2 WHERE name = $1`, inst.HostName, now)
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if state, reason, _, _, _, _, accrued := f.instanceRow(inst.ID); state != "ready" || reason != "" || accrued <= 0.01 {
		t.Fatalf("after lowering both limits: state %q, reason %q, accrued $%v; want it still running", state, reason, accrued)
	}
	var capUSD float64
	if err := f.d.Owner.QueryRow(ctx, `SELECT spend_cap_usd FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&capUSD); err != nil || capUSD != devbox.DefaultBoxSpendCapUSD {
		t.Errorf("running box's cap = $%v, %v; want the one it was ordered with", capUSD, err)
	}
}

// Raising the monthly limit re-arms the 50, 80 and 100% alerts for the new amount: each is sent
// again once spend is past it, once. The rows a server from before this wrote count too, and its
// own insert still works on them.
func TestRaisingTheMonthlyLimitRearmsBudgetAlerts(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	push := &fakePush{}
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), push, &now)
	rec.MonthlyBudgetUSD = 25
	ctx := context.Background()
	alerts := func(step string, want ...string) {
		t.Helper()
		before := len(push.records())
		for range 2 { // the second pass must add nothing
			if err := rec.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
		}
		var got []string
		for _, p := range push.records()[before:] {
			got = append(got, p.Msg.Title+": "+p.Msg.Body)
		}
		ok := len(got) == len(want)
		for i := range min(len(got), len(want)) {
			ok = ok && strings.Contains(got[i], want[i])
		}
		if !ok {
			t.Fatalf("%s: alerts = %q, want %q", step, got, want)
		}
	}

	// All three were sent this month against $25, by an older server.
	f.spend("devbox-a", 26)
	for _, pct := range []int{50, 80, 100} {
		f.exec(`INSERT INTO devbox_budget_alerts (account_id, month, threshold_pct, spent_usd, ceiling_usd) VALUES ($1, '2026-11', $2, 26, 25)`, f.accountID, pct)
	}
	alerts("already sent")
	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(120.0))
	alerts("$26 of $120")
	f.spend("devbox-b", 40)
	alerts("$66 of $120", "$66.00 of $120.00 (50%)")
	f.spend("devbox-c", 35)
	alerts("$101 of $120", "$101.00 of $120.00 (80%)")

	// Lowering sends only what the lower limit newly reaches; going back up to $120 repeats nothing.
	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(75.0))
	alerts("$101 of $75", "$101.00 of $75.00 (100%)")
	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(120.0))
	alerts("back to $120")
	f.spend("devbox-d", 20)
	alerts("$121 of $120", "$121.00 of $120.00 (100%)")

	tags := map[string]bool{}
	for _, p := range push.records() {
		if tags[p.Msg.Tag] {
			t.Errorf("tag %q used twice: a phone replaces the first alert without a sound", p.Msg.Tag)
		}
		tags[p.Msg.Tag] = true
	}

	// What a server rolled back to runs on these rows.
	tag, err := f.d.Owner.Exec(ctx, `INSERT INTO devbox_budget_alerts (account_id, month, threshold_pct, spent_usd, ceiling_usd, sent_at)
		VALUES ($1, '2026-11', 100, 121, 25, now()) ON CONFLICT (account_id, month, threshold_pct) DO NOTHING`, f.accountID)
	if err != nil || tag.RowsAffected() != 0 {
		t.Errorf("the previous server's insert: %d rows, %v; want a clean no-op", tag.RowsAffected(), err)
	}
}

// SQL can read what the server enforces: what the account saved (devbox_spend_limits), else the
// server's own value (devbox_spend_limit_server).
func TestSpendLimitTablesMatchTheServer(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := time.Now().UTC()
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	rec.MonthlyBudgetUSD, rec.BoxSpendCapUSD, rec.MaxActiveBoxes = 75, 5, 2
	ctx := context.Background()
	check := func(step string, want devbox.SpendLimits) {
		t.Helper()
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		var got devbox.SpendLimits
		if err := f.d.Owner.QueryRow(ctx, `SELECT coalesce(l.monthly_usd, s.monthly_usd), coalesce(l.box_usd, s.box_usd), coalesce(l.max_active, s.max_active)
			FROM devbox_spend_limit_server s LEFT JOIN devbox_spend_limits l ON l.account_id = $1`, f.accountID).
			Scan(&got.MonthlyUSD, &got.BoxUSD, &got.MaxActive); err != nil {
			t.Fatal(err)
		}
		if got.MonthlyUSD != want.MonthlyUSD || got.BoxUSD != want.BoxUSD || got.MaxActive != want.MaxActive {
			t.Errorf("%s: the tables say %+v, want %+v", step, got, want)
		}
		l, err := rec.SpendLimits(ctx, f.accountID)
		if err != nil || l.MonthlyUSD != got.MonthlyUSD || l.BoxUSD != got.BoxUSD || l.MaxActive != got.MaxActive {
			t.Errorf("%s: the tables say %+v, the server enforces %+v (%v)", step, got, l, err)
		}
	}
	check("nothing saved", devbox.SpendLimits{MonthlyUSD: 75, BoxUSD: 5, MaxActive: 2})
	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(12.0))
	saveMaxActive(t, rec, f, ptr(4))
	rec.BoxSpendCapUSD, rec.MaxActiveBoxes = 4, 3 // a deploy changed the env
	check("$12 and 4 saved, and new server values", devbox.SpendLimits{MonthlyUSD: 12, BoxUSD: 4, MaxActive: 4})
}
