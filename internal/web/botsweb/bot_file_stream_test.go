package botsweb

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

func TestWarmBotFileDelivery(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	srv := serve(t, h)
	var size atomic.Int64
	link := &hostclient.Link{Server: srv.URL, Host: "host-1", Token: webtest.KeyOf(t, h, "host-1"), HTTP: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &countedBotConn{Conn: c, bytes: &size}, nil
	}}}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	done := make(chan struct{})
	go func() { defer close(done); link.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-link.Connected():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE hosts SET bot_turns_allowed=true WHERE name='host-1'`); err != nil {
		t.Fatal(err)
	}
	a := hostclient.BotTurnStartArgs{BotID: "11111111-1111-4111-8111-111111111111", TurnID: "22222222-2222-4222-8222-222222222222", Provider: "example", Prompt: "Continue", ReuseAgentID: "warm"}
	a.Files = []hostclient.BotFile{
		{Path: "state/large.md", Content: strings.Repeat("a", 200000)},
		{Path: "state/other.md", Content: strings.Repeat("b", 200000)},
	}
	reg := fleet.New(d.Owner)
	for i := range 4 {
		if i == 2 {
			a.Files[0].Content = strings.Repeat("c", 200000)
		}
		if i == 3 {
			a.Files = a.Files[:1]
		}
		args, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		size.Store(0)
		c, err := reg.Enqueue(ctx, link.Host, hostclient.BotTurnStartKind, args, time.Minute, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		var got hostclient.Command
		select {
		case got = <-link.Commands():
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		n := size.Load()
		switch i {
		case 0:
			if n < 400000 {
				t.Fatalf("first send: %d bytes", n)
			}
		case 1, 3:
			if n > 4096 {
				t.Fatalf("unchanged files sent again: %d bytes", n)
			}
		case 2:
			if n < 200000 || n > 204096 {
				t.Fatalf("one changed file: %d bytes", n)
			}
		}
		if got.ID != c.ID {
			t.Fatal("wrong command")
		}
		var actual hostclient.BotTurnStartArgs
		if err := json.Unmarshal(got.Args, &actual); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(actual.Files, a.Files) {
			t.Fatal("file mismatch")
		}
	}
}

type countedBotConn struct {
	net.Conn
	bytes *atomic.Int64
}

func (c *countedBotConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.bytes.Add(int64(n))
	return n, err
}

// A client without the subprotocol always receives the original arguments.
func TestWarmBotOlderHost(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := openStream(t, h, "host-1")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE hosts SET bot_turns_allowed=true WHERE name='host-1'`); err != nil {
		t.Fatal(err)
	}
	a := hostclient.BotTurnStartArgs{BotID: "11111111-1111-4111-8111-111111111111", TurnID: "22222222-2222-4222-8222-222222222222", Provider: "example", Prompt: "Continue", ReuseAgentID: "warm",
		Files: []hostclient.BotFile{{Path: "state/large.md", Content: strings.Repeat("a", 2000)}}}
	args, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := fleet.New(d.Owner).Enqueue(t.Context(), "host-1", hostclient.BotTurnStartKind, args, time.Minute, time.Now()); err != nil {
			t.Fatal(err)
		}
		var actual hostclient.BotTurnStartArgs
		if err := json.Unmarshal(b.Command().Args, &actual); err != nil || !slices.Equal(actual.Files, a.Files) {
			t.Fatalf("legacy delivery: %v", err)
		}
	}
}
