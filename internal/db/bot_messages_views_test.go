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

// A message sent with a bot's token is from that bot, by the name it has now, whatever its agent is
// titled: the bot the token names, else the one whose turn its agent ran. One of an agent without a
// bot is from the agent, by its title.
func TestAMessageSentWithABotsTokenIsFromTheBot(t *testing.T) {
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
	twoAccounts(t, d)
	bot := one(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, 'scout', 'Scout', 'claude', 'opus', 'claude', 'haiku') RETURNING id::text`)
	thread := one(`INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, bot)
	one(`INSERT INTO hosts (name, last_seen) VALUES ('host-1', now()) ON CONFLICT (name) DO UPDATE SET last_seen = now() RETURNING name`)
	one(`INSERT INTO workspaces (host, id) VALUES ('host-1', 'wks') RETURNING id`)
	for _, id := range []string{"agent-1", "bots-agent", ""} {
		one(`INSERT INTO agents (host, id, workspace_id, title, provider, status) VALUES ('host-1', $1, 'wks', 'Sort the example shelf', 'claude', 'idle') RETURNING id`, id)
	}
	other := one(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, 'other', 'Other', 'claude', 'opus', 'claude', 'haiku') RETURNING id::text`)
	otherThread := one(`INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, other)
	// the same agent id on another host is another agent, and a turn that waits has none yet
	for _, turn := range [][4]string{{bot, thread, "host-1", "bots-agent"}, {other, otherThread, "host-2", "agent-1"}, {other, otherThread, "host-1", ""}, {other, otherThread, "", ""}} {
		one(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, host, agent_id) VALUES (1, $1, $2, 'message', $3, $4) RETURNING id::text`, turn[0], turn[1], turn[2], turn[3])
	}
	message := func(host, agent string, botID any) string {
		t.Helper()
		token := one(`INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, bot_id)
			VALUES (1, $1, $2, 'all', '{input}', 3600, gen_random_uuid()::text, now() + interval '1 hour', $3::uuid) RETURNING id::text`, host, agent, botID)
		return one(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body)
			VALUES (1, $1, $2, 'user', 'external_untrusted', 'agent-token:' || $3::text, 'hi') RETURNING id::text`, bot, thread, token)
	}
	ofBot, ofAgent := message("host-1", "agent-1", bot), message("host-1", "agent-1", nil)
	ofBotsAgent, named := message("host-1", "bots-agent", nil), message("host-1", "bots-agent", other)
	titled, unknown := message("host-1", "", nil), message("host-2", "", nil)
	want := func(when, id, sender string) {
		t.Helper()
		if got := one(`SELECT sender FROM bot_message_senders WHERE message_id = $1::bigint`, id); got != sender {
			t.Errorf("%s: from %q, want %q", when, got, sender)
		}
	}
	want("a bot's token", ofBot, "Scout")
	want("an agent without a bot", ofAgent, "Sort the example shelf")
	want("the agent of a bot's turn", ofBotsAgent, "Scout")
	want("a bot's token, used by another bot's agent", named, "Other")
	want("no agent named, on a host with a turn that has none", titled, "Sort the example shelf")
	want("no agent named and no title", unknown, "An agent")
	one(`UPDATE bots SET name = 'Lookout' WHERE id = $1 RETURNING name`, bot)
	want("the bot renamed", ofBot, "Lookout")
	want("the bot whose turn it was renamed", ofBotsAgent, "Lookout")
	want("the agent, after that", ofAgent, "Sort the example shelf")
}
