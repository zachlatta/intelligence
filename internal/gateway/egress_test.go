package gateway

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestEgressSumsPerMinute(t *testing.T) {
	t.Parallel()
	clk := &clock{t: time.Date(2026, 12, 4, 10, 0, 30, 0, time.UTC)}
	store := &memEgress{}
	e := &Egress{Store: store, SpoolDir: t.TempDir(), FlushEvery: 10 * time.Millisecond, Now: clk.now, Logf: t.Logf}
	run := EgressKey{AccountID: 1, RunID: testRunID, Host: "host-a", SNI: "registry.example.com"}
	hostOnly := EgressKey{AccountID: 1, Host: "host-a", SNI: "registry.example.com"}
	e.Add(run, 0, 0, 1)
	e.Add(run, 10, 100, 0)
	e.Add(run, 5, 50, 0)
	e.Add(hostOnly, 1, 2, 1)
	clk.add(time.Minute)
	e.Add(run, 7, 70, 0)
	runUntilCleanup(t, func(c context.Context) { e.Run(c) })
	eventually(t, "three rows", func() bool { store.mu.Lock(); defer store.mu.Unlock(); return len(store.rows) == 3 })
	store.mu.Lock()
	defer store.mu.Unlock()
	m0 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	want := map[string]EgressRow{
		"run 0":  {EgressKey: run, Minute: m0, BytesUp: 15, BytesDown: 150, Connections: 1},
		"run 1":  {EgressKey: run, Minute: m0.Add(time.Minute), BytesUp: 7, BytesDown: 70},
		"host 0": {EgressKey: hostOnly, Minute: m0, BytesUp: 1, BytesDown: 2, Connections: 1},
	}
	for name, w := range want {
		found := false
		for _, r := range store.rows {
			if r == w {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no row %+v in %+v", name, w, store.rows)
		}
	}
}

// downEgress fails every write while down is set.
type downEgress struct {
	memEgress
	down   atomic.Bool
	writes atomic.Int64
}

func (d *downEgress) Write(ctx context.Context, rows []EgressRow) (int, error) {
	d.writes.Add(1)
	if d.down.Load() {
		return 0, errDown
	}
	return d.memEgress.Write(ctx, rows)
}

func TestEgressKeepsCountsWhileTheDatabaseIsDownAndSpoolsAtExit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := &downEgress{}
	store.down.Store(true)
	e := &Egress{Store: store, SpoolDir: dir, FlushEvery: 10 * time.Millisecond, Logf: t.Logf}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx) }()
	k := EgressKey{AccountID: 1, Host: "host-a", SNI: "example.com"}
	e.Add(k, 1, 10, 1)
	eventually(t, "a failed write", func() bool { return store.writes.Load() >= 2 })
	e.Add(k, 2, 20, 0)
	// still down: a later flush retries the earlier counts with the new ones
	eventually(t, "another failed write", func() bool { return store.writes.Load() >= 4 })
	cancel()
	<-done
	spooled, _ := filepath.Glob(filepath.Join(dir, "gateway_egress-*.jsonl"))
	if len(spooled) != 1 {
		t.Fatalf("spool files %v, want one", spooled)
	}

	// The next process replays the spool once the database answers.
	store2 := &memEgress{}
	e2 := &Egress{Store: store2, SpoolDir: dir, FlushEvery: 10 * time.Millisecond, Logf: t.Logf}
	runUntilCleanup(t, func(c context.Context) { e2.Run(c) })
	eventually(t, "the replayed row", func() bool {
		r, ok := store2.bySNI("example.com")
		return ok && r.BytesUp == 3 && r.BytesDown == 30 && r.Connections == 1
	})
	eventually(t, "the spool removed", func() bool {
		left, _ := filepath.Glob(filepath.Join(dir, "gateway_egress-*.jsonl"))
		return len(left) == 0
	})
}

func TestEgressBoundsWhatItHoldsWhileDown(t *testing.T) {
	t.Parallel()
	store := &downEgress{}
	store.down.Store(true)
	var logs lockedBuffer
	e := &Egress{Store: store, SpoolDir: t.TempDir(), MaxPending: 2, Logf: logs.logf}
	for _, sni := range []string{"a.example.com", "b.example.com", "c.example.com"} {
		e.Add(EgressKey{AccountID: 1, Host: "host-a", SNI: sni}, 1, 1, 1)
	}
	e.Add(EgressKey{AccountID: 1, Host: "host-a", SNI: "a.example.com"}, 1, 1, 0) // an existing key still sums
	e.mu.Lock()
	n := len(e.pending)
	e.mu.Unlock()
	if n != 2 {
		t.Errorf("%d pending rows, want the bound of 2", n)
	}
	e.flush(context.Background())
	if logs.String() == "" {
		t.Error("dropped counts were not logged")
	}
}

func TestEgressDBStoreSumsIntoTheMinuteRow(t *testing.T) {
	t.Parallel()
	f := newDBFixture(t)
	ctx := context.Background()
	s := &EgressDBStore{DB: f.pool(t)}
	m := time.Now().UTC().Truncate(time.Minute)
	row := EgressRow{EgressKey: EgressKey{AccountID: 1, Host: "host-a", SNI: "registry.example.com"}, Minute: m,
		BytesUp: 5, BytesDown: 50, Connections: 1}
	for range 2 {
		if dropped, err := s.Write(ctx, []EgressRow{row}); err != nil || dropped != 0 {
			t.Fatalf("Write: %d dropped, %v", dropped, err)
		}
	}
	// A row the database refuses (its run is gone) is dropped; the rest of the batch lands.
	gone := row
	gone.RunID = "00000000-0000-4000-8000-00000000dead"
	other := row
	other.SNI = "git.example.com"
	dropped, err := s.Write(ctx, []EgressRow{gone, other})
	if err != nil || dropped != 1 {
		t.Fatalf("Write with a refused row: %d dropped, %v; want 1, nil", dropped, err)
	}
	var up, down, conns int64
	var runNull bool
	if err := f.d.Owner.QueryRow(ctx, `SELECT bytes_up, bytes_down, connections, run_id IS NULL FROM gateway_egress
		WHERE account_id = 1 AND host = 'host-a' AND host_sni = 'registry.example.com' AND minute = $1`, m).Scan(&up, &down, &conns, &runNull); err != nil {
		t.Fatal(err)
	}
	if up != 10 || down != 100 || conns != 2 || !runNull {
		t.Errorf("row up=%d down=%d conns=%d runNull=%v: want both writes summed into one host row", up, down, conns, runNull)
	}
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM gateway_egress`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("%d rows, want 2", n)
	}
}
