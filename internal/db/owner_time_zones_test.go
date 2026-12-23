package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// owner_time_zones is the account's own: no other account reads where its owner is.
func TestOwnerTimeZonesAreSiloed(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := t.Context()
	_, annPool, bobPool := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO owner_time_zones (account_id, time_zone, reported_at) VALUES (1, 'Europe/Berlin', now())`); err != nil {
		t.Fatal(err)
	}
	var ann, bob int
	if err := annPool.QueryRow(ctx, `SELECT count(*) FROM owner_time_zones`).Scan(&ann); err != nil {
		t.Fatal(err)
	}
	if err := bobPool.QueryRow(ctx, `SELECT count(*) FROM owner_time_zones`).Scan(&bob); err != nil {
		t.Fatal(err)
	}
	if ann != 1 || bob != 0 {
		t.Fatalf("ann reads %d and bob %d, want 1 and 0", ann, bob)
	}
}
