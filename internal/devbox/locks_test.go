package devbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
)

func TestShardedLockKeyDerivation(t *testing.T) {
	t.Parallel()
	if got1, got2 := devbox.AccountLockKey(1), devbox.AccountLockKey(1); got1 != got2 {
		t.Fatalf("AccountLockKey not deterministic: %d != %d", got1, got2)
	}
	if devbox.AccountLockKey(1) == devbox.AccountLockKey(2) {
		t.Fatalf("AccountLockKey(1) == AccountLockKey(2)")
	}
	if got1, got2 := devbox.BoxLockKey("box-a"), devbox.BoxLockKey("box-a"); got1 != got2 {
		t.Fatalf("BoxLockKey not deterministic: %d != %d", got1, got2)
	}
	if devbox.BoxLockKey("box-a") == devbox.BoxLockKey("box-b") {
		t.Fatalf("BoxLockKey(box-a) == BoxLockKey(box-b)")
	}
	if devbox.AccountLockKey(1) == devbox.BoxLockKey("1") {
		t.Fatalf("account and box lock key namespaces collided")
	}
	if devbox.AccountLockKey(1) == devbox.OrphanSweepLockKey || devbox.BoxLockKey("1") == devbox.OrphanSweepLockKey {
		t.Fatalf("sharded lock key collided with OrphanSweepLockKey")
	}
}

func TestShardedAccountLockDoesNotBlockOtherAccounts(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()

	for _, h := range []string{"ann-seed", "bob-seed"} {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen) VALUES ($1, $2)`, h, t0); err != nil {
			t.Fatal(err)
		}
		dbtest.Reader(t, d, h)
	}
	var annID, bobID int64
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'ann-seed'`).Scan(&annID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM host_keys WHERE host = 'bob-seed'`).Scan(&bobID); err != nil {
		t.Fatal(err)
	}

	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	rec := &devbox.Reconciler{
		DB:        d.Owner,
		Providers: map[string]devbox.Provider{fp.Name(): fp},
		Now:       func() time.Time { return now },
	}

	// Provision one box for Ann and one for Bob before locking Ann.
	annBox, err := rec.Provision(ctx, annID, "devbox-ann-1", fp.DefaultSpec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	bobBox, err := rec.Provision(ctx, bobID, "devbox-bob-1", fp.DefaultSpec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{annBox.HostName, bobBox.HostName} {
		if _, err := d.Owner.Exec(ctx, `UPDATE devbox_instances SET state = 'ready', ready_at = $2, last_active_at = $2 WHERE host_name = $1`, h, now); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(ctx, `UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = $2, connected = true WHERE name = $1`, h, now); err != nil {
			t.Fatal(err)
		}
	}

	// Hold Ann's sharded account advisory lock in another transaction.
	holder, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }()
	var locked bool
	if err := holder.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, devbox.AccountLockKey(annID)).Scan(&locked); err != nil || !locked {
		t.Fatalf("acquire ann account lock: locked=%v err=%v", locked, err)
	}

	// Bob's spend limit, max-active, and provision must proceed concurrently without blocking on Ann.
	opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	monthly := 75.0
	if _, err := rec.SaveSpendLimit(opCtx, bobID, "bob", devbox.LimitMonthly, &monthly, true); err != nil {
		t.Fatalf("SaveSpendLimit(bob) blocked or failed while ann locked: %v", err)
	}
	maxActive := 3
	if _, err := rec.SaveMaxActive(opCtx, bobID, "bob", &maxActive, true); err != nil {
		t.Fatalf("SaveMaxActive(bob) blocked or failed while ann locked: %v", err)
	}
	if _, err := rec.Provision(opCtx, bobID, "devbox-bob-2", fp.DefaultSpec, devbox.ProvisionOpts{}); err != nil {
		t.Fatalf("Provision(bob) blocked or failed while ann locked: %v", err)
	}

	// Advance clock by 2 hours: Reconcile must accrue Bob's box while skipping Ann's locked account.
	now = t0.Add(2 * time.Hour)
	if err := rec.Reconcile(opCtx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var annAccrued, bobAccrued float64
	if err := d.Owner.QueryRow(ctx, `SELECT accrued_usd FROM devbox_instances WHERE id = $1`, annBox.ID).Scan(&annAccrued); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT accrued_usd FROM devbox_instances WHERE id = $1`, bobBox.ID).Scan(&bobAccrued); err != nil {
		t.Fatal(err)
	}
	if annAccrued != 0.18 {
		t.Errorf("locked account ann accrued = %.2f, want unchanged 0.18", annAccrued)
	}
	if bobAccrued != 0.36 {
		t.Errorf("unlocked account bob accrued = %.2f, want updated 0.36", bobAccrued)
	}
}

func TestShardedBoxLockIsolatesBoxesWithinSameAccount(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	now := t0
	fp := devbox.NewFakeProvider("hetzner_auction")
	fp.Now = func() time.Time { return now }
	rec := &devbox.Reconciler{
		DB:             f.d.Owner,
		Providers:      map[string]devbox.Provider{fp.Name(): fp},
		MaxActiveBoxes: 3,
		Now:            func() time.Time { return now },
	}

	box1, err := rec.Provision(ctx, f.accountID, "devbox-shard-1", fp.DefaultSpec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	box2, err := rec.Provision(ctx, f.accountID, "devbox-shard-2", fp.DefaultSpec, devbox.ProvisionOpts{})
	if err != nil {
		t.Fatal(err)
	}
	// Put both boxes into wiping state.
	f.exec(`UPDATE devbox_instances SET state = 'wiping', wiping_started_at = $1 WHERE id IN ($2, $3)`, now, box1.ID, box2.ID)

	// Hold only box1's per-box advisory lock.
	holder, err := f.d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }()
	var locked bool
	if err := holder.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, devbox.BoxLockKey(box1.ID)).Scan(&locked); err != nil || !locked {
		t.Fatalf("acquire box1 lock: locked=%v err=%v", locked, err)
	}

	// Account-level spend limit update must NOT be blocked by a single box's wipe lock.
	opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	monthly := 60.0
	if _, err := rec.SaveSpendLimit(opCtx, f.accountID, "tester", devbox.LimitMonthly, &monthly, true); err != nil {
		t.Fatalf("SaveSpendLimit blocked by box1 lock: %v", err)
	}

	// Reconcile wipes both boxes; box2 must commit wipe and delete, while box1 must NOT delete
	// because its box lock prevented committing its wipe record.
	if err := rec.Reconcile(opCtx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	rec.WaitJobs()
	if fp.DeleteCount(box2.ProviderInstanceID) != 1 {
		t.Fatalf("box2 delete count = %d, want 1 (should not be blocked by box1 lock)", fp.DeleteCount(box2.ProviderInstanceID))
	}
	if fp.DeleteCount(box1.ProviderInstanceID) != 0 {
		t.Fatalf("box1 delete count = %d, want 0 while box1 lock is held", fp.DeleteCount(box1.ProviderInstanceID))
	}
}
