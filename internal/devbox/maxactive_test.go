package devbox_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/devbox"
)

// saveMaxActive saves how many boxes may be active at once as the owner's browser would, past any
// large-raise question.
func saveMaxActive(t *testing.T, rec *devbox.Reconciler, f *fixture, n *int) {
	t.Helper()
	ctx := audit.WithActor(context.Background(), audit.Actor{Kind: audit.ActorBrowser, ID: "zach"})
	if _, err := rec.SaveMaxActive(ctx, f.accountID, "zach", n, true); err != nil {
		t.Fatalf("SaveMaxActive: %v", err)
	}
}

// With nothing saved the server's count applies (its own default when it sets none); a saved one
// replaces it and clearing brings it back, each at once and with a history row for a real change.
// The spend limits keep theirs throughout, and all three share one history.
func TestMaxActiveSaveClearAndHistory(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	check := func(step string, inForce, server int, saved bool) {
		t.Helper()
		l, err := rec.SpendLimits(context.Background(), f.accountID)
		if err != nil || l.MaxActive != inForce || l.ServerMaxActive != server || (l.SavedMaxActive != nil) != saved {
			t.Fatalf("%s: %+v, %v; want %d in force, the server's %d, saved %v", step, l, err, inForce, server, saved)
		}
	}
	check("a server that sets none", devbox.DefaultMaxActiveBoxes, devbox.DefaultMaxActiveBoxes, false)
	rec.MaxActiveBoxes = 2
	check("nothing saved", 2, 2, false)

	saveMaxActive(t, rec, f, ptr(4))
	now = now.Add(time.Minute)
	saveMaxActive(t, rec, f, ptr(4)) // the same again is no change
	check("saved 4", 4, 2, true)
	saveLimit(t, rec, f, devbox.LimitBox, ptr(1.25))
	check("after a spend limit is saved", 4, 2, true)
	now = now.Add(time.Minute)
	saveMaxActive(t, rec, f, nil)
	check("cleared", 2, 2, false)
	if l, err := rec.SpendLimits(context.Background(), f.accountID); err != nil || l.BoxUSD != 1.25 {
		t.Errorf("the limit per box after clearing the count = $%v, %v; want the saved $1.25", l.BoxUSD, err)
	}

	rows, err := f.d.Owner.Query(context.Background(), `SELECT limit_name || ' ' || unit || ' ' || coalesce(old_value::text, '-') || ' ' || coalesce(new_value::text, '-')
		|| ' ' || server_value || ' ' || changed_by FROM devbox_spend_limit_history WHERE account_id = $1 ORDER BY changed_at`, f.accountID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if want := []string{"active count - 4 2 zach", "box usd - 1.25 2.5 zach", "active count 4 - 2 zach"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("history = %q, %v; want %q", got, err, want)
	}
	if err := db.CheckContract(context.Background(), f.d.Owner, f.d.Readonly); err != nil {
		t.Errorf("the read-only SQL contract: %v", err)
	}
}

func TestSaveMaxActiveRefusesBadCounts(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	for _, n := range []int{0, -1, devbox.MaxMaxActive + 1, 1 << 40} {
		if _, err := rec.SaveMaxActive(context.Background(), f.accountID, "zach", &n, true); !errors.Is(err, devbox.ErrInvalidLimit) {
			t.Errorf("saving %d: %v, want ErrInvalidLimit", n, err)
		}
	}
	// The table refuses them too, whatever writes it.
	for _, v := range []string{"0", "-1", "51"} {
		if _, err := f.d.Owner.Exec(context.Background(), `INSERT INTO devbox_spend_limits (account_id, max_active) VALUES ($1, `+v+`)`, f.accountID); err == nil {
			t.Errorf("devbox_spend_limits took max_active = %s", v)
		}
	}
	saveMaxActive(t, rec, f, ptr(devbox.MaxMaxActive))
}

// Five times the count in force, or five more, is asked about once more; anything less, and
// lowering, is not. Clearing a low count can be a large raise too.
func TestLargeMaxActiveRaisesNeedConfirming(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	rec.MaxActiveBoxes = 6
	for _, tc := range []struct {
		from  int
		to    *int
		large bool
	}{
		{1, ptr(4), false},
		{1, ptr(5), true},
		{3, ptr(7), false},
		{3, ptr(8), true},
		{20, ptr(1), false},
		{1, nil, true}, // back to the server's 6
		{2, nil, false},
	} {
		saveMaxActive(t, rec, f, &tc.from)
		_, err := rec.SaveMaxActive(context.Background(), f.accountID, "zach", tc.to, false)
		var raise *devbox.LargeActiveRaiseError
		if errors.As(err, &raise) != tc.large || (!tc.large && err != nil) {
			t.Errorf("%d to %v: %v, want large = %v", tc.from, tc.to, err, tc.large)
			continue
		}
		if tc.large && raise.From != tc.from {
			t.Errorf("large raise = %+v, want from %d", raise, tc.from)
		}
		if l, err := rec.SpendLimits(context.Background(), f.accountID); err != nil || (l.MaxActive == tc.from) != tc.large {
			t.Errorf("%d: now %d, %v; a raise not confirmed changes nothing", tc.from, l.MaxActive, err)
		}
	}
	if l, err := rec.SpendLimits(context.Background(), f.accountID+1000); err != nil || l.MaxActive != 6 || l.SavedMaxActive != nil {
		t.Errorf("another account's = %+v, %v; want the server's 6", l, err)
	}
}

// The saved count is what the running server's next detection, proposal and approval go by, and
// raising it orders nothing by itself.
func TestSavedMaxActiveGatesDetectingProposingAndApproving(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	rec, det := newTestDetector(f, fake, &fakePush{}, &now)
	ctx := context.Background()
	if _, err := rec.Provision(ctx, f.accountID, "devbox-first", fake.DefaultSpec, devbox.ProvisionOpts{}); err != nil {
		t.Fatal(err)
	}
	ordered := func(step string, want int) {
		t.Helper()
		det.Wait()
		if n := len(fake.CreateReqs()); n != want {
			t.Fatalf("%s: %d boxes ordered, want %d", step, n, want)
		}
	}
	f.queueForBox(now.Add(-15 * time.Minute))
	detect := func(step string, want int) []devbox.Proposal {
		t.Helper()
		props, err := det.Detect(ctx)
		if err != nil || len(props) != want {
			t.Fatalf("%s: Detect = %d proposals, %v; want %d", step, len(props), err, want)
		}
		return props
	}
	detect("one box, the server's limit of 1", 0)
	if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); !errors.Is(err, devbox.ErrMaxActiveBoxes) || !strings.Contains(err.Error(), "at most 1") {
		t.Errorf("Propose at the server's limit = %v, want ErrMaxActiveBoxes naming it", err)
	}

	saveMaxActive(t, rec, f, ptr(2))
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	ordered("raised to 2", 1)
	p := detect("raised to 2", 1)[0]
	ordered("proposed", 1)

	saveMaxActive(t, rec, f, ptr(1))
	if _, err := det.ApproveProposal(ctx, f.accountID, p.ID, "zach", devbox.ApprovalOpts{}); !errors.Is(err, devbox.ErrMaxActiveBoxes) {
		t.Errorf("approving after lowering to 1 = %v, want ErrMaxActiveBoxes", err)
	}
	ordered("lowered to 1", 1)

	saveMaxActive(t, rec, f, ptr(2))
	if _, err := det.ApproveProposal(ctx, f.accountID, p.ID, "zach", devbox.ApprovalOpts{}); err != nil {
		t.Fatalf("approving after raising to 2 again: %v", err)
	}
	ordered("approved", 2)
	if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); !errors.Is(err, devbox.ErrMaxActiveBoxes) {
		t.Errorf("Propose with 2 of 2 = %v, want ErrMaxActiveBoxes", err)
	}

	saveMaxActive(t, rec, f, ptr(3))
	if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); err != nil {
		t.Errorf("Propose with 2 of 3: %v", err)
	}
}

