package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/zachlatta/intelligence/internal/boxwire"
)

func TestBoxDisplay(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	caller := keyOf(t, h, "host-a")
	target := keyOf(t, h, "host-b")
	openStream(t, h, "host-a")
	b := openStream(t, h, "host-b")
	ownerExec(t, d, "UPDATE hosts SET runtime='container',lifecycle='ready',last_seen=now()")
	id := uuid.NewString()
	ownerExec(t, d, `INSERT INTO boxes(id,account_id,owner_kind,request_id,phase,created_by_host,image)
 SELECT $1,account_id,'personal',gen_random_uuid(),'running','host-a','image' FROM host_keys WHERE host='host-a'`, id)
	ownerExec(t, d, `INSERT INTO box_placements(box_id,account_id,host,placed_at) SELECT id,account_id,'host-b',now() FROM boxes`)
	ownerExec(t, d, `INSERT INTO shell_sessions(box_id,generation,host,account_id,image) SELECT id,generation,'host-b',account_id,image FROM boxes`)
	srv := httptest.NewServer(h)
	defer srv.Close()
	rec := call(t, h, "POST", "/api/boxes/"+id+"/attach", `{"generation":1}`, hostJSON(caller))
	var ticket boxwire.Ticket
	if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &ticket) != nil || ticket.Token == "" {
		t.Fatalf("attach status %d", rec.Code)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dial := func(key, token string, want bool) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, srv.URL+boxwire.DisplayPath, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + key}, boxwire.TicketHeader: {token}}})
		if (err == nil) != want {
			t.Fatalf("want dial %v: %v", want, err)
		}
		return c
	}
	dial(target, ticket.Token, false)
	client := dial(caller, ticket.Token, true)
	defer client.CloseNow()
	dial(caller, ticket.Token, false)
	f, err := b.ReadFrame(ctx)
	if err != nil || f.Box == nil || f.Box.Terminal.ID != ticket.Terminal {
		t.Fatalf("missing control %v", err)
	}
	host := dial(target, f.Box.Token, true)
	defer host.CloseNow()
	check := func(from, to *websocket.Conn, p []byte) {
		t.Helper()
		if err := from.Write(ctx, websocket.MessageBinary, p); err != nil {
			t.Fatal(err)
		}
		typ, got, err := to.Read(ctx)
		if err != nil || typ != websocket.MessageBinary || string(got) != string(p) {
			t.Fatalf("frame mismatch %v", err)
		}
	}
	check(client, host, boxwire.Frame(boxwire.Input, []byte("hi")))
	check(host, client, boxwire.Frame(boxwire.Output, []byte("ok")))
	check(host, client, boxwire.Number(boxwire.Exit, 7))
}
