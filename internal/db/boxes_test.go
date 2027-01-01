package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestBoxOwnership(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	own := dbtest.Reader(t, d, "host-a")
	other := dbtest.Reader(t, d, "host-b")
	var id string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO boxes(account_id,request_id,owner_kind,image,created_by_host)
 VALUES(1,gen_random_uuid(),'personal','image','host-a') RETURNING id::text`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE boxes SET owner_kind='workflow' WHERE id=$1`,
		`INSERT INTO shell_sessions(account_id,host,image,box_id,generation) VALUES(2,'host-a','image',$1,1)`,
		`INSERT INTO shell_sessions(account_id,host,image,box_id) VALUES(1,'host-a','image',$1)`,
		`INSERT INTO box_placements(account_id,box_id) VALUES(2,$1)`,
	} {
		if _, err := d.Owner.Exec(ctx, q, id); err == nil {
			t.Errorf("accepted %s", q)
		}
	}
	var n int
	if err := own.QueryRow(ctx, "SELECT count(*) FROM boxes").Scan(&n); err != nil || n != 1 {
		t.Fatalf("own %d %v", n, err)
	}
	if err := other.QueryRow(ctx, "SELECT count(*) FROM boxes").Scan(&n); err != nil || n != 0 {
		t.Fatalf("unscoped read %d %v", n, err)
	}
}