// Room for more boxes is not money for them: the monthly limit and the limit per box still refuse.
func TestRaisingMaxActiveNeverPassesTheSpendLimits(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	fake.DefaultSpec.HourlyUSD = 0.25
	rec, det := newTestDetector(f, fake, &fakePush{}, &now)
	ctx := context.Background()
	saveMaxActive(t, rec, f, ptr(devbox.MaxMaxActive))

	p, err := det.Propose(ctx, f.accountID, "zach", "a test")
	if err != nil {
		t.Fatal(err)
	}
	f.spend("devbox-spent", 20)
	saveLimit(t, rec, f, devbox.LimitMonthly, ptr(15.0))
	if _, err := det.ApproveProposal(ctx, f.accountID, p.ID, "zach", devbox.ApprovalOpts{}); !errors.Is(err, devbox.ErrMonthlyBudgetExceeded) {
		t.Errorf("approving over the monthly limit = %v, want ErrMonthlyBudgetExceeded", err)
	}
	if err := det.DenyProposal(ctx, f.accountID, p.ID, "zach"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(devbox.DefaultDenyCooldown)
	f.queueForBox(now.Add(-15 * time.Minute))
	if props, err := det.Detect(ctx); err != nil || len(props) != 0 {
		t.Errorf("Detect over the monthly limit = %d proposals, %v; want none", len(props), err)
	}
	if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); !errors.Is(err, devbox.ErrMonthlyBudgetExceeded) {
		t.Errorf("Propose over the monthly limit = %v, want ErrMonthlyBudgetExceeded", err)
	}

	saveLimit(t, rec, f, devbox.LimitMonthly, nil)
	saveLimit(t, rec, f, devbox.LimitBox, ptr(0.20))
	if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); !errors.Is(err, devbox.ErrBoxSpendCapExceeded) {
		t.Errorf("Propose a $0.25/h box under $0.20 = %v, want ErrBoxSpendCapExceeded", err)
	}
	if n := len(fake.CreateReqs()); n != 0 {
		t.Errorf("%d boxes ordered past the spend limits", n)
	}
}

