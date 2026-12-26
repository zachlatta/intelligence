package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/sandbox"
)

const (
	testLane      = "22222222-2222-4333-8444-555555555555"
	testOtherLane = "33333333-2222-4333-8444-555555555555"
	testLaneTurn  = "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	testLaneTurn2 = "cccccccc-bbbb-4ccc-8ddd-eeeeeeeeeeee"
)

// gatewayBotWatcher is a connected watcher of a host in gateway mode, whose turn tokens name their turn.
func gatewayBotWatcher(t *testing.T, d *paseotest.Daemon) *Watcher {
	t.Helper()
	env, err := GatewayAgentEnv("127.0.0.1:13128", "https://intelligence.example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "bots")
	w := &Watcher{
		Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: d.URL(), Token: tok, ClientID: "test"})
		},
		RetryEvery: 50 * time.Millisecond, TurnPoll: 20 * time.Millisecond,
		BotsDir: dir, AgentEnv: env, GatewayRelayAddr: "127.0.0.1:13128", BotGateway: turnTokens(dir),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go w.Run(ctx)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	return w
}

func turnTokens(dir string) *BotGatewayTokens {
	return &BotGatewayTokens{BotsDir: dir, Mint: func(_ context.Context, turn string, _ GatewayTokenSpec) (string, time.Time, error) {
		return "igt_" + turn, time.Now().Add(time.Hour), nil
	}}
}

// startTurn runs a bot_turn_start as a command of its own.
func startTurn(t *testing.T, w *Watcher, args string) (CommandResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return w.Execute(ctx, Command{ID: "start-" + sha256Hex(args), Kind: BotTurnStartKind, Args: json.RawMessage(args)})
}

