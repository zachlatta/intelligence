package db_test

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestBotAlertKeysSchemaAndRLS(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	const annID int64 = 1

	var botID, keyID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, runtime)
		VALUES ($1, 'ops-watch', 'Ops Watch', 'claude', 'm', 'claude', 'm', 'paseo') RETURNING id::text`, annID).Scan(&botID); err != nil {
		t.Fatalf("insert bot: %v", err)
	}

	now := time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)
	// Rejects expires_at <= created_at.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_alert_keys (account_id, bot_id, device_name, key_prefix, key_hash, created_at, expires_at)
		VALUES ($1, $2, 'ups-1', 'ibak_1234567', 'bad-exp-hash', $3, $3)`, annID, botID, now); err == nil {
		t.Fatal("expected check violation for expires_at <= created_at")
	}

	// Insert an active key and a revoked key.
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_alert_keys (account_id, bot_id, device_name, key_prefix, key_hash, created_at, expires_at)
		VALUES ($1, $2, 'garage-ups', 'ibak_abcdef1', 'hash-active', now() - interval '1 hour', now() + interval '30 days')
		RETURNING id::text`, annID, botID).Scan(&keyID); err != nil {
		t.Fatalf("insert active alert key: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_alert_keys (account_id, bot_id, device_name, key_prefix, key_hash, created_at, expires_at, revoked_at)
		VALUES ($1, $2, 'old-ups', 'ibak_revoked', 'hash-revoked', now() - interval '2 hours', now() + interval '30 days', now() - interval '10 minutes')`,
		annID, botID); err != nil {
		t.Fatalf("insert revoked alert key: %v", err)
	}

	// Verify bot_alert_key_status exposes active correctly and omits key_hash.
	var hasHash bool
	if err := d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'bot_alert_key_status' AND column_name = 'key_hash')`).Scan(&hasHash); err != nil {
		t.Fatal(err)
	}
	if hasHash {
		t.Fatal("bot_alert_key_status must not expose key_hash")
	}

	var activeCount, totalCount int
	if err := ann.QueryRow(ctx, `SELECT count(*) FILTER (WHERE active), count(*) FROM bot_alert_key_status WHERE bot_id = $1`, botID).
		Scan(&activeCount, &totalCount); err != nil {
		t.Fatalf("ann query bot_alert_key_status: %v", err)
	}
	if activeCount != 1 || totalCount != 2 {
		t.Fatalf("ann got active=%d total=%d, want 1 and 2", activeCount, totalCount)
	}

	var bobCount int
	if err := bob.QueryRow(ctx, `SELECT count(*) FROM bot_alert_key_status`).Scan(&bobCount); err != nil || bobCount != 0 {
		t.Fatalf("bob saw %d rows in bot_alert_key_status (err=%v)", bobCount, err)
	}
	if err := bob.QueryRow(ctx, `SELECT count(*) FROM bot_alert_keys`).Scan(&bobCount); err != nil || bobCount != 0 {
		t.Fatalf("bob saw %d rows in bot_alert_keys (err=%v)", bobCount, err)
	}

	// Insert a delivery row and check uniqueness + urgency constraint + RLS.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_alert_deliveries (account_id, key_id, bot_id, idempotency_key, urgency, title, body, created_at)
		VALUES ($1, $2, $3, 'evt-1', 'urgent', 'Power lost', 'On battery', $4)`,
		annID, keyID, botID, now); err != nil {
		t.Fatalf("insert delivery: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_alert_deliveries (account_id, key_id, bot_id, idempotency_key, urgency, title, body, created_at)
		VALUES ($1, $2, $3, 'evt-1', 'urgent', 'Power lost', 'On battery', $4)`,
		annID, keyID, botID, now); err == nil {
		t.Fatal("expected unique violation on duplicate (key_id, idempotency_key)")
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_alert_deliveries (account_id, key_id, bot_id, idempotency_key, urgency, title, body, created_at)
		VALUES ($1, $2, $3, 'evt-2', 'critical', 'Bad urgency', '', $4)`,
		annID, keyID, botID, now); err == nil {
		t.Fatal("expected check violation for urgency='critical'")
	}

	var annDeliveries, bobDeliveries int
	if err := ann.QueryRow(ctx, `SELECT count(*) FROM bot_alert_deliveries`).Scan(&annDeliveries); err != nil || annDeliveries != 1 {
		t.Fatalf("ann saw %d deliveries (err=%v)", annDeliveries, err)
	}
	if err := bob.QueryRow(ctx, `SELECT count(*) FROM bot_alert_deliveries`).Scan(&bobDeliveries); err != nil || bobDeliveries != 0 {
		t.Fatalf("bob saw %d deliveries (err=%v)", bobDeliveries, err)
	}
}
