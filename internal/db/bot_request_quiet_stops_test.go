package db_test

import (
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func requestUpgradeFixture(t *testing.T) *flight {
	t.Helper()
	// Give the shipped function and its replacement the same evidence.
	d := dbtest.NewBeforeMigration(t, "_bot_request_quiet_stops.sql")
	f := flightOn(t, d)
	f.exec(`INSERT INTO accounts(id,username,password_hash,role_name) VALUES (2,'other','x','other_reader');
 INSERT INTO bots(account_id,slug,name,provider,model,bg_provider,bg_model)
 SELECT a,s,s,'claude','m','claude','m' FROM (VALUES (1,'first'),(1,'second'),(2,'first')) v(a,s);
 INSERT INTO bot_threads(account_id,bot_id,is_default) SELECT account_id,id,true FROM bots;
 INSERT INTO agent_approval_tokens(account_id,requested_host,requested_agent_id,requested_scope,requested_actions,
 requested_ttl_seconds,claim_hash,request_expires_at)
 VALUES (1,'host-1','agent','all','{launch}',3600,'fixture',now()+interval '1 hour')`)

	// A reply after the run ended can still be progress if the reporting
	// turn then ends quietly. A later reply, or the reporter's own reply,
	// must survive. A shared launch has just one outcome message.
	add := func(name, bot, report string, runs ...string) {
		t.Helper()
		launch := f.text(`INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,status,host,replied,created_at,finished_at,settled_at)
 SELECT b.account_id,b.id,h.id,'message','succeeded','host-1',true,now()-interval '1 hour',now()-interval '20 minutes',now()-interval '19 minutes'
 FROM bots b JOIN bot_threads h ON h.bot_id=b.id WHERE b.slug=$1 AND b.account_id=1 RETURNING id`, bot)
		ask := func(label string) string {
			return f.text(`INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,body,created_at)
 SELECT account_id,bot_id,thread_id,id,'user','owner',$2,created_at FROM bot_turns WHERE id=$1 RETURNING id::text`, launch, label)
		}
		id := ask(name)
		if name == "shared" {
			ask("other on shared turn")
		}
		reporter := f.text(`INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,status,host,replied,outcome,created_at,finished_at,settled_at)
 SELECT account_id,bot_id,thread_id,'message',CASE WHEN $2='failed' THEN 'failed' ELSE 'succeeded' END,
 'host-1',$2='replied',$2,now()-interval '25 minutes',now()-interval '10 minutes',now()-interval '9 minutes'
 FROM bot_turns WHERE id=$1 RETURNING id`, launch, report)
		wake := f.text(`INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,body,asked_message_id,created_at)
 SELECT account_id,bot_id,thread_id,id,'user','system','Outcome',$2,created_at FROM bot_turns WHERE id=$1 RETURNING id::text`, reporter, id)
		for _, status := range runs {
			run := f.run(name, status, "created_at=now()-interval '50 minutes',finished_at=now()-interval '30 minutes'")
			f.exec(`INSERT INTO agent_approval_token_uses(token_id,account_id,run_id,bot_turn_id,action,allowed,at)
 SELECT id,1,$1,$2,'launch',true,now()-interval '50 minutes' FROM agent_approval_tokens`, run, launch)
			f.exec(`INSERT INTO bot_run_outcomes(run_id,account_id,bot_id,message_id)
 SELECT $1,account_id,bot_id,id FROM bot_messages WHERE id=$2`, run, wake)
		}
		reply := launch
		if report == "replied" {
			reply = reporter
		}
		if name == "own post" || name == "later post" {
			// An owner post is separate from a chat reply. The reporting
			// turn can post a result and end without a chat reply.
			if name == "own post" {
				reply = reporter
			}
			f.exec(`WITH post AS (
 INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body,asked_message_id,created_at)
 SELECT account_id,bot_id,thread_id,'bot','bot','Result',$2,
 CASE WHEN $3 THEN finished_at ELSE now() END FROM bot_turns WHERE id=$1 RETURNING *)
 INSERT INTO bot_owner_posts(account_id,bot_id,reason,status,title,turn_id,thread_id,asked_message_id,message_id,posted_at)
 SELECT account_id,bot_id,'asked','posted','Result',$1,thread_id,asked_message_id,id,created_at FROM post`, reply, id, reply == reporter)
			return
		}
		f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,body,created_at)
 SELECT account_id,bot_id,thread_id,id,'bot','bot','Update',finished_at FROM bot_turns WHERE id=$1`, reply)
	}
	add("quiet", "first", "no_change", "failed", "canceled")
	add("normal", "first", "no_change", "succeeded")
	add("failed report", "first", "failed", "failed")
	add("answered", "first", "replied", "failed")
	add("shared", "second", "no_change", "canceled")
	add("own post", "first", "no_change", "failed")
	add("later post", "first", "no_change", "failed")
	f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body)
 SELECT account_id,bot_id,id,'user','owner','Independent' FROM bot_threads WHERE account_id=2`)
	return f
}

