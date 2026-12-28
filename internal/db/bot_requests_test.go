package db_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const oldRequestWriter = `INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,author,body)
 SELECT account_id,bot_id,id,'user','owner','account:owner','Find the timetable' FROM bot_threads LIMIT 1`

func TestRequestUpgradeAndOldWriter(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "_bot_requests.sql")
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING`)
	seedTopic(t, d, 1)
	exec(oldRequestWriter)
	exec(`UPDATE bot_messages SET created_at=now()-interval '8 days'`)
	exec(oldRequestWriter)
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	exec(oldRequestWriter)
	var got string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(state,',' ORDER BY asked_message_id) FROM bot_requests`).Scan(&got); err != nil || got != "unknown,open" {
		t.Fatalf("upgrade and old writer: %q %v", got, err)
	}
	exec(`DELETE FROM bot_messages WHERE role='user'`)
	var n int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM bot_requests`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("removed messages: %d requests %v", n, err)
	}
}

func TestRequestUpgradeKeepsOldFailureHidden(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "_bot_requests.sql")
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name)
 VALUES (1,'upgrade','x','upgrade_reader') ON CONFLICT (id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	seedTopic(t, d, 1)
	if _, err := d.Owner.Exec(ctx, `
 INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,status,host,replied,created_at,finished_at,settled_at)
 SELECT account_id,bot_id,id,'message',s,'host-1',s='succeeded',at,at+interval '1 minute',at+interval '2 minutes'
 FROM bot_threads CROSS JOIN (VALUES ('failed',now()-interval '2 days'),('succeeded',now()-interval '1 day')) v(s,at);
 INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,body,created_at)
 SELECT account_id,bot_id,thread_id,id,'user','owner',CASE status WHEN 'failed' THEN 'Check the trail' ELSE 'Check the crossing' END,created_at
 FROM bot_turns ORDER BY created_at;
 INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,body,created_at)
 SELECT account_id,bot_id,thread_id,id,'bot','bot','The crossing is open.',finished_at FROM bot_turns WHERE status='succeeded'`); err != nil {
		t.Fatal(err)
	}
	hidden := func(when string) {
		t.Helper()
		var n int
		if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM needs_you WHERE kind='failed'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s: %d failure cards, want none: %v", when, n, err)
		}
	}
	hidden("before upgrade")
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	var states string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(state,',' ORDER BY asked_message_id) FROM bot_requests WHERE historical`).Scan(&states); err != nil || states != "unknown,done" {
		t.Fatalf("backfill: %q, want unknown,done: %v", states, err)
	}
	hidden("after upgrade")
}

func TestRequestTriggersDoNotWaitForOldIndexesOrPromises(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "_bot_requests.sql")
	writer, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(ctx) }()
	if _, err := writer.Exec(ctx, `LOCK TABLE bot_followups IN ROW SHARE MODE;
 LOCK TABLE agent_approval_token_uses, workflow_runs, workflow_proposals IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("migrations/*_bot_requests.sql")
	if err != nil || len(files) != 1 {
		t.Fatalf("request migration %v: %v", files, err)
	}
	sql, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	install, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = install.Rollback(ctx) }()
	if _, err := install.Exec(ctx, `SET LOCAL lock_timeout='500ms'; SET LOCAL statement_timeout='3s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := install.Exec(ctx, string(sql)); err != nil {
		t.Fatal(err)
	}
}

