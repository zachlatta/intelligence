package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The setting that turned V1 gate verdicts off goes. Should an account have used it after all, nothing is dropped.
func TestTheGateReviewSettingIsDropped(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "_drop_gate_review_settings.sql")
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'ann_reader');
		INSERT INTO gate_review_settings (account_id, enforced) VALUES (1, false)`)
	if err := db.Migrate(ctx, d.Owner); err == nil || !strings.Contains(err.Error(), "gate_review_settings has 1 row(s)") {
		t.Fatalf("with an account that used it: %v", err)
	}
	exec(`DELETE FROM gate_review_settings`) // which is still there
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	var used int
	if err := d.Owner.QueryRow(ctx, `SELECT (to_regclass('gate_review_settings') IS NOT NULL)::int + (SELECT count(*) FROM pg_description WHERE description ~ 'gate_review_settings')`).Scan(&used); err != nil || used != 0 {
		t.Errorf("the setting is still there or named in a comment: %d (%v)", used, err)
	}
}
