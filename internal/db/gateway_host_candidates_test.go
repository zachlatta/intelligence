package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// A host whose agents reach a provider through Intelligence's gateway (usage_sources.gateway) no
// longer reads its own sign-ins, and may hold no local broker leases either (a workstation, an
// overflow host, or a host whose leases were retired after cutover). model_group_candidates still
// treats the account's healthy enabled broker logins as active on that host, a broken broker login
// as broken, and a disabled or other account's login as inactive.
func TestModelGroupCandidatesUsesBrokerLoginsOnGatewayRoutedHosts(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	exec := func(q string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO model_groups(account_id,name,token) VALUES
 (1,'Frontier Models','frontier_models_model');
 INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES
 ('claude','ok@example.com',now(),now()),
 ('claude','broken@example.com',now(),now()),
 ('claude','disabled@example.com',now(),now()),
 ('claude','other@example.com',now(),now());
 INSERT INTO broker_provider_logins(account_id,provider,login,sealed,status,enabled,access_expires_at,enrolled_at,updated_at) VALUES
 (1,'claude','ok@example.com','\x00','active',true,now()+interval '1 hour',now(),now()),
 (1,'claude','broken@example.com','\x00','needs_enroll',true,now()-interval '1 hour',now(),now()),
 (1,'claude','disabled@example.com','\x00','active',false,now()+interval '1 hour',now(),now()),
 (2,'claude','other@example.com','\x00','active',true,now()+interval '1 hour',now(),now());
 INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
 SELECT 1,id,v.pos,'claude','claude-opus-5-5','',v.login,'7d'
 FROM model_groups, (VALUES
   (0,'ok@example.com'),
   (1,'broken@example.com'),
   (2,'disabled@example.com'),
   (3,'other@example.com')
 ) AS v(pos,login)
 WHERE account_id=1;
 INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed,source) VALUES
 ('claude','ok@example.com','7d',604800,20,date_trunc('minute',now())+interval '4 days',now(),now(),'gateway'),
 ('claude','broken@example.com','7d',604800,20,date_trunc('minute',now())+interval '4 days',now(),now(),'gateway'),
 ('claude','disabled@example.com','7d',604800,20,date_trunc('minute',now())+interval '4 days',now(),now(),'gateway'),
 ('claude','other@example.com','7d',604800,20,date_trunc('minute',now())+interval '4 days',now(),now(),'gateway');
 -- ann-host routes Claude through the gateway, with no broker leases and only a stale local cswap row.
 INSERT INTO usage_sources(host,provider,account,ok,received_at,gateway) VALUES
 ('ann-host','claude','',true,now(),true);
 INSERT INTO usage_sources(host,provider,account,ok,error,received_at,auth_source) VALUES
 ('ann-host','claude','ok@example.com',false,'cswap usage status: relogin_required',now()-interval '2 hours','cswap');
 UPDATE hosts SET providers='[{"name":"claude","available":true,"models":[{"id":"claude-opus-5-5"}]}]'
 WHERE name='ann-host'`)

	type want struct {
		status   string
		eligible bool
		reason   string
	}
	wants := map[string]want{
		"ok@example.com":       {status: "active", eligible: true, reason: ""},
		"broken@example.com":   {status: "broken", eligible: false, reason: "Login broken"},
		"disabled@example.com": {status: "inactive", eligible: false, reason: "Inactive login"},
		"other@example.com":    {status: "inactive", eligible: false, reason: "Inactive login"},
	}
	rows, err := ann.Query(ctx, `SELECT login, host_auth_status, eligible, reason
 FROM model_group_candidates WHERE host='ann-host' AND provider='claude' ORDER BY position`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var login, status, reason string
		var eligible bool
		if err := rows.Scan(&login, &status, &eligible, &reason); err != nil {
			t.Fatal(err)
		}
		seen++
		w, ok := wants[login]
		if !ok {
			t.Fatalf("unexpected candidate %q", login)
		}
		if status != w.status || eligible != w.eligible || reason != w.reason {
			t.Errorf("%s: got status=%q eligible=%t reason=%q; want status=%q eligible=%t reason=%q",
				login, status, eligible, reason, w.status, w.eligible, w.reason)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen != len(wants) {
		t.Fatalf("saw %d candidates, want %d", seen, len(wants))
	}
}