func upgradeRequestFacts(t *testing.T, f *flight) {
	t.Helper()
	const metadata = `SELECT jsonb_build_array(p.oid,p.proowner,p.proacl,p.prosecdef,p.proconfig,p.provolatile,
 p.proisstrict,p.proparallel,obj_description(p.oid,'pg_proc'))::text
 FROM pg_proc p WHERE oid='public.bot_request_facts_for(bigint[],boolean)'::regprocedure`
	before := f.text(metadata)
	if err := db.Migrate(ctx, f.d.Owner); err != nil {
		t.Fatal(err)
	}
	if after := f.text(metadata); after != before {
		t.Fatalf("function metadata changed\nbefore %s\nafter %s", before, after)
	}
}

func TestRequestQuietStopsUpgrade(t *testing.T) {
	t.Parallel()
	f := requestUpgradeFixture(t)
	const facts = `WITH facts AS MATERIALIZED (
 SELECT * FROM bot_request_facts_for(ARRAY(SELECT asked_message_id FROM bot_requests),$1))
 SELECT jsonb_agg(f ORDER BY f.asked_message_id)::text FROM facts f`
	old := []string{f.text(facts, false), f.text(facts, true)}
	if got := f.text(`SELECT string_agg(decision,',' ORDER BY asked_message_id) FROM bot_request_facts`); got != "open,done,open,done,open,done,done,done,open" {
		t.Fatalf("unexpected fixture decisions: %s", got)
	}
	upgradeRequestFacts(t, f)
	for i, recovery := range []bool{false, true} {
		if got := f.text(facts, recovery); got != old[i] {
			t.Errorf("include_recovery=%t: facts changed\nbefore %s\nafter %s", recovery, old[i], got)
		}
	}
}

