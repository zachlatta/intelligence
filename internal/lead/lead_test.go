package lead

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// server is a Lead that runs until stop, counting how many of a test's servers work at once.
type server struct {
	*Lead
	stop func()
}

func start(t *testing.T, p *pgxpool.Pool, working, most *atomic.Int32) *server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	l := New(p)
	// settle stays a second: the next one holds the lock some time before it says that it leads
	l.tick, l.leaveWait, l.nextWait = 20*time.Millisecond, 30*time.Millisecond, 30*time.Second
	l.Do(func(ctx context.Context) {
		n := working.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond) // a pass that ends
		working.Add(-1)
	})
	go l.Run(ctx)
	s := &server{l, cancel}
	t.Cleanup(func() { cancel(); <-l.done })
	return s
}

func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never: %s", what)
		}
	}
}

func is(s *server, want State) func() bool { return func() bool { return s.State() == want } }

// One server works at a time; the next takes over when it stops, and the first says it has left only
// once the next leads.
func TestTheNextServerTakesOver(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	var working, most atomic.Int32
	a := start(t, d.Owner, &working, &most)
	wait(t, "the first leads and works", func() bool { return a.State() == Leading && working.Load() == 1 })
	b := start(t, dbtest.Pool(t, d), &working, &most)
	wait(t, "the second waits for the lead", func() bool { // Standby is also what it is before it has asked
		waits, err := locked(t.Context(), d.Owner, leadKey, false)
		return err == nil && waits
	})
	time.Sleep(150 * time.Millisecond)
	if b.State() != Standby || a.State() != Leading || working.Load() != 1 {
		t.Fatalf("beside the first: %v, %v, %d working", a.State(), b.State(), working.Load())
	}
	a.stop()
	left := make(chan bool, 1)
	go func() { left <- a.Handover() }()
	wait(t, "the first says it left", is(a, Left))
	if b.State() != Leading {
		t.Errorf("the first left while the second is %v", b.State())
	}
	if !<-left {
		t.Error("Handover did not say that another server took over")
	}
	wait(t, "the second works", func() bool { return working.Load() == 1 })
	if most.Load() != 1 {
		t.Errorf("%d servers worked at once", most.Load())
	}
}

func TestWithNoNextServerItLeavesAtOnce(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	var working, most atomic.Int32
	a := start(t, d.Owner, &working, &most)
	wait(t, "it leads", is(a, Leading))
	a.stop()
	begin := time.Now()
	if a.Handover() {
		t.Error("another server took over from the only one")
	}
	if d := time.Since(begin); d > time.Second || a.State() != Left {
		t.Errorf("it left after %v, as %v", d, a.State())
	}
}

// A lost connection to Postgres ends the work and starts it again, but the server stays the one to
// send requests to while no other leads.
func TestALostConnectionIsTakenUpAgain(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	var working, most atomic.Int32
	a := start(t, d.Owner, &working, &most)
	wait(t, "it works", func() bool { return working.Load() == 1 })
	var terms atomic.Int32
	a.Do(func(ctx context.Context) { terms.Add(1); <-ctx.Done() })
	var ended bool
	if err := d.Owner.QueryRow(context.Background(), `SELECT bool_or(pg_terminate_backend(pid)) FROM pg_stat_activity
		WHERE application_name = $1 AND datname = current_database()`, appName).Scan(&ended); err != nil || !ended {
		t.Fatalf("end its connection: %v, %v", ended, err)
	}
	wait(t, "it works again", func() bool {
		if s := a.State(); s != Leading {
			t.Fatalf("it is %v while no other server leads", s)
		}
		return terms.Load() == 1 && working.Load() == 1
	})
}

// A server that must migrate alone has the one that answers step aside first. When it fails, the
// older one goes on.
func TestTakeOverAndItsFailure(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := context.Background()
	var working, most atomic.Int32
	a := start(t, d.Owner, &working, &most)
	var asides atomic.Int32
	a.OnAside(func(aside bool) {
		if !aside {
			return
		}
		asides.Add(1)
		if other, err := Other(ctx, d.Owner); err != nil || !other || a.State() != Aside || working.Load() != 0 {
			t.Errorf("as it ends its streams it is %v, holds the lead: %v (%v), %d working", a.State(), other, err, working.Load())
		}
	})
	wait(t, "the first leads", is(a, Leading))

	failed := New(dbtest.Pool(t, d))
	if err := failed.TakeOver(ctx); err != nil {
		t.Fatal(err)
	}
	if a.State() != Aside || asides.Load() != 1 || working.Load() != 0 {
		t.Fatalf("the first is %v (%d asides, %d working) while another took over", a.State(), asides.Load(), working.Load())
	}
	failed.Close() // its migration failed: the process ends
	wait(t, "the first goes on", is(a, Leading))

	b := New(dbtest.Pool(t, d))
	if err := b.TakeOver(ctx); err != nil {
		t.Fatal(err)
	}
	run, stop := context.WithCancel(ctx)
	defer stop()
	go b.Run(run)
	wait(t, "the second leads", func() bool { return b.State() == Leading })
	wait(t, "the first stands by", is(a, Standby))
}

func TestOther(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := context.Background()
	if other, err := Other(ctx, d.Owner); err != nil || other {
		t.Fatalf("with no server: %v, %v", other, err)
	}
	var working, most atomic.Int32
	a := start(t, d.Owner, &working, &most)
	wait(t, "it leads", is(a, Leading))
	if other, err := Other(ctx, d.Owner); err != nil || !other {
		t.Fatalf("beside one: %v, %v", other, err)
	}
}
