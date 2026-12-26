package db_test

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestProposalRoutesAreAccountScoped(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, first, second := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, `WITH filed AS (
 INSERT INTO workflow_proposals(account_id,proposer,operation,summary,created_at,expires_at)
 VALUES(1,'example','run','Check the garden',now(),now()+interval '1 day')
 RETURNING account_id,id,revision,created_at
 )
 INSERT INTO workflow_proposal_routes(account_id,proposal_id,revision,first_filed_at,owner_need)
 SELECT account_id,id,revision,created_at,'other' FROM filed`); err != nil {
		t.Fatal(err)
	}
	for pool, want := range map[*pgxpool.Pool]int{first: 1, second: 0, d.Readonly: 0} {
		var got int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM workflow_proposal_routes").Scan(&got); err != nil || got != want {
			t.Fatalf("route count=%d, want %d: %v", got, want, err)
		}
	}
}

func TestProposalRouteUpgrade(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	old := shippedMigrations(t, "20261226T0632_proposal_bot_waits.sql")
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("DROP SCHEMA public CASCADE; CREATE SCHEMA public")
	migrate := func() {
		t.Helper()
		if err := db.MigrateFrom(ctx, d.Owner, old); err != nil {
			t.Fatal(err)
		}
	}
	migrate()
	exec("INSERT INTO accounts(id,username,password_hash,role_name) VALUES(1,'reader','x','reader_role')")
	const file = `INSERT INTO workflow_proposals(account_id,proposer,operation,summary,created_at,expires_at) VALUES(1,'example','create','Create a plan',now(),now()+interval '1 day')`
	exec(file)
	const query = `SELECT string_agg(to_jsonb(n)::text,'' ORDER BY id) FROM needs_you n`
	var before, after string
	if err := d.Owner.QueryRow(ctx, query).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	migrate()
	if err := d.Owner.QueryRow(ctx, query).Scan(&after); err != nil || before != after {
		t.Fatalf("old reader changed after migration: %v", err)
	}
	exec(file)
	exec("UPDATE workflow_proposals SET advisor_woken_revision=revision")
	var n int
	if err := d.Owner.QueryRow(ctx, "SELECT count(*) FROM needs_you WHERE kind='proposal' AND NOT EXISTS(SELECT 1 FROM workflow_proposal_routes)").Scan(&n); err != nil || n != 2 {
		t.Fatalf("old writes: %d rows, %v", n, err)
	}
}
