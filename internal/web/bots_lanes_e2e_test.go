package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// laneRig is a server, a host client (hostclient.Client, on a fake Paseo daemon) and the stream
// between them, with bot helper and its open goal, which works in a thread of its own.
type laneRig struct {
	t       *testing.T
	h       *testServer
	d       dbtest.DB
	daemon  *paseotest.Daemon
	botsDir string
	url     string
	keyFile string
	bot     bot.Bot
	goal    bot.Goal
	stop    func() // ends the host client, as its computer dying does
}

func newLaneRig(t *testing.T) *laneRig {
	t.Helper()
	return newLaneRigVia(t, func(url string) string { return url }, time.Millisecond)
}

// newLaneRigVia is newLaneRig with the host's stream going to via(the server's URL), and an agent's idle
// settling for settle.
func newLaneRigVia(t *testing.T, via func(url string) string, settle time.Duration) *laneRig {
	t.Helper()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.BotInterval = 50 * time.Millisecond })
	srv := serve(t, h)
	daemon := paseotest.New(t, "tok")
	daemon.Live()
	r := &laneRig{t: t, h: h, d: d, daemon: daemon, url: srv.URL, botsDir: filepath.Join(t.TempDir(), "bots"), keyFile: filepath.Join(t.TempDir(), "host.key")}
	ctx, cancel := context.WithCancel(context.Background())
	key := keyOf(t, h, "host-1")
	if err := os.WriteFile(r.keyFile, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	r.stop = startHostClient(t, "host-1", via(srv.URL), key, r.botsDir, daemon)
	var running sync.WaitGroup
	h.srv.botEngine.Settle = settle
	running.Go(func() { h.srv.botEngine.Run(ctx, 50*time.Millisecond) })
	t.Cleanup(func() { cancel(); running.Wait() })

	r.wait("the host to say it keeps lanes", func() bool {
		return r.str(`SELECT 'bot_lanes' = ANY (features) FROM hosts WHERE name = 'host-1'`) == "true"
	})
	allowBotTurns(t, d, "host-1")
	r.post("/api/bots", `{"slug":"helper","name":"Helper","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","host":"host-1","ownerMain":false}`, &r.bot)
	// Its owner lets it run three turns at once; a bot runs one until then.
	if rec := call(t, h, http.MethodPut, "/api/bots/helper", `{"maxTurns":3}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("maxTurns = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPut, "/api/bots/helper/files", `{"path":"MEMORY.md","content":"# Memory\n\nfirst\n\nmiddle\n\nlast\n"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("file = %d %s", rec.Code, rec.Body)
	}
	r.post("/api/bots/helper/goals", `{"title":"Plan the launch","objective":"Plan the example launch end to end."}`, &r.goal)
	if r.goal.ThreadID == r.bot.DefaultThreadID {
		t.Fatal("the goal has no thread of its own")
	}
	return r
}

// startHostClient runs a host client (a computer) on daemon until the test ends or stop is called.
func startHostClient(t *testing.T, name, server, key, botsDir string, daemon *paseotest.Daemon) (stop func()) {
	t.Helper()
	host := &hostclient.Client{Name: name, Version: "v", Settle: 10 * time.Millisecond, Logf: t.Logf,
		Watcher: &hostclient.Watcher{RetryEvery: 20 * time.Millisecond, BotsDir: botsDir, Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: daemon.URL(), Token: "tok", ClientID: "test"})
		}},
		Link: &hostclient.Link{Server: server, Token: key, Host: name, RetryEvery: 20 * time.Millisecond}}
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Go(func() { _ = host.Run(ctx) })
	stop = func() { cancel(); running.Wait() }
	t.Cleanup(stop)
	return stop
}

