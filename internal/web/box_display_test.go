package web

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/zachlatta/intelligence/internal/boxwire"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

func openBoxDisplay(t *testing.T, ctx context.Context, action, body string) (*websocket.Conn, *websocket.Conn, dbtest.DB, string) {
	t.Helper()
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
	t.Cleanup(srv.Close)
	rec := call(t, h, "POST", "/api/boxes/"+id+"/"+action, body, hostJSON(caller))
	var ticket boxwire.Ticket
	if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &ticket) != nil || ticket.Token == "" {
		t.Fatalf("attach status %d", rec.Code)
	}
	dial := func(key, token string, want bool) *websocket.Conn {
		t.Helper()
		c, err := boxwire.Dial(ctx, srv.URL, key, token, nil)
		if (err == nil) != want {
			t.Fatalf("want dial %v: %v", want, err)
		}
		return c
	}
	dial(target, ticket.Token, false)
	client := dial(caller, ticket.Token, true)
	t.Cleanup(func() { client.CloseNow() })
	dial(caller, ticket.Token, false)
	f, err := b.ReadFrame(ctx)
	if err != nil || f.Box == nil || f.Box.Terminal.ID != ticket.Terminal {
		t.Fatalf("missing control %v", err)
	}
	host := dial(target, f.Box.Token, true)
	t.Cleanup(func() { host.CloseNow() })
	return client, host, d, ticket.Terminal
}

func TestBoxDisplay(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, host, _, _ := openBoxDisplay(t, ctx, "attach", `{"generation":1}`)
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

func TestBoxDisplaySlowReader(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	client, host, _, _ := openBoxDisplay(t, ctx, "exec", `{"generation":1,"args":["cat","big"]}`)
	// As in the host, keep reading input (and answering control frames) during output.
	go func() {
		for {
			if _, err := boxwire.Receive(ctx, host, false); err != nil {
				return
			}
		}
	}()
	const total = 20 << 20
	go func() {
		p := boxwire.Frame(boxwire.Output, make([]byte, boxwire.Max))
		for sent := 0; sent < total; sent += boxwire.Max {
			if boxwire.Send(ctx, host, p) != nil {
				return
			}
		}
		_ = boxwire.Send(ctx, host, boxwire.Number(boxwire.Exit, 7))
	}()
	// At 250 kB/s a multi-megabyte TCP buffer can hide progress for an entire
	// write deadline. Keep draining over eight real heartbeat periods.
	start := time.Now()
	for got := 0; ; {
		p, err := boxwire.Receive(ctx, client, true)
		if err != nil {
			t.Fatalf("lost exit after %d/%d bytes: %v", got, total, err)
		}
		if p[1] == boxwire.Exit {
			if got != total || boxwire.Code(p) != 7 {
				t.Fatalf("bytes %d, exit %d", got, boxwire.Code(p))
			}
			return
		}
		if p[1] != boxwire.Output {
			t.Fatalf("unexpected frame %d", p[1])
		}
		got += len(p) - 2
		time.Sleep(time.Duration(got)*time.Second/250000 - time.Since(start))
	}
}

func TestBoxDisplayDeadPeer(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	_, host, d, term := openBoxDisplay(t, ctx, "attach", `{"generation":1}`)
	// Leave the client completely unread. The listening host should see a
	// disconnect and the shell should remain available for a new display.
	if _, err := boxwire.Receive(ctx, host, false); err == nil || ctx.Err() != nil {
		t.Fatalf("dead peer did not disconnect: %v", err)
	}
	for {
		var phase, state string
		err := d.Owner.QueryRow(ctx, "SELECT b.phase,t.state FROM boxes b JOIN box_terminals t ON b.id=t.box_id WHERE t.id=$1", term).Scan(&phase, &state)
		if err != nil {
			t.Fatal(err)
		}
		if phase != "running" {
			t.Fatalf("lost box: %s", phase)
		}
		if state == "detached" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
