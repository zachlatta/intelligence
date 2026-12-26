package db_test

import (
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
)

// mergeQueueMigration is the file of the queue's schema, whatever time it has.
func mergeQueueMigration(t *testing.T) string {
	t.Helper()
	names, err := db.ShippedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(names, func(n string) bool { return strings.HasSuffix(n, "_merge_queue_shadow.sql") })
	if i < 0 {
		t.Fatal("no migration of the merge queue")
	}
	return names[i]
}

// everything is the definition of each relation, column, constraint, index, policy, trigger and function
// of the public schema.
const everything = `SELECT string_agg(d, E'\n' ORDER BY d COLLATE "C") FROM (
	SELECT 'relation ' || c.relname || ' ' || c.relkind::text || ' ' || c.relrowsecurity || ' ' || coalesce(array_to_string(c.reloptions, ','), '') || coalesce(pg_get_viewdef(CASE WHEN c.relkind = 'v' THEN c.oid END), '') AS d
		FROM pg_class c WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'S')
	UNION ALL SELECT 'column ' || c.relname || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod) || ' ' || a.attnotnull || ' ' || coalesce(pg_get_expr(f.adbin, f.adrelid), '')
		FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid LEFT JOIN pg_attrdef f ON f.adrelid = a.attrelid AND f.adnum = a.attnum
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v') AND a.attnum > 0 AND NOT a.attisdropped
	UNION ALL SELECT 'constraint ' || conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid) FROM pg_constraint WHERE connamespace = 'public'::regnamespace AND conrelid <> 0
	UNION ALL SELECT 'index ' || indexdef FROM pg_indexes WHERE schemaname = 'public'
	UNION ALL SELECT 'policy ' || tablename || ' ' || policyname || ' ' || coalesce(qual, '') FROM pg_policies WHERE schemaname = 'public'
	UNION ALL SELECT 'trigger ' || pg_get_triggerdef(oid) FROM pg_trigger WHERE NOT tgisinternal
	UNION ALL SELECT 'function ' || p.oid::regprocedure || ' ' || md5(p.prosrc) FROM pg_proc p WHERE p.pronamespace = 'public'::regnamespace
) x`

// The queue's migration only adds: every definition from before it is there after it, word for word, so
// the version that is live runs on it. The land service's tables get nothing, not even an index.
func TestTheMergeQueuesSchemaOnlyAdds(t *testing.T) {
	t.Parallel()
	migration := mergeQueueMigration(t)
	src, err := fs.ReadFile(db.MigrationDir(), migration)
	if err != nil {
		t.Fatal(err)
	}
	if breaks, keeps := runner.MigrationProblems(string(src)); breaks != "" || keeps != "" {
		t.Errorf("the queue would not take its own migration: %q %q", breaks, keeps)
	}
	d := dbtest.New(t)
	read := func() []string {
		t.Helper()
		var s string
		if err := d.Owner.QueryRow(ctx, everything).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return strings.Split(s, "\n")
	}
	if _, err := d.Owner.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, migration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	before := read()
	upgrade := shippedMigrations(t, migration)
	upgrade[migration] = &fstest.MapFile{Data: src}
	if err := db.MigrateFrom(ctx, d.Owner, upgrade); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	after := map[string]bool{}
	for _, l := range read() {
		after[l] = true
		if !slices.Contains(before, l) && strings.Contains(l, "repo_land_") {
			t.Errorf("the land service's tables are left alone: %s", l)
		}
	}
	if len(before) < 1000 {
		t.Fatalf("only %d definitions are read", len(before))
	}
	for _, l := range before {
		if !after[l] {
			t.Errorf("gone or changed: %s", l)
		}
	}
}

