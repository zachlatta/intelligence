package scheduler

import (
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestPersonalPlacement(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.host("host-a", hostSpec{ephemeral: true})
	f.host("host-b", hostSpec{slots: 1})
	f.host("host-c", hostSpec{})
	f.exec("UPDATE hosts SET intermittent=true WHERE name='host-c'")
	f.exec("UPDATE hosts SET box_ready_at=$1,capacity_at=$1::timestamptz-interval '4 minutes'", f.now)
	reserve := func(want string) {
		t.Helper()
		id := f.str(`INSERT INTO boxes(account_id,owner_kind,request_id,image,created_by_host)
 VALUES(1,'personal',gen_random_uuid(),'image','host-b') RETURNING id::text`)
		f.exec("INSERT INTO box_placements(account_id,box_id) VALUES(1,$1)", id)
		err := pgx.BeginFunc(ctx, f.d.Owner, func(tx pgx.Tx) error {
			host, err := PlaceBox(ctx, tx, 1, id, f.now)
			if host != want {
				t.Errorf("host %q, want %q", host, want)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	reserve("host-b")
	reserve("")
	if f.num("SELECT count(*) FROM box_placements WHERE queue_reason<>''") != 1 {
		t.Fatal("no reason")
	}
	f.exec("UPDATE boxes SET phase='stopped',desired_state='stopped'")
	reserve("host-b")
}
