package workflow

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestPlanLimitFixedModelMeterLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id,username,password_hash,role_name) VALUES (1,'owner','x','role_1');
 INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES
 (1,'claude','one','USD',NULL),(1,'codex','two','USD',25);
 INSERT INTO hosts(name,last_seen) VALUES('host-1',now());
 INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES('codex','two',now(),now());
 INSERT INTO usage_sources(host,provider,account,ok,received_at,auth_source) VALUES('host-1','codex','two',true,now(),'broker')`); err != nil {
		t.Fatal(err)
	}
	lock, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, "LOCK TABLE usage_readings, gateway_login_state IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	check := func(provider string) error {
		t.Helper()
		tx, err := d.Owner.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout='100ms'"); err != nil {
			t.Fatal(err)
		}
		_, err = FixedModelLimitReason(ctx, tx, 1, "host-1", provider, "model")
		return err
	}
	if err := check("claude"); err != nil {
		t.Errorf("unexpected meter query without a limit: %v", err)
	}
	if err := check("codex"); err == nil {
		t.Error("configured limit bypassed when the meter was unavailable")
	}
}
