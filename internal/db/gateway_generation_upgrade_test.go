package db_test

import (
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const generationMigration = "20261221T1548_gateway_request_generation_kind.sql"

// shippedMigrations is the shipped migrations, less generationMigration and every one after it when
// before is true (the previous schema), else all of them.
func shippedMigrations(t *testing.T, before bool) fstest.MapFS {
	t.Helper()
	dir := db.MigrationDir()
	names, err := db.ShippedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	out := fstest.MapFS{}
	found := false
	for _, n := range names {
		if n == generationMigration {
			found = true
		}
		if before && found {
			break
		}
		b, err := fs.ReadFile(dir, n)
		if err != nil {
			t.Fatal(err)
		}
		out[n] = &fstest.MapFile{Data: b}
	}
	if !found {
		t.Fatalf("%s is not shipped", generationMigration)
	}
	return out
}

// Upgrading a database at the previous schema, with rows the deployed gateway wrote (sessions,
// no kinds), adds generation_kind without backfilling: every old row reads unrecorded, keeps its
// session evidence and its charge, and the views' totals stay what they were. The deployed
// gateway's insert keeps working after the upgrade, and a new checkpoint row keeps its own
// charge with no agent.
func TestGenerationMigrationUpgradesThePreviousSchemaWithoutBackfill(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, true)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	var has bool
	if err := d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'gateway_requests' AND column_name = 'generation_kind')`).Scan(&has); err != nil || has {
		t.Fatalf("the previous schema already has generation_kind (%v)", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader')
		ON CONFLICT (id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	var wf, run string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES (1, 'upgrade', 1, now(), now()) RETURNING id::text`).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		VALUES ($1, 1, 1, '{"steps":[]}'::jsonb, now())`, wf); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		VALUES (1, $1, 1, 'host-a', 'Run', 'in', 'running', now(), now()) RETURNING id::text`, wf).Scan(&run); err != nil {
		t.Fatal(err)
	}
	const native = "3f2b1c0d-9e8f-4a7b-8c6d-5e4f3a2b1c0d"
	// What the deployed gateway writes: its own columns, sessions included.
	deployed := `INSERT INTO gateway_requests (account_id, run_id, host, provider, path, status, started_at,
		input_tokens, output_tokens, client_session, client_session_state)
		VALUES (1, $1::uuid, 'host-a', $2, $3, 200, now(), $4, $5, $6, $7)`
	for _, r := range [][]any{
		{run, "antigravity", "/v1internal:streamGenerateContent", 10, 5, "", "absent"},
		{run, "antigravity", "/v1internal:streamGenerateContent", 100, 7, "", "absent"},
		{run, "claude", "/v1/messages", 1000, 9, native, "uuid"},
	} {
		if _, err := d.Owner.Exec(ctx, deployed, r...); err != nil {
			t.Fatal(err)
		}
	}
	totals := func() (n, tokens int64) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, `SELECT sum(requests)::bigint, sum(total_tokens)::bigint FROM gateway_attribution_totals WHERE run_id = $1`, run).Scan(&n, &tokens); err != nil {
			t.Fatal(err)
		}
		return n, tokens
	}
	n0, tok0 := totals()

	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, false)); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	var unrecorded, sessions int64
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE generation_kind = 'unrecorded'), count(*) FILTER (WHERE client_session = $1)
		FROM gateway_requests`, native).Scan(&unrecorded, &sessions); err != nil || unrecorded != 3 || sessions != 1 {
		t.Fatalf("after the upgrade: %d unrecorded, %d sessions kept (%v)", unrecorded, sessions, err)
	}
	if n, tok := totals(); n != n0 || tok != tok0 || tok0 != 15+107+1009 {
		t.Fatalf("totals moved: %d %d, were %d %d", n, tok, n0, tok0)
	}
	var reasons string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(unknown_reason, ',' ORDER BY request_id) FROM gateway_request_agents`).Scan(&reasons); err != nil ||
		reasons != "no_session,no_session,session_not_reported" {
		t.Fatalf("old rows read %q (%v)", reasons, err)
	}
	// The deployed gateway keeps writing; the new gateway's checkpoint keeps its own charge.
	if _, err := d.Owner.Exec(ctx, deployed, run, "antigravity", "/v1internal:streamGenerateContent", 1, 1, "", "absent"); err != nil {
		t.Fatalf("deployed gateway after the upgrade: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO gateway_requests (account_id, run_id, host, provider, path, status, started_at,
		input_tokens, output_tokens, client_session_state, generation_kind)
		VALUES (1, $1::uuid, 'host-a', 'antigravity', '/v1internal:streamGenerateContent', 200, now(), 40, 2, 'absent', 'checkpoint')`, run); err != nil {
		t.Fatal(err)
	}
	var ckReq, ckTok int64
	var agent *string
	if err := d.Owner.QueryRow(ctx, `SELECT requests_checkpoint, tokens_checkpoint,
		(SELECT agent_id FROM gateway_request_agents WHERE generation_kind = 'checkpoint')
		FROM gateway_attribution_totals WHERE run_id = $1 AND provider = 'antigravity'`, run).Scan(&ckReq, &ckTok, &agent); err != nil ||
		ckReq != 1 || ckTok != 42 || agent != nil {
		t.Fatalf("checkpoint: %d %d %v (%v)", ckReq, ckTok, agent, err)
	}
	if n, tok := totals(); n != n0+2 || tok != tok0+2+42 {
		t.Fatalf("totals after new rows: %d %d", n, tok)
	}
}