// Lowering the count below what runs leaves every box running: it only refuses new ones, until
// fewer run than the count.
func TestLoweringMaxActiveStopsNoRunningBox(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	rec, det := newTestDetector(f, fake, &fakePush{}, &now)
	ctx := context.Background()
	saveMaxActive(t, rec, f, ptr(3))
	var ids []string
	for _, host := range []string{"devbox-a", "devbox-b", "devbox-c"} {
		inst, err := rec.Provision(ctx, f.accountID, host, fake.DefaultSpec, devbox.ProvisionOpts{})
		if err != nil {
			t.Fatal(err)
		}
		f.markReady(host, now)
		f.insertRun(host, "running", now) // busy, so not idle
		ids = append(ids, inst.ID)
	}
	saveMaxActive(t, rec, f, ptr(1))
	for range 3 {
		now = now.Add(20 * time.Minute)
		f.exec(`UPDATE hosts SET last_seen = $1 WHERE ephemeral`, now)
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := det.Detect(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range ids {
		if state, reason, _, _, _, _, _ := f.instanceRow(id); state != "ready" || reason != "" {
			t.Errorf("after lowering to 1: box %s is %q (%s), want it still running", id, state, reason)
		}
	}
	for left := 3; left > 0; left-- {
		if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); !errors.Is(err, devbox.ErrMaxActiveBoxes) {
			t.Errorf("Propose with %d running of 1 = %v, want ErrMaxActiveBoxes", left, err)
		}
		f.exec(`UPDATE devbox_instances SET state = 'deleted' WHERE id = $1`, ids[left-1])
	}
	if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); err != nil {
		t.Errorf("Propose once none runs: %v", err)
	}
}

