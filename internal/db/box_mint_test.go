package db_test

import (
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"testing"
)

func TestBoxMint(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	dbtest.Reader(t, d, "host-a")
	var id string
	err := d.Owner.QueryRow(ctx, `WITH b AS (INSERT INTO boxes(account_id,owner_kind,request_id,image,created_by_host,phase)
 VALUES(1,'personal',gen_random_uuid(),'example.com/runtime@sha256:x','host-a','running') RETURNING id),
 p AS (INSERT INTO box_placements(box_id,account_id,host) SELECT id,1,'host-a' FROM b),
 c AS (INSERT INTO box_containers(box_id,account_id,host,container_id,generation,phase) SELECT id,1,'host-a','container',1,'running' FROM b)
 INSERT INTO shell_sessions(account_id,host,box_id,generation,image) SELECT 1,'host-a',id,1,'example.com/runtime@sha256:x' FROM b RETURNING id::text`).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	s := runcreds.Store{DB: d.Owner}
	r := runcreds.MintRequest{AccountID: 1, Host: "host-a", Owner: runcreds.Owner{ShellID: id}, ContainerID: "other", Generation: 2}
	if _, _, err = s.Mint(ctx, r); err == nil {
		t.Fatal("unbound mint")
	}
	r.ContainerID = "container"
	r.Generation = 1
	r.ImageDigest = "wrong"
	if _, _, err = s.Mint(ctx, r); err == nil {
		t.Fatal("other image")
	}
	r.ImageDigest = "sha256:x"
	if _, _, err = s.Mint(ctx, r); err != nil {
		t.Fatal(err)
	}
}
