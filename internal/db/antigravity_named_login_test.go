package db_test

import (
	"slices"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// On the gateway, hosts no longer read their own agy sign-in ("default"): only the broker login
// they lease, under its email. A model group member naming "default" then finds only stale
// readings, though the same Google account's readings under its email are fresh. The migration
// moves such members to the account's broker login when the readings show they are one account
// (the same week, reset and percent at the same time), and leaves any other login as it was.
func TestAntigravityDefaultMembersMoveToTheBrokerLoginTheyAre(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	exec := func(q string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO model_groups(account_id,name,token) VALUES
 (1,'Frontier Models','frontier_models_model'), (2,'Frontier Models','frontier_models_model');
 INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES
 ('antigravity','default',now(),now()), ('antigravity','g@example.com',now(),now()),
 ('antigravity','h@example.com',now(),now());
 INSERT INTO broker_provider_logins(account_id,provider,login,sealed,access_expires_at,enrolled_at,updated_at) VALUES
 (1,'antigravity','g@example.com','\x00',now()+interval '1 hour',now(),now()),
 (2,'antigravity','h@example.com','\x00',now()+interval '1 hour',now(),now());
 INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
 SELECT account_id,id,2,'antigravity','gemini-4-neon','','default','gemini/7d' FROM model_groups;
 INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
 SELECT account_id,id,0,'claude','claude-opus-5-5','',CASE account_id WHEN 1 THEN 'ann-host' ELSE 'bob-host' END || '@example.com','7d'
 FROM model_groups;
 -- the host's own sign-in, last read before the host moved to the gateway
 INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed) VALUES
 ('antigravity','default','gemini/7d',604800,9.69,date_trunc('minute',now())+interval '5 days',now()-interval '3 hours',now()-interval '2 hours');
 -- ann's broker login read beside it: the same account. bob's: another one.
 INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed) VALUES
 ('antigravity','g@example.com','gemini/7d',604800,9.69,date_trunc('minute',now())+interval '5 days',now()-interval '2 hours 1 minute',now()-interval '2 hours 1 minute'),
 ('antigravity','g@example.com','gemini/7d',604800,10.5,date_trunc('minute',now())+interval '5 days',now(),now()),
 ('antigravity','h@example.com','gemini/7d',604800,9.69,date_trunc('minute',now())+interval '2 days',now()-interval '2 hours',now()),
 ('antigravity','h@example.com','gemini/7d',604800,40,date_trunc('minute',now())+interval '2 days',now(),now());
 INSERT INTO usage_sources(host,provider,account,ok,received_at,auth_source) VALUES
 ('ann-host','antigravity','g@example.com',true,now(),'broker');
 INSERT INTO usage_active(host,provider,account,since,until) VALUES
 ('ann-host','antigravity','g@example.com',now(),now());
 UPDATE hosts SET providers='[{"name":"antigravity","available":true,"models":[{"id":"gemini-4-neon"}]}]'
 WHERE name='ann-host'`)

	for range 2 {
		exec(`DELETE FROM schema_migrations WHERE version LIKE '%_antigravity_default_members_to_broker_login'`)
		if err := db.Migrate(ctx, d.Owner); err != nil {
			t.Fatal(err)
		}
	}
	const members = `SELECT concat_ws(':',g.revision,m.position,m.provider,m.login)
 FROM model_groups g JOIN model_group_members m ON m.group_id=g.id ORDER BY m.position`
	if got := strings1(t, ann, members); !slices.Equal(got, []string{
		"2:0:claude:ann-host@example.com",
		"2:2:antigravity:g@example.com",
	}) {
		t.Errorf("ann's members = %v, want the Antigravity one on g@example.com", got)
	}
	if got := strings1(t, bob, members); !slices.Equal(got, []string{
		"1:0:claude:bob-host@example.com",
		"1:2:antigravity:default",
	}) {
		t.Errorf("bob's members = %v, want them as they were: h@example.com is another account", got)
	}
	var eligible bool
	var reason string
	if err := ann.QueryRow(ctx, `SELECT eligible, reason FROM model_group_candidates
 WHERE provider='antigravity' AND host='ann-host'`).Scan(&eligible, &reason); err != nil || !eligible {
		t.Errorf("ann's Antigravity member on its fresh broker meter: eligible=%t (%q), error=%v", eligible, reason, err)
	}
}
