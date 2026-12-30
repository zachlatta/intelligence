package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/runner/netfw"
)

// The real CLI runs a different command in each container. Hold the model's
// answer until that command is visible through the database.
func TestBotTranscriptOnDocker(t *testing.T) {
	t.Parallel()
	image, fence := requireGateDocker(t)
	bin, _ := botDockerTools(t, fence)
	done := map[string]chan struct{}{"pear": make(chan struct{}), "plum": make(chan struct{})}
	at, _ := publishGateway(t, image, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v1/messages") {
			_, _ = io.WriteString(w, `{"input_tokens":100}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		fruit := "pear"
		if strings.Contains(string(b), "Pick plum") {
			fruit = "plum"
		}
		stop, block, delta := "tool_use", map[string]any{"type": "tool_use", "name": "Bash", "id": "toolu_" + fruit, "input": map[string]any{}}, map[string]any{"type": "input_json_delta", "partial_json": `{"command":"echo ` + fruit + `"}`}
		if strings.Contains(string(b), "toolu_"+fruit) {
			select {
			case <-done[fruit]:
			case <-r.Context().Done():
				return
			case <-time.After(time.Minute):
				return
			}
			stop, block, delta = "end_turn", map[string]any{"type": "text", "text": ""}, map[string]any{"type": "text_delta", "text": "Picked " + fruit + "."}
		}
		claudeStreams(w, stop, block, delta)
	}))
	g := newV2RigWith(t, func(c *runner.HostConfig, _ string) {
		c.GatewayURL = "http://" + at.String()
		c.Policy = netfw.Policy{Gateway: []netfw.Endpoint{{Prefix: netip.PrefixFrom(at.Addr(), at.Addr().BitLen()), Ports: []uint16{at.Port()}}}}
		c.Engine, c.Network, c.Binary = runner.Docker{}, fence, bin
	})
	g.w.BotsDir = t.TempDir()
	_, digest, _ := strings.Cut(image, "@")
	publishTestImage(t, g.d, digest)
	needsExec(t, g.d, "UPDATE runtime_images SET image=split_part($1,'@',1),image_ref=$1 WHERE digest=$2", image, digest)
	g.transcriptBot()
	var first string
	for _, fruit := range []string{"pear", "plum"} {
		turn, agent := g.askOrchard("Pick " + fruit)
		t.Cleanup(func() { _, _ = g.m.Remove(context.Background(), turn, false) })
		if first != "" && !needsValue[bool](t, g.d, `SELECT b.reused_agent AND b.lane_id=a.lane_id FROM bot_turns a,bot_turns b WHERE a.id=$1 AND b.id=$2`, first, turn) {
			t.Fatal("no session reuse")
		}
		const content = `SELECT coalesce(string_agg(item::text,' ' ORDER BY seq_start),'') FROM transcript_entries WHERE host='host-a' AND agent_id=$1`
		for deadline := time.Now().Add(30 * time.Second); ; {
			if strings.Contains(needsValue[string](t, g.d, content, agent), "echo "+fruit) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("missing live command for %s", fruit)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if st, _, _ := g.botTurnRow(turn); st != bot.TurnRunning {
			t.Fatal(st)
		}
		close(done[fruit])
		if st := g.waitTurn(turn); st != bot.TurnSucceeded {
			t.Fatal(st)
		}
		g.botDeliver()
		got := needsValue[string](t, g.d, content, agent)
		other := map[string]string{"pear": "plum", "plum": "pear"}[fruit]
		if !strings.Contains(got, "Pick "+fruit) || !strings.Contains(got, "echo "+fruit) || !strings.Contains(got, "Picked "+fruit+".") || strings.Contains(got, other) {
			t.Fatalf("wrong entries for %s (bytes %d)", fruit, len(got))
		}
		if first != "" && !needsValue[bool](t, g.d, `SELECT a.session_id<>'' AND b.session_id=a.session_id AND a.agent_id<>b.agent_id FROM bot_turns a,bot_turns b WHERE a.id=$1 AND b.id=$2`, first, turn) {
			t.Fatal("not the same session with separate agents")
		}
		first = turn
	}
}

// claudeStreams is a Claude model's answer of one content block, as its API streams it.
func claudeStreams(w http.ResponseWriter, stop string, block, delta map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(kind string, data map[string]any) {
		data["type"] = kind
		raw, _ := json.Marshal(data)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, raw)
	}
	send("message_start", map[string]any{"message": map[string]any{"type": "message", "id": fmt.Sprint("msg_", time.Now().UnixNano()), "role": "assistant", "model": "claude-opus-5-5", "content": []any{}, "usage": map[string]int{"input_tokens": 100, "output_tokens": 1}}})
	send("content_block_start", map[string]any{"index": 0, "content_block": block})
	send("content_block_delta", map[string]any{"index": 0, "delta": delta})
	send("content_block_stop", map[string]any{"index": 0})
	send("message_delta", map[string]any{"delta": map[string]string{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 10}})
	send("message_stop", map[string]any{})
}
