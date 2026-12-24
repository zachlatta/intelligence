package dbtest

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
)

// cleanupServer is an admin connection to the test server and a check of which databases of an
// invented migration version are on it. Whatever the test leaves of that version goes at its end.
func cleanupServer(t *testing.T, hash string) (base string, admin *pgx.Conn, databases func() []string) {
	t.Helper()
	base = os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	connect := func() *pgx.Conn {
		c, err := pgx.Connect(context.Background(), base)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	admin = connect()
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	names := func(query string) []string {
		rows, err := admin.Query(context.Background(), query, hash)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	databases = func() []string {
		return names("SELECT datname::text FROM pg_database WHERE strpos(datname, $1) > 0 ORDER BY datname")
	}
	t.Cleanup(func() {
		for _, name := range databases() {
			_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		}
		for _, name := range names("SELECT rolname::text FROM pg_roles WHERE strpos(rolname, $1) > 0 ORDER BY length(rolname) DESC") {
			_, _ = admin.Exec(context.Background(), "DROP ROLE IF EXISTS "+pgx.Identifier{name}.Sanitize())
		}
	})
	return base, admin, databases
}

func mustAcquire(t *testing.T, sp *slotPool) *slot {
	t.Helper()
	s, err := sp.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// slotWorks writes through s, reads it back read-only, and gives s back clean.
func slotWorks(t *testing.T, sp *slotPool, s *slot) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.owner.Exec(ctx, `INSERT INTO accounts (username, password_hash, role_name) VALUES ('someone', 'x', 'some_role')`); err != nil {
		t.Fatalf("write to %s: %v", s.name, err)
	}
	var n int
	if err := s.readonly.QueryRow(ctx, "SELECT count(*) FROM schema_migrations").Scan(&n); err != nil || n == 0 {
		t.Fatalf("read %s: %d migrations, %v", s.name, n, err)
	}
	if !sp.resetSlot(ctx, s) {
		t.Fatalf("%s cannot be used again", s.name)
	}
}

// One small package still running on another version kept every idle database of that version, and
// the next full suite had no space for its own.
func TestCleanupLeavesAnotherVersionOnlyItsSlotInUse(t *testing.T) {
	t.Parallel()
	const hash = "deadbeef0003"
	base, admin, databases := cleanupServer(t, hash)

	ended, running := newSlotPool(base, hash), newSlotPool(base, hash)
	t.Cleanup(ended.closeAll)
	t.Cleanup(running.closeAll)
	for range 3 {
		mustAcquire(t, ended)
	}
	held := mustAcquire(t, running)
	ended.closeAll()

	dropStaleVersions(context.Background(), admin, db.MigrationHash())
	want := []string{held.name, "tmpl_" + hash}
	if got := databases(); !slices.Equal(got, want) {
		t.Errorf("databases left = %v, want only the one in use and its template %v", got, want)
	}
	slotWorks(t, running, held)
	slotWorks(t, running, mustAcquire(t, running)) // its template still makes new ones

	running.closeAll()
	dropStaleVersions(context.Background(), admin, db.MigrationHash())
	if got := databases(); len(got) > 0 {
		t.Errorf("databases left once nobody uses the version: %v", got)
	}
}

func TestASlotBeingDroppedCannotBeClaimed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const hash = "deadbeef0004"
	base, admin, databases := cleanupServer(t, hash)
	first := newSlotPool(base, hash)
	t.Cleanup(first.closeAll)
	dropped := mustAcquire(t, first)

	// A comment not yet committed holds the database's own lock, so its drop waits half way. Taken
	// while the slot is in use: once it is idle, any other test's cleanup may drop it.
	hold, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close(ctx)
	tx, err := hold.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "COMMENT ON DATABASE "+pgx.Identifier{dropped.name}.Sanitize()+" IS 'held'"); err != nil {
		t.Fatal(err)
	}
	first.closeAll()
	cleaner, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer cleaner.Close(ctx)
	cleaned := make(chan struct{})
	go func() {
		dropStaleVersions(ctx, cleaner, db.MigrationHash())
		close(cleaned)
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var waiting bool
		if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE 'DROP DATABASE%' AND strpos(query, $1) > 0)`, dropped.name).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the cleanup never came to drop the idle slot")
		}
	}

	next := newSlotPool(base, hash)
	t.Cleanup(next.closeAll)
	id, err := next.claimSlotIDLocked(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if id == dropped.id {
		t.Errorf("slot %d was claimed while its database was being dropped", id)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	<-cleaned
	if got := databases(); slices.ContainsFunc(got, func(name string) bool { return strings.HasPrefix(name, "s_") }) {
		t.Errorf("slot databases left: %v", got)
	}
	next.nextHint = 0
	again := mustAcquire(t, next)
	if again.id != dropped.id {
		t.Errorf("claimed slot %d once the drop was over, want %d again", again.id, dropped.id)
	}
	slotWorks(t, next, again)
}

// Every test process cleaned only as it started, and not at all while another one was cleaning, so
// what a run left behind meanwhile stayed until the space was gone.
func TestMakingADatabaseClearsWhatOtherVersionsLeftSinceTheProcessStarted(t *testing.T) {
	t.Parallel()
	const hash = "deadbeef0005"
	base, _, databases := cleanupServer(t, hash)
	mine := newSlotPool(base, db.MigrationHash())
	t.Cleanup(mine.closeAll)
	mustAcquire(t, mine)

	other := newSlotPool(base, hash)
	mustAcquire(t, other)
	other.closeAll()

	mine.adminMu.Lock()
	mine.nextHint = 500 // an id no other test process has a database for
	mine.adminMu.Unlock()
	fresh := mustAcquire(t, mine)
	if got := databases(); len(got) > 0 {
		t.Errorf("databases of a version nobody uses = %v after making %s", got, fresh.name)
	}
	fresh.dirty.Store(true)
	mine.release(fresh)
}
