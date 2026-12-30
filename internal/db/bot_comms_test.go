package db_test

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const commsMigration = "20261224T0146_bot_comms.sql"

// Channels lands on a server at work and changes nothing for any bot: every bot's switch is off, no
// account's wakes are let go, bot_status says what it said, and what the server before it writes still
// goes in. bot_status and needs_you, which that server reads by column, only gain at their ends.
func TestChannelsMigrationChangesNothingForABotAtWork(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, commsMigration)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	one := func(sql string, args ...any) (v string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	columns := func(rel string) []string {
		t.Helper()
		rows, err := d.Owner.Query(ctx, `SELECT attname || ' ' || format_type(atttypid, atttypmod) FROM pg_attribute
			WHERE attrelid = $1::regclass AND attnum > 0 AND NOT attisdropped ORDER BY attnum`, rel)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING`)
	exec(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (1, 'helper', 'Helper', 'claude', 'm', 'claude', 'm')`)
	exec(`INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT 1, id, true FROM bots`)
	exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) SELECT 1, bot_id, id, 'bot', 'bot', 'x', 'News' FROM bot_threads`)
	exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, agent_id, started_at) SELECT 1, bot_id, id, 'message', 'running', 'host-1', 'a-1', now() FROM bot_threads`)
	exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, start_retry_at) SELECT 1, bot_id, id, 'message', '2026-12-24 09:00+00' FROM bot_threads`)
	exec(`INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, blocked_reason, created_by) SELECT 1, bot_id, id, 'Plan', 'Plan it', 'needs_input', 'Which?', 'owner' FROM bot_threads`)
	status := `SELECT (to_jsonb(s) - '{allow_emergency_notices,avatar_shape,avatar_color,reflect_enabled,reflect_every_hours,last_reflected_at,last_reflect_turn_id,last_reflect_status,last_reflect_summary,last_reflect_at}'::text[])::text FROM bot_status s`
	turns := `SELECT string_agg((to_jsonb(t) - '{topic_id,topic_due_at,emergency_notified,held_reply,reply_held_at,away,decision_sent_back_at,agent_wait_since,turn_limit_minutes,wrap_up_command_id,wrap_up_tried_at,wrap_up_at,timed_out,idle_topic_ids,held_command_id,context_tokens,context_window,context_low_at,replaced_agent_id,replaced_agent_host,replaced_archive_command_id,replaced_agent_archived_at,session_id,session_kept_at,session_not_kept,session_dropped_at,handoff_at,handoff_seq,stall_command_id,tool_handoff,failure_event_id,start_event_id,failure_notice_state,failure_notice_recorded_at}'::text[])::text, E'\n' ORDER BY created_at, id) FROM bot_turns t`
	// without the columns that this migration, the posts and the bot proposal groups after it add at the end
	needs := `SELECT string_agg((to_jsonb(n) - '{link,post_id,post_bot_id,post_bot_name,post_title,post_body,asker_kind,asker_verified,asker_run_id,asker_host,asker_claimed,reason,operation,group_key,group_count,group_ids,post_request_id}'::text[])::text, E'\n' ORDER BY id) FROM needs_you n`
	was := map[string]string{status: one(status), turns: one(turns), needs: one(needs)}
	cols := map[string][]string{"bot_status": columns("bot_status"), "needs_you": columns("needs_you")}

	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if one(`SELECT count(*)::text FROM bot_turns WHERE handoff_at IS NOT NULL OR handoff_seq IS NOT NULL OR stall_command_id IS NOT NULL OR tool_handoff IS NOT NULL`) != "0" {
		t.Error("upgrade checkpointed a turn")
	}
	if one(`SELECT count(*)::text FROM bot_turns WHERE failure_event_id IS NOT NULL OR start_event_id IS NOT NULL OR failure_notice_state IS NOT NULL OR failure_notice_recorded_at IS NOT NULL`) != "0" {
		t.Error("upgrade attributed an event to an old turn")
	}
	for q, want := range was {
		if got := one(q); got != want {
			t.Errorf("%s\n = %s\nwas %s", q, got, want)
		}
	}
	for rel, want := range cols {
		if got := columns(rel); !slices.Equal(got[:min(len(want), len(got))], want) {
			t.Errorf("%s = %v\nwant it to begin %v", rel, got, want)
		}
	}
	if got := one(`SELECT (SELECT count(*) FROM bots WHERE comms_wakes_enabled) || ' ' || (SELECT count(*) FROM bot_comms_settings) || ' ' || (SELECT count(*) FROM comms_channels)`); got != "0 0 0" {
		t.Errorf("bots let in, settings and channels = %s, want none", got)
	}
	exec(`INSERT INTO bot_comms_settings (account_id) VALUES (1)`)
	if one(`SELECT bot_comms_paused::text FROM bot_comms_settings`) != "true" {
		t.Error("an account's settings do not start paused")
	}
	exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind) SELECT 1, bot_id, id, 'heartbeat' FROM bot_threads`)
	exec(`UPDATE bot_turns SET start_retry_at = now() WHERE kind = 'heartbeat'`)
	if got := one(`SELECT (start_retry_at < now() + interval '1 day' AND topic_due_at IS NULL)::text FROM bot_turns WHERE kind = 'heartbeat'`); got != "true" {
		t.Error("a turn of another kind is parked too")
	}
}

