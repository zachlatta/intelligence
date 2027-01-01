package db_test

import "testing"

func TestPlanLimits(t *testing.T) {
	t.Parallel()
	tx, exec := frozen(t)
	exec(`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('claude','one',now(),now());
 INSERT INTO broker_provider_logins(account_id,provider,login,sealed,status,enabled,access_expires_at,enrolled_at,updated_at)
 VALUES (1,'claude','one','\x00','active',true,now()+interval '1 hour',now(),now());
 INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
 SELECT 1,id,1,'claude','claude-opus-5-5','','one','7d' FROM model_groups;
 INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES
 (1,'claude','one','USD',25),(2,'claude','one','USD',0),(1,'codex','one','USD',0)`)
	want := func(reason string) {
		t.Helper()
		rows := candidateRows(t, tx)
		if len(rows) != 1 || rows[0].Reason != reason || rows[0].Eligible != (reason == freshReason || reason == fallbackReason) {
			t.Fatalf("want %q, got %+v", reason, rows)
		}
	}
	want(staleReason)
	exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
 VALUES ('claude','one','7d',604800,25,now()+interval '3 days',now()-interval '1 hour',now())`)
	const blocked = "Quota reserve"
	want(blocked)
	for _, pct := range []int{0, 1, 25, 95, 100} {
		exec("UPDATE plan_fees SET limit_pct=$1 WHERE account_id=1 AND provider='claude'", pct)
		exec("UPDATE usage_readings SET used_pct=$1", pct)
		want(blocked)
		if pct > 0 {
			exec("UPDATE usage_readings SET used_pct=$1", float64(pct)-0.01)
			want(freshReason)
		}
	}
	exec("UPDATE plan_fees SET limit_pct=25 WHERE account_id=1 AND provider='claude'")
	exec("UPDATE usage_readings SET used_pct=15,last_observed=first_observed")
	want(staleReason)
	exec("UPDATE usage_readings SET used_pct=14.9")
	want(fallbackReason)
	exec("UPDATE usage_readings SET last_observed=now(), used_pct=24.5")
	exec(`INSERT INTO workflow_model_suggestions(account_id,requested_by,group_id,token,revision,provider,login,long_window,snapshot,message,created_at)
 SELECT 1,'session',id,token,revision,'claude','one','7d','{}','',now()+interval '1 second' FROM model_groups`)
	want("Quota reserved for recent suggestions")
	exec("DELETE FROM workflow_model_suggestions")
	exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
 VALUES ('claude','one','5h',18000,25,now()+interval '3 hours',now(),now()),
 ('claude','one','fable/7d',604800,30,now()+interval '3 days',now(),now())`)
	want("Quota window unavailable")
	exec("UPDATE usage_readings SET used_pct=1 WHERE window_id='5h'")
	want(freshReason)
	// A second selection cannot spend the two points left on the short window.
	exec("UPDATE usage_readings SET used_pct=23 WHERE window_id='5h'")
	exec("UPDATE usage_readings SET used_pct=1 WHERE window_id='7d'")
	exec(`INSERT INTO workflow_model_suggestions(account_id,requested_by,group_id,token,revision,provider,login,long_window,snapshot,message,created_at)
 SELECT 1,'session',id,token,revision,'claude','one','7d','{}','',now()+interval '1 second' FROM model_groups`)
	want("Quota reserved for recent suggestions")
	exec("DELETE FROM workflow_model_suggestions")
	// A longer window can appear after the member was configured.
	exec("UPDATE model_group_members SET long_window='5h'")
	exec("UPDATE usage_readings SET used_pct=25 WHERE window_id='7d'")
	want("Quota window unavailable")
	exec("UPDATE usage_readings SET used_pct=1 WHERE window_id='7d'")
	exec("UPDATE model_group_members SET model='claude-fable-5-2',long_window='7d'")
	want(blocked)
	exec("UPDATE plan_fees SET limit_pct=NULL WHERE account_id=1 AND provider='claude'")
	want(freshReason)
}

func TestPlanLimitHeaderWindow(t *testing.T) {
	t.Parallel()
	tx, exec := frozen(t)
	exec(`INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES('claude','one',now(),now());
 INSERT INTO broker_provider_logins(account_id,provider,login,sealed,status,enabled,access_expires_at,enrolled_at,updated_at)
 VALUES(1,'claude','one','\x00','active',true,now()+interval '1 hour',now(),now());
 INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
 SELECT 1,id,1,'claude','claude-opus-5-5','','one','7d' FROM model_groups;
 INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES(1,'claude','one','USD',30);
 INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
 VALUES ('claude','one','7d',604800,10,now()+interval '3 days',now(),now());
 INSERT INTO gateway_login_state(login_id,account_id,last_headers,last_seen_at)
 SELECT id,account_id,jsonb_build_object('anthropic-ratelimit-unified-5h-utilization','0.30',
 'anthropic-ratelimit-unified-5h-reset',extract(epoch from now()+interval '1 hour')::bigint::text),now() FROM broker_provider_logins`)
	check := func(want bool) {
		t.Helper()
		if got := candidateRows(t, tx); len(got) != 1 || got[0].Eligible != want {
			t.Errorf("want eligible %v, got %+v", want, got)
		}
	}
	check(false)
	exec("UPDATE plan_fees SET limit_pct=31")
	check(true)
	exec("UPDATE plan_fees SET limit_pct=NULL")
	check(true)
	exec("UPDATE plan_fees SET limit_pct=30")
	exec("UPDATE gateway_login_state SET last_headers=last_headers || jsonb_build_object('anthropic-ratelimit-unified-5h-reset','1')")
	check(true)
}
