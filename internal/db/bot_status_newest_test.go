package db_test

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// seedManyBots makes account 1 twenty bots without messages: ten whose main chat is only
// the owner's (owner_main), each with a main chat, a side thread and a topic's thread.
const seedManyBots = `
INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, owner_main) SELECT 1, 'bot-' || n, 'Bot ' || n, 'claude', 'm', 'claude', 'm', n % 2 = 0 FROM generate_series(1, 20) n;
INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT 1, id, true FROM bots;
INSERT INTO bot_threads (account_id, bot_id, title) SELECT 1, id, 'Side' FROM bots;
INSERT INTO comms_channels (account_id, slug, name) VALUES (1, 'general', 'General');
INSERT INTO comms_topics (account_id, channel_id, title) SELECT 1, id, 'Plan' FROM comms_channels;
INSERT INTO bot_threads (account_id, bot_id, topic_id) SELECT 1, b.id, t.id FROM bots b, comms_topics t`

func addMessages(t *testing.T, d dbtest.DB, each int) {
	t.Helper()
	for _, q := range []string{
		fmt.Sprintf(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body)
			SELECT 1, h.bot_id, h.id, CASE WHEN n %% 2 = 0 THEN 'bot' ELSE 'user' END, CASE WHEN n %% 2 = 0 THEN 'bot' ELSE 'owner' END, 'x', repeat('Example words. ', 30)
			FROM generate_series(1, %d) n, bot_threads h ORDER BY h.topic_id IS NOT NULL, n`, each/3),
		// a reply and what it answers go with a turn of theirs
		`WITH paired AS (
				SELECT id, thread_id, role, lead(id) OVER (PARTITION BY thread_id ORDER BY id) AS reply_id
				FROM bot_messages WHERE turn_id IS NULL
			),
			t AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, replied, trigger_message_id, finished_at)
				SELECT 1, m.bot_id, m.thread_id, 'message', 'succeeded', 'ann-host', true, m.id, now()
				FROM bot_messages m JOIN paired p ON p.id = m.id WHERE p.role = 'user'
				RETURNING id, thread_id, trigger_message_id),
			targets AS (
				SELECT t.id AS turn_id, t.trigger_message_id AS msg_id FROM t
				UNION ALL
				SELECT t.id AS turn_id, p.reply_id AS msg_id FROM t JOIN paired p ON p.id = t.trigger_message_id WHERE p.reply_id IS NOT NULL
			)
			UPDATE bot_messages m SET turn_id = targets.turn_id FROM targets WHERE m.id = targets.msg_id`,
		`INSERT INTO bot_reads (account_id, bot_id, last_read_message_id) SELECT 1, bot_id, max(id) FROM bot_messages GROUP BY bot_id
			ON CONFLICT (account_id, bot_id) DO UPDATE SET last_read_message_id = excluded.last_read_message_id`,
		`ANALYZE bots, bot_threads, bot_messages, bot_turns, bot_reads`,
	} {
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// rowsRead is how many rows of table q's plan went through, those it threw away included.
func rowsRead(t *testing.T, p *pgxpool.Pool, table, q string, args ...any) (total float64, scans string) {
	t.Helper()
	var raw []byte
	if err := p.QueryRow(ctx, `EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) `+q, args...).Scan(&raw); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	num := func(n map[string]any, key string) float64 { v, _ := n[key].(float64); return v }
	var walk func(v any)
	walk = func(v any) {
		n, ok := v.(map[string]any)
		if !ok {
			return
		}
		if n["Relation Name"] == table {
			rows := (num(n, "Actual Rows") + num(n, "Rows Removed by Filter") + num(n, "Rows Removed by Index Recheck")) * num(n, "Actual Loops")
			total += rows
			if rows > 0 {
				scans += fmt.Sprintf("%.0f rows in %.0f loops: %v %v %v %v\n", rows, num(n, "Actual Loops"), n["Node Type"], n["Index Name"], n["Index Cond"], n["Filter"])
			}
		}
		if subs, ok := n["Plans"].([]any); ok {
			for _, s := range subs {
				walk(s)
			}
		}
	}
	walk(out[0]["Plan"])
	return total, scans
}

// bot_status reads each bot's newest message, not every message there is, however many there are. It read
// them all, working out who wrote each and its first line, and kept one for each bot, which
// took as long for one bot as for all of them.
func TestBotStatusReadsOnlyTheNewestMessages(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, seedManyBots); err != nil {
		t.Fatal(err)
	}
	for range 2 { // twice as many are read no slower
		addMessages(t, d, 45)
		for _, c := range []struct {
			q    string
			bots float64
			args []any
		}{
			{"SELECT * FROM bot_status", 20, nil},
			{"SELECT * FROM bot_status WHERE slug = 'bot-3' AND deleted_at IS NULL", 1, nil},
			{"SELECT * FROM bot_status WHERE id = $1", 1, []any{strings1(t, d.Owner, "SELECT id::text FROM bots WHERE slug = 'bot-4'")[0]}},
			{"SELECT count(*) FROM bot_status WHERE deleted_at IS NULL AND unread_count > 0", 20, nil},
		} {
			// the newest of each of its two threads that are no topic's, and that one again with who wrote it
			if got, scans := rowsRead(t, ann, "bot_messages", c.q, c.args...); got > 5*c.bots {
				t.Errorf("%s read %.0f messages, want at most %.0f:\n%s", c.q, got, 5*c.bots, scans)
			}
		}
	}
}

// bot_status says what it said before it read only the newest messages: the view as the migration before
// made it, and as it is, give the same rows to each account.
func TestBotStatusSaysWhatItSaid(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	src, err := os.ReadFile("migrations/20261224T1608_bot_reflection.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, was, _ := strings.Cut(string(src), "CREATE OR REPLACE VIEW bot_status WITH (security_invoker = true) AS\n")
	was, _, found := strings.Cut(was, ";\n")
	if !found {
		t.Fatal("that migration no longer makes bot_status")
	}
	if _, err := d.Owner.Exec(ctx, seedManyBots+`;
		UPDATE bots SET deleted_at = now(), status = 'archived' WHERE slug IN ('bot-5', 'bot-6');
		UPDATE bots SET status = 'paused' WHERE slug = 'bot-7';
		INSERT INTO bot_threads (account_id, bot_id, title, is_background) SELECT 1, id, 'Background', true FROM bots WHERE owner_main;
		INSERT INTO bot_threads (account_id, bot_id, title, archived_at) SELECT 1, id, 'Old', now() FROM bots WHERE slug IN ('bot-8', 'bot-9');
		INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, owner_main) VALUES
			(1, 'silent', 'Silent', 'claude', 'm', 'claude', 'm', false), (1, 'silent-main', 'Silent main', 'claude', 'm', 'claude', 'm', true),
			(1, 'no-thread', 'No thread', 'claude', 'm', 'claude', 'm', true), (2, 'bot-1', 'Other', 'claude', 'm', 'claude', 'm', false);
		INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT account_id, id, true FROM bots WHERE slug LIKE 'silent%' OR account_id = 2;
		INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, started_at) SELECT 1, bot_id, id, 'message', 'running', 'ann-host', now() FROM bot_threads WHERE is_default AND account_id = 1;
		INSERT INTO bot_turns (account_id, bot_id, thread_id, kind) SELECT 1, bot_id, id, 'message' FROM bot_threads WHERE account_id = 1 AND topic_id IS NULL AND archived_at IS NULL;
		INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, blocked_reason)
			SELECT 1, bot_id, id, 'Plan', 'x', 'needs_input', 'Which day?' FROM bot_threads WHERE account_id = 1 AND is_default;
		INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, bot_id)
			SELECT 1, 'ann-host', 'a-1', 'all', '{input}', 3600, 'x', now(), id FROM bots WHERE slug = 'bot-2'`); err != nil {
		t.Fatal(err)
	}
	// every thread, in turn, has its bot's newest message, by each kind of author and with each kind of first line
	compare := func(step string, bothAccounts bool) int {
		t.Helper()
		n := 0
		accounts := map[string]*pgxpool.Pool{"ann": ann}
		if bothAccounts {
			accounts["bob"] = bob
		}
		for name, p := range accounts {
			var bots int
			if err := pgx.BeginTxFunc(ctx, p, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
				read := func(from string) []map[string]any {
					return queryJSONRows(t, ctx, tx, `SELECT row_to_json(s)::text FROM (`+from+`) s ORDER BY s.id`)
				}
				old, now := read(was), read(`SELECT * FROM bot_status`)
				bots = len(now)
				if len(old) != len(now) {
					t.Fatalf("%s: %s reads %d rows, was %d", step, name, len(now), len(old))
				}
				for i := range old {
					for col, want := range old[i] {
						if got, ok := now[i][col]; !ok || fmt.Sprint(got) != fmt.Sprint(want) {
							t.Errorf("%s: %s reads %v.%s = %v, was %v", step, name, old[i]["slug"], col, got, want)
						}
					}
					// and what a bot's character looks like, which it has said since
					if len(old[i])+2 != len(now[i]) || now[i]["avatar_shape"] != "" || now[i]["avatar_color"] != "" {
						t.Errorf("%s: %d columns, was %d: %v", step, len(now[i]), len(old[i]), now[i])
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			n += bots
		}
		return n
	}
	if n := compare("no messages", true); n != 24 {
		t.Fatalf("%d bots compared, want 24", n)
	}
	for i, c := range []struct{ role, origin, author, body string }{
		{"user", "owner", "account:ann", "Which one is next?"},
		{"bot", "bot", "turn:x", "```\ncode first\n```"},
		{"user", "bot", "bot:bot-3:turn:99999999-9999-4999-8999-999999999999", "---\n\n# **From** a bot"},
		{"user", "external_untrusted", "agent-token:' || (SELECT id FROM agent_approval_tokens) || '", "| a | b |\n|---|---|"},
		{"system", "system", "", "#\n-\n"},
		{"user", "routine", "routine", strings.Repeat("long ", 400)},
	} {
		for _, where := range []string{"is_default", "title = 'Side'"} {
			if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body)
				SELECT account_id, bot_id, id, $1, $2, '`+c.author+`', $3 FROM bot_threads WHERE (`+where+`)
				AND bot_id NOT IN (SELECT id FROM bots WHERE slug LIKE 'silent%') AND ('x' || bot_id < 'x8' OR $4 % 2 = 0)`, c.role, c.origin, c.body, i); err != nil {
				t.Fatal(err)
			}
			// bob only has a default thread; skip re-querying bob when only ann's other threads changed.
			compare(fmt.Sprintf("message %d in the threads where %s", i, where), where == "is_default")
		}
		for _, where := range []string{"is_background", "title = 'Old'", "topic_id IS NOT NULL"} {
			if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body)
				SELECT account_id, bot_id, id, $1, $2, '`+c.author+`', $3 FROM bot_threads WHERE (`+where+`)
				AND bot_id NOT IN (SELECT id FROM bots WHERE slug LIKE 'silent%') AND ('x' || bot_id < 'x8' OR $4 % 2 = 0)`, c.role, c.origin, c.body, i); err != nil {
				t.Fatal(err)
			}
		}
		compare(fmt.Sprintf("message %d in non-chat threads", i), false)
	}
	addMessages(t, d, 30)
	compare("many messages, read", true)
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Error(err)
	}
}
