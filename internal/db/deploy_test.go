package db_test

import (
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestDeployMark(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ sql, mode, why string }{
		{"-- Adds widgets.\nCREATE TABLE widgets ();", "", ""},
		{"-- deploy: restart (drops a column the old version reads)\nALTER TABLE a DROP COLUMN b;", db.DeployRestart, "drops a column the old version reads"},
		{"-- Words.\n  -- Deploy: Overlap (the list only grows)\nSELECT 1;", db.DeployOverlap, "the list only grows"},
		{"-- deploy: restart\nSELECT 1;", "", ""}, // no reason given: no mark
		{"-- deploy: later (x)\nSELECT 1;", "", ""},
		{"SELECT '\n-- see deploy: restart (no)';", "", ""},
	} {
		if mode, why := db.DeployMark(tt.sql); mode != tt.mode || why != tt.why {
			t.Errorf("DeployMark(%q) = %q, %q; want %q, %q", tt.sql, mode, why, tt.mode, tt.why)
		}
	}
}

// unmigrated is a test database whose migrations are not on record, for a test with its own.
func unmigrated(t *testing.T) *pgxpool.Pool {
	t.Helper()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, "DROP TABLE schema_migrations"); err != nil {
		t.Fatal(err)
	}
	return d.Owner
}

func TestPendingRestartIsTheUnappliedMarkedOnes(t *testing.T) {
	t.Parallel()
	p := unmigrated(t)
	dir := fstest.MapFS{
		"20260101T0000_a.sql": {Data: []byte("-- deploy: restart (old)\nCREATE TABLE deploy_a (n int);")},
		"20260102T0000_b.sql": {Data: []byte("CREATE TABLE deploy_b (n int);")},
	}
	if got, err := db.PendingRestart(ctx, p, dir); err != nil || len(got) != 1 {
		t.Fatalf("on a database never migrated: %v, %v; want the one marked", got, err)
	}
	if err := db.MigrateWithin(ctx, p, dir, 0); err != nil {
		t.Fatal(err)
	}
	dir["20260103T0000_c.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE deploy_c (n int);")}
	if got, err := db.PendingRestart(ctx, p, dir); err != nil || len(got) != 0 {
		t.Fatalf("with only an ordinary one left: %v, %v; want none", got, err)
	}
	dir["20260104T0000_d.sql"] = &fstest.MapFile{Data: []byte("-- deploy: restart (gone)\nDROP TABLE deploy_a;")}
	if got, err := db.PendingRestart(ctx, p, dir); err != nil || len(got) != 1 || got[0] != "20260104T0000_d" {
		t.Fatalf("pending = %v, %v; want 20260104T0000_d", got, err)
	}
}

