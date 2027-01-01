package db_test

import (
	"github.com/google/uuid"
	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"testing"
	"time"
)

func TestBoxRetention(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	dbtest.Reader(t, d, "host-a")
	now := time.Now()
	s := box.Store{DB: d.Owner, Now: func() time.Time { return now }}
	a := box.Personal{Account: 1, Host: "host-a"}
	spec := box.Spec{Request: uuid.NewString(), Image: "image"}
	b, err := s.Create(ctx, a, spec)
	if err != nil || b.Phase != "queued" {
		t.Fatalf("queued %+v %v", b, err)
	}
	if err := s.Stop(ctx, a, b.Key); err != nil {
		t.Fatal(err)
	}
	now = now.Add(31 * 24 * time.Hour)
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	b, err = s.Status(ctx, a, b.ID)
	if err != nil || b.Reminder == nil || b.Phase != "stopped" {
		t.Fatal("missing reminder")
	}
	if err := s.Delete(ctx, a, b.Key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, a, spec); err == nil {
		t.Fatal("delayed request revived removed box")
	}
	if err := s.Delete(ctx, a, b.Key, ""); err != nil {
		t.Fatal("lost delete acknowledgement", err)
	}
}
func TestBoxOrphan(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	dbtest.Reader(t, d, "host-a")
	now := time.Now()
	s := box.Store{DB: d.Owner, Now: func() time.Time { return now }}
	a := box.Actor{Account: 1, Host: "host-a"}
	spec := box.Spec{Request: uuid.NewString(), Image: "image"}
	b, err := s.Create(ctx, a, spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, "UPDATE boxes SET phase='running'"); err != nil {
		t.Fatal(err)
	}
	term, err := s.Attach(ctx, a, b.Key, "")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts(name,last_seen,stream_id) VALUES('host-a',$1,gen_random_uuid())`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO shell_sessions(account_id,host,image,box_id,generation) SELECT account_id,'host-a',image,id,generation FROM boxes`); err != nil {
		t.Fatal(err)
	}
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Attach(ctx, a, b.Key, term); err != nil {
		t.Error("orphan blocked reattach", err)
	}
}