func readBot(t *testing.T, elem ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(elem...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeBot(t *testing.T, content string, elem ...string) {
	t.Helper()
	p := filepath.Join(elem...)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func bad(t *testing.T, kind, args string) {
	t.Helper()
	if _, err := ParseCommand(kind, json.RawMessage(args)); err == nil {
		t.Errorf("%s %s parsed", kind, args)
	}
}

// The key that proves a request is from a turn is kept in that turn's folder alone, for its owner only.
func TestATurnsKeyIsKeptInItsOwnFolder(t *testing.T) {
	t.Parallel()
	w := gatewayBotWatcher(t, daemon(t))
	args := botStartArgs(t, map[string]string{"MEMORY.md": "m\n"}, map[string]any{"laneId": testLane})
	if _, err := w.Execute(t.Context(), Command{ID: "start-key", Kind: BotTurnStartKind, Args: json.RawMessage(args), BotTurnKey: "k1"}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(w.BotsDir, testBotID, "threads", testLane)
	if got := readBot(t, dir, BotTurnKeys, testTurnID); got != "k1\n" {
		t.Errorf("its key = %q", got)
	}
	if st, err := os.Stat(filepath.Join(dir, BotTurnKeys, testTurnID)); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("its mode = %v (%v)", st, err)
	}
}

// The bot's main folder and a lane's each keep only their own turn's key, whichever turn comes first, also where an
// earlier host linked the main folder's keys into the lane.
func TestMainAndLaneTurnsKeepTheirOwnKeys(t *testing.T) {
	t.Parallel()
	for name, order := range map[string][]string{"main first": {testTurnID, testLaneTurn}, "lane first": {testLaneTurn, testTurnID, testLaneTurn}} {
		w := gatewayBotWatcher(t, daemon(t))
		main := filepath.Join(w.BotsDir, testBotID)
		lane := filepath.Join(main, "threads", testLane)
		dirs := map[string]string{testTurnID: main, testLaneTurn: lane}
		start := func(turn string, n int) {
			t.Helper()
			more := map[string]any{"turnId": turn}
			if turn == testLaneTurn {
				more["laneId"] = testLane
			}
			if _, err := w.Execute(t.Context(), Command{ID: fmt.Sprintf("start-%d", n), Kind: BotTurnStartKind,
				Args: json.RawMessage(botStartArgs(t, map[string]string{"MEMORY.md": "m\n"}, more)), BotTurnKey: "key of " + turn}); err != nil {
				t.Fatalf("%s: start %d, turn %s: %v", name, n, turn, err)
			}
		}
		check := func() {
			t.Helper()
			for turn, dir := range dirs {
				if st, err := os.Lstat(filepath.Join(dir, BotTurnKeys)); err != nil || !st.IsDir() {
					t.Fatalf("%s: %s has no key folder of its own: %v (%v)", name, dir, st, err)
				}
				es, err := os.ReadDir(filepath.Join(dir, BotTurnKeys))
				if err != nil || len(es) != 1 || es[0].Name() != turn || readBot(t, dir, BotTurnKeys, turn) != "key of "+turn+"\n" {
					t.Errorf("%s: %s holds the keys %v (%v), want only that of %s", name, dir, es, err, turn)
				}
			}
		}
		for n, turn := range order {
			start(turn, n)
		}
		check()
		if err := os.RemoveAll(filepath.Join(lane, BotTurnKeys)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(main, BotTurnKeys), filepath.Join(lane, BotTurnKeys)); err != nil {
			t.Fatal(err)
		}
		start(testLaneTurn, len(order))
		check()
	}
}

// Two turns of one bot run at once, each in its own folder with its own files, turn, agent and relay
// route, which the real Paseo client's env check accepts, and each gets its own turn's gateway token.
func TestTwoTurnsOfABotAreKeptApartOnTheHost(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := gatewayBotWatcher(t, d)
	main := filepath.Join(w.BotsDir, testBotID)
	lane := filepath.Join(main, "threads", testLane)
	laneKey := botLane{testBotID, testLane}.key()

	if _, err := startTurn(t, w, botStartArgs(t, map[string]string{"MEMORY.md": "main\n"}, nil)); err != nil {
		t.Fatal(err)
	}
	res, err := startTurn(t, w, botStartArgs(t, map[string]string{"MEMORY.md": "lane\n", "memory/2026-12-22.md": "- day\n"},
		map[string]any{"turnId": testLaneTurn, "laneId": testLane}))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ dir, memory, turn, relay string }{{main, "main\n", testTurnID, testBotID}, {lane, "lane\n", testLaneTurn, laneKey}} {
		if st, err := os.Lstat(c.dir); err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v (%v)", c.dir, st, err)
		}
		if got := readBot(t, c.dir, "MEMORY.md"); got != c.memory {
			t.Errorf("%s MEMORY.md = %q", c.dir, got)
		}
		if got := readBot(t, c.dir, ".turn"); got != c.turn+"\n" {
			t.Errorf("%s .turn = %q", c.dir, got)
		}
		if tok, err := w.BotGateway.Token(context.Background(), c.relay); err != nil || tok != "igt_"+c.turn {
			t.Errorf("relay route %s has token %q (%v), want its turn's", c.relay, tok, err)
		}
	}
	ag := d.Requests("agent.create.request")
	if len(ag) != 2 {
		t.Fatalf("agent creates = %d", len(ag))
	}
	env := map[string]string{}
	for k, v := range ag[1]["env"].(map[string]any) {
		env[k] = v.(string)
	}
	if err := paseo.CheckEnv(env); err != nil {
		t.Errorf("Paseo refuses the turn's env: %v", err)
	}
	for k, want := range map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:13128/bot/" + laneKey + "/anthropic",
		"INTELLIGENCE_BOT_ID": testBotID, "INTELLIGENCE_BOT_TURN_ID": testLaneTurn, "INTELLIGENCE_BOT_DIR": lane} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
	labels := ag[1]["labels"].(map[string]any)
	if labels["intelligence.bot"] != testBotID || labels["intelligence.bot-turn"] != testLaneTurn || labels["intelligence.bot-lane"] != testLane {
		t.Errorf("labels = %v", labels)
	}
	if cwd := ag[1]["config"].(map[string]any)["cwd"]; cwd != lane {
		t.Errorf("cwd = %v", cwd)
	}
	// What the provider wrapper routes: the lane's agents by the lane, never by the bot.
	eventually(t, w, "both agents", func(PaseoStatus) bool { return len(w.BotWorkspaces()) == 2 })
	if got := w.BotWorkspaces()[res.WorkspaceID]; got != laneKey {
		t.Errorf("the wrapper's route for the lane's workspace = %q, want the lane", got)
	}
	// The lane's edit syncs from its folder, and the main chat's folder is not looked at.
	writeBot(t, "lane, edited\n", lane, "MEMORY.md")
	args, _ := json.Marshal(BotWorkspaceCollectArgs{BotID: testBotID, TurnID: testLaneTurn, LaneID: testLane,
		Base: map[string]string{"MEMORY.md": sha256Hex("lane\n"), "memory/2026-12-22.md": sha256Hex("- day\n")}})
	got, err := execute(t, w, BotWorkspaceCollectKind, string(args))
	if err != nil || len(got.BotFiles.Changed) != 1 || got.BotFiles.Changed[0].Content != "lane, edited\n" || len(got.BotFiles.Deleted) != 0 {
		t.Fatalf("collect = %+v (%v)", got.BotFiles, err)
	}
	// After the host client restarts, each route still finds its own turn (an agent started before
	// lanes' routes named their bot too, by the lane alone), and an unknown one none.
	fresh := turnTokens(w.BotsDir)
	for id, turn := range map[string]string{testBotID: testTurnID, laneKey: testLaneTurn, testLane: testLaneTurn} {
		if tok, err := fresh.Token(context.Background(), id); err != nil || tok != "igt_"+turn {
			t.Errorf("after a restart, %s: %q (%v)", id, tok, err)
		}
	}
	if tok, err := fresh.Token(context.Background(), testOtherLane); err == nil {
		t.Errorf("an unknown lane got %q", tok)
	}
}

