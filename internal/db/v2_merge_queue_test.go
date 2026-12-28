package db_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func seedV2Train(t *testing.T, d dbtest.DB, account int64, repo, host, state, runtime string) string {
	t.Helper()
	var endedAt any
	var phase any
	if state == "releasing" {
		phase = "checking"
	} else {
		endedAt = time.Now().UTC()
	}
	var id string
	err := d.Owner.QueryRow(ctx, `INSERT INTO repo_merge_trains
		(account_id, repo, mode, state, position, host, runtime, container_id, release_phase, created_at, ended_at)
		VALUES ($1, $2, 'land', $3, 1, $4, $5, 'it-test-g0', $6, now(), $7)
		RETURNING id::text`,
		account, repo, state, host, runtime, phase, endedAt).Scan(&id)
	if err != nil {
		t.Fatalf("seed train: %v", err)
	}
	return id
}

func TestV2ContainerMergeQueueSchemaAndBrokerGrants(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, _, _ = twoAccounts(t, d)
	r := seedGateway(t, d, 2, "bob")

	// Both the read-only SQL contract and the secret-broker role contract must hold.
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("CheckContract: %v", err)
	}
	b := brokerPool(t, d)
	if err := db.CheckSecretBrokerRole(ctx, b); err != nil {
		t.Fatalf("CheckSecretBrokerRole: %v", err)
	}

	// repo_queue_settings new columns and jsonb object checks.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO repo_queue_settings
		(account_id, repo, mode, file_mode, land_policy, land_rules, observed_release_rules, observed_release_rules_sha, observed_release_rules_error, observed_release_rules_at)
		VALUES (2, 'github.com/acme/app', 'land', 'land', 'policy-1', '{"branch":"main"}'::jsonb, '{"branch":"main"}'::jsonb, 'abc123', '', now())`); err != nil {
		t.Fatalf("insert repo_queue_settings with v2 columns: %v", err)
	}
	for _, bad := range []string{
		`UPDATE repo_queue_settings SET land_rules = '[]'::jsonb WHERE account_id = 2`,
		`UPDATE repo_queue_settings SET observed_release_rules = '"str"'::jsonb WHERE account_id = 2`,
	} {
		if _, err := d.Owner.Exec(ctx, bad); err == nil {
			t.Errorf("accepted non-object jsonb: %s", bad)
		}
	}

	// repo_merge_trains new runtime check constraint.
	trainID := seedV2Train(t, d, 2, "github.com/acme/app", "bob-host", "releasing", "container")
	if _, err := d.Owner.Exec(ctx, `UPDATE repo_merge_trains SET runtime = 'bogus' WHERE id = $1`, trainID); err == nil {
		t.Error("accepted invalid repo_merge_trains.runtime")
	}

	// intelligence_secret_broker can SELECT land_policy, land_rules on repo_queue_settings and
	// runtime, container_id on repo_merge_trains, and CANNOT write either table.
	var policy string
	var rules []byte
	if err := b.QueryRow(ctx, `SELECT land_policy, land_rules FROM repo_queue_settings WHERE account_id = 2 AND repo = 'github.com/acme/app'`).
		Scan(&policy, &rules); err != nil || policy != "policy-1" || !strings.Contains(string(rules), `"main"`) {
		t.Fatalf("broker select repo_queue_settings: policy=%q rules=%q err=%v", policy, string(rules), err)
	}
	var rt, cid string
	if err := b.QueryRow(ctx, `SELECT runtime, container_id FROM repo_merge_trains WHERE id = $1`, trainID).
		Scan(&rt, &cid); err != nil || rt != "container" || cid != "it-test-g0" {
		t.Fatalf("broker select repo_merge_trains: runtime=%q container_id=%q err=%v", rt, cid, err)
	}
	for _, write := range []string{
		`UPDATE repo_queue_settings SET land_rules = '{}'::jsonb WHERE account_id = 2`,
		`UPDATE repo_merge_trains SET runtime = 'host' WHERE id = '` + trainID + `'`,
	} {
		if _, err := b.Exec(ctx, write); err == nil {
			t.Errorf("broker was allowed to write: %s", write)
		}
	}

	// run_credentials ownership constraint: exactly one of run_id, bot_turn_id, train_id.
	if _, err := d.Owner.Exec(ctx, `INSERT INTO run_credentials
		(account_id, host, container_id, token_hash, hard_expires_at)
		VALUES (2, 'bob-host', 'c-none', decode(repeat('11', 32), 'hex'), now() + interval '1 hour')`); err == nil {
		t.Error("accepted run_credentials with zero owners")
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO run_credentials
		(account_id, run_id, train_id, host, container_id, token_hash, hard_expires_at)
		VALUES (2, $1, $2, 'bob-host', 'c-both', decode(repeat('22', 32), 'hex'), now() + interval '1 hour')`, r.run, trainID); err == nil {
		t.Error("accepted run_credentials with both run_id and train_id")
	}

	// Exactly one live run_credential per train.
	var credID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO run_credentials
		(account_id, train_id, host, container_id, token_hash, hard_expires_at)
		VALUES (2, $1, 'bob-host', 'it-test-g0', decode(repeat('33', 32), 'hex'), now() + interval '1 hour')
		RETURNING id::text`, trainID).Scan(&credID); err != nil {
		t.Fatalf("insert train run_credential: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO run_credentials
		(account_id, train_id, host, container_id, token_hash, hard_expires_at)
		VALUES (2, $1, 'bob-host', 'it-test-g1', decode(repeat('44', 32), 'hex'), now() + interval '1 hour')`, trainID); err == nil {
		t.Error("accepted second live run_credential for the same train")
	}

	// A derived gateway credential under the train root.
	var derivedID string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO derived_credentials
		(account_id, run_credential_id, kind, host, token_hash, delivery, routes, expires_at)
		VALUES (2, $1, 'gateway', 'bob-host', decode(repeat('55', 32), 'hex'), 'exec_env', ARRAY['git', 'land'], now() + interval '1 hour')
		RETURNING id::text`, credID).Scan(&derivedID); err != nil {
		t.Fatalf("insert derived credential: %v", err)
	}

	// Listen on run_credential_revoked before ending the train.
	listenConn, err := d.Owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer listenConn.Release()
	if _, err := listenConn.Exec(ctx, `LISTEN run_credential_revoked`); err != nil {
		t.Fatal(err)
	}

	// Ending the train revokes the root credential, cascades to derived_credentials, and emits NOTIFY.
	if _, err := d.Owner.Exec(ctx, `UPDATE repo_merge_trains
		SET state = 'superseded', release_phase = 'closed', ended_at = now()
		WHERE id = $1`, trainID); err != nil {
		t.Fatalf("end train: %v", err)
	}

	var reason string
	var rootRevoked, derivedRevoked bool
	if err := d.Owner.QueryRow(ctx, `SELECT revoked_at IS NOT NULL, revoke_reason FROM run_credentials WHERE id = $1`, credID).
		Scan(&rootRevoked, &reason); err != nil || !rootRevoked || reason != "run_ended" {
		t.Fatalf("train root after end: revoked=%v reason=%q err=%v", rootRevoked, reason, err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM derived_credentials WHERE id = $1`, derivedID).
		Scan(&derivedRevoked); err != nil || !derivedRevoked {
		t.Fatalf("derived credential after train end: revoked=%v err=%v", derivedRevoked, err)
	}

	wantPayloads := map[string]bool{"rc:" + credID: false, "dc:" + derivedID: false}
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for len(wantPayloads) > 0 {
		n, err := listenConn.Conn().WaitForNotification(waitCtx)
		if err != nil {
			t.Fatalf("waiting for run_credential_revoked notifications (remaining %v): %v", wantPayloads, err)
		}
		delete(wantPayloads, n.Payload)
	}
}
