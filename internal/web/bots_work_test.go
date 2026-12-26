package web

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const secretThought = "First the example dates.\n\nPrivate middle of the thought, with `rm -rf /example` in it."

// botWorkDemo is chief with one turn at work on host-1 from entry 1 of bot-agent's transcript, and the
// means to add to that. Entry 0's turn came before it.
func botWorkDemo(t *testing.T) (h *testServer, turn string, add func(items ...string), exec func(sql string, args ...any), botID string) {
	t.Helper()
	d := dbtest.New(t)
	h = newServer(t, d, d.Owner, "v")
	chief := seedBotPages(t, h)
	rep := wfReport()
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "bot-agent", WorkspaceID: "w-docs", Cwd: "/w/docs", Title: "Chief",
		Provider: "claude", Model: "claude-opus-5-5", Status: "running", CreatedAt: time.Now()})
	if ack := openStream(t, h, "host-1").call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	demo := &runPageDemo{Host: "host-1", Reg: fleet.New(d.Owner), Seq: map[string]int{}}
	add = func(items ...string) {
		t.Helper()
		if err := demo.Add(t.Context(), "bot-agent", time.Now(), items...); err != nil {
			t.Fatal(err)
		}
	}
	exec = func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	add(shellCall("completed", "git status")) // an earlier turn's
	if err := d.Owner.QueryRow(t.Context(), `UPDATE bot_turns SET status = 'running', host = 'host-1', agent_id = 'bot-agent', transcript_seq = 1,
			started_at = now(), running_at = now()
		WHERE bot_id = $1 AND status = 'queued' RETURNING id::text`, chief.ID).Scan(&turn); err != nil {
		t.Fatal(err)
	}
	return h, turn, add, exec, chief.ID
}

func shellCall(status, command string) string {
	return demoTool("Bash", status, map[string]any{"type": "shell", "command": command, "output": "private output"})
}

func editCall(path string) string {
	return demoTool("Edit", "completed", map[string]any{"type": "edit", "filePath": path, "unifiedDiff": "-private old\n+private new"})
}

// botFrames is every frame of one answer of chief's stream, up to its ready.
func botFrames(t *testing.T, h *testServer, path string) *runStreamLog {
	t.Helper()
	_, r := openBotStream(t, serve(t, h), h.cookie, path, "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	return &log
}

func stepLines(steps []botStreamStep) string {
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		line := s.Text
		if s.Thinking {
			line = "(" + line + ")"
		}
		if s.N > 1 {
			line += fmt.Sprintf(" x%d", s.N)
		}
		out = append(out, line)
	}
	return strings.Join(out, ", ")
}

// TestBotStreamActivityHasThinking: a thought is a line of the live activity that says only how it begins; it is
// neither the reply being written nor what the bot is said to do. Calls alike in a row are one line that says
// which they are.
func TestBotStreamActivityHasThinking(t *testing.T) {
	t.Parallel()
	h, turn, add, _, _ := botWorkDemo(t)
	add(demoText("reasoning", secretThought), shellCall("completed", "git status"), shellCall("completed", "git log"), demoText("reasoning", "  "),
		demoText("reasoning", "**Planning the change**\n\nMore of it."))
	log := botFrames(t, h, "/api/bots/chief/stream")
	frame := log.of("activity")[0]
	act := decodeFrame[botStreamActivity](t, frame)
	if got := stepLines(act.Steps); got != "(First the example dates.), Checking the code x2, (Planning the change)" {
		t.Fatalf("steps = %s", got)
	}
	if act.TurnID != turn || act.Text != "" || act.HTML != "" || act.Doing != "Checking the code" || act.Earlier {
		t.Fatalf("activity = %+v", act)
	}
	calls, last := act.Steps[1], act.Steps[2]
	if calls.Seq != 3 || calls.End != 4 || last.Status != "running" || act.Steps[0].Status != "" {
		t.Fatalf("steps = %+v", act.Steps)
	}
	if strings.Contains(frame.Data, "rivate") {
		t.Fatalf("the activity has more than how a step is called: %s", frame.Data)
	}

	// words that follow are the reply, never the thought
	add(demoText("assistant_message", "All is well."))
	act = decodeFrame[botStreamActivity](t, botFrames(t, h, "/api/bots/chief/stream").of("activity")[0])
	if act.Text != "All is well." || act.Doing != "Writing its reply" || act.Steps[2].Status != "" {
		t.Fatalf("while it writes = %+v", act)
	}

	// of a long turn it has the last lines, and says there are more
	for i := range 8 {
		add(shellCall("completed", "git status"), editCall(fmt.Sprintf("docs/%d.md", i)))
	}
	act = decodeFrame[botStreamActivity](t, botFrames(t, h, "/api/bots/chief/stream").of("activity")[0])
	if len(act.Steps) != botActivitySteps || !act.Earlier {
		t.Fatalf("a long turn has %d lines, earlier %v", len(act.Steps), act.Earlier)
	}
}