// What the server sends a host that reports no lanes has no new field, so its strict decoder takes
// it; and with laneId it is refused before anything runs, never run in the wrong folder.
func TestAnOlderHostTakesTheMainFoldersTurnAndRefusesALanes(t *testing.T) {
	t.Parallel()
	type oldStart struct { // BotTurnStartArgs before lanes
		BotID           string            `json:"botId"`
		TurnID          string            `json:"turnId"`
		Files           []BotFile         `json:"files,omitempty"`
		Provider        string            `json:"provider"`
		Model           string            `json:"model,omitempty"`
		Thinking        string            `json:"thinking,omitempty"`
		Mode            string            `json:"mode,omitempty"`
		Title           string            `json:"title,omitempty"`
		Prompt          string            `json:"prompt"`
		TurnPrompt      string            `json:"turnPrompt,omitempty"`
		ReuseAgentID    string            `json:"reuseAgentId,omitempty"`
		IsolatedSession bool              `json:"isolatedSession,omitempty"`
		Labels          map[string]string `json:"labels,omitempty"`
	}
	type oldCollect struct {
		BotID  string            `json:"botId"`
		TurnID string            `json:"turnId"`
		Base   map[string]string `json:"base,omitempty"`
	}
	type oldGate struct {
		BotID   string `json:"botId"`
		Command string `json:"command"`
	}
	decode := func(args, into any) error {
		b, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		return dec.Decode(into)
	}
	start := BotTurnStartArgs{BotID: testBotID, TurnID: testTurnID, Provider: "claude", Prompt: "go", Files: []BotFile{{Path: "MEMORY.md"}}}
	collect := BotWorkspaceCollectArgs{BotID: testBotID, TurnID: testTurnID, Base: map[string]string{"MEMORY.md": ""}}
	gate := BotGateRunArgs{BotID: testBotID, Command: "true"}
	for name, err := range map[string]error{"start": decode(start, &oldStart{}), "collect": decode(collect, &oldCollect{}), "gate": decode(gate, &oldGate{})} {
		if err != nil {
			t.Errorf("an older host refuses a main folder's %s: %v", name, err)
		}
	}
	start.LaneID, collect.LaneID, gate.LaneID = testLane, testLane, testLane
	for name, err := range map[string]error{"start": decode(start, &oldStart{}), "collect": decode(collect, &oldCollect{}), "gate": decode(gate, &oldGate{})} {
		if err == nil {
			t.Errorf("an older host ran a lane's %s in the main folder", name)
		}
	}
}

