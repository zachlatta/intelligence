package db_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestBoxStopTerminal(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	dbtest.Reader(t, d, "host-a")
	s := box.Store{DB: d.Owner, Now: time.Now}
	a := box.Actor{Account: 1, Host: "host-a"}
	b, err := s.Create(ctx, a, box.Spec{Request: uuid.NewString(), Image: "image"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE box_placements SET host='host-a'; UPDATE boxes SET phase='running',storage_path='work'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Attach(ctx, a, b.Key, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(ctx, a, b.Key); err != nil {
		t.Fatal(err)
	}
	if err := s.Report(ctx, a, b.Key, "stopped", false, ""); err != nil {
		t.Fatal(err)
	}
	current, err := s.Status(ctx, a, b.ID)
	if err != nil || len(current.Terminals) > 0 {
		t.Error("stopped box offered dead terminal", err)
	}
	if err := s.Delete(ctx, a, b.Key, ""); err == nil {
		t.Error("removed without storage inspection")
	}
	var recovery string
	if err := d.Owner.QueryRow(ctx, "SELECT recovery_status FROM boxes WHERE id=$1", b.ID).Scan(&recovery); err != nil || recovery != "storage unavailable" {
		t.Error("lost storage not flagged", recovery, err)
	}
}
