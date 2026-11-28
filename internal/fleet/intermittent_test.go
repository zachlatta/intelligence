package fleet

import (
	"context"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

const (
	streamA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	streamB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

// availability reads host's availability and whether it is available, through host_status and host_current.
func availability(t *testing.T, d dbtest.DB, host string) (string, bool, string) {
	t.Helper()
	var status, current string
	var available bool
	if err := d.Owner.QueryRow(context.Background(), `SELECT s.availability, s.available,
		coalesce((SELECT c.availability FROM host_current c WHERE c.host = s.name), '')
		FROM host_status s WHERE s.name = $1`, host).Scan(&status, &available, &current); err != nil {
		t.Fatal(err)
	}
	return status, available, current
}

func minuteAt(t *testing.T, d dbtest.DB, host string, at time.Time) {
	t.Helper()
	if _, err := d.Owner.Exec(context.Background(), `INSERT INTO host_minutes (host, minute, samples, cpus, load1, mem_total, mem_available_min)
		VALUES ($1, $2, 12, 8, 1, 100, 50) ON CONFLICT DO NOTHING`, host, at.Truncate(time.Minute)); err != nil {
		t.Fatal(err)
	}
}

// TestAnIntermittentHostIsAvailableOnlyWhileItIsUp: a host that comes and goes reads away while it
// holds no stream (even with a fresh minute from before it slept), returning while it has only
// just come back or has not measured itself lately, and available once it has held its stream a
// minute and sent a minute; it comes back by itself when it reports again. Any other host is
// available while it is online, as before.
func TestAnIntermittentHostIsAvailableOnlyWhileItIsUp(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	ctx := context.Background()
	now := time.Now().UTC()
	for _, host := range []string{"laptop", "server"} {
		if err := r.Attach(ctx, host, map[string]string{"laptop": streamA, "server": streamB}[host], now); err != nil {
			t.Fatal(err)
		}
		minuteAt(t, d, host, now.Add(-time.Minute))
	}
	if err := r.SetIntermittent(ctx, "laptop", true); err != nil {
		t.Fatal(err)
	}
	if got, ok, _ := availability(t, d, "server"); got != "available" || !ok {
		t.Fatalf("server = %s %v, want available", got, ok)
	}
	// just back: it waits a minute before it takes work (a dark wake lasts seconds)
	if got, ok, cur := availability(t, d, "laptop"); got != "returning" || ok || cur != "returning" {
		t.Fatalf("laptop just attached = %s %v (host_current %s), want returning", got, ok, cur)
	}
	settle := func() {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, "UPDATE hosts SET online_since = now() - interval '2 minutes' WHERE name = 'laptop'"); err != nil {
			t.Fatal(err)
		}
	}
	settle()
	if got, ok, cur := availability(t, d, "laptop"); got != "available" || !ok || cur != "available" {
		t.Fatalf("laptop up for 2 minutes = %s %v (host_current %s), want available", got, ok, cur)
	}

	// it sleeps: its stream ends. Its newest minute is still fresh, but it is away.
	if err := r.Detach(ctx, "laptop", streamA); err != nil {
		t.Fatal(err)
	}
	if err := r.Detach(ctx, "server", streamB); err != nil {
		t.Fatal(err)
	}
	if got, ok, cur := availability(t, d, "laptop"); got != "away" || ok || cur != "away" {
		t.Fatalf("laptop asleep = %s %v (host_current %s), want away", got, ok, cur)
	}
	if got, ok, _ := availability(t, d, "server"); got != "offline" || ok {
		t.Fatalf("server without a stream = %s %v, want offline", got, ok)
	}

	// a stream that holds on while it stops measuring itself (the minute is 5 minutes old) is not available
	if err := r.Attach(ctx, "laptop", streamA, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, "DELETE FROM host_minutes WHERE host = 'laptop'"); err != nil {
		t.Fatal(err)
	}
	minuteAt(t, d, "laptop", time.Now().Add(-5*time.Minute))
	settle()
	if got, ok, _ := availability(t, d, "laptop"); got != "returning" || ok {
		t.Fatalf("laptop with a stale minute = %s %v, want returning", got, ok)
	}
	// it reports again: available, with nothing done by hand
	minuteAt(t, d, "laptop", time.Now().Add(-time.Minute))
	if got, ok, _ := availability(t, d, "laptop"); got != "available" || !ok {
		t.Fatalf("laptop reporting again = %s %v, want available", got, ok)
	}

	// unmarked, it is an ordinary host again
	if err := r.SetIntermittent(ctx, "laptop", false); err != nil {
		t.Fatal(err)
	}
	if err := r.Detach(ctx, "laptop", streamA); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := availability(t, d, "laptop"); got != "offline" {
		t.Fatalf("unmarked laptop without a stream = %s, want offline", got)
	}
}

// TestOnlineSinceSpansAStreamTakeover: a newer stream taking over a host that is still online
// (the host client redialed) keeps when it came online; a stream after it was offline starts anew.
func TestOnlineSinceSpansAStreamTakeover(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	r := New(d.Owner)
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Second)
	since := func() time.Time {
		t.Helper()
		var at time.Time
		if err := d.Owner.QueryRow(ctx, "SELECT online_since FROM hosts WHERE name = 'laptop'").Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at.UTC()
	}
	if err := r.Attach(ctx, "laptop", streamA, t0); err != nil {
		t.Fatal(err)
	}
	if got := since(); !got.Equal(t0) {
		t.Fatalf("online_since = %s, want %s", got, t0)
	}
	if err := r.Attach(ctx, "laptop", streamB, t0.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := since(); !got.Equal(t0) {
		t.Fatalf("a takeover while online moved online_since to %s", got)
	}
	if err := r.Detach(ctx, "laptop", streamB); err != nil {
		t.Fatal(err)
	}
	back := t0.Add(time.Hour)
	if err := r.Attach(ctx, "laptop", streamA, back); err != nil {
		t.Fatal(err)
	}
	if got := since(); !got.Equal(back) {
		t.Fatalf("coming back after being away: online_since = %s, want %s", got, back)
	}
	// a stream left behind by a server that died (never detached) and not seen for over a minute is no run of being online
	later := back.Add(10 * time.Minute)
	if err := r.Attach(ctx, "laptop", streamB, later); err != nil {
		t.Fatal(err)
	}
	if got := since(); !got.Equal(later) {
		t.Fatalf("after a stale stream: online_since = %s, want %s", got, later)
	}
}

func TestSetIntermittentNeedsAKnownHost(t *testing.T) {
	t.Parallel()
	r := New(dbtest.New(t).Owner)
	if err := r.SetIntermittent(context.Background(), "nobody", true); err != ErrUnknownHost {
		t.Fatalf("err = %v, want ErrUnknownHost", err)
	}
}