func TestRequestWaitingReasonsUpgrade(t *testing.T) {
	t.Parallel()
	f := requestUpgradeFixture(t)
	// Put the topic messages in a different order from the question joins.
	// All 31 requests wait on both. Of the 15 unsettled turns, 14 also
	// filed proposals. Compare the two functions without picking a winner
	// for either tie.
	f.exec(`
 INSERT INTO bot_threads(account_id,bot_id,title)
 SELECT 1,id,'tie'||n FROM bots CROSS JOIN generate_series(1,31) n WHERE account_id=1 AND slug='first';
 INSERT INTO bot_turns(id,account_id,bot_id,thread_id,kind,status,host,summary,created_at,finished_at,settled_at)
 SELECT md5('turn'||n)::uuid,1,h.bot_id,h.id,'message','succeeded','host-1',h.title,
        now()-interval '40 min',now()-interval '20 min',now()-interval '20 min'
 FROM bot_threads h JOIN generate_series(1,31) n ON h.title='tie'||n;
 INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,body,created_at)
 SELECT 1,bot_id,thread_id,id,'user','owner',summary,created_at FROM bot_turns WHERE summary LIKE 'tie%' ORDER BY summary;
 INSERT INTO bot_owner_posts(account_id,bot_id,thread_id,reason,status,title)
 SELECT 1,b.id,h.id,'decision','posted','Choose' FROM bots b JOIN bot_threads h ON h.bot_id=b.id AND h.is_default
 WHERE b.account_id=1 AND b.slug='first';
 INSERT INTO bot_owner_post_joins(account_id,post_id,bot_id,turn_id,thread_id)
 SELECT 1,p.id,t.bot_id,t.id,t.thread_id FROM bot_turns t CROSS JOIN bot_owner_posts p
 WHERE p.title='Choose' AND t.summary LIKE 'tie%' ORDER BY t.summary;
 WITH channel AS (INSERT INTO comms_channels(account_id,slug,name) VALUES(1,'general','General') RETURNING id),
 topic AS (INSERT INTO comms_topics(account_id,channel_id,title,status,waiting_since)
           SELECT 1,id,'Check','waiting_owner',now() FROM channel RETURNING id)
 INSERT INTO comms_messages(account_id,topic_id,sender_type,sender_bot_id,turn_id,body)
 SELECT 1,p.id,'bot',t.bot_id,t.id,t.summary FROM topic p,bot_turns t WHERE t.summary LIKE 'tie%' ORDER BY md5(t.summary);
 UPDATE comms_topics SET asking_message_ids=ARRAY(SELECT max(id) FROM comms_messages);
 UPDATE bot_turns SET settled_at=NULL,agent_id=summary FROM generate_series(1,15) n WHERE summary='tie'||n;
 INSERT INTO workflow_proposals(account_id,operation,workflow_id,summary,proposer,filed_by_agent_id,created_at,expires_at)
 SELECT 1,'run',w.id,'Route','host:host-1',t.agent_id,t.finished_at-interval '2 minutes',now()+interval '1 day'
 FROM bot_turns t CROSS JOIN workflows w WHERE t.agent_id LIKE 'tie%' AND t.summary<>'tie15';
 ANALYZE bot_turns; ANALYZE bot_messages; ANALYZE comms_messages; ANALYZE bot_owner_post_joins; ANALYZE bot_requests;`)

	type fact struct {
		Recovery bool
		ID       int64
		Reason   string
		Rest     string
	}
	read := func(conn *pgx.Conn) []fact {
		t.Helper()
		rows, err := conn.Query(ctx, `WITH x AS MATERIALIZED (
 SELECT array_agg(asked_message_id ORDER BY asked_message_id DESC) ids FROM bot_requests WHERE state='open')
 SELECT m.mode,f.asked_message_id,f.waiting_on,(to_jsonb(f)-'waiting_on')::text
 FROM x CROSS JOIN (VALUES(true),(false)) m(mode)
 CROSS JOIN LATERAL public.bot_request_facts_for(x.ids,m.mode) f ORDER BY 1,2`)
		if err != nil {
			t.Fatal(err)
		}
		facts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[fact])
		if err != nil {
			t.Fatal(err)
		}
		const perMode = 9 + 31
		if len(facts) != 2*perMode || facts[perMode-1].Recovery || !facts[perMode].Recovery {
			t.Fatalf("got %d facts, want %d in each mode", len(facts), perMode)
		}
		return facts
	}
	warm := func() []fact {
		t.Helper()
		// Plans belong to a connection. A cold plan can hide a change
		// in which tied reason survives.
		conn, err := f.d.Owner.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		for range 4 {
			read(conn.Conn())
		}
		got := read(conn.Conn())
		if !slices.Equal(got, read(conn.Conn())) {
			t.Fatal("request facts changed on a repeat read")
		}
		return got
	}
	before := warm()
	upgradeRequestFacts(t, f)
	for i, after := range warm() {
		if old := before[i]; old != after {
			t.Errorf("request %d recovery=%t: %s -> %s, other fields changed=%t",
				old.ID, old.Recovery, old.Reason, after.Reason, old.Rest != after.Rest)
		}
	}
}
