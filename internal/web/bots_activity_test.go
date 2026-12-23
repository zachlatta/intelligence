package web

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// TestBotStreamSendsTheRunningTurnsLiveActivity: while a turn runs, GET /api/bots/{id}/stream
// sends "activity": the reply its agent is writing (rendered, raw HTML as text) and what it is
// doing in plain words, with each line so far, again as they change; once the turn ends, an empty one.
func TestBotStreamSendsTheRunningTurnsLiveActivity(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	chief := seedBotPages(t, h)
	srv := serve(t, h)
	ctx := t.Context()

	_, r := openBotStream(t, srv, h.cookie, "/api/bots/chief/stream", "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	if n := len(log.of("activity")); n != 0 {
		t.Fatalf("activity before any turn runs: %d", n)
	}

	rep := wfReport()
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "bot-agent", WorkspaceID: "w-docs", Cwd: "/w/docs", Title: "Chief",
		Provider: "claude", Model: "claude-opus-5-5", Status: "running", CreatedAt: time.Now()})
	if ack := openStream(t, h, "host-1").call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	demo := &runPageDemo{Host: "host-1", reg: fleet.New(d.Owner), seq: map[string]int{}}
	if err := demo.add(ctx, "bot-agent", time.Now(),
		demoText("assistant_message", "An answer from an earlier turn."),
		demoTool("Read", "completed", map[string]any{"type": "read", "filePath": "MEMORY.md"}),
		demoTool("Bash", "completed", map[string]any{"type": "shell", "command": "intelligence sql 'SELECT 1'"}),
		demoTool("Bash", "running", map[string]any{"type": "shell", "command": "pdw search --priority self 'example launch'"}),
		demoText("assistant_message", "Looking at the **example** launch <b>now</b>")); err != nil {
		t.Fatal(err)
	}
	// the turn began after the earlier turn's answer (transcript_seq 1)
	var turnID string
	if err := d.Owner.QueryRow(ctx, `UPDATE bot_turns SET status = 'running', host = 'host-1', agent_id = 'bot-agent', transcript_seq = 1,
			started_at = now(), running_at = now()
		WHERE bot_id = $1 AND status = 'queued' RETURNING id::text`, chief.ID).Scan(&turnID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, fleet.NotifySQL, fleet.BotTopic(chief.ID)); err != nil {
		t.Fatal(err)
	}
	act := decodeFrame[botStreamActivity](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "activity" }))
	if act.TurnID != turnID || act.AgentID != "bot-agent" || act.Text != "Looking at the **example** launch <b>now</b>" ||
		!strings.Contains(act.HTML, "<strong>example</strong>") || strings.Contains(act.HTML, "<b>") {
		t.Fatalf("activity = %+v", act)
	}
	var labels []string
	for _, st := range act.Steps {
		labels = append(labels, st.Text+"/"+st.Status)
	}
	if got := strings.Join(labels, ", "); got != "Reading its notes/completed, Checking the database/completed, Searching your data/running" {
		t.Fatalf("steps = %s", got)
	}
	if act.Doing != "Writing its reply" {
		t.Fatalf("doing = %q", act.Doing)
	}

	// The reply grows: the stream sends it again.
	if err := demo.replace(ctx, "bot-agent", time.Now(), demoText("assistant_message", "Looking at the example launch now. Two items are due.")); err != nil {
		t.Fatal(err)
	}
	grown := decodeFrame[botStreamActivity](t, log.read(t, r, func(f sseFrame) bool {
		return f.Event == "activity" && strings.Contains(decodeFrame[botStreamActivity](t, f).Text, "Two items")
	}))
	if grown.TurnID != turnID {
		t.Fatalf("grown = %+v", grown)
	}

	// A step after it: those were words on the way, and say what it is doing. No command shows.
	if err := demo.add(ctx, "bot-agent", time.Now(), demoTool("Bash", "running", map[string]any{"type": "shell", "command": "intelligence sql 'SELECT secret'"}),
		demoTool("Bash", "running", map[string]any{"type": "shell", "command": "intelligence sql 'SELECT secret again'"})); err != nil {
		t.Fatal(err)
	}
	onTheWay := log.read(t, r, func(f sseFrame) bool {
		return f.Event == "activity" && len(decodeFrame[botStreamActivity](t, f).Steps) == 5
	})
	if a := decodeFrame[botStreamActivity](t, onTheWay); a.Text != "" || a.HTML != "" || a.Doing != "Looking at the example launch now. Two items are due." || !a.Steps[3].Said || a.Steps[4].Text != "Checking the database" {
		t.Fatalf("on the way = %+v", a)
	}
	if strings.Contains(onTheWay.Data, "secret") {
		t.Fatalf("a command is sent: %s", onTheWay.Data)
	}
	// A long answer stays while a last step runs.
	long := "Two items are due.\n\nThe first is the example launch review."
	if err := demo.add(ctx, "bot-agent", time.Now(), demoText("assistant_message", long), demoTool("Read", "running", map[string]any{"type": "read", "filePath": "MEMORY.md"})); err != nil {
		t.Fatal(err)
	}
	kept := decodeFrame[botStreamActivity](t, log.read(t, r, func(f sseFrame) bool {
		return f.Event == "activity" && decodeFrame[botStreamActivity](t, f).Doing == "Reading its notes"
	}))
	if kept.Text != long {
		t.Fatalf("kept = %+v", kept)
	}

	// The turn ends: its activity is cleared.
	if _, err := d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, turnID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, fleet.NotifySQL, fleet.BotTopic(chief.ID)); err != nil {
		t.Fatal(err)
	}
	done := decodeFrame[botStreamActivity](t, log.read(t, r, func(f sseFrame) bool {
		return f.Event == "activity" && decodeFrame[botStreamActivity](t, f).TurnID == ""
	}))
	if done.Text != "" || len(done.Steps) != 0 {
		t.Fatalf("after the turn = %+v", done)
	}
}
