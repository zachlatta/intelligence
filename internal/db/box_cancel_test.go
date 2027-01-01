package db_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestBoxCancelResume(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	dbtest.Reader(t, d, "host-a")
	s := box.Store{DB: d.Owner, Now: time.Now}
	a := box.Actor{Account: 1, Host: "host-a"}
	b, err := s.Create(ctx, a, box.Spec{Request: uuid.NewString(), Image: "image"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE box_placements SET host='host-a'; UPDATE boxes SET phase='stopped',desired_state='stopped',storage_path='work',snapshot_meta='{"manifest":"old"}'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Resume(ctx, a, b.Key); err != nil {
		t.Fatal(err)
	}
	b, err = s.Status(ctx, a, b.ID)
	if err != nil || b.Phase != "queued" {
		t.Fatal(b.Phase, err)
	}
	if err := s.Stop(ctx, a, b.Key); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, a, b.Key, "old"); err == nil {
		t.Fatal("accepted evidence from an older generation")
	}
	if err := s.Report(ctx, a, b.Key, "stopped", false, "new"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, a, b.Key, "new"); err != nil {
		t.Fatal(err)
	}
}
