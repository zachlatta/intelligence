package db_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestNeonMediumMigrationRestoresAntigravityAndReplacesFrontierMember(t *testing.T) {
	t.Parallel()
	const medium, next = "20261120T1950_restore_antigravity_neon_medium.sql", "20261120T2037_remove_carbon_medium.sql"
	d := dbtest.NewBeforeMigration(t, medium) // where an older migration has Antigravity's plan off
	exec := func(q string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO accounts(id,username,password_hash,role_name) VALUES (1,'ann','x','ann_reader'), (2,'bob','x','bob_reader');
 INSERT INTO hosts(name,last_seen) VALUES ('ann-host',now());
 INSERT INTO host_keys(host,account_id,key_hash,created_at) VALUES ('ann-host',1,'ann-hash',now());
 INSERT INTO model_groups(account_id,name,token) VALUES
 (1,'Renamed frontier','frontier_models_model'), (1,'Other','other_model'),
 (2,'Frontier Models','frontier_models_model');
 INSERT INTO usage_accounts(provider,account,first_seen,last_seen)
 VALUES('antigravity','default',now(),now());
 INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
 SELECT account_id,id,3,'antigravity','gemini-4-neon-xhigh','','default','gemini/7d' FROM model_groups;
 INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window,enabled)
 SELECT account_id,id,5,'antigravity','gemini-4-neon-medium','','default','gemini/7d',false
 FROM model_groups WHERE account_id=2;
 INSERT INTO usage_sources(host,provider,account,ok,received_at)
 VALUES('ann-host','antigravity','default',true,now());
 INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
 VALUES('antigravity','default','gemini/7d',604800,10,now()+interval '5 days',now(),now());
 INSERT INTO usage_active(host,provider,account,since,until)
 VALUES('ann-host','antigravity','default',now(),now());
 UPDATE hosts SET providers='[{"name":"antigravity","available":true,"models":[{"id":"gemini-4-neon-medium"}]}]'
 WHERE name='ann-host'`)

	for range 2 {
		exec(`DELETE FROM schema_migrations WHERE version LIKE '%_restore_antigravity_neon_medium'`)
		if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, next)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	if got := strings1(t, d.Owner, `SELECT key FROM settings WHERE scope = 'provider' AND value->>'enabled' = 'false' ORDER BY key`); !slices.Equal(got, []string{"gemini", "muse"}) {
		t.Errorf("disabled providers = %v, want Gemini and Muse", got)
	}
	const members = `SELECT concat_ws(':',g.token,g.revision,m.position,m.model,m.enabled)
 FROM model_groups g JOIN model_group_members m ON m.group_id=g.id WHERE g.account_id=%d ORDER BY g.token,m.position`
	if got := strings1(t, d.Owner, fmt.Sprintf(members, 1)); !slices.Equal(got, []string{
		"frontier_models_model:2:3:gemini-4-neon-medium:t",
		"other_model:1:3:gemini-4-neon-xhigh:t",
	}) {
		t.Errorf("frontier and other group members = %v", got)
	}
	if got := strings1(t, d.Owner, fmt.Sprintf(members, 2)); !slices.Equal(got, []string{"frontier_models_model:2:5:gemini-4-neon-medium:f"}) {
		t.Errorf("preexisting Medium selection = %v", got)
	}
	var eligible bool
	if err := d.Owner.QueryRow(ctx, `SELECT eligible AND thinking='' AND login='default' AND long_window='gemini/7d'
 FROM model_group_candidates WHERE account_id=1 AND token='frontier_models_model' AND model='gemini-4-neon-medium'`).Scan(&eligible); err != nil || !eligible {
		t.Errorf("Medium should be eligible with the reported catalog and meter: eligible=%t, error=%v", eligible, err)
	}
}
