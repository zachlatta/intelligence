package web

import (
	"slices"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// How long a normal answer takes on a quiet host, on the real clock and over the whole path: a fake Paseo daemon, a
// real host client (its report, then its transcript sync) on a real stream to a test HTTP server, and the engine as it
// runs in production, with its one second of settling. The time is from just before the agent goes idle to when
// its answer is in the chat. It uses nothing newer than newLaneRigVia, so the same file measures an older commit:
//
//	go test -run TestIdleToPostOnAQuietHostOnTheRealClock -count=1 -v ./internal/web
//
// The commit before transcripts.whole_at measures a median of two seconds here (the host's report and the one second
// of settling), and an answer may come at most a second later than that.
func TestIdleToPostOnAQuietHostOnTheRealClock(t *testing.T) {
	const (
		turns  = 9
		settle = time.Second
		before = 2 * time.Second
		most   = before + time.Second
	)
	r := newLaneRigVia(t, func(url string) string { return url }, settle)
	agentOf := func(turn string) string { return r.str(`SELECT agent_id FROM bot_turns WHERE id = $1`, turn) }
	back := func(turn string) {
		t.Helper()
		r.wait("the turn's files", func() bool {
			return r.str(`SELECT status = 'succeeded' AND collected_at IS NOT NULL FROM bot_turns WHERE id = $1`, turn) == "true"
		})
	}

	atWork := func(agent string) { // for a new one, once the daemon has moved it itself, which would undo a move of ours
		t.Helper()
		r.wait("the agent to be seen at work", func() bool {
			return r.str(`SELECT status FROM agents WHERE host = 'host-1' AND id = $1`, agent) == "running"
		})
	}

	// The rig's goal ends its round and waits for its owner, so the host has nothing else to do.
	r.wait("the goal's round to run", func() bool { return r.turnIn(r.goal.ThreadID) != "" })
	round := r.turnIn(r.goal.ThreadID)
	atWork(agentOf(round))
	for _, args := range [][]string{
		{"goal", "checkpoint", "--id", r.goal.ID, "--decision", "needs_input", "--progress", "Drafted", "--reason", "Which date?"},
		{"done"},
	} {
		if code, out := r.cli(r.env(round), args...); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, out)
		}
	}
	r.daemon.Write(agentOf(round), paseotest.Message("assistant_message", "Round: done."))
	r.daemon.MoveAgent(agentOf(round), "idle")
	back(round)

	var took []time.Duration
	seen := map[string]bool{}
	for range turns {
		var m bot.Message
		r.post("/api/bots/helper/messages", `{"text":"What is on today?"}`, &m)
		r.wait("the turn to run", func() bool { return r.turnIn(r.bot.DefaultThreadID) == m.TurnID })
		agent := agentOf(m.TurnID)
		if seen[agent] {
			r.daemon.MoveAgent(agent, "running")
		}
		seen[agent] = true
		atWork(agent)
		r.daemon.Write(agent, paseotest.Message("assistant_message", "Two reviews today."))
		idle := time.Now()
		r.daemon.MoveAgent(agent, "idle")
		r.wait("the answer", func() bool {
			return r.str(`SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, m.TurnID) == "Two reviews today."
		})
		took = append(took, time.Since(idle))
		back(m.TurnID)
	}
	slices.Sort(took)
	median := took[len(took)/2]
	t.Logf("idle to post, %d turns: least %s, median %s, most %s", turns,
		took[0].Round(time.Millisecond), median.Round(time.Millisecond), took[len(took)-1].Round(time.Millisecond))
	if median > most {
		t.Errorf("the median from idle to post is %s, want at most %s", median, most)
	}
}
