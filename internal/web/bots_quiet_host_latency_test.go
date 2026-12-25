package web

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// A normal answer does not wait for the 30 seconds a turn gives a host that never says its transcript is whole, over the
// whole path: a fake Paseo daemon, a real host client (its report, then its transcript sync) on a real stream to a test
// HTTP server, and the engine with its one second of settling. The time is from just before the agent goes idle to when its
// answer is in the chat: about two seconds. The limit is far from that, as a busy machine is slow;
// TestIdleToPostOnAQuietHost in internal/bot has the exact times, on the test's clock.
func TestIdleToPostOnAQuietHostOnTheRealClock(t *testing.T) {
	t.Parallel()
	const (
		turns = 3 // the first on a new agent, the others on it again
		most  = 15 * time.Second
	)
	r := newLaneRigVia(t, func(url string) string { return url }, time.Second)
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
		took := time.Since(idle)
		t.Logf("idle to post: %s", took.Round(time.Millisecond))
		if took > most {
			t.Errorf("idle to post took %s, want at most %s", took, most)
		}
		back(m.TurnID)
	}
}
