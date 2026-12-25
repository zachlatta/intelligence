package bot

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A bot that may move has its two goals at work on two hosts (host_choice.go). Each keeps to its own: its folder, its
// agent, its checkpoints and its files, which come back into one MEMORY.md. The limits count the bot's turns wherever
// they run, and a goal whose agent will not stop on one host holds only itself up.
func TestTwoGoalsOfABotRunOnTwoHosts(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	f.loads(calm, calm)
	f.maxTurns("rover", 4) // two rounds and a chat, and one place that is always left for chat
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "rover", "MEMORY.md", "# Memory\n\n## Birds\n- heron\n\n## Fish\n- perch\n", ""); err != nil {
		t.Fatal(err)
	}
	g := f.makeGoals("rover", "A", "B", "C")
	f.pass()
	f.pass()
	f.wantGoals("rover", "A active, B active, C queued", "with room on two hosts")
	if n := len(f.turnsWhere(`kind = 'goal'`)); n != 2 {
		t.Fatalf("%d rounds, want one of each running goal: the limits are the bot's, not a host's", n)
	}
	var rounds, hosts [2]string
	agents := [2]string{"agent-a", "agent-b"}
	for i := range rounds {
		rounds[i] = f.oneTurn(`goal_id = $1`, g[i].ID)
		c, a, ok := f.started(rounds[i])
		if !ok {
			t.Fatalf("goal %s has not started", g[i].Title)
		}
		if hosts[i] = c.Host; a.LaneID != g[i].ThreadID {
			t.Errorf("goal %s works in folder %q on %s, want its thread's", g[i].Title, a.LaneID, c.Host)
		}
		f.run(rounds[i], agents[i])
		f.agent(agents[i], "running", 1, "Looked into goal "+g[i].Title+".")
		f.moveAgent(agents[i], c.Host)
	}
	if hosts != [2]string{"host-1", "host-2"} {
		t.Fatalf("the goals are on %v, want one on each host", hosts)
	}

	// The chat goes on beside them.
	chat := f.say("rover", "", "Hi")
	f.pass()
	c, _, ok := f.started(chat)
	if !ok {
		t.Fatal("the chat waits for goals on other hosts")
	}
	f.run(chat, "agent-chat")
	f.moveAgent("agent-chat", c.Host)

	// Both rounds end at once, seen by two servers. A round is only its own host's to end.
	if _, err := f.s.CheckpointGoal(f.ctx, f.ann, hosts[1], rounds[0], CheckpointInput{Decision: GoalDecisionContinue, Progress: "Not mine"}); err == nil {
		t.Error("a host checkpointed a round that runs on another")
	}
	for i, id := range rounds {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, hosts[i], id, CheckpointInput{Decision: GoalDecisionContinue, Progress: "More done"}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Done(f.ctx, f.ann, hosts[i], id, "done"); err != nil {
			t.Fatal(err)
		}
		f.exec(`UPDATE agents SET status = 'closed', updated_at = $2 WHERE id = $1`, agents[i], f.clock.Now())
	}
	f.clock.Add(3 * time.Minute)
	var wg sync.WaitGroup
	for i, e := range []*Engine{f.e, f.secondServer()} {
		wg.Go(func() {
			if err := e.settleTurn(f.ctx, f.ann, rounds[i]); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for i, id := range rounds {
		if got := f.text(`SELECT c.host || ' ' || (c.args->>'laneId') FROM bot_turns t JOIN commands c ON c.id = coalesce(t.collect_command_id, t.lane_collect_command_id) WHERE t.id = $1`, id); got != hosts[i]+" "+g[i].ThreadID {
			t.Errorf("goal %s's files are asked of %q, want %s and its own folder", g[i].Title, got, hosts[i])
		}
	}
	f.collect(rounds[0], map[string]string{"MEMORY.md": "# Memory\n\n## Birds\n- heron\n- kingfisher (A)\n\n## Fish\n- perch\n"})
	f.collect(rounds[1], map[string]string{"MEMORY.md": "# Memory\n\n## Birds\n- heron\n\n## Fish\n- perch\n- pike (B)\n"})
	const merged = "# Memory\n\n## Birds\n- heron\n- kingfisher (A)\n\n## Fish\n- perch\n- pike (B)\n"
	if got := f.file("rover", "MEMORY.md"); got != merged {
		t.Errorf("MEMORY.md = %q, want %q", got, merged)
	}

	// The first goal's host may run bots no more, and its agent is at work there again: its next round waits until
	// that has stopped, and the other goal's goes on meanwhile, with its agent left alone.
	f.mayRunBots(hosts[0], false)
	f.exec(`UPDATE agents SET status = 'running', updated_at = $2 WHERE id = $1`, agents[0], f.clock.Now())
	f.clock.Add(goalRoundGap + time.Minute)
	f.loads(calm, calm)
	for range 3 {
		f.pass()
	}
	next := func(i int) string { return f.oneTurn(`goal_id = $1 AND id <> $2`, g[i].ID, rounds[i]) }
	b := f.wantOn(next(1), hosts[1])
	if b.LaneID != g[1].ThreadID || !hasFile(b.Files, "MEMORY.md", merged) {
		t.Errorf("goal B's next round has folder %q, want its own with what both goals saved", b.LaneID)
	}
	f.waitsFor(next(0), "agent is still at work on "+hosts[0])
	stops := func() string {
		return f.text(`SELECT coalesce(string_agg(host || ' ' || (args->>'agentId'), ', '), '') FROM commands WHERE kind = 'cancel_agent'`)
	}
	if got, want := stops(), hosts[0]+" "+agents[0]; got != want {
		t.Errorf("told to stop: %q, want only %q", got, want)
	}

	// Then it moves, to the host of the other goal: two rounds on one host, in two folders.
	f.exec(`UPDATE agents SET status = 'idle', updated_at = $2 WHERE id = $1`, agents[0], f.clock.Now())
	f.pass()
	a := f.wantOn(next(0), hosts[1])
	if a.LaneID != g[0].ThreadID || a.ReuseAgentID != "" || !strings.Contains(a.Prompt, "Looked into goal A.") {
		t.Errorf("goal A moved into folder %q with agent %q, want its own folder and a new agent with a handoff", a.LaneID, a.ReuseAgentID)
	}
	if n := f.count(`SELECT count(*) FROM (SELECT lane_id FROM bot_turns WHERE status IN ('starting', 'running') GROUP BY lane_id HAVING count(*) > 1) x`); n != 0 {
		t.Errorf("%d lanes have two turns at work", n)
	}
	f.wantGoals("rover", "A active, B active, C queued", "after the move")
}

func hasFile(files []hostclient.BotFile, path, content string) bool {
	for _, f := range files {
		if f.Path == path {
			return f.Content == content
		}
	}
	return false
}

// Two servers that look at once, while each host in turn has the most room, never start a third goal's round, nor two of one goal.
func TestTwoServersWithTwoHostsKeepToTheGoalLimit(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	f.maxTurns("rover", 5)
	other := f.secondServer()
	other.Paseo = f.e.Paseo
	for i := range 6 {
		f.makeGoals("rover", fmt.Sprintf("Goal %d", i))
		if i%2 == 0 {
			f.loads(calm, busier)
		} else {
			f.loads(busier, calm)
		}
		var wg sync.WaitGroup
		for _, e := range []*Engine{f.e, other, f.e, other} {
			wg.Go(func() {
				if err := e.advanceGoals(f.ctx); err != nil {
					t.Error(err)
				}
				if err := e.dispatch(f.ctx); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if n := f.count(`SELECT count(DISTINCT goal_id) FROM bot_turns WHERE kind = 'goal'`); n != min(i+1, 2) {
			t.Fatalf("with %d goals made, %d have a round, want %d", i+1, n, min(i+1, 2))
		}
	}
	if n := f.starts(); n != 2 {
		t.Errorf("%d starts, want one of each running goal", n)
	}
}