func TestMergeQueueKeepsTheReadOnlyContract(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
	f := flightOn(t, d)
	run := f.run("Water the beds", "waiting", "")
	const repo = "github.com/acme/app"
	f.exec(`INSERT INTO repo_queue_settings (account_id, repo) VALUES (1, $1)`, repo)
	if got := f.text(`SELECT mode || ' ' || cardinality(stop_bot_slugs) || ' ' || cardinality(reorder_bot_slugs) FROM repo_queue_settings`); got != "shadow 0 0" {
		t.Errorf("a new queue is %q", got)
	}
	f.exec(`INSERT INTO repo_queue_items (run_id, account_id, repo, state, updated_at) VALUES ($1, 1, $2, 'ready', now())`, run, repo)
	train := `INSERT INTO repo_merge_trains (account_id, repo, mode, state, position, created_at) VALUES (1, 'github.com/acme/app', 'shadow', $1, $2, now())`
	f.exec(train, "assembling", 1)
	f.exec(train, "planned", 1)
	f.exec(train, "planned", 2)
	for _, state := range []string{"assembling", "planned"} { // two servers at once never make two
		if _, err := d.Owner.Exec(ctx, train, state, 1); err == nil {
			t.Errorf("a second %s train", state)
		}
	}
	if got := f.text(`SELECT title || ' ' || state FROM repo_merge_queue`); got != "Water the beds ready" {
		t.Errorf("the view says %q", got)
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
}

// What the planner reads in a migration is what happens: the statements of a live version go on after
// each one it lets through, and at least one of them fails after each one it does not.
func TestTheLiveVersionRunsOnTheMigrationsThePlanTakes(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	live := []string{
		`INSERT INTO beds (id, name) VALUES (nextval('bed_ids'), 'roses')`,
		`UPDATE beds SET name = 'tulips' WHERE id = 1 AND name IS NOT NULL`,
		`INSERT INTO beds (id) VALUES (nextval('bed_ids'))`,
		`SELECT id, name, size FROM beds ORDER BY id`,
		`SELECT id FROM big_beds`,
		`SELECT bed_name(1)`,
		`UPDATE beds SET size = 3000000000 WHERE id = 1`,
	}
	for _, tt := range []struct {
		sql  string
		runs bool
	}{
		{`ALTER TABLE beds ADD COLUMN soil text`, true},
		{`ALTER TABLE beds ADD COLUMN soil text NOT NULL DEFAULT ''`, true},
		{`CREATE TABLE pots (id int); ALTER TABLE pots ADD COLUMN bed int NOT NULL; ALTER TABLE pots DROP COLUMN id`, true},
		{`CREATE INDEX ON beds (name)`, true},
		{`DROP VIEW big_beds; CREATE VIEW big_beds AS SELECT id, name FROM beds WHERE size > 20`, true},
		{`ALTER TABLE beds DROP CONSTRAINT beds_size_check, ADD CONSTRAINT beds_size_check CHECK (size >= -1)`, true},
		{`CREATE OR REPLACE FUNCTION bed_name(n int) RETURNS text LANGUAGE sql AS $$ SELECT name || '' FROM beds WHERE id = n $$`, true},
		{`ALTER TABLE beds ADD COLUMN soil text NOT NULL`, false},
		{`ALTER TABLE beds DROP COLUMN size CASCADE`, false},
		{`ALTER TABLE beds DROP size CASCADE`, false},
		{`ALTER TABLE beds RENAME COLUMN name TO label`, false},
		{`ALTER TABLE beds RENAME TO plots`, false},
		{`DROP VIEW big_beds; ALTER TABLE beds ALTER COLUMN size TYPE int; CREATE VIEW big_beds AS SELECT id FROM beds`, false},
		{`ALTER TABLE beds ALTER COLUMN name SET NOT NULL`, false},
		{`DROP TABLE beds CASCADE`, false},
		{`DROP VIEW big_beds`, false},
		{`DROP FUNCTION bed_name(int)`, false},
		{`DROP SEQUENCE bed_ids`, false},
		{`ALTER VIEW big_beds RENAME TO wide_beds`, false},
	} {
		tx, err := d.Owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `CREATE SEQUENCE bed_ids; CREATE TABLE beds (id int, name text, size bigint CONSTRAINT beds_size_check CHECK (size >= 0));
			CREATE VIEW big_beds AS SELECT id FROM beds WHERE size > 10; CREATE FUNCTION bed_name(n int) RETURNS text LANGUAGE sql AS $$ SELECT name FROM beds WHERE id = n $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, tt.sql); err != nil {
			t.Fatalf("%s: %v", tt.sql, err)
		}
		runs := true
		for _, q := range live {
			if _, err := tx.Exec(ctx, q); err != nil {
				runs = false
				break
			}
		}
		_ = tx.Rollback(ctx)
		breaks, _ := runner.MigrationProblems(tt.sql)
		if runs != tt.runs || (breaks == "") != tt.runs {
			t.Errorf("%s\n\tthe live version goes on: %v; the plan takes it: %v (%s); want %v", tt.sql, runs, breaks == "", breaks, tt.runs)
		}
	}
}
