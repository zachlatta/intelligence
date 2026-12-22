package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Who wrote a message, what is unread and what a goal asks are readable with SQL, each by its own
// account alone.
func TestBotMessageViews(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	one := func(q string, args ...any) (out string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, q, args...).Scan(&out); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return out
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	twoAccounts(t, d)
	bot := func(slug, name string) (id, thread string) {
		id = one(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, $1, $2, 'claude', 'opus', 'claude', 'haiku') RETURNING id::text`, slug, name)
		return id, one(`INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, id)
	}
	chief, chiefThread := bot("chief", "Chief")
	scout, thread := bot("scout", "Scout")
	turn := one(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind) VALUES (1, $1, $2, 'message') RETURNING id::text`, chief, chiefThread)
	gone := "99999999-9999-4999-8999-999999999999"

	for _, c := range []struct{ role, origin, author, sender string }{
		{"user", "owner", "account:ann", ""},
		{"bot", "bot", "turn:" + turn, "Scout"},
		{"user", "bot", "bot:chief:turn:" + turn, "Chief"},
		{"user", "bot", "turn:" + turn, "Chief"},
		{"user", "bot", "bot:chief:turn:" + gone, "Chief"},
		{"user", "bot", "turn:" + gone, "Another bot"},
		{"user", "external_untrusted", "agent-token:" + gone, "An agent"},
		{"user", "external_untrusted", "agent-token:not-an-id", "An agent"},
	} {
		id := one(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id) VALUES (1, $1, $2, $3, $4, $5, 'hi', CASE WHEN $3 = 'bot' THEN $6::uuid END) RETURNING id::text`,
			scout, thread, c.role, c.origin, c.author, turn)
		if got := one(`SELECT sender FROM bot_message_senders WHERE message_id = $1::bigint`, id); got != c.sender {
			t.Errorf("%s by %q is from %q, want %q", c.role, c.author, got, c.sender)
		}
		if got := one(`SELECT last_message_sender || ' ' || last_message_from_owner FROM bot_status WHERE id = $1`, scout); got != c.sender+" "+map[bool]string{true: "true", false: "false"}[c.sender == ""] {
			t.Errorf("bot_status says the newest message, by %q, is from %q", c.author, got)
		}
	}

	// a waiting goal shows beside a running one
	for _, g := range [][3]string{{"Plan", "needs_input", "Which day?"}, {"Sort", "active", ""}} {
		exec(`INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, blocked_reason) VALUES (1, $1, $2, $3, 'x', $4, $5)`, scout, thread, g[0], g[1], g[2])
	}
	if got := one(`SELECT concat_ws('|', active_goal_title, waiting_goals, waiting_goal_title, waiting_goal_question, waiting_goal_thread_id = $2::uuid) FROM bot_status WHERE id = $1`, scout, thread); got != "Sort|1|Plan|Which day?|t" {
		t.Errorf("goals = %s", got)
	}

	// what unread_count counts, one by one
	if got := one(`SELECT concat_ws('|', (SELECT unread_count FROM bot_status WHERE id = $1), (SELECT count(*) FROM bot_unread_messages WHERE bot_id = $1 AND thread_id = $2::uuid))`, scout, thread); got != "0|0" {
		t.Errorf("a reply of a turn with no owner message is unread: %s", got)
	}
	first := one(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) VALUES (1, $1, $2, 'bot', 'bot', 'x', 'one') RETURNING id::text`, scout, thread)
	exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) VALUES (1, $1, $2, 'bot', 'bot', 'x', 'two')`, scout, thread)
	if got := one(`SELECT concat_ws('|', (SELECT unread_count FROM bot_status WHERE id = $1), count(*), min(message_id)) FROM bot_unread_messages WHERE bot_id = $1`, scout); got != "2|2|"+first {
		t.Errorf("unread = %s, want 2|2|%s", got, first)
	}
	exec(`INSERT INTO bot_reads (account_id, bot_id, last_read_message_id) VALUES (1, $1, $2::bigint)`, scout, first)
	if got := one(`SELECT concat_ws('|', (SELECT unread_count FROM bot_status WHERE id = $1), count(*)) FROM bot_unread_messages WHERE bot_id = $1`, scout); got != "1|1" {
		t.Errorf("unread past the first = %s, want 1|1", got)
	}
}