func TestRequestMigrationLockDeadlineAndRestart(t *testing.T) {
	t.Parallel()
	for _, suffix := range []string{"_bot_requests.sql", "_bot_request_wake.sql"} {
		t.Run(suffix, func(t *testing.T) {
			d := dbtest.NewBeforeMigration(t, suffix)
			files, err := filepath.Glob("migrations/*" + suffix)
			if err != nil || len(files) != 1 {
				t.Fatalf("request migration %v: %v", files, err)
			}
			body, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatal(err)
			}
			writer, err := d.Owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = writer.Rollback(ctx) }()
			if _, err := writer.Exec(ctx, `LOCK TABLE bot_messages IN ROW EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			// Shorten admission only. A separate statement timeout also
			// bounds the test if admission ever loops forever again.
			name := filepath.Base(files[0])
			short := "SET LOCAL statement_timeout='3s';\n" + strings.Replace(string(body), "interval '10 seconds'", "interval '100 milliseconds'", 1)
			err = db.MigrateFrom(ctx, d.Owner, fstest.MapFS{name: {Data: []byte(short)}})
			var cause *pgconn.PgError
			if !errors.As(err, &cause) || cause.Code != "55P03" || !strings.Contains(cause.Message, "bot_messages") {
				t.Fatalf("want lock deadline naming the blocked table, got %v", err)
			}
			var recorded bool
			if err := writer.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version=$1)`,
				strings.TrimSuffix(name, ".sql")).Scan(&recorded); err != nil || recorded {
				t.Fatalf("failed migration recorded=%v: %v", recorded, err)
			}
			if err := writer.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := db.Migrate(ctx, d.Owner); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRequestUpgradeCountsGoalOpeningsOnce(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "_bot_requests.sql")
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name)
 VALUES (1,'upgrade','x','upgrade_reader') ON CONFLICT (id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	seedTopic(t, d, 1)
	if _, err := d.Owner.Exec(ctx, oldRequestWriter); err != nil {
		t.Fatal(err)
	}
	// The previous writer made the thread, opening and goal together.
	if _, err := d.Owner.Exec(ctx, `
 INSERT INTO bot_threads(account_id,bot_id,title,created_by)
 SELECT account_id,bot_id,n,'account:owner' FROM bot_threads CROSS JOIN unnest(ARRAY['Command','Page']) n WHERE is_default;
 INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,author,body)
 SELECT account_id,bot_id,id,'user','owner',created_by,title FROM bot_threads WHERE NOT is_default AND title IN ('Command','Page');
 INSERT INTO bot_goals(account_id,bot_id,thread_id,title,objective,status,asked_message_id)
 SELECT h.account_id,h.bot_id,h.id,h.title,h.title,'paused',
 CASE WHEN h.title='Command' THEN (SELECT min(id) FROM bot_messages WHERE role='user') END
 FROM bot_threads h WHERE h.title IN ('Command','Page')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	var total, waiting int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE f.waiting_on='goal')
 FROM bot_requests r LEFT JOIN bot_request_facts f USING (asked_message_id)`).Scan(&total, &waiting); err != nil || total != 2 || waiting != 2 {
		t.Fatalf("want two requests waiting on goals, got %d total and %d waiting: %v", total, waiting, err)
	}
}

func TestRequestReadsAreAccountScoped(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, a, b := twoAccounts(t, d)
	seedTopic(t, d, 1)
	if _, err := d.Owner.Exec(ctx, oldRequestWriter); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := d.Owner.QueryRow(ctx, `SELECT asked_message_id FROM bot_requests`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,asked_message_id)
 SELECT account_id,bot_id,thread_id,'message',id FROM bot_messages WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"bot_requests", "bot_open_requests", "public.bot_request_turn_links($1::bigint,NULL)", "bot_request_facts", "public.bot_request_facts_for(ARRAY[$1::bigint])"} {
		var na, nb int
		query := "SELECT count(*) FROM " + table + " WHERE asked_message_id=$1"
		if err := a.QueryRow(ctx, query, id).Scan(&na); err != nil {
			t.Fatal(err)
		}
		if err := b.QueryRow(ctx, query, id).Scan(&nb); err != nil {
			t.Fatal(err)
		}
		if na != 1 || nb != 0 {
			t.Errorf("%s: readers saw %d and %d", table, na, nb)
		}
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE bot_requests SET state='dropped',ended_at=now(),ended_by_kind='archive',ended_by_id=bot_id::text,why='Bot archived'`); err != nil {
		t.Fatal(err)
	}
	var mine, other int
	const drops = "SELECT count(*) FROM bot_unseen_request_drops"
	if err := a.QueryRow(ctx, drops).Scan(&mine); err != nil || mine != 1 {
		t.Fatalf("own drop %d: %v", mine, err)
	}
	if err := b.QueryRow(ctx, drops).Scan(&other); err != nil || other != 0 {
		t.Fatalf("other drops %d: %v", other, err)
	}
	if _, err := a.Exec(ctx, `UPDATE bot_requests SET why='Changed'`); err == nil {
		t.Fatal("reader wrote a request")
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_routines(account_id,bot_id,name,instructions,run_at,asked_message_id)
 SELECT account_id,bot_id,'Return','Check back',now(),asked_message_id FROM bot_requests`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `DELETE FROM bot_routines WHERE asked_message_id IS NOT NULL`); err != nil {
		t.Fatal(err)
	}
	const removed = "SELECT count(*) FROM bot_request_removed_routines"
	if err := a.QueryRow(ctx, removed).Scan(&mine); err != nil || mine != 1 {
		t.Fatalf("own removal %d: %v", mine, err)
	}
	if err := b.QueryRow(ctx, removed).Scan(&other); err != nil || other != 0 {
		t.Fatalf("other removals %d: %v", other, err)
	}
}
