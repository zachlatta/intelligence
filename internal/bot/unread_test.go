package bot

import (
	"testing"
)

// unread reads bot_status as the owner pool, which sees every account's rows.
func (f *fixture) unread(id string) int {
	f.t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT unread_count FROM bot_status WHERE id = $1`, id).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.d.Owner.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

// say posts a message of role in bot b's default thread, as SQL (a reply's path is the engine's).
func (f *fixture) say(b Bot, role, body string) int64 {
	f.t.Helper()
	var id int64
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body)
		VALUES ($1, $2, $3, $4, CASE WHEN $4 = 'bot' THEN 'bot' ELSE 'owner' END, $5) RETURNING id`, b.Account, b.ID, b.DefaultThreadID, role, body).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// The bot's replies past the account's read cursor are unread; marking it read moves the cursor
// to its newest message, never back, and only for the account that read.
func TestBotUnreadCounts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.bot(f.ann, "chief")
	other := f.bot(f.ann, "helper")
	f.say(b, "user", "hi")
	f.say(b, "bot", "hello")
	f.say(b, "bot", "and another thing")
	f.say(other, "bot", "elsewhere")
	if n := f.unread(b.ID); n != 2 {
		t.Fatalf("unread = %d, want 2 (the owner's own message is not unread)", n)
	}
	last, err := f.s.MarkRead(f.ctx, f.ann, "chief")
	if err != nil {
		t.Fatal(err)
	}
	if n := f.unread(b.ID); n != 0 || last == 0 {
		t.Fatalf("after reading: unread = %d, cursor %d", n, last)
	}
	if n := f.unread(other.ID); n != 1 {
		t.Fatalf("reading one bot read another: %d", n)
	}
	f.say(b, "bot", "news")
	if n := f.unread(b.ID); n != 1 {
		t.Fatalf("a new reply: unread = %d", n)
	}
	// It never moves back, and reading again with nothing new changes nothing.
	f.exec(`UPDATE bot_reads SET last_read_message_id = last_read_message_id + 1000 WHERE bot_id = $1`, b.ID)
	again, err := f.s.MarkRead(f.ctx, f.ann, b.ID)
	if err != nil || again != last+1000 {
		t.Fatalf("cursor moved back to %d (%v)", again, err)
	}
	// Another account's bot is not found.
	_, err = f.s.MarkRead(f.ctx, f.bob, "chief")
	wantStatus(t, err, 404)
}

// MarkReadUpTo moves the cursor at most to upTo so an in-flight read request never marks a newer
// message read that arrived after the client switched away.
func TestBotMarkReadUpTo(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b := f.bot(f.ann, "chief")
	m1 := f.say(b, "bot", "first")
	m2 := f.say(b, "bot", "second")
	if n := f.unread(b.ID); n != 2 {
		t.Fatalf("unread = %d, want 2", n)
	}
	// Client only saw m1 before m2 arrived on the server.
	cur, err := f.s.MarkReadUpTo(f.ctx, f.ann, "chief", m1)
	if err != nil {
		t.Fatal(err)
	}
	if cur != m1 {
		t.Fatalf("cursor = %d, want %d", cur, m1)
	}
	if n := f.unread(b.ID); n != 1 {
		t.Fatalf("unread after MarkReadUpTo(m1) = %d, want 1 (m2 must stay unread)", n)
	}
	// Clamps to newest if upTo is larger than any message.
	cur, err = f.s.MarkReadUpTo(f.ctx, f.ann, "chief", m2+500)
	if err != nil {
		t.Fatal(err)
	}
	if cur != m2 {
		t.Fatalf("cursor = %d, want %d (clamped to newest)", cur, m2)
	}
	if n := f.unread(b.ID); n != 0 {
		t.Fatalf("unread = %d, want 0", n)
	}
	// Negative upTo is refused.
	_, err = f.s.MarkReadUpTo(f.ctx, f.ann, "chief", -1)
	wantStatus(t, err, 400)
}
