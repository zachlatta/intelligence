package db_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/boxwire"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
)

func TestBoxWorkflowAdapter(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	dbtest.Reader(t, d, "host-a")
	s := box.Store{DB: d.Owner, Now: time.Now}
	run := uuid.NewString()
	for _, query := range []string{
		"INSERT INTO workflows(account_id,name,version,created_at,updated_at) VALUES(1,'Task',1,now(),now())",
		"INSERT INTO workflow_versions(workflow_id,version,account_id,definition,created_at) SELECT id,1,1,'{}',now() FROM workflows",
		"INSERT INTO workflow_runs(id,account_id,workflow_id,version,host,title,input,status,runtime,created_at,updated_at) SELECT '" + run + "',1,id,1,'host-a','Task','Test','starting','container',now(),now() FROM workflows",
		"INSERT INTO run_placements(account_id,run_id,host,req_cpus,req_mem,req_disk,queued_at,placed_at) VALUES(1,'" + run + "','host-a',2,4096,500,now(),now())",
	} {
		if _, err := d.Owner.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	owner := box.Workflow{Account: 1, RunID: run}
	spec := box.Spec{Request: uuid.NewString(), Repo: "github.com/acme/app", Branch: "topic", Image: "image@sha256:abcd"}
	b, err := s.Run(ctx, owner, spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Status(ctx, box.Personal{Account: 1, Host: "host-a"}, b.ID); err == nil {
		t.Fatal("personal access to workflow")
	}
	if _, err := s.Run(ctx, box.Workflow{Account: 2, RunID: run}, spec); err == nil {
		t.Fatal("foreign run")
	}
	var count, epochs int
	if err := d.Owner.QueryRow(ctx, "SELECT count(*),(SELECT count(*) FROM shell_sessions) FROM pod_bookings WHERE host='host-a'").Scan(&count, &epochs); err != nil || count != 1 || epochs != 0 {
		t.Fatalf("bookings %d personal epochs %d %v", count, epochs, err)
	}
	if _, err := s.Create(ctx, owner, spec); err != nil {
		t.Fatal(err)
	}
	if got, err := s.List(ctx, owner); err != nil || len(got) != 1 || got[0].Key != b {
		t.Fatalf("list: %+v %v", got, err)
	}
	if _, err := s.Status(ctx, box.Workflow{Account: 1, RunID: uuid.NewString()}, b.ID); err == nil {
		t.Fatal("unrelated run")
	}
	if _, err := s.Status(ctx, box.Workflow{Account: 1}, b.ID); err == nil {
		t.Fatal("missing run")
	}
	if err := s.ObserveHost(ctx, box.Personal{Account: 1, Host: "host-b"}, boxwire.Report{ID: b.ID, Generation: 1, Phase: "running"}); err == nil {
		t.Fatal("wrong host")
	}
	if err := s.Report(ctx, owner, b, "running", false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Attach(ctx, owner, b, ""); err == nil {
		t.Fatal("interactive workflow attach")
	}
	if _, err := s.Exec(ctx, box.Personal{Account: 1, Host: "host-a"}, b); err == nil {
		t.Fatal("personal exec")
	}
	term, err := s.Exec(ctx, owner, b)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(31 * 24 * time.Hour)
	s.Now = func() time.Time { return now }
	if err := s.Report(ctx, owner, b, "running", false, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Status(ctx, owner, b.ID); err != nil || got.Phase != "running" || got.Warned != nil {
		t.Fatalf("personal idle policy applied: %+v %v", got, err)
	}
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	code := 0
	if err := s.Detach(ctx, owner, b, term, &code); err != nil {
		t.Errorf("sweep detached workflow command: %v", err)
	}
	if err := s.Stop(ctx, owner, b); err != nil {
		t.Fatal(err)
	}
	creds := runcreds.Store{DB: d.Owner}
	container, _ := runner.ContainerName(b.ID, b.Generation)
	mint := runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{RunID: run}, Generation: 1, ContainerID: container, ImageDigest: "sha256:abcd"}
	if _, _, err := creds.Mint(ctx, mint); err == nil {
		t.Error("late workflow credential after stop")
	}
	if err := s.Report(ctx, owner, b, "stopped", false, "saved"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(31 * 24 * time.Hour)
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Status(ctx, owner, b.ID); err != nil || got.Reminder != nil {
		t.Fatal("personal reminder for run")
	}
	if err := s.Resume(ctx, owner, b); err != nil {
		t.Fatal(err)
	}
	if err := s.Report(ctx, owner, b, "running", false, ""); err == nil {
		t.Fatal("stale generation")
	}
	mint.Generation = 2
	if _, _, err := creds.Mint(ctx, mint); err == nil {
		t.Error("credential for stale container")
	}
	mint.ContainerID, _ = runner.ContainerName(b.ID, 2)
	if _, _, err := creds.Mint(ctx, mint); err != nil {
		t.Fatalf("valid resumed credential: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, "UPDATE workflow_runs SET status='canceled' WHERE id=$1", run); err != nil {
		t.Fatal(err)
	}
	if err := s.Report(ctx, owner, box.Key{ID: b.ID, Generation: 2}, "running", false, ""); err == nil {
		t.Error("late readiness after cancellation")
	}
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Status(ctx, owner, b.ID); err != nil || got.Generation != 2 || got.Phase != "stopping" {
		t.Fatalf("run ended: %+v %v", got, err)
	}
	if err := d.Owner.QueryRow(ctx, "SELECT count(*) FROM shell_sessions").Scan(&epochs); err != nil || epochs != 0 {
		t.Fatal("workflow re-admitted as personal")
	}
}