func (r *laneRig) wait(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (r *laneRig) str(sql string, args ...any) (v string) {
	r.t.Helper()
	if err := r.d.Owner.QueryRow(r.t.Context(), `SELECT coalesce((`+sql+`)::text, '')`, args...).Scan(&v); err != nil {
		r.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func (r *laneRig) post(path, body string, into any) {
	r.t.Helper()
	rec := call(r.t, r.h, http.MethodPost, path, body, sameOriginFetch)
	if rec.Code >= 300 {
		r.t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
	}
	if into != nil {
		decodeBotBody(r.t, rec.Body.Bytes(), into)
	}
}

// turnIn is the thread's running turn, or "".
func (r *laneRig) turnIn(thread string) string {
	r.t.Helper()
	return r.str(`SELECT id FROM bot_turns WHERE thread_id = $1 AND status = 'running'`, thread)
}

// env is what Paseo was given for the agent of turn, which that turn or an earlier one in its thread
// started.
func (r *laneRig) env(turn string) map[string]string {
	r.t.Helper()
	agent, thread := r.str(`SELECT agent_id FROM bot_turns WHERE id = $1`, turn), r.str(`SELECT thread_id FROM bot_turns WHERE id = $1`, turn)
	for _, req := range r.daemon.Requests("agent.create.request") {
		env := map[string]string{"PASEO_AGENT_ID": agent} // the daemon sets it for each agent
		for k, v := range req["env"].(map[string]any) {
			env[k], _ = v.(string)
		}
		first := env["INTELLIGENCE_BOT_TURN_ID"]
		if first == turn || r.str(`SELECT count(*) FROM bot_turns WHERE id = $1 AND thread_id = $2 AND agent_id = $3`, first, thread, agent) == "1" {
			return env
		}
	}
	r.t.Fatalf("no agent was created for turn %s", turn)
	return nil
}

// cli runs intelligence bot as the agent with env does.
func (r *laneRig) cli(env map[string]string, args ...string) (int, string) {
	getenv := func(k string) string {
		switch k {
		case "HOST_SERVER":
			return r.url
		case "HOST_KEY_FILE":
			return r.keyFile
		}
		return env[k]
	}
	var out bytes.Buffer
	code := cli.BotCLI(r.t.Context(), args, getenv, strings.NewReader(""), &out, &out, http.DefaultClient)
	return code, out.String()
}

// The whole path, over the real stream: a host client (hostclient.Client, on a fake Paseo daemon)
// runs a goal's long round in the goal's own thread, and a message to the main chat starts its turn
// without waiting for the round. Both agents use the real CLI at once, each for its own turn alone,
// both edit the same files, and nothing either wrote is lost.
func TestAChatStartsDuringAGoalsLongRoundEndToEnd(t *testing.T) {
	t.Parallel()
	r := newLaneRig(t)
	b, goal, daemon, botsDir, wait, str, post, turnIn := r.bot, r.goal, r.daemon, r.botsDir, r.wait, r.str, r.post, r.turnIn
	wait("the goal's round to run", func() bool { return turnIn(goal.ThreadID) != "" })
	round := turnIn(goal.ThreadID)

	// The round's agent is still at work: the message's turn starts all the same.
	var msg bot.Message
	sent := time.Now()
	post("/api/bots/helper/messages", `{"text":"What is on today?"}`, &msg)
	wait("the chat's turn to run", func() bool { return turnIn(b.DefaultThreadID) != "" })
	took := time.Since(sent)
	if st := str(`SELECT status FROM bot_turns WHERE id = $1`, round); st != "running" {
		t.Fatalf("the goal's round is %s, want it still running", st)
	}
	if n := str(`SELECT count(*) FROM bot_turns WHERE bot_id = $1 AND status = 'running'`, b.ID); n != "2" {
		t.Fatalf("%s turns run", n)
	}
	t.Logf("the chat's turn ran %s after its message, with the goal's round still running", took.Round(time.Millisecond))

	envs := map[string]map[string]string{msg.TurnID: r.env(msg.TurnID), round: r.env(round)}
	cli := func(turn string, args ...string) (int, string) { return r.cli(envs[turn], args...) }
	edit := func(turn, path string, f func(string) string) {
		t.Helper()
		p := filepath.Join(envs[turn]["INTELLIGENCE_BOT_DIR"], path)
		old, _ := os.ReadFile(p)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(f(string(old))), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if code, out := cli(msg.TurnID, "goal", "checkpoint", "--id", goal.ID, "--decision", "complete", "--progress", "not mine"); code == 0 {
		t.Errorf("the chat's turn checkpointed the goal: %s", out)
	}
	var both sync.WaitGroup
	for _, x := range []struct {
		turn, from, to, note string
		last                 []string
	}{
		{msg.TurnID, "first", "FIRST", "- chat's note", []string{"reply", "--text", "Two reviews today."}},
		{round, "last", "LAST", "- goal's note", []string{"goal", "checkpoint", "--id", goal.ID, "--decision", "needs_input", "--progress", "Drafted", "--reason", "Which date?"}},
	} {
		both.Go(func() {
			edit(x.turn, "MEMORY.md", func(s string) string { return strings.Replace(s, x.from, x.to, 1) })
			edit(x.turn, "memory/2026-12-22.md", func(s string) string { return s + x.note + "\n" })
			for _, args := range [][]string{x.last, {"done"}} {
				if code, out := cli(x.turn, args...); code != 0 {
					t.Errorf("%v: exit %d: %s", args, code, out)
				}
			}
		})
	}
	both.Wait()
	for _, turn := range []string{msg.TurnID, round} { // its folder is read once its agent has stopped
		agent := str(`SELECT agent_id FROM bot_turns WHERE id = $1`, turn)
		daemon.Write(agent, paseotest.Message("assistant_message", "Done."))
		daemon.MoveAgent(agent, "idle")
	}
	wait("both turns' files", func() bool {
		return str(`SELECT count(*) FROM bot_turns WHERE id IN ($1, $2) AND status = 'succeeded' AND collected_at IS NOT NULL`, msg.TurnID, round) == "2"
	})
	if got := str(`SELECT content FROM bot_files WHERE bot_id = $1 AND path = 'MEMORY.md'`, b.ID); got != "# Memory\n\nFIRST\n\nmiddle\n\nLAST\n" {
		t.Errorf("MEMORY.md = %q, want both turns' edits", got)
	}
	if got := str(`SELECT content FROM bot_files WHERE bot_id = $1 AND path = 'memory/2026-12-22.md'`, b.ID); !strings.Contains(got, "- chat's note") || !strings.Contains(got, "- goal's note") {
		t.Errorf("the daily note = %q, want both", got)
	}
	reply := str(`SELECT thread_id FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, msg.TurnID)
	if reply != b.DefaultThreadID {
		t.Errorf("the chat's reply is in thread %q", reply)
	}
	if got := str(`SELECT string_agg(body, ' | ' ORDER BY id) FROM bot_messages WHERE thread_id = $1 AND turn_id IS NULL AND role <> 'user'`, b.DefaultThreadID); !strings.Contains(got, "?thread="+goal.ThreadID) || !strings.Contains(got, "Needs your input") {
		t.Errorf("the main chat's notes = %q, want linked ones that it started and needs input", got)
	}
	if html := botMessageHTML("Started goal [Plan](/bots/helper?thread="+goal.ThreadID+")", nil); !strings.Contains(html, `href="/bots/helper?thread=`+goal.ThreadID+`"`) {
		t.Errorf("the note renders without its link: %s", html)
	}
	// Answering in the goal's thread goes on with it there.
	post("/api/bots/helper/messages", `{"threadId":"`+goal.ThreadID+`","text":"The 20th."}`, nil)
	wait("the goal's next turn", func() bool { return turnIn(goal.ThreadID) != "" })
	var st struct{ Dirs []string }
	for _, req := range daemon.Requests("agent.create.request") {
		st.Dirs = append(st.Dirs, req["config"].(map[string]any)["cwd"].(string))
	}
	if len(st.Dirs) < 2 || st.Dirs[0] != filepath.Join(botsDir, b.ID, "threads", goal.ThreadID) || st.Dirs[1] != filepath.Join(botsDir, b.ID) {
		out, _ := json.Marshal(st.Dirs)
		t.Errorf("the agents' folders = %s", out)
	}
}

// The main check. While a goal's round runs, the owner's messages to the main chat are answered
// before the round ends: once with intelligence bot reply, once with only the agent's final answer.
// Every message, reply and transcript entry is in its own thread, turn and agent, once, though the
// round writes and reports all the while.
func TestAReplyArrivesDuringAGoalsLongRound(t *testing.T) {
	t.Parallel()
	r := newLaneRig(t)
	main := r.bot.DefaultThreadID
	r.wait("the goal's round to run", func() bool { return r.turnIn(r.goal.ThreadID) != "" })
	round := r.turnIn(r.goal.ThreadID)
	agentOf := func(turn string) string { return r.str(`SELECT agent_id FROM bot_turns WHERE id = $1`, turn) }
	worker := agentOf(round)

	want := map[string][]string{} // by agent
	write := func(agent, kind, text string) {
		t.Helper()
		want[agent] = append(want[agent], kind+": "+text)
		r.daemon.Write(agent, paseotest.Message(kind, text))
		r.daemon.MoveAgent(agent, "running")
	}
	stored := func(agent string) string { // what it said
		return r.str(`SELECT string_agg(kind || ': ' || text, E'\n' ORDER BY seq_start) FROM transcript_entries WHERE host = 'host-1' AND agent_id = $1 AND kind <> 'user_message'`, agent)
	}
	stillWorking := func(when string) {
		t.Helper()
		if st := r.str(`SELECT status FROM bot_turns WHERE id = $1`, round); st != "running" {
			t.Fatalf("%s the goal's round is %s, want it still running", when, st)
		}
	}
	say := func(text string) string {
		t.Helper()
		var m bot.Message
		r.post("/api/bots/helper/messages", `{"text":"`+text+`"}`, &m)
		r.wait("the turn of "+text, func() bool { return r.turnIn(main) == m.TurnID })
		return m.TurnID
	}
	replyTo := func(turn string) string {
		return r.str(`SELECT string_agg(body, ' | ' ORDER BY id) FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, turn)
	}

	write(worker, "assistant_message", "Round: reading.")
	sent := time.Now()
	first := say("What is on today?")
	chatter := agentOf(first)
	if chatter == worker {
		t.Fatal("the chat's turn has the round's agent")
	}
	write(chatter, "assistant_message", "Looking.")
	write(worker, "assistant_message", "Round: drafting.")
	if code, out := r.cli(r.env(first), "reply", "--text", "Two reviews today."); code != 0 {
		t.Fatalf("reply: exit %d: %s", code, out)
	}
	if got := replyTo(first); got != "Two reviews today." {
		t.Fatalf("the reply = %q", got)
	}
	stillWorking("when the reply arrives,")
	t.Logf("the reply arrived %s after its message, with the goal's round still running", time.Since(sent).Round(time.Millisecond))
	if code, out := r.cli(r.env(first), "done"); code != 0 {
		t.Fatalf("done: exit %d: %s", code, out)
	}
	write(chatter, "assistant_message", "Done.")
	r.daemon.MoveAgent(chatter, "idle") // its folder is read once it has stopped
	r.wait("the first chat's files", func() bool {
		return r.str(`SELECT collected_at IS NOT NULL FROM bot_turns WHERE id = $1`, first) == "true"
	})

	// The second is answered by what the agent says last, read from its transcript.
	write(worker, "assistant_message", "Round: checking the draft.")
	second := say("And tomorrow?")
	if second == first {
		t.Fatal("the second message joined the ended turn")
	}
	chatter2 := agentOf(second)
	write(worker, "assistant_message", "Round: still checking.")
	write(chatter2, "assistant_message", "Nothing tomorrow.")
	r.daemon.MoveAgent(chatter2, "idle")
	r.wait("both transcripts", func() bool {
		return stored(chatter2) == strings.Join(want[chatter2], "\n") && stored(worker) == strings.Join(want[worker], "\n")
	})
	r.wait("the second reply", func() bool { return replyTo(second) != "" })
	stillWorking("when the second reply arrives,")

	// Now the round ends.
	if code, out := r.cli(r.env(round), "goal", "checkpoint", "--id", r.goal.ID, "--decision", "needs_input", "--progress", "Drafted", "--reason", "Which date?"); code != 0 {
		t.Fatalf("checkpoint: exit %d: %s", code, out)
	}
	if code, out := r.cli(r.env(round), "done"); code != 0 {
		t.Fatalf("done: exit %d: %s", code, out)
	}
	write(worker, "assistant_message", "Round: done.")
	r.daemon.MoveAgent(worker, "idle")
	r.wait("every turn to end and its files to be back", func() bool {
		return r.str(`SELECT count(*) FROM bot_turns WHERE status = 'succeeded' AND collected_at IS NOT NULL`) == "3"
	})

	if n := r.str(`SELECT count(*) FROM bot_turns`); n != "3" {
		t.Errorf("%s turns, want 3", n)
	}
	name := map[string]string{first: "first", second: "second", round: "round", "": "-"}
	list := func(thread string) (out []string) {
		t.Helper()
		rows, err := r.d.Owner.Query(t.Context(), `SELECT role, coalesce(turn_id::text, ''), body FROM bot_messages WHERE thread_id = $1 ORDER BY id`, thread)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var role, turn, body string
			if err := rows.Scan(&role, &turn, &body); err != nil {
				t.Fatal(err)
			}
			head, _, _ := strings.Cut(body, " [")
			out = append(out, role+" "+name[turn]+" "+head)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	wantMain := []string{"bot - Started goal", "user first What is on today?", "bot first Two reviews today.",
		"user second And tomorrow?", "bot second Nothing tomorrow.", "bot - Needs your input on goal"}
	if got := list(main); !slices.Equal(got, wantMain) {
		t.Errorf("the main chat = %q, want %q", got, wantMain)
	}
	wantGoal := []string{"user - Plan the example launch end to end.", "bot round Round: done."}
	if got := list(r.goal.ThreadID); !slices.Equal(got, wantGoal) {
		t.Errorf("the goal's thread = %q, want %q", got, wantGoal)
	}
	entries := 0
	for agent, lines := range want {
		entries += len(lines)
		if got := stored(agent); got != strings.Join(lines, "\n") {
			t.Errorf("agent %s's transcript = %q, want %q", agent, got, lines)
		}
	}
	if n := r.str(`SELECT count(*) FROM transcript_entries WHERE kind <> 'user_message'`); n != strconv.Itoa(entries) {
		t.Errorf("%s transcript entries, want %d", n, entries)
	}
	// An entry's turn is its agent's (bot_turns.host, agent_id): never one of another thread.
	if n := r.str(`SELECT count(*) FROM (SELECT e.agent_id FROM transcript_entries e JOIN bot_turns t ON t.host = e.host AND t.agent_id = e.agent_id
			GROUP BY e.agent_id HAVING count(DISTINCT t.thread_id) <> 1) x`); n != "0" {
		t.Errorf("%s agents worked in more than one thread", n)
	}
}

// The whole path with two computers: the bot runs one turn at a time on one, which dies in the middle of a turn. A
// routine with the other for its own goes on there all the same: its gate, a script of one of the bot's skills, runs
// in a folder made for it, its agent works and ends its turn, and its files are saved. When the first
// computer is back its turn ends too, and both turns' lines are kept.
//
// Not parallel: it changes PATH, where a host finds the `intelligence` that a gate does not run without.
func TestARoutineOnASecondComputerEndToEnd(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "intelligence"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+bin)
	r := newLaneRig(t)
	put := func(path, body string) {
		t.Helper()
		if rec := call(t, r.h, http.MethodPut, path, body, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
		}
	}
	r.wait("the goal's round to run", func() bool { return r.turnIn(r.goal.ThreadID) != "" })
	round := r.turnIn(r.goal.ThreadID)
	roundEnv := r.env(round)
	put("/api/bots/helper", `{"maxTurns":1}`)

	second := *r
	second.daemon, second.botsDir, second.keyFile = paseotest.New(t, "tok"), filepath.Join(t.TempDir(), "bots"), filepath.Join(t.TempDir(), "host.key")
	second.daemon.Live()
	key := keyOf(t, r.h, "attic-box")
	if err := os.WriteFile(second.keyFile, []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	startHostClient(t, "attic-box", r.url, key, second.botsDir, second.daemon)
	r.wait("the second computer to say it keeps lanes", func() bool {
		return r.str(`SELECT 'bot_lanes' = ANY (features) AND connected FROM hosts WHERE name = 'attic-box'`) == "true"
	})
	allowBotTurns(t, r.d, "attic-box")

	r.stop()
	if _, err := r.d.Owner.Exec(t.Context(), `UPDATE hosts SET last_seen = now() - interval '5 minutes' WHERE name = 'host-1'`); err != nil { // as time would
		t.Fatal(err)
	}
	script := hostclient.BotSkillsDir + "/boiler/check.sh"
	body, _ := json.Marshal(map[string]string{"path": script, "content": `echo '{"wakeAgent": true, "summary": "the boiler is cold"}'` + "\n"})
	put("/api/bots/helper/files", string(body))
	var routine bot.Routine
	r.post("/api/bots/helper/routines", `{"name":"Boiler","instructions":"Look at the boiler.","every":"1h","host":"attic-box","gateCommand":"sh `+script+`"}`, &routine)
	if routine.Host != "attic-box" {
		t.Fatalf("routine = %+v", routine)
	}
	if _, err := r.d.Owner.Exec(t.Context(), `UPDATE bot_routines SET next_at = now()`); err != nil {
		t.Fatal(err)
	}
	r.wait("the routine's turn to run", func() bool {
		return r.str(`SELECT count(*) FROM bot_turns WHERE routine_id = $1 AND status = 'running' AND away AND host = 'attic-box'`, routine.ID) == "1"
	})
	turn := r.str(`SELECT id FROM bot_turns WHERE routine_id = $1`, routine.ID)
	if got := r.str(`SELECT gate_summary FROM bot_turns WHERE id = $1`, turn); got != "the boiler is cold" {
		t.Errorf("its gate said %q", got)
	}
	if st := r.str(`SELECT status FROM bot_turns WHERE id = $1`, round); st != "running" {
		t.Fatalf("the turn on the dead computer is %s, want it still running", st)
	}
	env := second.env(turn)
	if want := filepath.Join(second.botsDir, r.bot.ID, "threads", routine.ID); env["INTELLIGENCE_BOT_DIR"] != want {
		t.Errorf("it works in %q, want %q", env["INTELLIGENCE_BOT_DIR"], want)
	}
	end := func(on *laneRig, env map[string]string, turn, from, to, says string, last ...string) {
		t.Helper()
		p := filepath.Join(env["INTELLIGENCE_BOT_DIR"], "MEMORY.md")
		old, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(strings.Replace(string(old), from, to, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{last, {"done"}} {
			if code, out := on.cli(env, args...); code != 0 {
				t.Fatalf("%v: exit %d: %s", args, code, out)
			}
		}
		agent := r.str(`SELECT agent_id FROM bot_turns WHERE id = $1`, turn)
		on.daemon.Write(agent, paseotest.Message("assistant_message", says))
		on.daemon.MoveAgent(agent, "idle") // its folder is read once it has stopped
		r.wait("the turn's files", func() bool {
			return r.str(`SELECT status = 'succeeded' AND collected_at IS NOT NULL FROM bot_turns WHERE id = $1`, turn) == "true"
		})
	}
	end(&second, env, turn, "first", "FIRST", "The boiler is cold.", "reply", "--text", "The boiler is cold.")
	if got := r.str(`SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, turn); got != "The boiler is cold." {
		t.Errorf("it posted %q", got)
	}

	startHostClient(t, "host-1", r.url, keyOf(t, r.h, "host-1"), r.botsDir, r.daemon)
	r.wait("the first computer to be back", func() bool {
		return r.str(`SELECT last_seen > now() - interval '1 minute' FROM hosts WHERE name = 'host-1'`) == "true"
	})
	end(r, roundEnv, round, "last", "LAST", "Drafted.", "goal", "checkpoint", "--id", r.goal.ID, "--decision", "needs_input", "--progress", "Drafted", "--reason", "Which date?")
	if got := r.str(`SELECT content FROM bot_files WHERE bot_id = $1 AND path = 'MEMORY.md'`, r.bot.ID); got != "# Memory\n\nFIRST\n\nmiddle\n\nLAST\n" {
		t.Errorf("MEMORY.md = %q, want both turns' edits", got)
	}
}
