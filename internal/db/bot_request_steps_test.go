package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// A request that is open as the server is updated tells of no step from before it; one that is made later has no
// such limit. The parts are there for both.
func TestRequestStepsUpgrade(t *testing.T) {
	t.Parallel()
	f := flightOn(t, dbtest.NewBeforeMigration(t, "_bot_request_steps.sql"))
	f.exec(`INSERT INTO bots(account_id,slug,name,provider,model,bg_provider,bg_model) VALUES (1,'first','First','claude','m','claude','m');
 INSERT INTO bot_threads(account_id,bot_id,is_default) SELECT account_id,id,true FROM bots;
 INSERT INTO agent_approval_tokens(account_id,requested_host,requested_agent_id,requested_scope,requested_actions,requested_ttl_seconds,claim_hash,request_expires_at)
 VALUES (1,'host-1','agent','all','{launch}',3600,'fixture',now()+interval '1 hour')`)
	ask := func() string {
		return f.text(`WITH t AS (INSERT INTO bot_turns(account_id,bot_id,thread_id,kind,status,host,created_at,finished_at,settled_at)
  SELECT b.account_id,b.id,h.id,'message','succeeded','host-1',now()-interval '1 hour',now(),now() FROM bots b JOIN bot_threads h ON h.bot_id=b.id RETURNING *),
 m AS (INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,body,created_at)
  SELECT account_id,bot_id,thread_id,id,'user','owner','Do it',created_at FROM t RETURNING turn_id)
 SELECT turn_id::text FROM m`)
	}
	turn := ask()
	run := f.run("work", "failed", "created_at=now()-interval '50 minutes',finished_at=now()-interval '30 minutes'")
	f.exec(`INSERT INTO agent_approval_token_uses(token_id,account_id,run_id,bot_turn_id,action,allowed,at)
 SELECT id,1,$1,$2,'launch',true,now()-interval '50 minutes' FROM agent_approval_tokens`, run, turn)
	if err := db.Migrate(ctx, f.d.Owner); err != nil {
		t.Fatal(err)
	}
	ask()
	if got := f.text(`SELECT string_agg((steps_from IS NOT NULL)::text, ',' ORDER BY asked_message_id) FROM bot_requests`); got != "true,false" {
		t.Errorf("limits: %s", got)
	}
	if got := f.text(`SELECT string_agg(p.state || ' ' || (p.at < r.steps_from), ',') FROM bot_request_parts p JOIN bot_requests r USING (asked_message_id)`); got != "failed true" {
		t.Errorf("parts: %s", got)
	}
}
