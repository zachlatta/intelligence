package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func fileStart(t *testing.T, text string) Command {
	t.Helper()
	args, err := json.Marshal(BotTurnStartArgs{BotID: "11111111-1111-4111-8111-111111111111", TurnID: "22222222-2222-4222-8222-222222222222",
		Provider: "example", Prompt: "Continue", ReuseAgentID: "warm", Files: []BotFile{{Path: "state/test.md", Content: text}}})
	if err != nil {
		t.Fatal(err)
	}
	return Command{Kind: BotTurnStartKind, Args: args}
}

func TestBotFileStream(t *testing.T) {
	t.Parallel()
	var sender, receiver BotFileStream
	text := strings.Repeat("check <this> & that\n", 1000)
	transfer := func(content string, full bool) Command {
		t.Helper()
		cmd := fileStart(t, content)
		f, err := sender.Pack(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(f.Command.Args, []byte("\"content\"")) != full {
			t.Fatalf("full=%v: sent %d bytes", full, len(f.Command.Args))
		}
		return *f.Command
	}
	restore := func(content string, full bool) []BotFile {
		t.Helper()
		c := transfer(content, full)
		if err := receiver.restore(&c); err != nil {
			t.Fatal(err)
		}
		var got BotTurnStartArgs
		if json.Unmarshal(c.Args, &got) != nil || len(got.Files) != 1 || got.Files[0].Content != content {
			t.Fatal("files changed")
		}
		return got.Files
	}
	restore(text, true)
	// Host disk loss and edits cannot affect the immutable copy.
	dir := t.TempDir()
	for range 2 {
		if err := materializeBotFiles(dir, restore(text, false), nil); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "state/test.md"))
		if err != nil || string(b) != text {
			t.Fatal("file not restored")
		}
		if err := writeBotFile(dir, "state/test.md", "edited"); err != nil {
			t.Fatal(err)
		}
	}
	for key := range receiver.entries {
		receiver.entries[key] = json.RawMessage("{}")
	}
	c := transfer(text, false)
	if err := receiver.restore(&c); err == nil {
		t.Fatal("accepted corrupt copy")
	}
	receiver = BotFileStream{}
	if err := receiver.restore(&c); err == nil {
		t.Fatal("accepted missing copy")
	}
	sender = BotFileStream{}
	restore(text, true)
	// The oldest file must leave both bounded dictionaries together.
	for i := range 2 * BotMaxFiles {
		restore(strings.Repeat("x", 128)+strconv.Itoa(i), true)
	}
	restore(text, true)
}

func TestBotFileStreamOldServer(t *testing.T) {
	t.Parallel()
	srv := newStreamServer(t)
	l, _ := link(t, srv)
	connected(t, l)
	cmd := fileStart(t, strings.Repeat("old", 100))
	srv.push(Frame{Type: CommandFrame, Command: &cmd})
	select {
	case got := <-l.Commands():
		if !bytes.Equal(got.Args, cmd.Args) {
			t.Fatal("ordinary command changed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no command from older server")
	}
}

// A receiver missing a referenced file must never run a partial command.
// Its replacement connection gets full content on replay.
func TestBotFileStreamReconnect(t *testing.T) {
	t.Parallel()
	cmd := fileStart(t, strings.Repeat("repeat", 500))
	var connections atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{BotFilesProtocol}})
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		if err := WriteFrame(ctx, c, Frame{Type: HelloFrame, Hello: &Hello{}}); err != nil {
			return
		}
		var files BotFileStream
		if connections.Add(1) == 1 {
			// The sender mistakenly believes this literal reached the host.
			if _, err := files.Pack(cmd); err != nil {
				t.Error(err)
				return
			}
		}
		f, err := files.Pack(cmd)
		if err != nil {
			t.Error(err)
			return
		}
		if err := WriteFrame(ctx, c, f); err != nil {
			return
		}
		_, _, _ = c.Read(ctx)
	}))
	defer server.Close()
	l := &Link{Server: server.URL, Host: "host", RetryEvery: time.Millisecond}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); l.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case c := <-l.Commands():
		if connections.Load() != 2 || !bytes.Contains(c.Args, []byte(strings.Repeat("repeat", 500))) {
			t.Fatal("ran without replaying full files")
		}
	case <-ctx.Done():
		t.Fatal("no replay")
	}
}
