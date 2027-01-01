package db_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// brokerPool connects as a login role for the secret broker on d; ensuring the role again updates
// it in place.
func brokerPool(t *testing.T, d dbtest.DB) *pgxpool.Pool {
	t.Helper()
	p := dbtest.SecretBroker(t, d)
	if err := db.EnsureSecretBrokerRole(ctx, d.Owner, d.Role+"_sb", "broker-pass"); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSecretBrokerRoleWritesOnlyItsTables(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, _, _ = twoAccounts(t, d)
	r := seedGateway(t, d, 2, "bob")
	var catalog string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO secret_catalog (account_id, name, vault_item_id) VALUES (2, 'acme/API_KEY', 'item-1') RETURNING id::text`).Scan(&catalog); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO secret_grants (account_id, catalog_id, principal_kind, granted_by) VALUES (2, $1, 'account_default', 'bob')`, catalog); err != nil {
		t.Fatal(err)
	}
	b := brokerPool(t, d)
	if err := db.CheckSecretBrokerRole(ctx, b); err != nil {
		t.Fatalf("the broker's own role fails its check: %v", err)
	}
	// Its role is no help to anything else: the contract still holds.
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}

	allowed := []string{
		`SELECT count(*) FROM secret_catalog`,
		`SELECT count(*) FROM secret_grants`,
		`SELECT count(*) FROM run_credentials`,
		`SELECT id, account_id, workflow_id, repo, status FROM workflow_runs`,
		`INSERT INTO secret_events (account_id, kind, secret_name) VALUES (2, 'fetch', 'acme/API_KEY')`,
		`INSERT INTO secret_requests (account_id, run_id, name, source) VALUES (2, '` + r.run + `', 'acme/API_KEY', 'workflow')`,
		`INSERT INTO secret_approvals (account_id, catalog_id, run_id, scope) VALUES (2, '` + catalog + `', '` + r.run + `', 'per_use')`,
		`INSERT INTO derived_credentials (account_id, run_credential_id, kind, upstream_ref, delivery, expires_at)
			VALUES (2, '` + r.credential + `', 'vault_secret', '` + catalog + `', 'exec_env', now() + interval '1 hour')`,
		`UPDATE derived_credentials SET revoked_at = now(), revoke_result = 'exposed' WHERE kind = 'vault_secret'`,
		`INSERT INTO secret_broker_roots (account_id, name, sealed) VALUES (2, 'github_app_key', '\x01'::bytea)`,
		`UPDATE secret_broker_roots SET sealed = '\x02'::bytea, updated_at = now()`,
	}
	for _, q := range allowed {
		if _, err := b.Exec(ctx, q); err != nil {
			t.Errorf("the broker cannot %s: %v", q, err)
		}
	}
	refused := []string{
		// grants change only from a browser session (the server)
		`INSERT INTO secret_grants (account_id, catalog_id, principal_kind, granted_by) VALUES (2, '` + catalog + `', 'workflow', 'broker')`,
		`UPDATE secret_grants SET revoked_at = now(), revoked_by = 'broker'`,
		`DELETE FROM secret_grants`,
		`INSERT INTO secret_catalog (account_id, name, vault_item_id) VALUES (2, 'acme/OTHER', 'item-2')`,
		`UPDATE secret_catalog SET approval = 'none'`,
		// it asks for approvals, never decides them
		`INSERT INTO secret_approvals (account_id, catalog_id, run_id, scope, status, decided_at, decided_by)
			VALUES (2, '` + catalog + `', '` + r.run + `', 'per_run', 'approved', now(), 'broker')`,
		`UPDATE secret_approvals SET status = 'approved', decided_at = now(), decided_by = 'broker'`,
		// no gateway tokens, no audit rewrites, no V1 state
		`INSERT INTO derived_credentials (account_id, run_credential_id, kind, host, delivery) VALUES (2, '` + r.credential + `', 'gateway', 'bob-host', 'exec_env')`,
		`UPDATE derived_credentials SET revoked_at = now(), revoke_result = 'ok' WHERE kind = 'gateway'`,
		`UPDATE secret_events SET detail = 'x'`,
		`SELECT count(*) FROM audit`,
		// a broker from before audit refuses to start with a right on it: the release that drops secret_events gives it
		`INSERT INTO audit (account_id, action, actor_kind) VALUES (2, 'secret.mint', 'server')`,
		`UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'manual'`,
		`UPDATE workflow_runs SET status = 'failed'`,
		`SELECT input FROM workflow_runs`,
		`SELECT count(*) FROM workflow_run_secrets`,
		`SELECT count(*) FROM broker_provider_logins`,
		`INSERT INTO hosts (name, last_seen) VALUES ('evil', now())`,
	}
	for _, q := range refused {
		tag, err := b.Exec(ctx, q)
		if err == nil && (strings.HasPrefix(q, "INSERT") || tag.RowsAffected() > 0 || strings.HasPrefix(q, "SELECT")) {
			t.Errorf("the broker could %s", q)
		}
	}
	var status string
	if err := d.Owner.QueryRow(ctx, `SELECT status FROM secret_approvals WHERE run_id = $1`, r.run).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("approval status %q, %v", status, err)
	}
}

func TestCheckSecretBrokerRoleRefusesPowerfulRoles(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	err := db.CheckSecretBrokerRole(ctx, d.Owner)
	if err == nil || !strings.Contains(err.Error(), "superuser") {
		t.Fatalf("owner pool: %v", err)
	}
	if err := db.CheckSecretBrokerRole(ctx, d.Readonly); err == nil || !strings.Contains(err.Error(), "intelligence_secret_broker") {
		t.Fatalf("read-only pool: %v", err)
	}
	b := brokerPool(t, d)
	// A broker role that was also let write a V1 table fails its check.
	if _, err := d.Owner.Exec(ctx, "GRANT UPDATE ON hosts TO intelligence_secret_broker"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Owner.Exec(context.Background(), "REVOKE UPDATE ON hosts FROM intelligence_secret_broker")
	})
	if err := db.CheckSecretBrokerRole(ctx, b); err == nil || !strings.Contains(err.Error(), "hosts") {
		t.Fatalf("broker role that can write hosts: %v", err)
	}
}

func TestEnsureSecretBrokerRoleRefusesBadNames(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	for _, c := range []struct{ role, pass string }{
		{"", "x"}, {"someone", ""}, {"intelligence_secret_broker", "x"}, {d.Role, "x"}, {"postgres", "x"},
	} {
		if err := db.EnsureSecretBrokerRole(ctx, d.Owner, c.role, c.pass); err == nil {
			t.Errorf("EnsureSecretBrokerRole(%q) succeeded", c.role)
		}
	}
}
