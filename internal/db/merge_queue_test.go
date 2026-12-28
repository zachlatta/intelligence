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

func TestReleaseStatusReadOnlyContract(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if err := db.CheckContract(t.Context(), d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
	var protected bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT relrowsecurity AND EXISTS (
		SELECT 1 FROM pg_policy WHERE polrelid = c.oid AND polcmd = 'r')
		FROM pg_class c WHERE c.oid = 'public.merge_queue_release_status'::regclass`).Scan(&protected); err != nil || !protected {
		t.Fatalf("release status SELECT policy: %v, %v", protected, err)
	}
}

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
	d := dbtest.NewBeforeMigration(t, migration)
	read := func() []string {
		t.Helper()
		var s string
		if err := d.Owner.QueryRow(ctx, everything).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return strings.Split(s, "\n")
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
// each one it takes. It may refuse one they would go on after (runs, not taken), and never takes one that
// stops them, however that is written.
func TestTheLiveVersionRunsOnTheMigrationsThePlanTakes(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	live := []string{
		`INSERT INTO beds (id, name) VALUES (nextval('bed_ids'), 'roses')`,
		`UPDATE beds SET name = 'tulips' WHERE id = 1 AND name IS NOT NULL`,
		`INSERT INTO beds (id, name) VALUES (nextval('bed_ids'), 'tulips')`,
		`INSERT INTO beds (id) VALUES (nextval('bed_ids'))`,
		`SELECT id, name, size FROM beds ORDER BY id`,
		`SELECT id FROM big_beds`,
		`SELECT bed_name(1)`,
		`UPDATE beds SET size = 3000000000 WHERE id = 1`,
		`DELETE FROM beds WHERE id = 1`,
	}
	for _, tt := range []struct {
		sql         string
		runs, takes bool
	}{
		{`ALTER TABLE beds ADD COLUMN soil text`, true, true},
		{`ALTER TABLE beds ADD COLUMN soil text NOT NULL DEFAULT ''`, true, true},
		{`ALTER TABLE beds ADD COLUMN soil text NOT NULL DEFAULT 'clay' CHECK (soil IN ('clay', 'sand')); UPDATE beds SET soil = 'sand'`, true, true},
		{`ALTER TABLE beds ADD COLUMN soil text CHECK (soil IN ('clay', 'sand'))`, true, true},
		{`CREATE TABLE pots (id int); ALTER TABLE pots ADD COLUMN bed int NOT NULL; ALTER TABLE pots DROP COLUMN id`, true, true},
		{`CREATE TABLE pots (bed int REFERENCES plots(id) ON DELETE CASCADE)`, true, true},
		{`CREATE INDEX ON beds (name)`, true, true},
		{`CREATE VIEW small_beds AS SELECT id FROM beds; /* DROP VIEW big_beds; */ COMMENT ON VIEW small_beds IS 'DROP TABLE beds; --'`, true, true},
		// They would go on, but only reading what is in it says so.
		{`DROP VIEW big_beds; CREATE VIEW big_beds AS SELECT id, name FROM beds WHERE size > 20`, true, false},
		{`ALTER TABLE beds DROP CONSTRAINT beds_size_check, ADD CONSTRAINT beds_size_check CHECK (size >= -1)`, true, false},
		{`CREATE OR REPLACE FUNCTION bed_name(n int) RETURNS text LANGUAGE sql AS $$ SELECT name || '' FROM beds WHERE id = n $$`, true, false},
		{`DO $$ BEGIN CREATE TABLE pots (id int); END $$`, true, false},
		{`ALTER TABLE beds ADD "current_user" text NOT NULL DEFAULT 'n' CHECK (current_user IN ('n'))`, false, false},
		{`ALTER TABLE beds ADD "current_user" text NOT NULL DEFAULT 'n' CHECK ("current_user" IN ('n'))`, true, true},
		{`ALTER TABLE beds ADD soil text NOT NULL DEFAULT E'\n' CHECK (soil IN ('n'))`, false, false},
		{`ALTER TABLE beds ADD soil text NOT NULL DEFAULT E'\156' CHECK (soil IN ('156'))`, false, false},
		{`ALTER TABLE beds ADD soil text NOT NULL DEFAULT E'\x6e' CHECK (soil IN ('x6e'))`, false, false},
		{`ALTER TABLE beds ADD plot int DEFAULT 1 REFERENCES plots(id) ON DELETE SET NULL`, false, false},
		{`ALTER TABLE beds ADD plot int DEFAULT NULL REFERENCES plots(id) ON DELETE SET NULL`, true, true},
		{`ALTER TABLE beds ADD COLUMN soil text NOT NULL`, false, false},
		{`ALTER TABLE beds ADD COLUMN soil text CHECK (soil IS NOT NULL)`, false, false},
		{`ALTER TABLE beds ADD COLUMN soil text DEFAULT 'loam' CHECK (soil IN ('clay', 'sand'))`, false, false},
		{`ALTER TABLE beds ADD COLUMN area bigint GENERATED ALWAYS AS (size * size * size) STORED`, false, false},
		{`CREATE UNIQUE INDEX ON beds (name)`, false, false},
		{`CREATE INDEX ON beds ((name::int))`, false, false},
		{`CREATE OR REPLACE FUNCTION bed_name(n int) RETURNS text LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no'; END $$`, false, false},
		{`ALTER TABLE beds DROP COLUMN size CASCADE`, false, false},
		{`ALTER TABLE beds DROP size CASCADE`, false, false},
		{`ALTER TABLE beds RENAME COLUMN name TO label`, false, false},
		{`ALTER TABLE beds RENAME TO plots_of_beds`, false, false},
		{`DROP VIEW big_beds; ALTER TABLE beds ALTER COLUMN size TYPE int; CREATE VIEW big_beds AS SELECT id FROM beds`, false, false},
		{`ALTER TABLE beds ALTER COLUMN name SET NOT NULL`, false, false},
		{`DROP TABLE beds CASCADE`, false, false},
		{`DROP VIEW big_beds`, false, false},
		{`DROP FUNCTION bed_name(int)`, false, false},
		{`DROP SEQUENCE bed_ids`, false, false},
		{`ALTER VIEW big_beds RENAME TO wide_beds`, false, false},
		// Drops that hide.
		{`DO $$ BEGIN ALTER TABLE beds DROP COLUMN name CASCADE; END $$`, false, false},
		{`DO $x$ BEGIN EXECUTE 'ALTER TABLE beds DR' || 'OP COLUMN name CASCADE'; END $x$`, false, false},
		{`ALTER TABLE beds /*live*/ DROP COLUMN name CASCADE`, false, false},
		{`ALTER/* /* */ */TABLE beds DROP -- it's $$
			COLUMN name CASCADE -- $$`, false, false},
		{`COMMENT ON TABLE beds IS '/*'; DROP TABLE beds CASCADE; COMMENT ON SEQUENCE bed_ids IS '*/'`, false, false},
		{`COMMENT ON TABLE beds IS E'\\'; DROP SEQUENCE bed_ids; --'; DROP TABLE beds CASCADE;`, false, false},
		{`DROP TABLE beds CASCADE; CREATE TABLE beds (id int)`, false, false},
		{`CREATE TABLE IF NOT EXISTS beds (id int); ALTER TABLE beds DROP COLUMN name CASCADE`, false, false},
		{`CREATE TABLE "Beds" (id int); DROP TABLE beds CASCADE`, false, false},
		{`CREATE SCHEMA beds; ALTER TABLE beds DROP COLUMN name CASCADE`, false, false},
		{`CREATE TABLE pots (id int); ALTER TABLE pots RENAME TO old_pots; ALTER TABLE beds RENAME TO pots; DROP TABLE pots CASCADE`, false, false},
	} {
		tx, err := d.Owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `CREATE SEQUENCE bed_ids; CREATE TABLE plots (id int PRIMARY KEY); CREATE TABLE beds (id int, name text, size bigint CONSTRAINT beds_size_check CHECK (size >= 0));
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
		if runs != tt.runs || (breaks == "") != tt.takes {
			t.Errorf("%s\n\tthe live version goes on: %v, want %v; the plan takes it: %v (%s), want %v", tt.sql, runs, tt.runs, breaks == "", breaks, tt.takes)
		}
	}
}

// Old binaries name these columns explicitly. Exercise their writes and the
// single-live-lease fence on the migrated schema, including a runless holder.
func TestTrainPriorLandContract(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
	f := flightOn(t, d)
	id := f.run("item", "running", "step=2")
	const repo = "example.com/group/app"
	f.exec("INSERT INTO repo_queue_settings(account_id,repo,mode) VALUES(1,$1,'land')", repo)
	f.exec("INSERT INTO repo_merge_trains(account_id,repo,mode,state,created_at) VALUES(1,$1,'shadow','assembling',now())", repo)
	for _, phase := range []any{nil, "misspelled", "closed"} {
		if _, err := d.Owner.Exec(ctx, "UPDATE repo_merge_trains SET state = 'releasing', mode = 'land', release_phase = $1", phase); err == nil {
			t.Fatalf("accepted active release with phase %v", phase)
		}
	}
	for _, phase := range []string{"assembling", "testing", "checking", "triage", "ready", "reserved", "pushing", "uncertain", "deploying", "watching", "stopped"} {
		f.exec("UPDATE repo_merge_trains SET state = 'releasing', mode = 'land', release_phase = $1", phase)
	}
	f.exec("UPDATE repo_merge_trains SET state = 'superseded', ended_at = now(), release_phase = 'closed'")
	for _, phase := range []string{"blocked", "restarted"} {
		f.exec("UPDATE repo_merge_trains SET state = 'failed', release_phase = $1", phase)
	}
	for table, columns := range map[string][]string{
		"repo_queue_settings": {"stop_bot_ids", "reorder_bot_ids"},
		"repo_land_leases":    {"train_id", "worker_run_id", "worker_base", "worker_head", "release_lane"},
		"repo_land_requests":  {"handover", "train_id"},
		"repo_merge_trains": {
			"release_phase", "release_epoch", "release_until", "release_build", "release_proof", "release_lane",
			"release_attempt", "watch_since", "watch_last", "release_samples", "release_lease",
		},
	} {
		for _, column := range columns {
			if f.text(`SELECT coalesce(col_description(attrelid, attnum), '') FROM pg_attribute
				WHERE attrelid = $1::text::regclass AND attname = $2`, table, column) == "" {
				t.Errorf("missing comment for %s.%s", table, column)
			}
		}
	}
	for _, table := range []string{"repo_land_leases", "repo_land_requests"} {
		if f.text(`SELECT EXISTS (SELECT 1 FROM pg_index i JOIN pg_attribute a
			ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
			WHERE i.indrelid = $1::text::regclass AND i.indisvalid AND a.attname = 'train_id')::text`, table) != "true" {
			t.Errorf("no index on %s.train_id", table)
		}
	}
	f.exec("INSERT INTO repo_merge_trains(account_id,repo,mode,state,created_at) VALUES(1,$1,'shadow','assembling',now())", repo)
	f.exec("UPDATE repo_merge_trains SET state='planned' WHERE state = 'assembling'")
	f.exec("UPDATE repo_merge_trains SET state='dropped',ended_at=now() WHERE state = 'planned'")
	f.exec("INSERT INTO repo_land_requests(account_id,run_id,repo,step,sha,attested,requested_at) VALUES(1,$1,$2,2,repeat('a',40),'',now())", id, repo)
	if f.text("SELECT status FROM repo_land_requests WHERE handover IS NULL AND train_id IS NULL") != "waiting" {
		t.Fatal("legacy request converted")
	}
	const lease = "INSERT INTO repo_land_leases(account_id,repo,run_id,expires_at) VALUES(1,$1,$2,now()+interval '1 hour')"
	f.exec(lease, repo, id)
	f.exec("UPDATE repo_land_leases SET released_at=now()")
	if _, err := d.Owner.Exec(ctx, lease, repo, nil); err == nil {
		t.Fatal("unowned lease")
	}
	f.exec("INSERT INTO repo_land_leases(account_id,repo,train_id,expires_at) VALUES(1,$1,gen_random_uuid(),now()+interval '1 hour')", repo)
	if _, err := d.Owner.Exec(ctx, lease, repo, id); err == nil {
		t.Fatal("second lease")
	}
	if f.text("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL AND run_id IS NOT NULL") != "0" {
		t.Fatal("run got write authority")
	}
}

func TestMigrationProtectsOldWrites(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	for _, tt := range []struct{ setup, migration, write string }{
		{
			`CREATE TABLE beds(id int PRIMARY KEY); INSERT INTO beds VALUES (1)`,
			`CREATE TABLE b(a int NOT NULL REFERENCES beds(id) ON DELETE SET NULL); INSERT INTO b VALUES(1)`,
			`DELETE FROM beds WHERE id=1`,
		},
		{
			`CREATE TABLE beds(id int PRIMARY KEY); INSERT INTO beds VALUES (1)`,
			`CREATE TABLE b(a int REFERENCES beds(id) ON DELETE SET NULL);
			 CREATE UNIQUE INDEX ON b(a);
			 CREATE TABLE c(k int REFERENCES b(a) ON DELETE CASCADE);
			 INSERT INTO b VALUES (1); INSERT INTO c VALUES (1)`,
			`DELETE FROM beds WHERE id=1`,
		},
		{
			`CREATE TABLE beds(id int PRIMARY KEY); INSERT INTO beds VALUES (1)`,
			`CREATE TABLE b(a int REFERENCES beds(id) ON DELETE CASCADE); INSERT INTO b VALUES(1)`,
			`UPDATE beds SET id=2 WHERE id=1`,
		},
		{
			`CREATE TABLE beds(id int PRIMARY KEY); INSERT INTO beds VALUES (1)`,
			`CREATE TABLE b(a int REFERENCES beds(id) ON DELETE CASCADE);
			 CREATE VIEW seed_b AS SELECT a FROM b; INSERT INTO seed_b VALUES (1)`,
			`UPDATE beds SET id=2 WHERE id=1`,
		},
		{
			`CREATE TABLE x(id int)`,
			`CREATE INDEX ON x ((id ^ 1000))`,
			`INSERT INTO x VALUES (10)`,
		},
	} {
		tx, err := d.Owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{tt.setup, tt.migration} {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		_, writeErr := tx.Exec(ctx, tt.write)
		_ = tx.Rollback(ctx)
		if why, _ := runner.MigrationProblems(tt.migration); why == "" || writeErr == nil {
			t.Errorf("%s: old write error %v, reader %q", tt.migration, writeErr, why)
		}
	}
}

func TestMigrationRejectsDefaultWithSideEffects(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	const migration = `CREATE TABLE foo(a int DEFAULT 1 + pg_temp.opaque()); INSERT INTO foo DEFAULT VALUES;`
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE observations(n int);
		CREATE FUNCTION pg_temp.opaque() RETURNS int LANGUAGE sql AS $$
			INSERT INTO observations VALUES(1) RETURNING n
		$$`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, migration); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM observations").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if why, _ := runner.MigrationProblems(migration); n != 1 || why == "" {
		t.Errorf("default wrote %d rows, reader %q", n, why)
	}
}

func TestMigrationRejectsIndirectEffects(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	const overload = `CREATE FUNCTION btrim(int) RETURNS void LANGUAGE SQL AS $$DELETE FROM beds$$;`
	const use = `CREATE TABLE sample(a int CHECK ((btrim(a) IS NULL) IN (TRUE, FALSE)));
		INSERT INTO sample VALUES (1);`
	for _, tt := range []struct{ base, migration string }{
		{"", overload + use},
		{overload, use},
		{"", `CREATE TABLE scratch(id int); ALTER TABLE scratch ADD size int; DROP TABLE scratch;
			CREATE VIEW scratch AS SELECT size FROM beds; UPDATE scratch SET size = 0;`},
	} {
		tx, err := d.Owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, "CREATE TABLE beds(id int PRIMARY KEY, size int); INSERT INTO beds VALUES (1,7);"+tt.base); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, tt.migration); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM beds WHERE id=1 AND size=7").Scan(&n); err != nil {
				t.Fatal(err)
			}
			if why, _ := runner.MigrationProblems(tt.migration); n != 0 || why == "" {
				t.Errorf("%s: untouched sentinel count %d, reader %q", tt.migration, n, why)
			}
		}()
	}
}