// Beside a server that still answers, a migration waits only briefly for a table in use, so what
// comes after it on that table is not held up, and is tried again; and one that holds its locks past
// the limit is undone.
func TestMigrateBesideHoldsNoLocksForLong(t *testing.T) {
	t.Parallel()
	p := unmigrated(t)
	dir := fstest.MapFS{"20260101T0000_a.sql": {Data: []byte("CREATE TABLE deploy_a (n int);")}}
	if err := db.MigrateWithin(ctx, p, dir, 0); err != nil {
		t.Fatal(err)
	}
	reader, err := p.Begin(ctx) // a long read of the old version's
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Exec(ctx, "SELECT * FROM deploy_a"); err != nil {
		t.Fatal(err)
	}
	dir["20260102T0000_b.sql"] = &fstest.MapFile{Data: []byte("ALTER TABLE deploy_a ADD COLUMN m int;")}
	migrated := make(chan error, 1)
	go func() { migrated <- db.MigrateWithin(ctx, p, dir, 10*time.Second) }()
	time.Sleep(db.BesideLockWait / 2) // the migration is waiting for the table now
	start := time.Now()
	if _, err := p.Exec(ctx, "SELECT * FROM deploy_a"); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*db.BesideLockWait {
		t.Errorf("another read of the table waited %v for the migration, want at most about %v", d, db.BesideLockWait)
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-migrated; err != nil {
		t.Fatalf("the migration was not tried again once the table was free: %v", err)
	}

	dir["20260103T0000_c.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE deploy_c (n int); SELECT pg_sleep(30);")}
	start = time.Now()
	if err := db.MigrateWithin(ctx, p, dir, 300*time.Millisecond); err == nil || !strings.Contains(err.Error(), "deploy: restart") {
		t.Fatalf("a migration past its limit: %v; want an error that names the mark", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("it was stopped after %v", d)
	}
	var there bool
	if err := p.QueryRow(ctx, "SELECT to_regclass('deploy_c') IS NOT NULL").Scan(&there); err != nil || there {
		t.Errorf("what it made is still there: %v, %v", there, err)
	}
}

// A server that stepped aside goes on when one of them fails, so none of them may stay. What one leaves for its
// commit is done before the next, which could not alter a table with a trigger that waits.
func TestMigrateTogetherIsAllOrNothing(t *testing.T) {
	t.Parallel()
	p := unmigrated(t)
	applied := func(want string) {
		t.Helper()
		var got string
		if err := p.QueryRow(ctx, "SELECT coalesce(string_agg(version, ' ' ORDER BY version), '') FROM schema_migrations").Scan(&got); err != nil || got != want {
			t.Fatalf("applied: %q, %v; want %q", got, err, want)
		}
	}
	dir := fstest.MapFS{
		"20260101T0000_a.sql": {Data: []byte(`CREATE TABLE deploy_a (n int);
			CREATE FUNCTION deploy_a_late() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.n < 0 THEN RAISE EXCEPTION 'below zero'; END IF; RETURN NULL; END $$;
			CREATE CONSTRAINT TRIGGER deploy_a_late AFTER INSERT ON deploy_a DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION deploy_a_late();`)},
		"20260102T0000_b.sql": {Data: []byte("SELECT 1 / 0;")},
	}
	// a database without one had no server to step aside
	if err := db.MigrateTogether(ctx, p, dir); err == nil {
		t.Fatal("a division by zero went in")
	}
	applied("20260101T0000_a")

	dir["20260102T0000_b.sql"] = &fstest.MapFile{Data: []byte("INSERT INTO deploy_a VALUES (1);")}
	dir["20260103T0000_c.sql"] = &fstest.MapFile{Data: []byte("ALTER TABLE deploy_a ADD COLUMN m int; INSERT INTO deploy_a VALUES (-1);")}
	dir["20260104T0000_d.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE deploy_d (n int);")}
	if err := db.MigrateTogether(ctx, p, dir); err == nil || !strings.Contains(err.Error(), "20260103T0000_c") || !strings.Contains(err.Error(), "below zero") {
		t.Fatalf("a trigger that waits for the commit: %v; want the error of the migration that woke it", err)
	}
	applied("20260101T0000_a")
	var rows int
	if err := p.QueryRow(ctx, "SELECT count(*) FROM deploy_a").Scan(&rows); err != nil || rows != 0 {
		t.Errorf("%d rows of the migrations that were undone, %v", rows, err)
	}

	dir["20260103T0000_c.sql"] = &fstest.MapFile{Data: []byte("ALTER TABLE deploy_a ADD COLUMN m int;")}
	if err := db.MigrateTogether(ctx, p, dir); err != nil {
		t.Fatal(err)
	}
	applied("20260101T0000_a 20260102T0000_b 20260103T0000_c 20260104T0000_d")
}

func TestRestartTriedIsForTheSameServerAndVersion(t *testing.T) {
	t.Parallel()
	p := dbtest.NewBeforeMigration(t, "_deploy_restarts.sql").Owner
	if tried, err := db.RestartTried(ctx, p, "a", "1"); err != nil || tried {
		t.Fatalf("before the table: %v, %v", tried, err)
	}
	if _, err := db.RecordRestart(ctx, p, "a", "1", []string{"m"}); err != nil {
		t.Fatalf("before the table: %v", err)
	}
	if err := db.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordRestart(ctx, p, "a", "1", []string{"m"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		server, version string
		want            bool
	}{{"a", "1", true}, {"b", "1", false}, {"a", "2", false}} {
		if tried, err := db.RestartTried(ctx, p, c.server, c.version); err != nil || tried != c.want {
			t.Errorf("%s at %s: %v, %v", c.server, c.version, tried, err)
		}
	}
}
