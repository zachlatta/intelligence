package db_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zachlatta/intelligence/internal/box"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runcreds"
)

func TestBoxRecoveryAndRollback(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	now := time.Now()
	dbtest.Reader(t, d, "host-a")
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts(name,last_seen,stream_id,online_since,runtime,pool,arch,cpus,mem_total,disk_of,disk_total,disk_free,docker_version,capacity_at,box_ready_at)
 VALUES('host-a',$1,gen_random_uuid(),$1::timestamptz-interval '1 hour','container','default','amd64',16,64000000000,'docker',120000000000,110000000000,'27',$1,$1)`, now); err != nil {
		t.Fatal(err)
	}
	s := box.Store{DB: d.Owner, Now: func() time.Time { return now }}
	actor := box.Actor{Account: 1, Host: "host-a"}
	b, err := s.Create(ctx, actor, box.Spec{Request: uuid.NewString(), Image: "example.com/runtime@sha256:x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Report(ctx, actor, b.Key, "running", false, ""); err != nil {
		t.Fatal(err)
	}
	var epoch, container string
	if err := d.Owner.QueryRow(ctx, `SELECT e.id::text,c.container_id FROM shell_sessions e JOIN box_containers c ON e.box_id=c.box_id WHERE e.box_id=$1`, b.ID).Scan(&epoch, &container); err != nil {
		t.Fatal(err)
	}
	tokens := runcreds.Store{DB: d.Owner}
	req := runcreds.MintRequest{AccountID: 1, Host: actor.Host, Owner: runcreds.Owner{ShellID: epoch}, ContainerID: container, Generation: b.Generation, ImageDigest: "sha256:x"}
	token, _, err := tokens.Mint(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	binding := runcreds.Binding{Host: req.Host, ContainerID: container}
	if _, _, err := tokens.MintGateway(ctx, token.Reveal(), binding, runcreds.GatewaySpec{Providers: []string{"claude"}, Routes: []string{"git"}}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(23 * time.Hour)
	if err := s.Report(ctx, actor, b.Key, "running", false, ""); err != nil {
		t.Fatal(err)
	}
	current, err := s.Status(ctx, actor, b.ID)
	if err != nil || current.Warned == nil {
		t.Fatal("missing idle warning")
	}
	now = now.Add(2 * time.Hour)
	// Hold the box lock in the attach transaction until a simultaneous
	// idle probe is waiting behind it.
	if _, err := d.Owner.Exec(ctx, `CREATE FUNCTION hold_attach() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock(9876); RETURN NEW; END; $$;
 CREATE TRIGGER hold_attach BEFORE INSERT ON box_terminals FOR EACH ROW EXECUTE FUNCTION hold_attach()`); err != nil {
		t.Fatal(err)
	}
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(9876)"); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 2)
	go func() { _, err := s.Attach(ctx, actor, b.Key, ""); result <- err }()
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		var waits bool
		if err := tx.QueryRow(check, "SELECT EXISTS(SELECT FROM pg_locks WHERE locktype='advisory' AND objid=9876 AND NOT granted)").Scan(&waits); err != nil {
			t.Fatal(err)
		}
		if waits {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	go func() { result <- s.Report(ctx, actor, b.Key, "running", false, "") }()
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
	current, err = s.Status(ctx, actor, b.ID)
	if err != nil || current.Phase != "running" || current.Warned != nil {
		t.Fatal("idle stop overrode attach")
	}
	if _, err = d.Owner.Exec(ctx, "UPDATE hosts SET lifecycle='lost'"); err != nil {
		t.Fatal(err)
	}
	if err = s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = tokens.Authenticate(ctx, token.Reveal(), binding); err == nil {
		t.Fatal("root survived confirmed loss")
	}
	if _, _, err = tokens.Mint(ctx, req); err == nil {
		t.Fatal("mint after loss")
	}
	// Rehearse the former server's shell insert on the expanded schema.
	var legacy string
	if err = d.Owner.QueryRow(ctx, `INSERT INTO shell_sessions(account_id,host,repo_url,image) VALUES(1,'host-a','','image') RETURNING id::text`).Scan(&legacy); err != nil {
		t.Fatal(err)
	}
	req.Owner.ShellID = legacy
	req.ContainerID = "legacy"
	req.Generation = 0
	req.ImageDigest = ""
	if _, _, err = tokens.Mint(ctx, req); err != nil {
		t.Fatalf("rollback mint: %v", err)
	}
	if _, err = d.Owner.Exec(ctx, `UPDATE shell_sessions SET ended_at=now(),end_reason='exit' WHERE id=$1`, legacy); err != nil {
		t.Fatal(err)
	}
}