func TestParseBotLanes(t *testing.T) {
	t.Parallel()
	for _, lane := range []string{"../x", "threads", strings.ToUpper(testBotID[:8]) + "X"} {
		bad(t, BotTurnStartKind, `{"botId":"`+testBotID+`","turnId":"`+testTurnID+`","provider":"claude","prompt":"go","laneId":"`+lane+`"}`)
		bad(t, BotWorkspaceCollectKind, `{"botId":"`+testBotID+`","turnId":"`+testTurnID+`","laneId":"`+lane+`"}`)
		bad(t, BotGateRunKind, `{"botId":"`+testBotID+`","command":"true","laneId":"`+lane+`"}`)
	}
	bad(t, BotGateRunKind, `{"botId":"`+testBotID+`","command":"true","files":[{"path":"MEMORY.md","content":""}]}`) // never over the main folder
	bad(t, BotGateRunKind, `{"botId":"`+testBotID+`","command":"true","laneId":"`+testLane+`","files":[{"path":"../x","content":""}]}`)
}

// A lane's folder reaches the bot's own scratch (a skill's scripts, a clone, a gate's script) by the
// paths it has in the main folder, never the other's bot files, .turn or instructions.
func TestALaneSeesTheBotsScratch(t *testing.T) {
	t.Parallel()
	w := botWatcher(t, daemon(t))
	main := filepath.Join(w.BotsDir, testBotID)
	lane := filepath.Join(main, "threads", testLane)
	for p, c := range map[string]string{"check.sh": "echo ok", "data/list.txt": "data", BotSkillsDir + "/triage/run.py": "run", BotSkillPath("triage"): "main's",
		BotSkillsDir + "/triage/scripts/logo.png": "\x89PNG\x00", BotSkillsDir + "/triage/scripts/deep/data.txt": "deep", BotSkillsDir + "/triage/gone.md": "deleted on the server",
		"MEMORY.md": "main's", "memory/2026-12-01.md": "main's", "CLAUDE.md": "main's", ".turn": testTurnID, "conflicts/a.md": "stale"} {
		writeBot(t, c, main, p)
	}
	// The server had gone.md once: what is left of it in the main folder is not the lane's to see.
	if err := noteSkillFiles(main, map[string]string{BotSkillsDir + "/triage/gone.md": ""}); err != nil {
		t.Fatal(err)
	}
	start := func(turn string, files map[string]string) {
		t.Helper()
		if _, err := startTurn(t, w, botStartArgs(t, files, map[string]any{"turnId": turn, "laneId": testLane})); err != nil {
			t.Fatal(err)
		}
	}
	start(testLaneTurn, map[string]string{BotSkillPath("triage"): "Triage.", BotSkillsDir + "/triage/scripts/helper.sh": "#!/bin/sh\necho lane\n"})
	for p, want := range map[string]string{"check.sh": "echo ok", "data/list.txt": "data", BotSkillPath("triage"): "Triage.",
		BotSkillsDir + "/triage/scripts/helper.sh": "#!/bin/sh\necho lane\n", BotSkillsDir + "/triage/run.py": "run",
		BotSkillsDir + "/triage/scripts/logo.png": "\x89PNG\x00", BotSkillsDir + "/triage/scripts/deep/data.txt": "deep",
		"shared/check.sh": "echo ok", ".turn": testLaneTurn + "\n"} {
		if got := readBot(t, lane, p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	for _, p := range []string{"MEMORY.md", "memory/2026-12-01.md", "CLAUDE.md", "threads", BotSkillsDir + "/triage/gone.md"} {
		if _, err := os.Lstat(filepath.Join(lane, p)); !os.IsNotExist(err) {
			t.Errorf("the lane has the main folder's %s (%v)", p, err)
		}
	}
	// Verify the skill scripts subdirectory in the lane is a real directory, never a symlink to main.
	if st, err := os.Lstat(filepath.Join(lane, BotSkillsDir, "triage", "scripts")); err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		t.Errorf("lane skill scripts subdir stat = %v (%v), want real directory", st, err)
	}
	// A bot file at a linked path replaces the link, and never writes through it.
	start(testLaneTurn2, map[string]string{"conflicts/a.md": "new", "shared/notes.md": "mine", "check.sh": "echo new"})
	for p, want := range map[string]string{"conflicts/a.md": "new", "shared/notes.md": "mine", "check.sh": "echo new"} {
		if got := readBot(t, lane, p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if a, b := readBot(t, main, "conflicts/a.md"), readBot(t, main, "check.sh"); a != "stale" || b != "echo ok" {
		t.Errorf("wrote through to the main folder: %q %q", a, b)
	}
	// Nothing the lane links counts as its work.
	args, _ := json.Marshal(BotWorkspaceCollectArgs{BotID: testBotID, TurnID: testLaneTurn2, LaneID: testLane})
	res, err := execute(t, w, BotWorkspaceCollectKind, string(args))
	if err != nil || len(res.BotFiles.Changed)+len(res.BotFiles.Unsaved)+len(res.BotFiles.Deleted) != 0 {
		t.Errorf("collect = %+v (%v)", res.BotFiles, err)
	}
}

func TestALanesFolderIsNeverASymlink(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	main, outside := filepath.Join(w.BotsDir, testBotID), t.TempDir()
	if err := os.MkdirAll(main, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(main, "threads")); err != nil {
		t.Fatal(err)
	}
	if _, err := startTurn(t, w, botStartArgs(t, map[string]string{"MEMORY.md": "x"}, map[string]any{"laneId": testLane})); err == nil {
		t.Error("a turn started through a symlinked threads directory")
	}
	args, _ := json.Marshal(BotWorkspaceCollectArgs{BotID: testBotID, TurnID: testTurnID, LaneID: testLane})
	if _, err := execute(t, w, BotWorkspaceCollectKind, string(args)); err == nil {
		t.Error("collected through a symlinked threads directory")
	}
	if es, _ := os.ReadDir(outside); len(es) != 0 || len(d.Requests("agent.create.request")) != 0 {
		t.Errorf("reached outside: %v", es)
	}
}

// A routine's gate runs in its lane's folder with the bot's files as they are now, and keeps what
// earlier gates wrote there until the file changes on the server.
func TestAGateRefreshesItsLanesFiles(t *testing.T) {
	t.Parallel()
	w := botWatcher(t, daemon(t))
	lane := filepath.Join(w.BotsDir, testBotID, "threads", testLane)
	gate := func(after, command string, files ...BotFile) {
		t.Helper()
		args, _ := json.Marshal(BotGateRunArgs{BotID: testBotID, LaneID: testLane, AfterTurn: after, Files: files, Command: command + `; echo '{"wakeAgent":false}'`})
		res, err := execute(t, w, BotGateRunKind, string(args))
		if err != nil || !res.Gate.OK() {
			t.Fatalf("gate = %+v (%v)", res.Gate, err)
		}
	}
	mem, seen := BotFile{Path: "MEMORY.md", Content: "one"}, BotFile{Path: "state/seen.json", Content: `{"n":0}`}
	gate("", `test "$(cat MEMORY.md)" = one && echo '{"n":1}' > state/seen.json`, mem, seen)
	mem.Content = "two"
	gate("", `true`, mem, seen)
	if a, b := readBot(t, lane, "MEMORY.md"), readBot(t, lane, "state/seen.json"); a != "two" || strings.TrimSpace(b) != `{"n":1}` {
		t.Errorf("MEMORY.md %q, state %q: want the owner's edit and the gate's own state", a, b)
	}
	seen.Content = `{"n":5}`
	gate("", `true`, seen) // edited on the server, and MEMORY.md deleted
	if b := readBot(t, lane, "state/seen.json"); b != seen.Content {
		t.Errorf("state = %q, want the server's newer one", b)
	}
	if _, err := os.Stat(filepath.Join(lane, "MEMORY.md")); !os.IsNotExist(err) {
		t.Errorf("a deleted file stayed (%v)", err)
	}
	// A turn the server did not know of when it queued the gate has the folder: it keeps its files.
	if _, err := startTurn(t, w, botStartArgs(t, map[string]string{"MEMORY.md": "turn's"}, map[string]any{"turnId": testLaneTurn, "laneId": testLane})); err != nil {
		t.Fatal(err)
	}
	gate("", `true`, BotFile{Path: "MEMORY.md", Content: "stale"})
	if got := readBot(t, lane, "MEMORY.md"); got != "turn's" {
		t.Errorf("a stale gate wrote over a turn's file: %q", got)
	}
	gate(testLaneTurn, `true`, BotFile{Path: "MEMORY.md", Content: "after"})
	if got := readBot(t, lane, "MEMORY.md"); got != "after" {
		t.Errorf("after the turn: %q", got)
	}
}

// A gate whose code is a companion file of a skill, in a routine's folder on a host: the first run there makes the
// folder with the file, a later one has the file's newest version, and one that the server could not send, but
// named (KeepFiles), is as it was there last, or missing. The gate sees which only by itself: an old copy runs as
// if it were the newest, a missing one is an error of the shell's, which fails the gate unless the command hides it.
func TestAGateHasItsSkillsScript(t *testing.T) {
	t.Parallel()
	const script = BotSkillsDir + "/boiler/check.sh"
	w := botWatcher(t, daemon(t))
	gate := func(command string, keep []string, files ...BotFile) *BotGateResult {
		t.Helper()
		args, _ := json.Marshal(BotGateRunArgs{BotID: testBotID, LaneID: testLane, Files: files, KeepFiles: keep, Command: command})
		res, err := execute(t, w, BotGateRunKind, string(args))
		if err != nil || res.Gate == nil {
			t.Fatalf("gate = %+v (%v)", res, err)
		}
		return res.Gate
	}
	says := func(version string) BotFile {
		return BotFile{Path: script, Content: `echo '{"wakeAgent": true, "summary": "` + version + `"}'` + "\n"}
	}
	const run = "sh " + script
	soul := BotFile{Path: "SOUL.md", Content: "x"} // what the server sends beside it
	missing := gate(run, []string{script}, soul)
	if missing.OK() || missing.WakeAgent || missing.ExitCode == 0 || !strings.Contains(missing.Stderr, "check.sh") {
		t.Errorf("a script that was never there: %+v", missing)
	}
	if hidden := gate(run+` 2>/dev/null || echo '{"wakeAgent": false}'`, []string{script}, soul); !hidden.OK() || hidden.WakeAgent {
		t.Errorf("a command that hides it: %+v", hidden)
	}
	if g := gate(run, nil, soul, says("one")); !g.OK() || g.Summary != "one" {
		t.Errorf("the first run with it: %+v", g)
	}
	if g := gate(run, nil, soul, says("two")); !g.OK() || g.Summary != "two" {
		t.Errorf("after it changed: %+v", g)
	}
	if g := gate(run, []string{script}, soul); !g.OK() || g.Summary != "two" {
		t.Errorf("a newer version that was not sent: %+v", g)
	}
}

// An agent left from the folder's earlier turn finds its own turn, not the one there now.
func TestTheFolderRemembersEachAgentsTurn(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	dir := filepath.Join(w.BotsDir, testBotID)
	first, err := startTurn(t, w, botStartArgs(t, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, ".turns", "agent-long-gone")
	writeBot(t, testLaneTurn2, old)
	past := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	second, err := startTurn(t, w, botStartArgs(t, nil, map[string]any{"turnId": testLaneTurn, "isolatedSession": true}))
	if err != nil || second.AgentID == first.AgentID {
		t.Fatalf("second = %+v (%v)", second, err)
	}
	for agent, turn := range map[string]string{first.AgentID: testTurnID, second.AgentID: testLaneTurn} {
		if got := strings.TrimSpace(readBot(t, dir, ".turns", agent)); got != turn {
			t.Errorf("agent %s has turn %q, want %q", agent, got, turn)
		}
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("an old agent's note stayed (%v)", err)
	}
}

// The provider wrapper starts a bot's Codex or Antigravity before the run-agents note lists a new
// workspace, so the agent's env names its lane's route, which Paseo accepts. Claude's base URL
// already does, and its env stays as it was: a changed one would end every warm session.
func TestABotsAgentEnvNamesItsRelayRoute(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := gatewayBotWatcher(t, d)
	key := botLane{testBotID, testLane}.key()
	for i, c := range []struct{ provider, want string }{{"claude", ""}, {"codex", key}, {"antigravity", key}} {
		if _, err := startTurn(t, w, botStartArgs(t, nil, map[string]any{"laneId": testLane, "turnId": testLaneTurn, "provider": c.provider})); err != nil {
			t.Fatalf("%s: %v", c.provider, err)
		}
		reqs := d.Requests("agent.create.request")
		if len(reqs) != i+1 {
			t.Fatalf("%s: %d agent creates", c.provider, len(reqs))
		}
		env := map[string]string{}
		for k, v := range reqs[i]["env"].(map[string]any) {
			env[k] = v.(string)
		}
		if env[sandbox.BotRouteEnv] != c.want {
			t.Errorf("%s: %s = %q, want %q", c.provider, sandbox.BotRouteEnv, env[sandbox.BotRouteEnv], c.want)
		}
		if err := paseo.CheckEnv(env); err != nil {
			t.Errorf("%s: Paseo refuses the env: %v", c.provider, err)
		}
	}
}

// A turn whose token cannot be minted falls back unattributed, and says so once.
func TestAFailedBotTurnMintIsLoggedOnce(t *testing.T) {
	t.Parallel()
	var logs []string
	b := &BotGatewayTokens{Logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
		Mint: func(context.Context, string, GatewayTokenSpec) (string, time.Time, error) {
			return "", time.Time{}, errors.New("mint: 503")
		}}
	b.SetTurn(testLane, testLaneTurn)
	for range 3 {
		if _, err := b.Token(context.Background(), testLane); !errors.Is(err, gatewayrelay.ErrNoBotTurn) {
			t.Fatalf("err = %v", err)
		}
	}
	if len(logs) != 1 || !strings.Contains(logs[0], testLaneTurn) || !strings.Contains(logs[0], "503") {
		t.Fatalf("logs = %q", logs)
	}
}

// Bots at work in one comms topic share its lane id. Each keeps a relay route and turn token of its
// own, while they run at once and after the host client restarts. The route older agents were given,
// the lane id alone, names no one of them, so it is nobody's turn rather than a guess.
func TestTwoBotsInOneLaneKeepTheirOwnTurnsToken(t *testing.T) {
	t.Parallel()
	const otherBot = "44444444-2222-4333-8444-555555555555"
	d := daemon(t)
	w := gatewayBotWatcher(t, d)
	turns := map[string]string{testBotID: testLaneTurn, otherBot: testLaneTurn2}
	for _, bot := range []string{testBotID, otherBot} {
		if _, err := startTurn(t, w, botStartArgs(t, nil, map[string]any{"botId": bot, "turnId": turns[bot], "laneId": testLane})); err != nil {
			t.Fatal(err)
		}
	}
	reqs := d.Requests("agent.create.request")
	if len(reqs) != 2 {
		t.Fatalf("agent creates = %d", len(reqs))
	}
	fresh := turnTokens(w.BotsDir)
	for i, bot := range []string{testBotID, otherBot} {
		base, _ := reqs[i]["env"].(map[string]any)["ANTHROPIC_BASE_URL"].(string)
		route := strings.TrimSuffix(strings.TrimPrefix(base, "http://127.0.0.1:13128/bot/"), "/anthropic")
		for name, tokens := range map[string]*BotGatewayTokens{"running": w.BotGateway, "restarted": fresh} {
			if tok, err := tokens.Token(context.Background(), route); err != nil || tok != "igt_"+turns[bot] {
				t.Errorf("%s: route %s of bot %s has token %q (%v), want its own turn's", name, route, bot, tok, err)
			}
		}
	}
	if tok, err := fresh.Token(context.Background(), testLane); err == nil {
		t.Errorf("the shared lane id alone got %q", tok)
	}
}
