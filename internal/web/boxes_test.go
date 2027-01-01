package web

import (
	"encoding/json"
	"github.com/google/uuid"
	"github.com/zachlatta/intelligence/internal/boxwire"
	"strings"
	"testing"
)

func TestBoxHostAccess(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	key := keyOf(t, h, "host-a")
	headers := hostJSON(key)
	path := "/api/boxes"
	post := func(want int) {
		t.Helper()
		rec := call(t, h, "POST", path, `{"request":"`+uuid.NewString()+`"}`, headers)
		if rec.Code != want {
			t.Fatalf("got %d wanted %d %s", rec.Code, want, rec.Body)
		}
	}
	post(403)
	read := func(want int) {
		t.Helper()
		data, _ := json.Marshal(map[string]string{"query": boxwire.ListQuery})
		hdr := hostJSON(key)
		hdr[boxwire.ReadHeader] = "1"
		rec := call(t, h, "POST", "/api/sql", string(data), hdr)
		if rec.Code != want {
			t.Fatalf("box read %d expected %d %s", rec.Code, want, rec.Body)
		}
	}
	read(403)
	openStream(t, h, "host-a")
	ownerExec(t, d, "UPDATE hosts SET lifecycle='ready',ephemeral=true,last_seen=now()")
	post(403)
	ownerExec(t, d, "UPDATE hosts SET ephemeral=false")
	headers[runTokenHeader] = "inside"
	post(403)
	delete(headers, runTokenHeader)
	post(409)
	publishTestImage(t, d, "sha256:"+strings.Repeat("a", 64))
	post(201)
	read(200)
	var recorded bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM audit_events a JOIN boxes b ON b.id::text=a.object_id
 WHERE a.action='box.create' AND a.actor_id='host-a' AND a.account_id=b.account_id AND a.object_type='box')`).Scan(&recorded); err != nil || !recorded {
		t.Fatal("missing host audit", err)
	}
}