// TestBotStreamTurnWork: a finished turn says what it came to in numbers, from its own entries alone, and
// ?work= answers with its lines.
func TestBotStreamTurnWork(t *testing.T) {
	t.Parallel()
	h, turn, add, exec, botID := botWorkDemo(t)
	add(demoText("reasoning", secretThought),
		demoTool("Read", "completed", map[string]any{"type": "read", "filePath": "docs/a.md", "content": "private content"}),
		editCall("docs/a.md"), editCall("docs/b.md"), editCall("docs/a.md"),
		shellCall("completed", "go test ./..."), shellCall("completed", "git status"), shellCall("failed", "git push"),
		demoTool("Grep", "completed", map[string]any{"type": "search", "query": "example"}),
		demoTool("ToolSearch", "completed", map[string]any{"type": "unknown"}),
		demoTool("Notice", "completed", map[string]any{"type": "plain_text", "text": "the harness's own"}),
		demoTool("mcp__example__look", "completed", map[string]any{"type": "unknown"}),
		demoText("assistant_message", "All done."))
	turnOf := func() botStreamTurn {
		t.Helper()
		for _, x := range decodeFrame[botStreamTurns](t, botFrames(t, h, "/api/bots/chief/stream").of("turns")[0]).Turns {
			if x.ID == turn {
				return x
			}
		}
		t.Fatal("no such turn")
		return botStreamTurn{}
	}
	if w := turnOf().Work; w != nil {
		t.Fatalf("work while it runs = %+v", w)
	}
	exec(`UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, turn)
	// the next turn of the same agent began after it: what that does is its own
	exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, agent_id, transcript_seq, created_at, started_at, finished_at)
		SELECT account_id, bot_id, thread_id, kind, 'succeeded', host, agent_id, 14, now(), now(), now() FROM bot_turns WHERE id = $1`, turn)
	add(shellCall("completed", "git status"), editCall("docs/c.md"))
	want := botStreamWork{Files: 2, Commands: 3, Reads: 1, Searches: 1, Other: 1, Thoughts: 1}
	if w := turnOf().Work; w == nil || *w != want {
		t.Fatalf("work = %+v, want %+v", w, want)
	}

	log := botFrames(t, h, "/api/bots/chief/stream?work="+turn)
	if len(log.of("bot"))+len(log.of("message")) != 0 {
		t.Fatal("?work= sent the chat too")
	}
	did := decodeFrame[botStreamDid](t, log.of("work")[0])
	if got := stepLines(did.Steps); got != "(First the example dates.), Reading a file, Changing a file x3, Running tests, Checking the code x2, Looking through files, Using a tool" {
		t.Fatalf("lines = %s", got)
	}
	if did.TurnID != turn || did.Earlier || strings.Contains(log.of("work")[0].Data, "rivate") {
		t.Fatalf("work = %s", log.of("work")[0].Data)
	}

	// one stopped before its agent did anything began at the same entry as the turn after it, and did none of that
	exec(`UPDATE bot_turns SET transcript_seq = 14, started_at = now() - interval '1 minute' WHERE id = $1`, turn)
	if w := turnOf().Work; w != nil {
		t.Fatalf("a turn that did nothing has the next one's work: %+v", w)
	}
	if did := decodeFrame[botStreamDid](t, botFrames(t, h, "/api/bots/chief/stream?work="+turn).of("work")[0]); len(did.Steps) != 0 {
		t.Fatalf("a turn that did nothing has the next one's lines: %s", stepLines(did.Steps))
	}

	srv := serve(t, h)
	status := func(path string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(context.WithoutCancel(t.Context()), http.MethodGet, srv.URL+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(h.cookie)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if cc := res.Header.Get("Cache-Control"); cc != "private, no-store" {
			t.Errorf("%s: status %d, Cache-Control = %q, want private, no-store", path, res.StatusCode, cc)
		}
		return res.StatusCode
	}
	got := []int{status("/api/bots/chief/stream?work=" + turn), status("/api/bots/chief/stream?work=nonsense"), status("/api/bots/chief/stream?work=" + botID)}
	if !reflect.DeepEqual(got, []int{http.StatusOK, http.StatusBadRequest, http.StatusNotFound}) {
		t.Fatalf("a turn, then two that are none = %v", got)
	}
}
