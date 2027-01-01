package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

func TestBoxPhone(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	daemon := paseotest.New(t, "test")
	daemon.SetAgents(paseotest.Agent("worker", "workspace", "running"))
	daemon.SetTimeline("worker", "e1", paseotest.Entry(1, 1, paseotest.Message("assistant_message", "previous")))
	phone := &phoneServer{name: "host-a", allowed: func(context.Context, string) bool { return false }}
	srv := httptest.NewServer(phone)
	defer srv.Close()
	target := paseo.Target{URL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws", ClientID: "phone"}
	if client, err := paseo.Dial(ctx, target); err == nil {
		client.Close()
		t.Fatal("unpaired client")
	}
	phone.allowed = func(context.Context, string) bool { return true }
	phone.sources = func() map[string]phoneSource {
		return map[string]phoneSource{"box-1": func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: daemon.URL(), ClientID: "box", Token: "test"})
		}}
	}
	c, err := paseo.Dial(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	agents, err := c.Agents(ctx)
	if err != nil || len(agents) != 1 || agents[0].ID != "box-1/worker" {
		t.Fatalf("agents %v %v", len(agents), err)
	}
	id := agents[0].ID
	if _, err = c.Timeline(ctx, id, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = c.SubscribeTimelines(ctx, []string{id}); err != nil {
		t.Fatal(err)
	}
	daemon.Stream("worker", 1, map[string]any{"type": "assistant_message", "text": "working"})
	select {
	case e := <-c.TimelineStreamEvents():
		if e.AgentID != id {
			t.Error("wrong agent")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if browser, _, err := websocket.Dial(ctx, target.URL, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"https://example.org"}}}); err == nil {
		browser.CloseNow()
		t.Fatal("browser origin accepted")
	}
	conn, _, err := websocket.Dial(ctx, target.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	for _, p := range []string{`{"type":"hello","protocolVersion":1}`, `{"type":"session","message":{"type":"send_agent_message_request","requestId":"test"}}`,
		`{"type":"session","message":{"type":"create_terminal_request","requestId":"test"}}`,
		`{"type":"session","message":{"type":"read_file_request","requestId":"test"}}`,
		`{"type":"session","message":{"type":"write_file_request","requestId":"test"}}`,
		`{"type":"session","message":{"type":"agent_permission_response","requestId":"test"}}`,
		`{"type":"session","message":{"type":"cancel_agent_request","requestId":"test"}}`} {
		if err := conn.Write(ctx, websocket.MessageText, []byte(p)); err != nil {
			t.Fatal(err)
		}
		_, data, err := conn.Read(ctx)
		if err != nil || !json.Valid(data) || strings.Contains(p, "session") && !strings.Contains(string(data), "rpc_error") {
			t.Fatal("unsafe RPC reply")
		}
	}
}

func TestBoxPhonePaseoClient(t *testing.T) {
	t.Parallel()
	cli, err := exec.LookPath("paseo")
	if err != nil {
		t.Skip("requires installed Paseo CLI and client")
	}
	cli, err = filepath.EvalSymlinks(cli)
	if err != nil {
		t.Fatal(err)
	}
	daemon := paseotest.New(t, "test")
	daemon.SetAgents(paseotest.Agent("worker", "workspace", "running"), paseotest.Agent("closed", "other", "closed"))
	daemon.SetTimeline("worker", "e1", paseotest.Entry(1, 1, paseotest.Message("assistant_message", "previous")))
	phone := &phoneServer{name: "host-a", allowed: func(context.Context, string) bool { return true }, sources: func() map[string]phoneSource {
		return map[string]phoneSource{"box-1": func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: daemon.URL(), ClientID: "viewer", Token: "test"})
		}}
	}}
	srv := httptest.NewServer(phone)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for seq := 1; ; seq++ {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				daemon.Stream("worker", seq, map[string]any{"type": "assistant_message", "text": "working"})
			}
		}
	}()
	cmd := exec.CommandContext(ctx, "node", "testdata/box-phone.mjs", cli, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Paseo client: %v\n%s", err, out)
	}
}