// A queued topic turn keeps its time in topic_due_at and is parked, as the server before Channels
// sees it, however it came to be queued; one no longer queued is neither.
func TestAQueuedTopicTurnStaysParked(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	twoAccounts(t, d)
	topic, bot := seedTopic(t, d, 1)
	var turn string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, lane_id, topic_id)
		SELECT 1, bot_id, id, 'comms', $1::uuid, $1::uuid FROM bot_threads WHERE bot_id = $2 RETURNING id::text`, topic, bot).Scan(&turn); err != nil {
		t.Fatal(err)
	}
	check := func(step, id string, parked, due bool) {
		t.Helper()
		var p, d2, linked bool
		if err := d.Owner.QueryRow(ctx, `SELECT coalesce(start_retry_at = '9999-01-01 00:00+00', false), topic_due_at IS NOT NULL, coalesce(topic_id = $2::uuid, false) FROM bot_turns WHERE id = $1`,
			id, topic).Scan(&p, &d2, &linked); err != nil {
			t.Fatal(err)
		}
		if p != parked || d2 != due || !linked {
			t.Errorf("%s: parked %v, a due time %v, its topic kept %v; want %v, %v, true", step, p, d2, linked, parked, due)
		}
	}
	change := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, `UPDATE bot_turns SET `+sql+` WHERE id = $1`, turn); err != nil {
			t.Fatal(err)
		}
	}
	check("queued", turn, true, false)
	change(`start_retry_at = now() + interval '1 minute'`)
	check("tried again later", turn, true, true)
	change(`start_failures = start_failures + 1`)
	check("changed in another way", turn, true, true)
	change(`start_retry_at = NULL`)
	check("due now", turn, true, false)
	change(`status = 'starting', host = 'host-1'`)
	check("starting", turn, false, false)
	change(`status = 'queued', start_retry_at = now() + interval '1 minute'`)
	check("queued again", turn, true, true)
	change(`status = 'canceled', finished_at = now()`)
	check("canceled", turn, false, false)
	// the server before Channels, retrying a failed turn, copies only what it knows
	var retry string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, lane_id, retry_of_turn_id, start_retry_at)
		SELECT account_id, bot_id, thread_id, kind, lane_id, id, now() FROM bot_turns WHERE id = $1 RETURNING id::text`, turn).Scan(&retry); err != nil {
		t.Fatal(err)
	}
	check("retried", retry, true, true)
}

// Each account reads only its own Channels, through every table and view of it.
func TestChannelsShowOnlyTheAccountsOwn(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	seedTopic(t, d, 1)
	for _, sql := range []string{
		`INSERT INTO bot_comms_settings (account_id) VALUES (1)`,
		`INSERT INTO comms_reactions (account_id, message_id, actor_type, emoji) SELECT 1, id, 'owner', '✅' FROM comms_messages`,
		`INSERT INTO comms_reads (account_id, topic_id, reader_type, last_read_message_id) SELECT 1, topic_id, 'owner', id FROM comms_messages`,
		`UPDATE comms_topics SET status = 'waiting_owner', waiting_since = now()`,
	} {
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, rel := range []string{"bot_comms_settings", "comms_channels", "comms_topics", "comms_messages", "comms_reactions", "comms_reads",
		"comms_message_refs", "comms_topic_status", "comms_channel_status", "needs_you"} {
		for name, c := range map[string]struct {
			pool interface {
				QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
			}
			want int
		}{"ann": {ann, 1}, "bob": {bob, 0}} {
			var n int
			if err := c.pool.QueryRow(ctx, `SELECT count(*) FROM `+rel).Scan(&n); err != nil || n != c.want {
				t.Errorf("%s reads %d rows of %s (%v), want %d", name, n, rel, err, c.want)
			}
		}
	}
}

// seedTopic makes a bot of the account's with a topic, and a message in it with a ref, and returns
// the topic's id and the bot's.
func seedTopic(t *testing.T, d dbtest.DB, account int64) (topic, bot string) {
	t.Helper()
	if err := d.Owner.QueryRow(ctx, `WITH b AS (INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model)
				VALUES ($1, 'topic-bot', 'Topic Bot', 'claude', 'm', 'claude', 'm') RETURNING id),
			c AS (INSERT INTO comms_channels (account_id, slug, name) VALUES ($1, 'general', 'General') RETURNING id),
			x AS (INSERT INTO comms_topics (account_id, channel_id, title) SELECT $1, id, 'Plan' FROM c RETURNING id),
			m AS (INSERT INTO comms_messages (account_id, topic_id, sender_type, body, refs) SELECT $1, id, 'owner', 'Hello', '[{"kind":"page","bot":"none","path":"pages/x.md"}]' FROM x),
			th AS (INSERT INTO bot_threads (account_id, bot_id, is_default) SELECT $1, id, true FROM b)
		SELECT x.id::text, b.id::text FROM x, b`, account).Scan(&topic, &bot); err != nil {
		t.Fatal(err)
	}
	return topic, bot
}
