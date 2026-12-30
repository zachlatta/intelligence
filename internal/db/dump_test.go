package db_test

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The real pg_dump is seen as it runs, holds up an ALTER TABLE and no CREATE TABLE, and ends well.
func TestMigrateBesideARealDump(t *testing.T) {
	t.Parallel()
	path, err := exec.LookPath("pg_dump")
	if err != nil {
		t.Skip("no pg_dump here")
	}
	d := dbtest.New(t)
	// more than fits in a pipe, so that the dump runs until its output is read
	if _, err := d.Owner.Exec(ctx, "CREATE TABLE dump_a AS SELECT repeat(md5(n::text), 100) AS s FROM generate_series(1, 2000) n"); err != nil {
		t.Fatal(err)
	}
	if running, err := db.DumpRunning(ctx, d.Owner); err != nil || running {
		t.Fatalf("a dump runs before there is one: %v, %v", running, err)
	}
	dump := exec.Command(path, "--dbname", d.OwnerURL)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "PG") {
			dump.Env = append(dump.Env, v)
		}
	}
	var complaint strings.Builder
	dump.Stderr = &complaint
	out, err := dump.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := dump.Start(); err != nil {
		t.Fatal(err)
	}
	ended := false
	defer func() {
		if !ended {
			_ = dump.Process.Kill()
			_ = dump.Wait()
		}
	}()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var holds bool
		if err := d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation = 'dump_a'::regclass AND mode = 'AccessShareLock' AND granted
			AND pid <> pg_backend_pid())`).Scan(&holds); err != nil {
			t.Fatal(err)
		}
		if holds {
			break
		}
		if time.Now().After(end) {
			_ = dump.Process.Kill()
			_ = dump.Wait()
			ended = true
			if strings.Contains(complaint.String(), "server version mismatch") {
				t.Skip("this pg_dump is older than the server")
			}
			t.Fatalf("the dump never held the table: %s", complaint.String())
		}
	}
	if running, err := db.DumpRunning(ctx, d.Owner); err != nil || !running {
		t.Fatalf("the dump is not seen: %v, %v", running, err)
	}
	dir := fstest.MapFS{
		"20990101T0000_b.sql": {Data: []byte("CREATE TABLE dump_b (n int);")},
		"20990102T0000_a.sql": {Data: []byte("ALTER TABLE dump_a ADD COLUMN n int;")},
	}
	start := time.Now()
	if err := db.MigrateBeside(ctx, d.Owner, dir); !errors.Is(err, db.ErrDump) || !strings.Contains(err.Error(), "20990102T0000_a") {
		t.Fatalf("beside the dump: %v; want ErrDump for the ALTER TABLE alone", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("it tried for %v", took)
	}
	if _, err := io.Copy(io.Discard, out); err != nil {
		t.Fatal(err)
	}
	ended = true
	if err := dump.Wait(); err != nil {
		t.Fatalf("the dump failed: %v: %s", err, complaint.String())
	}
	if err := db.WaitForDump(ctx, d.Owner, "new", "abc1234", db.Patience{Most: time.Minute, Poll: 20 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateBeside(ctx, d.Owner, dir); err != nil {
		t.Fatalf("after the dump: %v", err)
	}
}
