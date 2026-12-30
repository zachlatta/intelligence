package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestBotDayAudit(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
	_, a, b := twoAccounts(t, d)
	var bot, thread, first, retry string
	put := func(id *string, q string, args ...any) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, q+" RETURNING id::text", args...).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	put(&bot, `INSERT INTO bots(account_id,slug,name,provider,model,bg_provider,bg_model) VALUES(1,'helper','Helper','claude','example','claude','example')`)
	put(&thread, `INSERT INTO bot_threads(account_id,bot_id,is_default) VALUES(1,$1,true)`, bot)
	put(&first, `INSERT INTO bot_turns(account_id,bot_id,thread_id,host,kind,status,created_at,started_at,running_at,finished_at) VALUES(1,$1,$2,'host-1','message','failed',now()-interval '1 hour',now()-interval '59 minutes',now()-interval '58 minutes',now()-interval '40 minutes')`, bot, thread)
	put(&retry, `INSERT INTO bot_turns(account_id,bot_id,thread_id,host,kind,status,created_at,started_at,running_at,finished_at,retry_of_turn_id) VALUES(1,$1,$2,'host-1','message','succeeded',now()-interval '40 minutes',now()-interval '39 minutes',now()-interval '38 minutes',now()-interval '37 minutes',$3)`, bot, thread, first)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,body,ack,created_at) VALUES
 (1,$1,$2,$3,'user','owner','Check.',false,now()-interval '1 hour'),
 (1,$1,$2,$3,'bot','bot','Looking.',true,now()-interval '38 minutes'),
 (1,$1,$2,$3,'bot','bot','Done.',false,now()-interval '37 minutes'),
 (1,$1,$2,NULL,'user','owner','Old.',false,now()-interval '2 days')`, bot, thread, retry); err != nil {
		t.Fatal(err)
	}
	var routine string
	put(&routine, `INSERT INTO bot_routines(account_id,bot_id,name,instructions,every_seconds,next_at) VALUES(1,$1,'Watch','Check.',600,now()-interval '20 minutes')`, bot)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO bot_routine_firings(account_id,bot_id,routine_id,kind,status,at,notice_recorded_at,notice_state,notice_sent_at) VALUES
 (1,$1,$2,'manual','gate_failed',now()-interval '1 hour',now()-interval '59 minutes','suppressed',NULL),
 (1,$1,$2,'manual','gate_failed',now()-interval '1 hour',now()-interval '59 minutes','sent',now()-interval '41 minutes'),
 (1,$1,$2,'manual','expired',now()-interval '10 minutes',NULL,NULL,NULL)`, bot, routine); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"SELECT count(*) FROM bot_routine_audit_24h WHERE status='gate_failed' AND NOT gate_result AND recorded_in_15m AND alert_at IS NULL",
		"SELECT count(*) FROM bot_routine_audit_24h WHERE status='gate_failed' AND NOT alerted_in_15m",
		"SELECT count(*) FROM bot_routine_audit_24h WHERE status='expired'",
		"SELECT count(*) FROM bot_routine_audit_24h WHERE status='overdue' AND firing_id IS NULL",
		"SELECT count(*) FROM bot_turn_audit_24h WHERE over_ten AND status='failed' AND alert_at IS NULL",
		"SELECT count(*) FROM bot_turn_audit_24h WHERE retry_of_turn_id IS NOT NULL AND visible_answers=1",
		"SELECT count(*) FROM bot_owner_starts_24h WHERE running_seconds BETWEEN 1319 AND 1321 AND running_p90 BETWEEN 1319 AND 1321",
	} {
		var n int
		if err := a.QueryRow(ctx, q).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s = %d (%v)", q, n, err)
		}
		if err := b.QueryRow(ctx, q).Scan(&n); err != nil || n != 0 {
			t.Fatalf("other account %s = %d (%v)", q, n, err)
		}
	}
}
