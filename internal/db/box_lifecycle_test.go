package db_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func TestBoxLifecycle(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	now := time.Now()
	dbtest.Reader(t, d, "host-a")
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name,last_seen,stream_id,online_since,runtime,pool,arch,cpus,mem_total,disk_of,disk_total,disk_free,docker_version,capacity_at,pod_ready_at)
 VALUES ('host-a',$1,gen_random_uuid(),$1::timestamptz-interval '1 hour','container','default','amd64',16,64000000000,'docker',120000000000,110000000000,'27',$1,$1)`, now); err != nil {
		t.Fatal(err)
	}
	s := box.Store{DB: d.Owner, Now: func() time.Time { return now }}
	a := box.Actor{Account: 1, Host: "host-a"}
	spec := box.Spec{Request: uuid.NewString(), Image: "image"}
	b, err := s.Create(ctx, a, spec)
	if err != nil || b.Phase != "starting" {
		t.Fatalf("create %+v %v", b, err)
	}
	again, err := s.Create(ctx, a, spec)
	if err != nil || again.ID != b.ID {
		t.Fatalf("retry %+v %v", again, err)
	}
	if _, err := s.Status(ctx, box.Actor{Account: 2}, b.ID); err == nil {
		t.Error("foreign read")
	}
	if err := s.Report(ctx, a, b.Key, "running", false, ""); err != nil {
		t.Fatal(err)
	}
	term, err := s.Attach(ctx, a, b.Key, "")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(25 * time.Hour)
	if err := s.Report(ctx, a, b.Key, "running", true, ""); err != nil {
		t.Fatal(err)
	}
	if active, err := s.Status(ctx, a, b.ID); err != nil || active.Phase != "running" {
		t.Fatalf("background job stopped: %+v %v", active, err)
	}
	now = now.Add(24 * time.Hour)
	if err := s.Report(ctx, a, b.Key, "running", false, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Detach(ctx, a, b.Key, term, nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(25 * time.Hour)
	if err := s.Report(ctx, a, b.Key, "running", false, ""); err != nil {
		t.Fatal(err)
	}
	b, err = s.Status(ctx, a, b.ID)
	if err != nil || b.Phase != "stopping" {
		t.Fatalf("idle %+v %v", b, err)
	}
	var n int
	if err := d.Owner.QueryRow(ctx, "SELECT count(*) FROM shell_sessions WHERE ended_at IS NULL").Scan(&n); err != nil || n != 0 {
		t.Fatalf("live epochs %d %v", n, err)
	}
	if err := s.Report(ctx, a, b.Key, "stopped", false, "manifest"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, a, b.Key, ""); err == nil {
		t.Error("unchecked deletion")
	}
	if _, err := d.Owner.Exec(ctx, "UPDATE hosts SET pod_ready_at=$1,last_seen=$1,capacity_at=$1", now); err != nil {
		t.Fatal(err)
	}
	if err := s.Resume(ctx, a, b.Key); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(ctx, a, b.Key); err == nil {
		t.Error("stale stop")
	}
	if err := s.Delete(ctx, a, b.Key, "manifest"); err == nil {
		t.Error("stale discard")
	}
}
