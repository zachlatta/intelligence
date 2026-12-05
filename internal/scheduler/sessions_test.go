package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// session makes a Grimm session of account 1 on runtime, on host ("" while a container session
// waits for one).
func (f *fixture) session(runtime, host string, ago time.Duration) string {
	f.t.Helper()
	return f.str(`INSERT INTO grimm_sessions (account_id, host, repo, title, branch, runtime, created_at)
		VALUES (1, $1, 'https://github.com/acme/app', 'grimm', 'grimm/' || substr(md5(random()::text), 1, 8), $2, $3) RETURNING id::text`,
		host, runtime, f.now.Add(-ago))
}

// enqueueSession makes a container session and asks the scheduler to place it.
func (f *fixture) enqueueSession(req Request, ago time.Duration) string {
	f.t.Helper()
	id := f.session("container", "", ago)
	if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error { return EnqueueSession(ctx, tx, id, req, f.now.Add(-ago)) }); err != nil {
		f.t.Fatalf("enqueue session: %v", err)
	}
	return id
}

func (f *fixture) sessionOn(id string) string {
	f.t.Helper()
	return f.str(`SELECT coalesce(host, '') FROM grimm_session_placements WHERE session_id = $1`, id)
}

func TestPlacesAContainerSessionAndLeavesV1SessionsAlone(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("v1-only", hostSpec{runtime: "paseo", mem: 512 * gib})
	f.host("small", hostSpec{mem: 16 * gib})
	f.host("big", hostSpec{runtime: "both", mem: 128 * gib})
	v1 := f.session("paseo", "v1-only", time.Minute)
	if err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error { return EnqueueSession(ctx, tx, v1, Request{}, f.now) }); !errors.Is(err, ErrNotContainer) {
		t.Fatalf("enqueue a paseo session: %v, want ErrNotContainer", err)
	}
	var launched []SessionPlacement
	f.s.LaunchSession = func(_ context.Context, tx pgx.Tx, p SessionPlacement) error {
		var host string
		if err := tx.QueryRow(ctx, `SELECT host FROM grimm_sessions WHERE id = $1`, p.SessionID).Scan(&host); err != nil {
			return err
		}
		if host != p.Host {
			return errors.New("session's host not set in the launch transaction")
		}
		launched = append(launched, p)
		return nil
	}
	s := f.enqueueSession(Request{CPUs: 2, Mem: 4 * gib}, time.Minute)
	if got := f.str(`SELECT concat_ws('|', host, coalesce(pool, '-')) FROM grimm_sessions WHERE id = $1`, s); got != "|default" {
		t.Fatalf("enqueued session row %s", got)
	}
	f.pass()
	if got := f.sessionOn(s); got != "big" {
		t.Fatalf("session placed on %q, want big", got)
	}
	if got := f.str(`SELECT host FROM grimm_sessions WHERE id = $1`, s); got != "big" {
		t.Errorf("session host %q", got)
	}
	if len(launched) != 1 || launched[0].SessionID != s || launched[0].Host != "big" || launched[0].Generation != 0 ||
		launched[0].Mem != 4*gib || launched[0].AccountID != 1 {
		t.Errorf("launched %+v", launched)
	}
	if got := f.str(`SELECT concat_ws('|', outcome, host, coalesce(run_id::text, '-')) FROM scheduler_decisions WHERE session_id = $1`, s); got != "placed|big|-" {
		t.Errorf("decision %s", got)
	}
	if got := f.str(`SELECT concat_ws('|', host, runtime, coalesce(pool, '-')) FROM grimm_sessions WHERE id = $1`, v1); got != "v1-only|paseo|-" {
		t.Errorf("V1 session changed: %s", got)
	}
	// Placed once: another pass launches nothing more.
	f.pass()
	if len(launched) != 1 {
		t.Errorf("launched again: %+v", launched)
	}
}

// A session books room like a run while it is active, and gives it back when it is archived.
func TestASessionBooksRoomBesideRunsUntilItEnds(t *testing.T) {
	t.Parallel()
	f := setup(t)
	// 12 GiB less the 2 GiB system reserve: 10 GiB to give.
	f.host("only", hostSpec{mem: 12 * gib})
	s := f.enqueueSession(Request{CPUs: 1, Mem: 4 * gib}, 3*time.Minute)
	a := f.enqueue("a", Request{CPUs: 1, Mem: 4 * gib}, 2*time.Minute)
	b := f.enqueue("b", Request{CPUs: 1, Mem: 4 * gib}, time.Minute)
	f.pass()
	if f.sessionOn(s) != "only" || f.placedOn(a) != "only" || f.placedOn(b) != "" {
		t.Fatalf("session on %q, a on %q, b on %q", f.sessionOn(s), f.placedOn(a), f.placedOn(b))
	}
	// A session still waiting says why, like a run.
	s2 := f.enqueueSession(Request{CPUs: 1, Mem: 4 * gib}, 0)
	f.pass()
	if reason := f.str(`SELECT queue_reason FROM grimm_session_placements WHERE session_id = $1`, s2); !strings.Contains(reason, "needs 4.0 GiB memory") {
		t.Errorf("waiting session's reason %q", reason)
	}
	if n := f.num(`SELECT count(*) FROM scheduler_decisions WHERE session_id = $1 AND outcome = 'queued'`, s2); n != 1 {
		t.Errorf("%d queued decisions for the waiting session", n)
	}
	f.exec(`UPDATE grimm_sessions SET status = 'archived', archived_at = now() WHERE id = $1`, s)
	f.pass()
	// Sessions go before runs: a person is waiting on one.
	if f.sessionOn(s2) != "only" || f.placedOn(b) != "" {
		t.Errorf("after the session ended: s2 on %q, b on %q", f.sessionOn(s2), f.placedOn(b))
	}
}

