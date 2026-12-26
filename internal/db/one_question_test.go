package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// A topic's question and its record are one row of Needs you, whichever server ends it, and joins are their account's alone
// (20261227T2119_one_question.sql).
func TestOneQuestionIsOneRow(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, one, two := twoAccounts(t, d)
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
	seedNeedsYou(t, d, 1, "ann-host")
	exec := func(sql string) {
		t.Helper()
		sql = seedID.ReplaceAllStringFunc(sql, func(n string) string { return "'" + seededID(1, n[1:len(n)-1]) + "'::uuid" })
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%.90s: %v", sql, err)
		}
	}
	rows := func() string {
		t.Helper()
		return strings.Join(strings1(t, one, `SELECT kind || ':' || title || ':' || more_waiting || ':' || replace(detail, E'\n', '/') FROM needs_you
			WHERE kind = 'topic' OR kind = 'decision' ORDER BY 1`), " | ")
	}
	want := func(what, has string, not ...string) {
		t.Helper()
		got := rows()
		if !strings.Contains(got, has) {
			t.Errorf("%s: no %q in %s", what, has, got)
		}
		for _, n := range not {
			if strings.Contains(got, n) {
				t.Errorf("%s: %q is in %s", what, n, got)
			}
		}
	}
	want("before", "topic:The fence:0:@owner which wood?")
	// a second question, of Reed, and records of both
	exec(`INSERT INTO comms_messages (account_id, topic_id, sender_type, sender_bot_id, body) VALUES (1, {topic of a bot}, 'bot', {reed}, '@owner which nails?')`)
	exec(`UPDATE comms_topics SET asking_message_ids = asking_message_ids || (SELECT max(id) FROM comms_messages) WHERE id = {topic of a bot}`)
	want("two", "topic:The fence:0:Fern: @owner which wood?//reed: @owner which nails?")
	exec(`INSERT INTO bot_owner_posts (id, account_id, bot_id, reason, status, title, body, topic_id, topic_message_id, decision_kind)
		SELECT {rec wood}, 1, {fern}, 'decision', 'waiting', 'Wood', 'which', topic_id, id, 'money' FROM comms_messages WHERE body = '@owner which wood?'`)
	want("one recorded, queued", "topic:The fence:0:@owner which nails?", "which wood?")
	want("counted behind the open one", "decision:Which seeds?:2:")
	exec(`UPDATE bot_owner_posts SET urgency = 'urgent' WHERE id = {rec wood}`)
	want("urgent is not queued unseen", "which wood?")
	want("nor counted twice", "decision:Which seeds?:1:")
	exec(`UPDATE bot_owner_posts SET urgency = 'normal' WHERE id = {rec wood}`)
	exec(`UPDATE bot_owner_posts SET status = 'answered' WHERE id = {d old}`)
	exec(`INSERT INTO bot_owner_posts (id, account_id, bot_id, reason, status, title, body, topic_id, topic_message_id, decision_kind, posted_at)
		SELECT {rec nails}, 1, {reed}, 'decision', 'posted', 'Nails', 'which', topic_id, id, 'none', now() FROM comms_messages WHERE body = '@owner which nails?'`)
	want("both recorded", "decision:Nails:0:which", "topic:The fence")
	exec(`UPDATE bot_owner_posts SET status = 'released' WHERE id = {rec nails}`)
	want("released", "topic:The fence:0:@owner which nails?", "decision:Nails")
	exec(`UPDATE bot_owner_posts SET status = 'posted' WHERE id = {rec nails}`)
	// a record closed from the main chat closes the question, though the topic is not told yet
	exec(`UPDATE bot_owner_posts SET status = 'dismissed' WHERE id = {rec wood}`)
	want("dismissed", "decision:Nails", "topic:The fence", "wood")
	exec(`UPDATE bot_owner_posts SET status = 'waiting' WHERE id = {rec wood}`)
	// what d37bee11 runs: it takes back one, then the owner writes in the topic
	exec(`UPDATE comms_topics SET asking_message_ids = (SELECT array_agg(id) FROM comms_messages WHERE body = '@owner which nails?') WHERE id = {topic of a bot}`)
	exec(`INSERT INTO comms_messages (account_id, topic_id, sender_type, body) VALUES (1, {topic of a bot}, 'owner', 'Short ones')`)
	exec(`UPDATE comms_topics SET status = 'open', asking_message_ids = '{}', waiting_since = NULL WHERE id = {topic of a bot}`)
	got := strings.Join(strings1(t, one, `SELECT p.title || ' ' || p.status || ' ' || coalesce(m.body, '-') || ' ' || (p.closed_at IS NOT NULL) FROM bot_owner_posts p LEFT JOIN comms_messages m ON m.id = p.answer_topic_message_id
		WHERE p.topic_message_id IS NOT NULL ORDER BY p.title`), "; ")
	if got != "Nails answered Short ones true; Wood withdrawn - true" {
		t.Errorf("the trigger left %s", got)
	}
	want("ended", "decision:Which seeds?:1:", "Nails", "The fence", "Wood")
	// one record a question; a topic goes and its records stay
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, topic_message_id) SELECT account_id, bot_id, reason, 'waiting', 'again', topic_message_id FROM bot_owner_posts WHERE topic_message_id IS NOT NULL LIMIT 1`); err == nil {
		t.Error("two records of one question")
	}
	// joins: scoped, not writable, and gone with the topic but for themselves
	exec(`INSERT INTO bot_owner_post_joins (account_id, post_id, bot_id, topic_id) VALUES (1, {rec wood}, {moss}, {topic of a bot}), (1, {rec wood}, {reed}, {topic of a bot})`)
	if a, b := len(strings1(t, one, `SELECT id::text FROM bot_owner_post_joins`)), len(strings1(t, two, `SELECT id::text FROM bot_owner_post_joins`)); a != 2 || b != 0 {
		t.Errorf("accounts read %d and %d joins, want 2 and 0", a, b)
	}
	if _, err := one.Exec(ctx, `DELETE FROM bot_owner_post_joins`); err == nil {
		t.Error("joins are writable by a reader")
	}
	exec(`DELETE FROM comms_topics WHERE id = {topic of a bot}`)
	if got := strings1(t, one, `SELECT title FROM bot_owner_posts WHERE title IN ('Wood', 'Nails') AND topic_id IS NULL`); len(got) != 2 {
		t.Errorf("records left: %v", got)
	}
	if n := len(strings1(t, one, `SELECT column_name FROM information_schema.columns WHERE table_name = 'needs_you'`)); n != 37 {
		t.Errorf("needs_you has %d columns", n)
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
}
