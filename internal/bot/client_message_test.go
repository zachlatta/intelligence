package bot

import (
	"errors"
	"sync"
	"testing"
)

func (f *fixture) scalar(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(f.ctx, sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// A message sent again with the client's own id for it (a retry whose first try landed, with its
// answer lost) is the same message: one row, one turn, and the same answer.
func TestPostOncePerClientID(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.bot(f.ann, "chief")
	first, created, err := f.s.Post(f.ctx, f.ann, owner, "chief", NewMessage{Text: "Plan the week", ClientID: "c-1"})
	if err != nil || !created || first.ClientID != "c-1" || first.TurnID == "" {
		t.Fatalf("first = %+v, created %v, %v", first, created, err)
	}
	again, created, err := f.s.Post(f.ctx, f.ann, owner, "chief", NewMessage{ThreadID: b.DefaultThreadID, Text: "Plan the week", ClientID: "c-1"})
	if err != nil || created || again.ID != first.ID || again.TurnID != first.TurnID || again.Body != "Plan the week" || again.ClientID != "c-1" {
		t.Fatalf("again = %+v, created %v, %v (first %+v)", again, created, err, first)
	}
	if n := f.scalar(`SELECT count(*) FROM bot_messages WHERE bot_id = $1`, b.ID); n != 1 {
		t.Fatalf("messages = %d, want 1", n)
	}
	if n := f.scalar(`SELECT count(*) FROM bot_turns WHERE bot_id = $1`, b.ID); n != 1 {
		t.Fatalf("turns = %d, want 1", n)
	}

	// The id names one message: other words, or another thread, conflict.
	var e *Error
	if _, _, err := f.s.Post(f.ctx, f.ann, owner, "chief", NewMessage{Text: "Something else", ClientID: "c-1"}); !errors.As(err, &e) || e.Status != 409 {
		t.Fatalf("other words = %v, want 409", err)
	}
	th, err := f.s.CreateThread(f.ctx, f.ann, owner, "chief", "Side")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.Post(f.ctx, f.ann, owner, "chief", NewMessage{ThreadID: th.ID, Text: "Plan the week", ClientID: "c-1"}); !errors.As(err, &e) || e.Status != 409 {
		t.Fatalf("other thread = %v, want 409", err)
	}
	if _, _, err := f.s.Post(f.ctx, f.ann, owner, "chief", NewMessage{Text: "Plan the week", ClientID: "not an id!"}); !errors.As(err, &e) || e.Status != 400 {
		t.Fatalf("bad id = %v, want 400", err)
	}

	// It is the bot's own: another bot may see the same id, and messages without one never match.
	f.bot(f.ann, "helper")
	if _, created, err := f.s.Post(f.ctx, f.ann, owner, "helper", NewMessage{Text: "Plan the week", ClientID: "c-1"}); err != nil || !created {
		t.Fatalf("another bot = %v, created %v", err, created)
	}
	for range 2 {
		if _, err := f.s.PostMessage(f.ctx, f.ann, owner, "helper", "", "No id"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.scalar(`SELECT count(*) FROM bot_messages WHERE body = 'No id'`); n != 2 {
		t.Fatalf("messages without an id = %d, want 2", n)
	}
}

// Two tries at once post one message.
func TestPostOnceConcurrently(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.bot(f.ann, "chief")
	var wg sync.WaitGroup
	var mu sync.Mutex
	made := 0
	for range 6 {
		wg.Go(func() {
			_, created, err := f.s.Post(f.ctx, f.ann, owner, "chief", NewMessage{Text: "Plan the week", ClientID: "same"})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			}
			if created {
				made++
			}
		})
	}
	wg.Wait()
	if n := f.scalar(`SELECT count(*) FROM bot_messages WHERE bot_id = $1`, b.ID); n != 1 || made != 1 {
		t.Fatalf("messages = %d, created %d times, want 1 and 1", n, made)
	}
}

// A /goal command retried with its client id runs once: one goal in one thread of its own, and one
// answer.
func TestGoalCommandOncePerClientID(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.bot(f.ann, "chief")
	first, created, err := f.s.Post(f.ctx, f.ann, owner, "chief", NewMessage{Text: "/goal Tidy the example docs", ClientID: "g-1"})
	if err != nil || !created || first.ClientID != "g-1" {
		t.Fatalf("first = %+v, created %v, %v", first, created, err)
	}
	again, created, err := f.s.Post(f.ctx, f.ann, owner, "chief", NewMessage{Text: "/goal Tidy the example docs", ClientID: "g-1"})
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("again = %+v, created %v, %v", again, created, err)
	}
	if n := f.scalar(`SELECT count(*) FROM bot_goals WHERE bot_id = $1`, b.ID); n != 1 {
		t.Fatalf("goals = %d, want 1", n)
	}
	if n := f.scalar(`SELECT count(*) FROM bot_threads WHERE bot_id = $1 AND NOT is_background`, b.ID); n != 2 {
		t.Fatalf("non-background threads = %d, want the main chat and the goal's", n)
	}
	if n := f.scalar(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND thread_id = $2`, b.ID, b.DefaultThreadID); n != 2 {
		t.Fatalf("main chat messages = %d, want the command and its answer", n)
	}
	if n := f.scalar(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND thread_id <> $2`, b.ID, b.DefaultThreadID); n != 1 {
		t.Fatalf("messages in the goal's thread = %d, want its objective", n)
	}
}
