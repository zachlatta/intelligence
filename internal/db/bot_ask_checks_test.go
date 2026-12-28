package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The checks before a bot asks, and what became of its questions, are their account's alone to read, and nobody's to
// write through SQL (20261229T0725_bot_ask_checks.sql).
func TestAskChecksShowOnlyTheAccountsOwn(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
	seedTopic(t, d, 1)
	for _, sql := range []string{
		`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status) SELECT account_id, bot_id, id, 'message', 'queued' FROM bot_threads LIMIT 1`,
		`INSERT INTO bot_ask_checks (id, item, account_id, bot_id, turn_id, ask, kind, target, outcome, state, revision, source, checked_at)
			SELECT gen_random_uuid(), 0, account_id, bot_id, id, 'Which park?', 'words', 'owner', 'ask', '', '', 'bot_messages', now() FROM bot_turns LIMIT 1`,
		`INSERT INTO bot_ask_log (account_id, bot_id, turn_id, check_id, path, verdict, at) SELECT account_id, bot_id, turn_id, id, 'notice', 'asked', now() FROM bot_ask_checks`,
	} {
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, table := range []string{"bot_ask_checks", "bot_ask_log"} {
		var a, b int
		if err := ann.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&a); err != nil {
			t.Fatal(err)
		}
		if err := bob.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&b); err != nil {
			t.Fatal(err)
		}
		if a != 1 || b != 0 {
			t.Errorf("%s: the accounts read %d and %d rows, want 1 and 0", table, a, b)
		}
		if _, err := ann.Exec(ctx, `DELETE FROM `+table); err == nil {
			t.Errorf("the read-only role can write %s", table)
		}
	}
}
