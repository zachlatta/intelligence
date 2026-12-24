package fleet

import (
	"context"
	"fmt"
	"testing"
	"time"
)

const (
	oldStream = "00000000-0000-4000-8000-000000000001"
	newStream = "00000000-0000-4000-8000-000000000002"
)

// A host that dialed again may leave its old stream's goroutine running for a while. That one must
// not take a command: it would mark it sent and write it to a connection no one reads, and the new
// stream, which sends again what has no result only when it starts, would never send it.
func TestAReplacedStreamTakesNoCommand(t *testing.T) {
	t.Parallel()
	r := commandRig(t)
	ctx := t.Context()
	for _, s := range []string{oldStream, newStream} {
		if err := r.Attach(ctx, "host-1", s, t1); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := r.Claim(ctx, "host-1", ClaimOptions{StreamID: newStream, Replay: true}, t1); err != nil || len(got) != 0 {
		t.Fatalf("the new stream's first claim = %v, %v", got, err)
	}
	c := enqueue(t, r, "archive_agent", `{"agentId":"a1"}`, t1)
	if got, err := r.Claim(ctx, "host-1", ClaimOptions{StreamID: oldStream}, t1.Add(time.Second)); err != nil || len(got) != 0 {
		t.Errorf("the replaced stream took %v, %v", got, err)
	}
	if got, err := r.Claim(ctx, "host-1", ClaimOptions{StreamID: newStream}, t1.Add(time.Second)); err != nil || len(got) != 1 || got[0].ID != c.ID {
		t.Errorf("the host's stream got %v, %v; want the command", got, err)
	}
}

// A claim by the old stream while the new one attaches is decided one way or the other: it waits for
// an attach under way and then takes nothing.
func TestAClaimWaitsForAStreamTakingOver(t *testing.T) {
	t.Parallel()
	r := commandRig(t)
	ctx := t.Context()
	if err := r.Attach(ctx, "host-1", oldStream, t1); err != nil {
		t.Fatal(err)
	}
	enqueue(t, r, "archive_agent", `{"agentId":"a1"}`, t1)
	attach, err := r.p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = attach.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := attach.Exec(ctx, "UPDATE hosts SET stream_id = $1 WHERE name = 'host-1'", newStream); err != nil {
		t.Fatal(err)
	}
	type claim struct {
		cmds []Command
		err  error
	}
	claimed := make(chan claim, 1)
	go func() {
		cmds, err := r.Claim(ctx, "host-1", ClaimOptions{StreamID: oldStream}, t1.Add(time.Second))
		claimed <- claim{cmds, err}
	}()
	for waiting := false; !waiting; {
		select {
		case c := <-claimed:
			t.Fatalf("the old stream's claim did not wait for the new one: %v, %v", c.cmds, c.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		default:
		}
		if err := r.p.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '%UPDATE commands SET status%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := attach.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if c := <-claimed; c.err != nil || len(c.cmds) != 0 {
		t.Errorf("the replaced stream took %v, %v", c.cmds, c.err)
	}
	if got, err := r.Claim(ctx, "host-1", ClaimOptions{StreamID: newStream, Replay: true}, t1.Add(time.Second)); err != nil || len(got) != 1 {
		t.Errorf("the new stream got %v, %v; want the command", got, err)
	}
}

// However the two interleave, the new stream ends up with the command: its own, or sent again.
func TestACommandSurvivesAnyTakeover(t *testing.T) {
	t.Parallel()
	r := commandRig(t)
	ctx := t.Context()
	for i := range 60 {
		was, is := fmt.Sprintf("00000000-0000-4000-8000-%012d", 2*i+10), fmt.Sprintf("00000000-0000-4000-8000-%012d", 2*i+11)
		if err := r.Attach(ctx, "host-1", was, t1); err != nil {
			t.Fatal(err)
		}
		c := enqueue(t, r, "archive_agent", fmt.Sprintf(`{"agentId":"a%d"}`, i), t1)
		done := make(chan error, 1)
		go func() {
			_, err := r.Claim(ctx, "host-1", ClaimOptions{StreamID: was}, t1.Add(time.Second))
			done <- err
		}()
		if err := r.Attach(ctx, "host-1", is, t1); err != nil {
			t.Fatal(err)
		}
		got, err := r.Claim(ctx, "host-1", ClaimOptions{StreamID: is, Replay: true}, t1.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].ID != c.ID {
			t.Fatalf("takeover %d: the new stream got %v and will not look at %s again", i, got, c.ID)
		}
		if _, err := r.p.Exec(ctx, "UPDATE commands SET status = 'succeeded', finished_at = $2 WHERE id = $1", c.ID, t1); err != nil {
			t.Fatal(err)
		}
	}
}
