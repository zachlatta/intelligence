package dbtest

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// says is a disk of 8 GB with this much free, whatever is on it.
func says(free int64) func(context.Context, *pgx.Conn) (diskSpace, bool) {
	return func(context.Context, *pgx.Conn) (diskSpace, bool) { return diskSpace{free, 8 << 30}, true }
}

// The databases there are grow after they are made, so each one keeps more of the disk free.
func TestTheReserveGrowsWithTheDatabases(t *testing.T) {
	t.Parallel()
	base := isolatedServer(t)
	sp := newMinimalSlotPool(base, "deadbeef0120")
	t.Cleanup(sp.closeAll)
	const databases = 3
	for range databases {
		mustAcquire(t, sp)
	}
	admin, err := pgx.Connect(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	const enough = databaseBytes + baseReserve + databases*growthBytes
	sp.disk = says(enough)
	if err := sp.makeRoom(t.Context(), admin, false); err != nil {
		t.Errorf("with room for %d databases to grow: %v", databases, err)
	}
	sp.disk = says(enough - 1)
	if err := sp.makeRoom(t.Context(), admin, false); !outOfSpace(err) {
		t.Errorf("without room for %d databases to grow: %v, want no room", databases, err)
	}
}

// Half the reserve is for a process with no database, so that it can go on. All its tests ask at
// once when it starts, and only one of them gets that.
func TestOnlyTheFirstDatabaseOfAProcessTakesFromTheReserve(t *testing.T) {
	t.Parallel()
	base := isolatedServer(t)
	sp := newMinimalSlotPool(base, "deadbeef0121")
	t.Cleanup(sp.closeAll)
	if err := sp.ensureSchemaInfo(t.Context()); err != nil { // the template first
		t.Fatal(err)
	}
	sp.patience = 10 * time.Second
	sp.disk = says(databaseBytes + baseReserve*3/4)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	var got atomic.Int32
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if _, err := sp.acquire(ctx); err == nil {
				got.Add(1)
			}
		})
	}
	// Once one test has its database and the other four are waiting, let them retry a few cycles
	// (still well below patience/5 = 2s, when waiting becomes urgent) then cancel.
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if got.Load() >= 1 && sp.waiting.Load() >= 4 {
			time.Sleep(300 * time.Millisecond)
			stop()
			break
		}
	}
	wg.Wait()
	if got.Load() != 1 {
		t.Errorf("%d tests of one process got a database, want 1", got.Load())
	}
}

// A test whose database is made goes on while another test of its process looks for room, however
// long that takes: only a test that goes on gives a database back.
func TestAMadeDatabaseDoesNotWaitForALookForRoom(t *testing.T) {
	t.Parallel()
	base := isolatedServer(t)
	sp := newMinimalSlotPool(base, "deadbeef0122")
	t.Cleanup(sp.closeAll)
	if err := sp.ensureSchemaInfo(t.Context()); err != nil { // the template, which looks for room too
		t.Fatal(err)
	}
	made, looking := make(chan struct{}), make(chan struct{})
	var looks atomic.Int32
	sp.disk = func(context.Context, *pgx.Conn) (diskSpace, bool) {
		if looks.Add(1) == 2 {
			close(looking)
			select {
			case <-made:
			case <-time.After(20 * time.Second):
				t.Error("the first test did not get its database while the second looked for room")
			}
		}
		return diskSpace{}, false
	}
	// Ends the test's waits, at once when a database cannot be made.
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() {
		if _, err := sp.acquire(ctx); err != nil {
			t.Errorf("the first test's database: %v", err)
			stop()
			return
		}
		select {
		case <-looking:
			close(made)
		case <-ctx.Done():
			t.Error("the second test never looked for room")
		}
	})
	for looks.Load() == 0 {
		if ctx.Err() != nil {
			t.Error("the first test never looked for room")
			return
		}
		time.Sleep(time.Millisecond)
	}
	wg.Go(func() {
		if _, err := sp.acquire(ctx); err != nil {
			t.Errorf("the second test's database: %v", err)
			stop()
		}
	})
}

// The tests of a process that wait for room take turns to look: each look holds up every process
// on the server, and dozens of them at once left no time for the tests that had a database.
func TestWaitingTestsOfAProcessLookForRoomInTurns(t *testing.T) {
	t.Parallel()
	base := isolatedServer(t)
	sp := newMinimalSlotPool(base, "deadbeef0123")
	t.Cleanup(sp.closeAll)
	held := mustAcquire(t, sp)
	const waiting = 16
	var looks atomic.Int32
	sp.disk = func(context.Context, *pgx.Conn) (diskSpace, bool) {
		looks.Add(1)
		return diskSpace{0, 8 << 30}, true
	}
	var wg sync.WaitGroup
	var got atomic.Int32
	for range waiting {
		wg.Go(func() {
			s, err := sp.acquire(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			got.Add(1)
			sp.release(s)
		})
	}
	time.Sleep(1500 * time.Millisecond)
	// Each test may look once before it knows, and a look is two: before and after it tidies.
	if n := looks.Load(); n > 4*waiting {
		t.Errorf("%d tests looked %d times in 1.5 seconds", waiting, n)
	}
	sp.release(held)
	wg.Wait()
	if got.Load() != waiting {
		t.Errorf("%d of %d waiting tests got the one database", got.Load(), waiting)
	}
}