// devbox_spend_limit_status says in SQL what the server enforces and how many boxes are active.
func TestMaxActiveInTheStatusView(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	rec, _ := newTestDetector(f, fake, &fakePush{}, &now)
	rec.MaxActiveBoxes = 2
	ctx := context.Background()
	if _, err := rec.Provision(ctx, f.accountID, "devbox-one", fake.DefaultSpec, devbox.ProvisionOpts{}); err != nil {
		t.Fatal(err)
	}
	f.spend("devbox-gone", 1)
	check := func(step string, inForce, server, active int, saved *int) {
		t.Helper()
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		var gotInForce, gotServer, gotActive int
		var gotSaved *int
		if err := f.d.Owner.QueryRow(ctx, `SELECT max_active, server_max_active, active_now, saved_max_active FROM devbox_spend_limit_status WHERE account_id = $1`, f.accountID).
			Scan(&gotInForce, &gotServer, &gotActive, &gotSaved); err != nil {
			t.Fatal(err)
		}
		if n, err := rec.ActiveBoxes(ctx, f.accountID); err != nil || n != gotActive {
			t.Errorf("%s: the view counts %d active, the server %d (%v)", step, gotActive, n, err)
		}
		if gotInForce != inForce || gotServer != server || gotActive != active || (saved == nil) != (gotSaved == nil) || (saved != nil && *saved != *gotSaved) {
			t.Errorf("%s: max %d, server %d, active %d, saved %v", step, gotInForce, gotServer, gotActive, gotSaved)
		}
	}
	check("nothing saved", 2, 2, 1, nil)
	saveMaxActive(t, rec, f, ptr(4))
	rec.MaxActiveBoxes = 3 // a deploy changed the env
	check("saved 4", 4, 3, 1, ptr(4))
}

// The server from before this column runs on its schema: these are its own statements, and none of
// them loses the saved count.
func TestThePreviousServersSQLRunsBesideMaxActive(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	saveMaxActive(t, rec, f, ptr(3))
	f.exec(`INSERT INTO devbox_spend_limits (account_id, monthly_usd, box_usd, updated_at, updated_by)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (account_id) DO UPDATE SET monthly_usd = $2, box_usd = $3, updated_at = $4, updated_by = $5`, f.accountID, 25.0, nil, now, "zach")
	f.exec(`INSERT INTO devbox_spend_limit_changes (account_id, limit_name, old_usd, new_usd, server_usd, changed_by, changed_at, caller)
		VALUES ($1, 'monthly', NULL, 25, 50, 'zach', $2, NULL)`, f.accountID, now)
	for range 2 {
		f.exec(`INSERT INTO devbox_spend_limit_server AS s (monthly_usd, box_usd, updated_at) VALUES ($1, $2, $3)
			ON CONFLICT (only_row) DO UPDATE SET monthly_usd = $1, box_usd = $2, updated_at = $3
			WHERE (s.monthly_usd, s.box_usd) IS DISTINCT FROM ($1, $2)`, 50.0, 2.5, now)
	}
	// Its Settings page reads this table and takes every row for dollars: a count is not in it.
	var changes int
	var server float64
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT count(*), min(server_usd) FROM devbox_spend_limit_changes`).Scan(&changes, &server); err != nil || changes != 1 || server != 50 {
		t.Errorf("the previous server's history = %d rows, server $%v, %v; want its own one", changes, server, err)
	}
	l, err := rec.SpendLimits(context.Background(), f.accountID)
	if err != nil || l.MaxActive != 3 || l.MonthlyUSD != 25 {
		t.Errorf("after the previous server saved $25: %+v, %v; want 3 at once kept", l, err)
	}
	// Before a server that knows the count has published its own, the view leaves it empty.
	var serverMax *int
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT server_max_active FROM devbox_spend_limit_status WHERE account_id = $1`, f.accountID).Scan(&serverMax); err != nil || serverMax != nil {
		t.Errorf("server_max_active = %v, %v; want NULL", serverMax, err)
	}
}