// A session whose host is lost is placed again, on a new container generation, however many hosts
// it loses: it is a conversation, not a run that may fail.
func TestALostHostsSessionIsAlwaysPlacedAgain(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("first", hostSpec{mem: 256 * gib})
	f.host("second", hostSpec{mem: 128 * gib})
	f.host("third", hostSpec{mem: 64 * gib})
	var launched []SessionPlacement
	f.s.LaunchSession = func(_ context.Context, _ pgx.Tx, p SessionPlacement) error {
		launched = append(launched, p)
		return nil
	}
	s := f.enqueueSession(Request{CPUs: 1, Mem: gib}, time.Minute)
	f.pass()
	if f.sessionOn(s) != "first" {
		t.Fatalf("placed on %q", f.sessionOn(s))
	}
	f.exec(`INSERT INTO run_credentials (account_id, grimm_session_id, host, container_id, token_hash, hard_expires_at)
		VALUES (1, $1, 'first', 'c1', sha256('\x02'::bytea), now() + interval '1 day')`, s)
	for i, gone := range []string{"first", "second"} {
		f.exec(`UPDATE hosts SET stream_id = NULL, last_seen = $1 WHERE name = $2`, f.now.Add(-6*time.Minute), gone)
		f.pass()
		want := []string{"second", "third"}[i]
		if got := f.sessionOn(s); got != want {
			t.Fatalf("after losing %s placed on %q, want %q", gone, got, want)
		}
	}
	if got := f.str(`SELECT concat_ws('|', status, host) FROM grimm_sessions WHERE id = $1`, s); got != "active|third" {
		t.Errorf("session row %s", got)
	}
	if got := f.str(`SELECT concat_ws('|', losses, lost_host, generation) FROM grimm_session_placements WHERE session_id = $1`, s); got != "2|second|2" {
		t.Errorf("placement %s", got)
	}
	if len(launched) != 3 || launched[1].LostHost != "first" || launched[1].Generation != 1 || launched[2].Generation != 2 {
		t.Errorf("launched %+v", launched)
	}
	if got := f.str(`SELECT string_agg(outcome || ':' || host, ',' ORDER BY id) FROM scheduler_decisions WHERE session_id = $1`, s); got != "placed:first,lost:first,placed:second,lost:second,placed:third" {
		t.Errorf("decisions %s", got)
	}
	if got := f.str(`SELECT revoke_reason FROM run_credentials WHERE grimm_session_id = $1`, s); got != "host_lost" {
		t.Errorf("credential revoke reason %q", got)
	}
}

func TestEnqueueSessionRefusesWhatNoHostCanTake(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("plain", hostSpec{})
	id := f.session("container", "", 0)
	err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error { return EnqueueSession(ctx, tx, id, Request{Mem: 500 * gib}, f.now) })
	if !errors.Is(err, ErrNoEligibleHost) {
		t.Errorf("bigger than any host: %v", err)
	}
	if n := f.num(`SELECT count(*) FROM grimm_session_placements`); n != 0 {
		t.Errorf("%d placements after a refusal", n)
	}
}

// With no LaunchSession (GRIMM_CONTAINER_RUNTIME off) a container session waits unplaced: placing
// it with nothing to start its container would leave it on a host with no container for good.
func TestASessionWaitsWhileNothingLaunchesIt(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("only", hostSpec{mem: 16 * gib})
	f.s.LaunchSession = nil
	s := f.enqueueSession(Request{CPUs: 1, Mem: 2 * gib}, time.Minute)
	f.pass()
	if got := f.sessionOn(s); got != "" {
		t.Fatalf("session placed on %q with nothing to launch it", got)
	}
	f.s.LaunchSession = func(context.Context, pgx.Tx, SessionPlacement) error { return nil }
	f.pass()
	if got := f.sessionOn(s); got != "only" {
		t.Fatalf("session on %q once it can be launched", got)
	}
}
