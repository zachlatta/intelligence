package db_test

import (
	"slices"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// TestBotReadsAreSiloedAndCountUnread: bot_reads is the account's own (row-level security, read
// only), commented column by column, and bot_status keeps every column it had, in order, with
// unread_count last: the bot's replies past the reader's cursor.
func TestBotReadsAreSiloedAndCountUnread(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatalf("CheckContract: %v", err)
	}
	_, annPool, bobPool := twoAccounts(t, d)

	var rls bool
	if err := d.Owner.QueryRow(ctx, `SELECT relrowsecurity FROM pg_class WHERE oid = 'public.bot_reads'::regclass`).Scan(&rls); err != nil || !rls {
		t.Fatalf("bot_reads: row-level security %v (%v)", rls, err)
	}
	var uncommented []string
	rows, err := d.Owner.Query(ctx, `SELECT a.attname FROM pg_attribute a WHERE a.attrelid = 'public.bot_reads'::regclass AND a.attnum > 0
		AND NOT a.attisdropped AND coalesce(col_description(a.attrelid, a.attnum), '') = ''`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		uncommented = append(uncommented, c)
	}
	if len(uncommented) > 0 || obj(t, d, "bot_reads") == "" {
		t.Fatalf("bot_reads uncommented: table %q, columns %v", obj(t, d, "bot_reads"), uncommented)
	}

	cols := func() []string {
		rows, err := d.Owner.Query(ctx, `SELECT attname FROM pg_attribute WHERE attrelid = 'public.bot_status'::regclass AND attnum > 0 ORDER BY attnum`)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				t.Fatal(err)
			}
			out = append(out, c)
		}
		return out
	}()
	before := []string{"id", "account_id", "slug", "name", "role", "is_primary", "template", "status", "provider", "model", "thinking",
		"bg_provider", "bg_model", "bg_thinking", "runtime", "host", "repo", "repo_url", "pdw_capabilities", "notify_policy", "quiet_hours",
		"created_by", "created_by_agent_token_id", "created_at", "updated_at", "deleted_at", "files", "threads", "last_message_at",
		"queued_turns", "active_turn_id", "active_turn_status", "active_turn_host", "last_turn_finished_at", "active_routines",
		"pending_routines", "emoji", "pages", "last_message_role", "last_message_preview", "active_turn_agent_id", "model_group_id",
		"model_group", "model_group_token", "bg_model_group_id", "bg_model_group", "bg_model_group_token", "unread_count"}
	if len(cols) < len(before) || !slices.Equal(cols[:len(before)], before) {
		t.Fatalf("bot_status columns prefix changed\n got %v\nwant prefix %v", cols, before)
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var botID, thread string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model)
		VALUES (1, 'chief', 'Bot', 'claude', 'opus', 'claude', 'haiku') RETURNING id::text`).Scan(&botID); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, $1, true) RETURNING id::text`, botID).Scan(&thread); err != nil {
		t.Fatal(err)
	}
	var first int64
	if err := d.Owner.QueryRow(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body)
		VALUES (1, $1, $2, 'bot', 'bot', 'one') RETURNING id`, botID, thread).Scan(&first); err != nil {
		t.Fatal(err)
	}
	mustExec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body) VALUES
		(1, $1, $2, 'user', 'owner', 'mine'), (1, $1, $2, 'bot', 'routine', 'two')`, botID, thread)
	unread := func() int64 {
		t.Helper()
		var n int64
		if err := annPool.QueryRow(ctx, `SELECT unread_count FROM bot_status WHERE id = $1`, botID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := unread(); n != 2 {
		t.Fatalf("never read: unread %d, want 2", n)
	}
	mustExec(`INSERT INTO bot_reads (account_id, bot_id, last_read_message_id) VALUES (1, $1, $2)`, botID, first)
	if n := unread(); n != 1 {
		t.Fatalf("read past the first: unread %d, want 1", n)
	}
	var n int
	if err := bobPool.QueryRow(ctx, `SELECT count(*) FROM bot_reads`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("bob reads %d of ann's bot_reads (%v)", n, err)
	}
	if err := annPool.QueryRow(ctx, `SELECT count(*) FROM bot_reads`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("ann reads %d of her bot_reads (%v)", n, err)
	}
	if _, err := annPool.Exec(ctx, `UPDATE bot_reads SET last_read_message_id = 0`); err == nil {
		t.Fatal("the read-only role wrote bot_reads")
	}
}

func obj(t *testing.T, d dbtest.DB, rel string) string {
	t.Helper()
	var c *string
	if err := d.Owner.QueryRow(t.Context(), `SELECT obj_description(('public.' || $1)::regclass, 'pg_class')`, rel).Scan(&c); err != nil {
		t.Fatal(err)
	}
	if c == nil {
		return ""
	}
	return *c
}
