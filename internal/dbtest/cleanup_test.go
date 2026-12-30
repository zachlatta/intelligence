package dbtest

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
)

// minimalMigrate builds the smallest schema that slotWorks and resetSlot need, so dbtest's own
// pool/cleanup/space tests do not replay hundreds of production migrations per synthetic hash.
func minimalMigrate(ctx context.Context, p *pgxpool.Pool) error {
	_, err := p.Exec(ctx, `
		CREATE TABLE schema_migrations (version text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
		INSERT INTO schema_migrations (version) VALUES ('0001_test');
		CREATE TABLE accounts (id bigserial PRIMARY KEY, username text NOT NULL, password_hash text NOT NULL, role_name text NOT NULL);`)
	return err
}

func newMinimalSlotPool(base, hash string) *slotPool {
	sp := newSlotPool(base, hash)
	sp.migrate = minimalMigrate
	return sp
}

// inventedHash is a migration version of this test's alone: another checkout may run the same test on
// the shared server at the same time.
func inventedHash() string { return fmt.Sprintf("deadbeef%04x", rand.IntN(1<<16)) }

// waitHeld waits until exactly n slots of version hash are held. Postgres lets go of a closed
// connection's locks a moment later.
func waitHeld(t *testing.T, admin *pgx.Conn, hash string, n int) {
	t.Helper()
	var held int
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if err := admin.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks
			WHERE locktype = 'advisory' AND objsubid = 2 AND classid = $1::int::oid`, slotClassFor(hash)).Scan(&held); err != nil {
			t.Fatal(err)
		}
		if held == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d slots of %s are held, want %d", held, hash, n)
		}
	}
}

// cleanupServer is an admin connection to the test server and a check of which databases of an
// invented migration version are on it. Whatever the test leaves of that version goes at its end.
func cleanupServer(t *testing.T, hash string) (base string, admin *pgx.Conn, databases func() []string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping database test in -short mode")
	}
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
	if !sp.resetSlot(ctx, s, false) {
		t.Fatalf("%s cannot be used again", s.name)
	}
}

// One small package still running on another version kept every idle database of that version, and
// the next full suite had no space for its own.
func TestCleanupLeavesAnotherVersionOnlyItsSlotInUse(t *testing.T) {
	t.Parallel()
	hash := inventedHash()
	base, admin, databases := cleanupServer(t, hash)

	ended, running := newMinimalSlotPool(base, hash), newMinimalSlotPool(base, hash)
	t.Cleanup(ended.closeAll)
	t.Cleanup(running.closeAll)
	for range 3 {
		mustAcquire(t, ended)
	}
	held := mustAcquire(t, running)
	ended.closeAll()
	waitHeld(t, admin, hash, 1)

	dropStaleVersions(context.Background(), admin, db.MigrationHash())
	want := []string{held.name, "tmpl_" + hash}
	if got := databases(); !slices.Equal(got, want) {
		t.Errorf("databases left = %v, want only the one in use and its template %v", got, want)
	}
	slotWorks(t, running, held)
	slotWorks(t, running, mustAcquire(t, running)) // its template still makes new ones

	running.closeAll()
	waitHeld(t, admin, hash, 0)
	dropStaleVersions(context.Background(), admin, db.MigrationHash())
	if got := databases(); len(got) > 0 {
		t.Errorf("databases left once nobody uses the version: %v", got)
	}
}

func TestASlotBeingDroppedCannotBeClaimed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hash := inventedHash()
	base, admin, databases := cleanupServer(t, hash)
	first := newMinimalSlotPool(base, hash)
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
	cleaner, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	// At work as the slot goes idle, as another process's cleanup may be: whichever comes first has
	// the slot's lock from then on.
	cleaned := make(chan struct{})
	go func() {
		defer close(cleaned)
		defer cleaner.Close(ctx)
		for {
			dropStaleVersions(ctx, cleaner, db.MigrationHash())
			if left, err := databaseExists(ctx, cleaner, dropped.name); err != nil || !left {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	first.closeAll()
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

	next := newMinimalSlotPool(base, hash)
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
	// Another test's cleanup may still be looking at the slot, which holds its lock for a moment.
	for deadline := time.Now().Add(20 * time.Second); id != dropped.id; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("slot %d cannot be claimed again once its drop is over", dropped.id)
		}
		next.nextHint = 0
		if id, err = next.claimSlotIDLocked(ctx, admin); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, "SELECT pg_advisory_unlock($1::int, $2::int)", next.slotClass, id); err != nil {
			t.Fatal(err)
		}
	}
	slotWorks(t, next, mustAcquire(t, next))
}

// Every test process cleaned only as it started, and not at all while another one was cleaning, so
// what a run left behind meanwhile stayed until the space was gone.
func TestMakingADatabaseClearsWhatOtherVersionsLeftSinceTheProcessStarted(t *testing.T) {
	t.Parallel()
	hash := inventedHash()
	base, admin, databases := cleanupServer(t, hash)
	mine := newSlotPool(base, db.MigrationHash())
	t.Cleanup(mine.closeAll)
	mustAcquire(t, mine)

	other := newMinimalSlotPool(base, hash)
	mustAcquire(t, other)
	other.closeAll()
	waitHeld(t, admin, hash, 0)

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
