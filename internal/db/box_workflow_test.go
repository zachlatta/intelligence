package db_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/dbtest"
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
	spec := box.Spec{Request: uuid.NewString(), Repo: "github.com/acme/app", Branch: "topic", Image: "image"}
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
	if err := d.Owner.QueryRow(ctx, "SELECT count(*),(SELECT count(*) FROM shell_sessions) FROM box_bookings WHERE host='host-a'").Scan(&count, &epochs); err != nil || count != 1 || epochs != 0 {
		t.Fatalf("bookings %d personal epochs %d %v", count, epochs, err)
	}
}
