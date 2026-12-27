package db

import (
	"context"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDeployMark(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ sql, mode, why string }{
		{"-- Adds widgets.\nCREATE TABLE widgets ();", "", ""},
		{"-- deploy: restart (drops a column the old version reads)\nALTER TABLE a DROP COLUMN b;", DeployRestart, "drops a column the old version reads"},
		{"-- Words.\n  -- Deploy: Overlap (the list only grows)\nSELECT 1;", DeployOverlap, "the list only grows"},
		{"-- deploy: restart\nSELECT 1;", "", ""}, // no reason given: no mark
		{"-- deploy: later (x)\nSELECT 1;", "", ""},
		{"SELECT '\n-- see deploy: restart (no)';", "", ""},
	} {
		if mode, why := DeployMark(tt.sql); mode != tt.mode || why != tt.why {
			t.Errorf("DeployMark(%q) = %q, %q; want %q, %q", tt.sql, mode, why, tt.mode, tt.why)
		}
	}
}

// emptyDB is a database of its own, with nothing in it.
func emptyDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	name := "beside_" + strings.ToLower(strings.NewReplacer("/", "_").Replace(t.Name()))
	for _, q := range []string{"DROP DATABASE IF EXISTS " + name + " WITH (FORCE)", "CREATE DATABASE " + name} {
		if _, err := admin.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database, cfg.MaxConns = name, 4
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.Close()
		_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = admin.Close(ctx)
	})
	return p
}

func TestPendingRestartIsTheUnappliedMarkedOnes(t *testing.T) {
	t.Parallel()
	p, ctx := emptyDB(t), context.Background()
	dir := fstest.MapFS{
		"20260101T0000_a.sql": {Data: []byte("-- deploy: restart (old)\nCREATE TABLE a (n int);")},
		"20260102T0000_b.sql": {Data: []byte("CREATE TABLE b (n int);")},
	}
	if got, err := pendingRestart(ctx, p, dir); err != nil || len(got) != 1 {
		t.Fatalf("on a database never migrated: %v, %v; want the one marked", got, err)
	}
	if err := migrateWithin(ctx, p, dir, 0); err != nil {
		t.Fatal(err)
	}
	dir["20260103T0000_c.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE c (n int);")}
	if got, err := pendingRestart(ctx, p, dir); err != nil || len(got) != 0 {
		t.Fatalf("with only an ordinary one left: %v, %v; want none", got, err)
	}
	dir["20260104T0000_d.sql"] = &fstest.MapFile{Data: []byte("-- deploy: restart (gone)\nDROP TABLE a;")}
	if got, err := pendingRestart(ctx, p, dir); err != nil || len(got) != 1 || got[0] != "20260104T0000_d" {
		t.Fatalf("pending = %v, %v; want 20260104T0000_d", got, err)
	}
}

// Beside a server that still answers, a migration waits only briefly for a table in use, so what
// comes after it on that table is not held up, and is tried again; and one that holds its locks past
// the limit is undone.
func TestMigrateBesideHoldsNoLocksForLong(t *testing.T) {
	t.Parallel()
	p, ctx := emptyDB(t), context.Background()
	dir := fstest.MapFS{"20260101T0000_a.sql": {Data: []byte("CREATE TABLE a (n int);")}}
	if err := migrateWithin(ctx, p, dir, 0); err != nil {
		t.Fatal(err)
	}
	reader, err := p.Begin(ctx) // a long read of the old version's
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Exec(ctx, "SELECT * FROM a"); err != nil {
		t.Fatal(err)
	}
	dir["20260102T0000_b.sql"] = &fstest.MapFile{Data: []byte("ALTER TABLE a ADD COLUMN m int;")}
	migrated := make(chan error, 1)
	go func() { migrated <- migrateWithin(ctx, p, dir, 10*time.Second) }()
	time.Sleep(besideLockWait / 2) // the migration is waiting for the table now
	start := time.Now()
	if _, err := p.Exec(ctx, "SELECT * FROM a"); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*besideLockWait {
		t.Errorf("another read of the table waited %v for the migration, want at most about %v", d, besideLockWait)
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-migrated; err != nil {
		t.Fatalf("the migration was not tried again once the table was free: %v", err)
	}

	dir["20260103T0000_c.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE c (n int); SELECT pg_sleep(30);")}
	start = time.Now()
	if err := migrateWithin(ctx, p, dir, 300*time.Millisecond); err == nil || !strings.Contains(err.Error(), "deploy: restart") {
		t.Fatalf("a migration past its limit: %v; want an error that names the mark", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("it was stopped after %v", d)
	}
	var there bool
	if err := p.QueryRow(ctx, "SELECT to_regclass('c') IS NOT NULL").Scan(&there); err != nil || there {
		t.Errorf("what it made is still there: %v, %v", there, err)
	}
}

func TestRestartTriedIsForTheSameServerAndVersion(t *testing.T) {
	t.Parallel()
	p, ctx := emptyDB(t), context.Background()
	if tried, err := RestartTried(ctx, p, "a", "1"); err != nil || tried {
		t.Fatalf("before the table: %v, %v", tried, err)
	}
	if err := RecordRestart(ctx, p, "a", "1", []string{"m"}); err != nil {
		t.Fatalf("before the table: %v", err)
	}
	if err := Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := RecordRestart(ctx, p, "a", "1", []string{"m"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		server, version string
		want            bool
	}{{"a", "1", true}, {"b", "1", false}, {"a", "2", false}} {
		if tried, err := RestartTried(ctx, p, c.server, c.version); err != nil || tried != c.want {
			t.Errorf("%s at %s: %v, %v", c.server, c.version, tried, err)
		}
	}
}
