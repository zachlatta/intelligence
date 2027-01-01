package gatewayhealth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/webpush"
)

var ctx = context.Background()

type pushes struct {
	mu   sync.Mutex
	sent map[int64][]webpush.Message
	fail error
}

func (p *pushes) SendAccount(_ context.Context, account int64, msg webpush.Message) (int, int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return 0, 0, p.fail
	}
	if p.sent == nil {
		p.sent = map[int64][]webpush.Message{}
	}
	p.sent[account] = append(p.sent[account], msg)
	return 1, 0, nil
}

func (p *pushes) of(account int64) []webpush.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]webpush.Message(nil), p.sent[account]...)
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	d   dbtest.DB
	clk *clock
	p   *pushes
	w   *Watcher
}

func setup(t *testing.T) *fixture {
	t.Helper()
	d := dbtest.New(t)
	for _, q := range []string{
		`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1'), (2, 'bo', 'x', 'role_2'), (3, 'cy', 'x', 'role_3')`,
		// Ann and Bo hold live gateway tokens; Cy's is revoked, so Cy does not depend on the gateway.
		`INSERT INTO derived_credentials (account_id, kind, host, token_hash, delivery, expires_at)
			VALUES (1, 'gateway', 'host-a', sha256('\x01'::bytea), 'exec_env', now() + interval '1 day'),
			       (1, 'gateway', 'host-b', sha256('\x02'::bytea), 'exec_env', now() + interval '1 day'),
			       (2, 'gateway', 'host-c', sha256('\x03'::bytea), 'exec_env', NULL)`,
		`INSERT INTO derived_credentials (account_id, kind, host, token_hash, delivery, expires_at, revoked_at, revoke_result)
			VALUES (3, 'gateway', 'host-d', sha256('\x04'::bytea), 'exec_env', now() + interval '1 day', now(), 'ok')`,
	} {
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	f := &fixture{d: d, clk: &clock{t: time.Now().UTC().Truncate(time.Second)}, p: &pushes{}}
	f.w = &Watcher{DB: d.Owner, Push: f.p, Now: f.clk.now, Logf: t.Logf}
	return f
}

func (f *fixture) beat(t *testing.T, instance string, at time.Time) {
	t.Helper()
	if err := Beat(ctx, f.d.Owner, instance, "v1", at.Add(-time.Hour), at); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) check(t *testing.T) {
	t.Helper()
	if err := f.w.Check(ctx); err != nil {
		t.Fatal(err)
	}
}

type alertRow struct {
	account    int64
	tokens     int
	recovered  bool
	lastBeatAt time.Time
}

func (f *fixture) alerts(t *testing.T) []alertRow {
	t.Helper()
	rows, err := f.d.Owner.Query(ctx, `SELECT account_id, (data->>'live_tokens')::int, cleared_at IS NOT NULL, (data->>'last_heartbeat_at')::timestamptz
		FROM notices WHERE kind = 'gateway_down' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []alertRow
	for rows.Next() {
		var a alertRow
		if err := rows.Scan(&a.account, &a.tokens, &a.recovered, &a.lastBeatAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

// Before any gateway has beaten (none deployed), nothing alerts; while the newest heartbeat is
// fresh, nothing alerts.
func TestNoAlertWithoutAStaleHeartbeat(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.check(t)
	f.beat(t, "gw-1", f.clk.now())
	f.clk.add(DefaultStaleAfter)
	f.check(t)
	if a := f.alerts(t); len(a) != 0 {
		t.Fatalf("alerts %+v", a)
	}
	if len(f.p.of(1)) != 0 || len(f.p.of(2)) != 0 {
		t.Fatal("pushed without a stale heartbeat")
	}
}

// A heartbeat older than the bound opens one alert, and one push, per account that holds a live
// gateway token, never again while it stays stale; a fresh heartbeat closes them with one more
// push each; a later outage alerts again.
func TestAStaleHeartbeatAlertsEachDependentAccountOnce(t *testing.T) {
	t.Parallel()
	f := setup(t)
	last := f.clk.now()
	f.beat(t, "gw-old", last.Add(-time.Hour)) // an instance replaced long ago does not count
	f.beat(t, "gw-1", last)
	f.clk.add(DefaultStaleAfter + time.Second)
	f.check(t)
	f.clk.add(time.Minute)
	f.check(t) // still stale: no repeat

	got := f.alerts(t)
	if len(got) != 2 || got[0].account != 1 || got[0].tokens != 2 || got[1].account != 2 || got[1].tokens != 1 ||
		got[0].recovered || !got[0].lastBeatAt.Equal(last) {
		t.Fatalf("alerts %+v", got)
	}
	for _, acct := range []int64{1, 2} {
		msgs := f.p.of(acct)
		if len(msgs) != 1 || !strings.Contains(msgs[0].Title, "gateway") || !strings.Contains(msgs[0].Body, "heartbeat") {
			t.Fatalf("account %d pushes %+v", acct, msgs)
		}
	}
	if len(f.p.of(3)) != 0 {
		t.Fatal("an account with no live gateway token was alerted")
	}
	var events int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM notices WHERE kind = 'gateway_health'`).Scan(&events); err != nil || events != 2 {
		t.Fatalf("%d notification events (%v), want 2", events, err)
	}

	// The gateway is back: each alert closes, with one push.
	f.beat(t, "gw-2", f.clk.now())
	f.check(t)
	f.check(t)
	got = f.alerts(t)
	if len(got) != 2 || !got[0].recovered || !got[1].recovered {
		t.Fatalf("after recovery %+v", got)
	}
	if msgs := f.p.of(1); len(msgs) != 2 || !strings.Contains(msgs[1].Title, "back") || msgs[1].Tag != msgs[0].Tag {
		t.Fatalf("recovery pushes %+v", msgs)
	}

	// Another outage is another alert.
	f.clk.add(DefaultStaleAfter + time.Second)
	f.check(t)
	if got = f.alerts(t); len(got) != 4 {
		t.Fatalf("a second outage: %d alerts", len(got))
	}
}

// A failed push is kept on the alert, not retried forever, and does not fail the check.
func TestAFailedPushIsRecorded(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.p.fail = errors.New("push service down")
	f.beat(t, "gw-1", f.clk.now())
	f.clk.add(DefaultStaleAfter + time.Second)
	f.check(t)
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM notices WHERE kind = 'gateway_down' AND data->>'send_error' LIKE '%push service down%'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("%d alerts kept the push error (%v)", n, err)
	}
}

// Beat inserts an instance's row and moves it forward; it never moves it back.
func TestBeat(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := f.clk.now()
	f.beat(t, "gw-1", now)
	f.beat(t, "gw-1", now.Add(30*time.Second))
	f.beat(t, "gw-1", now.Add(10*time.Second)) // a late write from an older tick
	var seen time.Time
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*), max(last_seen_at) FROM gateway_heartbeats`).Scan(&n, &seen); err != nil {
		t.Fatal(err)
	}
	if n != 1 || !seen.Equal(now.Add(30*time.Second)) {
		t.Fatalf("%d rows, last seen %v", n, seen)
	}
}
