package db_test

import (
	"slices"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestNeedsYouHistoryContract(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, one, two := twoAccounts(t, d)
	if err := db.CheckContract(t.Context(), d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO needs_you_history(account_id,kind,id,revision,shown_at,closed_at,closed_by,close_reason)
 SELECT 1,'proposal',gen_random_uuid(),1,'2025-01-01',at,actor,'decided' FROM (VALUES
 ('2025-01-05 23:59:59Z'::timestamptz,'state'),('2025-01-06 00:00Z','owner'),('2025-01-06 01:00Z','bot')) v(at,actor)`); err != nil {
		t.Fatal(err)
	}
	const q = "SELECT week_start::text||' '||closed_without_owner FROM needs_you_weekly ORDER BY week_start"
	if got := strings1(t, one, q); !slices.Equal(got, []string{"2024-12-30 1", "2025-01-06 1"}) {
		t.Fatal(got)
	}
	if len(strings1(t, two, q))+len(strings1(t, two, "SELECT kind FROM needs_you_history")) != 0 {
		t.Fatal("cross-account reads")
	}
	if _, err := one.Exec(t.Context(), "DELETE FROM needs_you_history"); err == nil {
		t.Fatal("writable")
	}
	if got := strings1(t, one, `SELECT column_name FROM information_schema.columns WHERE table_name='needs_you_history' ORDER BY ordinal_position`); !slices.Equal(got, []string{"account_id", "kind", "id", "revision", "member_ids", "shown_at", "phone_told", "closed_at", "closed_by", "close_reason"}) {
		t.Fatal(got)
	}
}
