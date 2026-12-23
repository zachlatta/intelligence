package hostclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

const (
	testBotID  = "11111111-2222-4333-8444-555555555555"
	testTurnID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
)

func botWatcher(t *testing.T, d *paseotest.Daemon) *Watcher {
	t.Helper()
	w := watcher(t, d)
	w.BotsDir = filepath.Join(t.TempDir(), "bots")
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	return w
}

func botStartArgs(t *testing.T, files map[string]string, extra map[string]any) string {
	t.Helper()
	var fs []BotFile
	for p, c := range files {
		fs = append(fs, BotFile{Path: p, Content: c})
	}
	a := map[string]any{"botId": testBotID, "turnId": testTurnID, "files": fs, "provider": "claude", "model": "claude-opus-5-5",
		"title": "Bot chief", "prompt": "You are Chief.", "turnPrompt": "New turn."}
	for k, v := range extra {
		a[k] = v
	}
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParseBotCommands(t *testing.T) {
	t.Parallel()
	good := map[string]string{
		BotTurnStartKind:        `{"botId":"` + testBotID + `","turnId":"` + testTurnID + `","provider":"claude","prompt":"go","turnPrompt":"go","files":[{"path":"MEMORY.md","content":"x"}]}`,
		BotWorkspaceCollectKind: `{"botId":"` + testBotID + `","turnId":"` + testTurnID + `","base":{"MEMORY.md":"` + strings.Repeat("a", 64) + `"}}`,
		BotGateRunKind:          `{"botId":"` + testBotID + `","command":"echo hi"}`,
	}
	for kind, args := range good {
		if _, err := ParseCommand(kind, json.RawMessage(args)); err != nil {
			t.Errorf("%s %s: %v", kind, args, err)
		}
	}
	bad := map[string]string{
		"start no bot":       `{"turnId":"` + testTurnID + `","provider":"claude","prompt":"go"}`,
		"start bad bot":      `{"botId":"../x","turnId":"` + testTurnID + `","provider":"claude","prompt":"go"}`,
		"start no provider":  `{"botId":"` + testBotID + `","turnId":"` + testTurnID + `","prompt":"go"}`,
		"start escape":       `{"botId":"` + testBotID + `","turnId":"` + testTurnID + `","provider":"claude","prompt":"go","files":[{"path":"../x","content":""}]}`,
		"start absolute":     `{"botId":"` + testBotID + `","turnId":"` + testTurnID + `","provider":"claude","prompt":"go","files":[{"path":"/etc/x","content":""}]}`,
		"start hidden":       `{"botId":"` + testBotID + `","turnId":"` + testTurnID + `","provider":"claude","prompt":"go","files":[{"path":".turn","content":""}]}`,
		"start unknown":      `{"botId":"` + testBotID + `","turnId":"` + testTurnID + `","provider":"claude","prompt":"go","shell":"rm"}`,
		"collect bad base":   `{"botId":"` + testBotID + `","turnId":"` + testTurnID + `","base":{"../x":"y"}}`,
		"gate empty command": `{"botId":"` + testBotID + `","command":"  "}`,
	}
	kinds := map[string]string{"start": BotTurnStartKind, "collect": BotWorkspaceCollectKind, "gate": BotGateRunKind}
	for name, args := range bad {
		kind := kinds[strings.Fields(name)[0]]
		if _, err := ParseCommand(kind, json.RawMessage(args)); err == nil {
			t.Errorf("%s: %s parsed", name, args)
		}
	}
}

func TestBotTurnStartMaterializesAnIsolatedDirectoryAndStartsAnAgent(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	dir := filepath.Join(w.BotsDir, testBotID)
	// a stale memory file the server no longer has, and the agent's own scratch, which stays
	if err := os.MkdirAll(filepath.Join(dir, "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	for p, c := range map[string]string{"memory/old.md": "gone", "scratch.txt": "mine"} {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, err := execute(t, w, BotTurnStartKind, botStartArgs(t, map[string]string{
		"MEMORY.md": "# Memory\n", BotSkillPath("triage"): "Triage.", "pages/week.md": "Week.",
	}, map[string]any{"thinking": "high"}))
	if err != nil {
		t.Fatal(err)
	}
	if res.AgentID == "" || res.WorkspaceID == "" || res.Reused {
		t.Fatalf("result = %+v", res)
	}
	st, err := os.Stat(dir)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("bot dir mode %v (%v)", st, err)
	}
	for p, want := range map[string]string{"MEMORY.md": "# Memory\n", BotSkillPath("triage"): "Triage.", "pages/week.md": "Week.", "scratch.txt": "mine", ".turn": testTurnID + "\n"} {
		got, err := os.ReadFile(filepath.Join(dir, p))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q (%v), want %q", p, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "memory", "old.md")); !os.IsNotExist(err) {
		t.Errorf("stale memory/old.md kept (%v)", err)
	}
	ws := d.Requests("workspace.create.request")
	if len(ws) != 1 {
		t.Fatalf("workspace creates = %d", len(ws))
	}
	src := ws[0]["source"].(map[string]any)
	if src["kind"] != "directory" || src["path"] != dir {
		t.Fatalf("workspace source = %v, want directory %s", src, dir)
	}
	ag := d.Requests("agent.create.request")
	if len(ag) != 1 {
		t.Fatalf("agent creates = %d", len(ag))
	}
	cfg := ag[0]["config"].(map[string]any)
	if cfg["cwd"] != dir || cfg["provider"] != "claude" || cfg["model"] != "claude-opus-5-5" {
		t.Fatalf("agent config = %v", cfg)
	}
	env, _ := ag[0]["env"].(map[string]any)
	if env["INTELLIGENCE_BOT_ID"] != testBotID || env["INTELLIGENCE_BOT_TURN_ID"] != testTurnID || env["INTELLIGENCE_BOT_DIR"] != dir {
		t.Fatalf("agent env = %v", env)
	}
	labels := ag[0]["labels"].(map[string]any)
	if labels["intelligence.bot"] != testBotID || labels["intelligence.bot-turn"] != testTurnID {
		t.Fatalf("labels = %v", labels)
	}
}

// On a host in gateway mode, a bot turn's agent reaches the loopback relay through its bot's
// route (so its traffic is attributed to the turn) with the relay's placeholder as its credential,
// which Paseo must accept as it does on the relay's plain /anthropic route.
func TestBotTurnStartInGatewayModePointsTheAgentAtItsBotsRelayRoute(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	env, err := GatewayAgentEnv("127.0.0.1:13128", "https://intelligence.example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	w := &Watcher{
		Dial: func(ctx context.Context) (*paseo.Client, error) {
			return paseo.Dial(ctx, paseo.Target{URL: d.URL(), Token: tok, ClientID: "test"})
		},
		RetryEvery: 50 * time.Millisecond, TurnPoll: 20 * time.Millisecond,
		BotsDir: filepath.Join(t.TempDir(), "bots"), AgentEnv: env, GatewayRelayAddr: "127.0.0.1:13128",
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go w.Run(ctx)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })

	res, err := execute(t, w, BotTurnStartKind, botStartArgs(t, map[string]string{"MEMORY.md": "# Memory\n"}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if res.AgentID == "" {
		t.Fatalf("result = %+v", res)
	}
	ag := d.Requests("agent.create.request")
	if len(ag) != 1 {
		t.Fatalf("agent creates = %d", len(ag))
	}
	got, _ := ag[0]["env"].(map[string]any)
	if want := "http://127.0.0.1:13128/bot/" + testBotID + "/anthropic"; got["ANTHROPIC_BASE_URL"] != want {
		t.Errorf("ANTHROPIC_BASE_URL = %v, want %s", got["ANTHROPIC_BASE_URL"], want)
	}
	if got["ANTHROPIC_AUTH_TOKEN"] != GatewayRelayPlaceholder {
		t.Errorf("ANTHROPIC_AUTH_TOKEN = %v, want the relay placeholder", got["ANTHROPIC_AUTH_TOKEN"])
	}
	if env["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:13128/anthropic" {
		t.Errorf("AgentEnv was changed: %v", env)
	}
}

func TestBotTurnStartRefusesASymlinkOutOfTheBotDirectory(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	dir := filepath.Join(w.BotsDir, testBotID)
	outside := t.TempDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "pages")); err != nil {
		t.Fatal(err)
	}
	_, err := execute(t, w, BotTurnStartKind, botStartArgs(t, map[string]string{"pages/escape.md": "out"}, nil))
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("err = %v, want a symlink refusal", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "escape.md")); !os.IsNotExist(err) {
		t.Fatalf("wrote through the symlink (%v)", err)
	}
	if n := len(d.Requests("agent.create.request")); n != 0 {
		t.Fatalf("agent started after a refused materialization: %d", n)
	}
}

func TestBotTurnStartContinuesTheWarmAgent(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	first, err := execute(t, w, BotTurnStartKind, botStartArgs(t, map[string]string{"MEMORY.md": "m"}, nil))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, w, "the bot agent", func(s PaseoStatus) bool {
		for _, a := range s.Agents {
			if a.ID == first.AgentID {
				return true
			}
		}
		return false
	})
	// park it, as an idle agent may be: the next turn unparks it and steers the new turn in
	if _, err := execute(t, w, ArchiveAgentKind, `{"agentId":"`+first.AgentID+`"}`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := w.Execute(ctx, Command{ID: "turn-2", Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, map[string]string{"MEMORY.md": "m2"},
		map[string]any{"reuseAgentId": first.AgentID, "turnPrompt": "Second turn."}))})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Reused || res.AgentID != first.AgentID || res.WorkspaceID != first.WorkspaceID {
		t.Fatalf("result = %+v, want the warm agent %s", res, first.AgentID)
	}
	if n := len(d.Requests("refresh_agent_request")); n != 1 {
		t.Fatalf("refreshes = %d", n)
	}
	sends := d.Requests("send_agent_message_request")
	if len(sends) != 1 || sends[0]["agentId"] != first.AgentID || !strings.Contains(sends[0]["text"].(string), "Second turn.") {
		t.Fatalf("sends = %v", sends)
	}
	if n := len(d.Requests("agent.create.request")); n != 1 {
		t.Fatalf("agent creates = %d, want only the first", n)
	}

	// An isolated turn never continues it; a missing agent falls back to a fresh one.
	for name, tc := range map[string]struct {
		extra map[string]any
		why   string
	}{
		"isolated": {map[string]any{"reuseAgentId": first.AgentID, "isolatedSession": true}, ""},
		"missing":  {map[string]any{"reuseAgentId": "agent-gone"}, "agent_missing"},
		"model":    {map[string]any{"reuseAgentId": first.AgentID, "model": "claude-haiku-5-5"}, "model_changed"},
	} {
		res, err := w.Execute(ctx, Command{ID: "turn-" + name, Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, nil, tc.extra))})
		if err != nil || res.Reused || res.AgentID == first.AgentID {
			t.Fatalf("%s: %+v (%v), want a fresh agent", name, res, err)
		}
		if res.ReuseSkipReason != tc.why {
			t.Errorf("%s: ReuseSkipReason = %q, want %q", name, res.ReuseSkipReason, tc.why)
		}
	}
}

func TestBotTurnStartReopensIdleClosedAgentAndRecordsSkipReasons(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	first, err := execute(t, w, BotTurnStartKind, botStartArgs(t, map[string]string{"MEMORY.md": "m"}, nil))
	if err != nil {
		t.Fatal(err)
	}
	// Simulate Paseo idle-runtime-cleanup: status becomes "closed" without archiving.
	d.MoveAgent(first.AgentID, "closed")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := w.Execute(ctx, Command{ID: "turn-closed-reopen", Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, map[string]string{"MEMORY.md": "m2"},
		map[string]any{"reuseAgentId": first.AgentID, "turnPrompt": "After quiet hour."}))})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Reused || res.AgentID != first.AgentID || res.ReuseSkipReason != "" {
		t.Fatalf("idle-closed reopen = %+v, want Reused=true AgentID=%s ReuseSkipReason=\"\"", res, first.AgentID)
	}
	if n := len(d.Requests("refresh_agent_request")); n != 1 {
		t.Fatalf("refreshes = %d, want 1", n)
	}
	if n := len(d.Requests("agent.create.request")); n != 1 {
		t.Fatalf("agent creates = %d, want 1", n)
	}

	// Errored agent falls back to a fresh session with reason agent_errored.
	d.MoveAgent(first.AgentID, "error")
	res, err = w.Execute(ctx, Command{ID: "turn-errored", Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, nil,
		map[string]any{"reuseAgentId": first.AgentID}))})
	if err != nil || res.Reused || res.AgentID == first.AgentID || res.ReuseSkipReason != "agent_errored" {
		t.Fatalf("errored fallback = %+v (%v), want fresh agent with agent_errored", res, err)
	}
	second := res.AgentID

	// Refresh failure on a closed agent falls back to a fresh session with reason refresh_failed.
	d.MoveAgent(second, "closed")
	d.FailRequest("refresh_agent_request", "session file corrupted")
	res, err = w.Execute(ctx, Command{ID: "turn-refresh-fail", Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, nil,
		map[string]any{"reuseAgentId": second}))})
	if err != nil || res.Reused || res.AgentID == second || res.ReuseSkipReason != "refresh_failed" {
		t.Fatalf("refresh failure fallback = %+v (%v), want fresh agent with refresh_failed", res, err)
	}
	third := res.AgentID
	d.FailRequest("refresh_agent_request", "")

	// Refused send_agent_message_request falls back to a fresh session with reason send_refused.
	d.FailRequest("send_agent_message_request", "agent cannot accept message")
	res, err = w.Execute(ctx, Command{ID: "turn-send-refused", Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, nil,
		map[string]any{"reuseAgentId": third}))})
	if err != nil || res.Reused || res.AgentID == third || res.ReuseSkipReason != "send_refused" {
		t.Fatalf("send refused fallback = %+v (%v), want fresh agent with send_refused", res, err)
	}
	fourth := res.AgentID
	d.FailRequest("send_agent_message_request", "")

	// Host env/gateway change starts a fresh session with reason env_changed.
	env, err := GatewayAgentEnv("127.0.0.1:13128", "https://intelligence.example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	w.AgentEnv = env
	w.GatewayRelayAddr = "127.0.0.1:13128"
	res, err = w.Execute(ctx, Command{ID: "turn-env-changed", Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, nil,
		map[string]any{"reuseAgentId": fourth}))})
	if err != nil || res.Reused || res.AgentID == fourth || res.ReuseSkipReason != "env_changed" {
		t.Fatalf("env changed fallback = %+v (%v), want fresh agent with env_changed", res, err)
	}
	fifth := res.AgentID

	// M1: A closed agent is NOT reopened for a routine turn (keeps prior behavior: fresh session with agent_closed),
	// whereas a chat/goal turn reopens it.
	d.MoveAgent(fifth, "closed")
	res, err = w.Execute(ctx, Command{ID: "turn-routine-closed", Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, nil,
		map[string]any{"reuseAgentId": fifth, "labels": map[string]string{"intelligence.bot-turn-kind": "routine"}}))})
	if err != nil || res.Reused || res.AgentID == fifth || res.ReuseSkipReason != "agent_closed" {
		t.Fatalf("routine closed fallback = %+v (%v), want fresh agent with agent_closed", res, err)
	}

	// M5: A pre-migration agent with no intelligence.bot-env-hash label starts fresh with env_untracked.
	dir := filepath.Join(w.BotsDir, testBotID)
	d.SetAgents(map[string]any{
		"id": "agent-legacy", "workspaceId": first.WorkspaceID, "provider": "claude",
		"model": "claude-opus-5-5", "status": "idle", "cwd": dir, "labels": map[string]any{},
	})
	res, err = w.Execute(ctx, Command{ID: "turn-env-untracked", Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, nil,
		map[string]any{"reuseAgentId": "agent-legacy"}))})
	if err != nil || res.Reused || res.AgentID == "agent-legacy" || res.ReuseSkipReason != "env_untracked" {
		t.Fatalf("env untracked fallback = %+v (%v), want fresh agent with env_untracked", res, err)
	}
}

func TestBotWorkspaceCollectReturnsChangedAllowedFiles(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: t.TempDir()}
	dir := filepath.Join(w.BotsDir, testBotID)
	write := func(p, c string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("MEMORY.md", "same")
	write("USER.md", "changed")
	write("memory/2026-12-21.md", "new day")
	write(BotSkillPath("triage"), "new skill")
	write("pages/week.md", "page")
	write("state/last.json", `{"n":1}`)
	write("notes/other.md", "not an allowed path")
	write(".hidden.md", "hidden")
	write(BotSkillPath(".secret"), "hidden dir")
	write("pages/big.md", strings.Repeat("x", 256<<10+1))
	write("pages/binary.md", "a\x00b")
	write("pages/bad.md", "\xff\xfe")
	if err := os.Symlink("/etc/hostname", filepath.Join(dir, "pages", "link.md")); err != nil {
		t.Fatal(err)
	}
	base := map[string]string{"MEMORY.md": sha256Hex("same"), "USER.md": sha256Hex("before"), "pages/gone.md": sha256Hex("x"),
		"notes/other.md": sha256Hex("whatever")}
	args, _ := json.Marshal(BotWorkspaceCollectArgs{BotID: testBotID, TurnID: testTurnID, Base: base})
	res, err := w.Execute(context.Background(), Command{ID: "c1", Kind: BotWorkspaceCollectKind, Args: args})
	if err != nil {
		t.Fatal(err)
	}
	if res.BotFiles == nil {
		t.Fatal("no bot files in the result")
	}
	got := map[string]BotFileChange{}
	for _, c := range res.BotFiles.Changed {
		got[c.Path] = c
	}
	want := map[string]string{"USER.md": "user", "memory/2026-12-21.md": "memory", BotSkillPath("triage"): "skill", "pages/week.md": "page", "state/last.json": "state"}
	if len(got) != len(want) {
		t.Fatalf("changed = %+v, want %v", res.BotFiles.Changed, want)
	}
	for p, kind := range want {
		c, ok := got[p]
		if !ok || c.Kind != kind || c.SHA256 != sha256Hex(c.Content) {
			t.Errorf("%s = %+v, want kind %s", p, c, kind)
		}
	}
	if strings.Join(res.BotFiles.Deleted, ",") != "pages/gone.md" {
		t.Errorf("deleted = %v, want pages/gone.md only", res.BotFiles.Deleted)
	}
	if len(res.BotFiles.Skipped) != 4 {
		t.Errorf("skipped = %v, want the big, binary, non-UTF-8 and symlinked pages", res.BotFiles.Skipped)
	}
	// A bot that never ran has nothing to collect.
	args, _ = json.Marshal(BotWorkspaceCollectArgs{BotID: "22222222-2222-4333-8444-555555555555", TurnID: testTurnID})
	res, err = w.Execute(context.Background(), Command{ID: "c2", Kind: BotWorkspaceCollectKind, Args: args})
	if err != nil || res.BotFiles == nil || len(res.BotFiles.Changed) != 0 {
		t.Fatalf("empty collect = %+v (%v)", res, err)
	}
}

func TestBotWorkspaceCollectCompanionSkillFiles(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: t.TempDir()}
	dir := filepath.Join(w.BotsDir, testBotID)
	write := func(p, c string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sk := func(rel string) string { return BotSkillsDir + "/triage/" + rel }
	write(BotSkillPath("triage"), "---\nname: triage\n---\n# Triage\n")
	write(sk("ref.md"), "reference notes")
	write(sk("scripts/helper.sh"), "#!/bin/sh\necho ok\n")
	write(sk("scripts/deep/ignored.txt"), "too deep")
	write(sk(".hidden.md"), "hidden file")
	write(sk(".hidden_dir/secret.md"), "hidden subdir")
	write(sk("binary.dat"), "a\x00b")
	write(sk("scripts/badutf8.bin"), "\xff\xfe")
	if err := os.Symlink("/etc/hostname", filepath.Join(dir, BotSkillsDir, "triage", "link.md")); err != nil {
		t.Fatal(err)
	}
	base := map[string]string{
		sk("old.md"): sha256Hex("gone"),
	}
	args, _ := json.Marshal(BotWorkspaceCollectArgs{BotID: testBotID, TurnID: testTurnID, Base: base})
	res, err := w.Execute(context.Background(), Command{ID: "c1", Kind: BotWorkspaceCollectKind, Args: args})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]BotFileChange{}
	for _, c := range res.BotFiles.Changed {
		got[c.Path] = c
	}
	want := []string{BotSkillPath("triage"), sk("ref.md"), sk("scripts/helper.sh")}
	if len(got) != len(want) {
		t.Fatalf("changed = %+v, want %v", res.BotFiles.Changed, want)
	}
	for _, p := range want {
		if c, ok := got[p]; !ok || c.Kind != "skill" {
			t.Errorf("%s = %+v, want kind skill", p, c)
		}
	}
	if strings.Join(res.BotFiles.Deleted, ",") != sk("old.md") {
		t.Errorf("deleted = %v, want [%s]", res.BotFiles.Deleted, sk("old.md"))
	}
	if len(res.BotFiles.Skipped) != 3 {
		t.Errorf("skipped = %v, want 3 (binary.dat, badutf8.bin, link.md)", res.BotFiles.Skipped)
	}
}

// Companion files a host had before they were synced, and those that never can be (a binary), outlive
// a turn that does not send them; one the server had and dropped is removed.
func TestBotSkillFilesOutliveATurnThatDoesNotKnowThem(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sk := func(rel string) string { return BotSkillsDir + "/triage/" + rel }
	for p, c := range map[string]string{sk("ref.md"): "mine", sk("scripts/run.sh"): "#!/bin/sh\n", sk("logo.png"): "\x89PNG\x00", BotSkillPath("stale"): "gone"} {
		writeBot(t, c, dir, p)
	}
	has := func(p string) bool {
		t.Helper()
		_, err := os.Stat(filepath.Join(dir, p))
		return err == nil
	}
	skill := BotFile{Path: BotSkillPath("triage"), Content: "Triage."}
	if err := materializeBotFiles(dir, []BotFile{skill}, nil); err != nil {
		t.Fatal(err)
	}
	if !has(sk("ref.md")) || !has(sk("scripts/run.sh")) || !has(sk("logo.png")) || has(BotSkillPath("stale")) {
		t.Fatalf("ref.md %v, run.sh %v, logo.png %v kept and the stale SKILL.md %v; want all but the last",
			has(sk("ref.md")), has(sk("scripts/run.sh")), has(sk("logo.png")), has(BotSkillPath("stale")))
	}
	r, err := collectBotWorkspace(dir, map[string]string{skill.Path: sha256Hex(skill.Content)})
	if err != nil || len(r.Changed) != 2 || r.Changed[0].Path != sk("ref.md") || r.Changed[1].Path != sk("scripts/run.sh") {
		t.Fatalf("collect = %+v (%v), want ref.md and scripts/run.sh", r, err)
	}
	// The server never got that report: its next turn knows neither file, and both are collected again.
	if err := materializeBotFiles(dir, []BotFile{skill}, nil); err != nil {
		t.Fatal(err)
	}
	if again, err := collectBotWorkspace(dir, map[string]string{skill.Path: sha256Hex(skill.Content)}); err != nil || !reflect.DeepEqual(again, r) {
		t.Fatalf("after a lost report, collect = %+v (%v), want %+v", again, err, r)
	}
	// It has both now, then ref.md is deleted there.
	run := BotFile{Path: sk("scripts/run.sh"), Content: "#!/bin/sh\necho new\n"}
	for _, files := range [][]BotFile{{skill, run, {Path: sk("ref.md"), Content: "mine"}}, {skill, run}} {
		if err := materializeBotFiles(dir, files, nil); err != nil {
			t.Fatal(err)
		}
	}
	if has(sk("ref.md")) || !has(sk("logo.png")) {
		t.Errorf("ref.md %v, logo.png %v; want the deleted file gone and the binary kept", has(sk("ref.md")), has(sk("logo.png")))
	}
	if st, err := os.Stat(filepath.Join(dir, sk("scripts/run.sh"))); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("run.sh = %v (%v), want it executable by the bot", st, err)
	}
}

// A companion file the server has but had no room to send stays as it is on disk, and only an edit of
// it is collected.
func TestBotSkillFilesWithNoRoomToSendStay(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: t.TempDir()}
	lane := filepath.Join(w.BotsDir, testBotID, botLanesDir, testLane)
	if err := os.MkdirAll(lane, 0o700); err != nil {
		t.Fatal(err)
	}
	ref, notes := BotFile{Path: BotSkillsDir + "/triage/ref.md", Content: "ref"}, BotFile{Path: BotSkillsDir + "/triage/notes.md", Content: "notes"}
	skill := BotFile{Path: BotSkillPath("triage"), Content: "Triage."}
	base := map[string]string{skill.Path: sha256Hex(skill.Content)}
	start := func(files []BotFile, keep ...string) {
		t.Helper()
		if _, err := w.prepareBotDir(botLane{testBotID, testLane}, BotTurnStartArgs{TurnID: testTurnID, Files: files, KeepFiles: keep}); err != nil {
			t.Fatal(err)
		}
	}
	collected := func(want ...string) {
		t.Helper()
		r, err := collectBotWorkspace(lane, base)
		var got []string
		for _, c := range r.Changed {
			got = append(got, c.Path)
		}
		if err != nil || !slices.Equal(got, want) || len(r.Deleted) != 0 {
			t.Errorf("collect = %v, deleted %v (%v), want %v", got, r.Deleted, err, want)
		}
	}
	start([]BotFile{skill, ref, notes})
	start([]BotFile{skill}, ref.Path) // notes.md is deleted on the server
	if got := readBot(t, lane, ref.Path); got != ref.Content {
		t.Errorf("ref.md = %q, want it kept", got)
	}
	if _, err := os.Stat(filepath.Join(lane, notes.Path)); !os.IsNotExist(err) {
		t.Errorf("notes.md is still there (%v)", err)
	}
	collected()
	// A routine's gate refreshes its folder by the same rule.
	start([]BotFile{skill, ref})
	if err := w.refreshBotDir(lane, BotGateRunArgs{Files: []BotFile{skill}, KeepFiles: []string{ref.Path}, AfterTurn: testTurnID}); err != nil {
		t.Fatal(err)
	}
	if got := readBot(t, lane, ref.Path); got != ref.Content {
		t.Errorf("after a gate's refresh ref.md = %q, want it kept", got)
	}
	writeBot(t, "edited", lane, ref.Path)
	collected(ref.Path)
	start([]BotFile{skill}, ref.Path) // that report was lost
	collected(ref.Path)
}

// A skill folder of any size never keeps the bot's other files from being saved.
func TestBotWorkspaceCollectCapsCompanionSkillFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	data := func(i int) string { return fmt.Sprintf("%s/triage/data/%04d.txt", BotSkillsDir, i) }
	for i := range 2100 {
		writeBot(t, "x", dir, data(i))
	}
	big := strings.Repeat("b", BotFileMaxBytes)
	for i := range 40 { // over the 8 MiB one collect returns
		writeBot(t, big, dir, fmt.Sprintf("%s/bulk/%02d.txt", BotSkillsDir, i))
	}
	others := []string{"MEMORY.md", "memory/2026-12-20.md", BotSkillPath("triage"), BotSkillPath("zebra"), "state/seen.json"}
	for _, p := range others {
		writeBot(t, "{}", dir, p)
	}
	r, err := collectBotWorkspace(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	companions, got := 0, map[string]bool{}
	for _, c := range r.Changed {
		got[c.Path] = true
		if BotSkillCompanion(c.Path) {
			companions++
		}
	}
	for _, p := range others {
		if !got[p] {
			t.Errorf("%s was not collected", p)
		}
	}
	if companions != botMaxSkillFiles || len(r.Skipped) > 41 {
		t.Errorf("%d companion files and %d reasons, want %d and one for all past it", companions, len(r.Skipped), botMaxSkillFiles)
	}
	// Those the folder already syncs count: a later turn adds none.
	base := map[string]string{}
	for _, c := range r.Changed {
		base[c.Path] = c.SHA256
	}
	if r, err = collectBotWorkspace(dir, base); err != nil || len(r.Changed) != 0 || len(r.Deleted) != 0 {
		t.Errorf("the next collect = %d changed, %d deleted (%v), want none", len(r.Changed), len(r.Deleted), err)
	}
}

func TestBotGateRunDecidesWithoutAnAgent(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: t.TempDir()}
	gate := func(command string) (CommandResult, error) {
		t.Helper()
		args, _ := json.Marshal(BotGateRunArgs{BotID: testBotID, Command: command})
		return w.Execute(context.Background(), Command{ID: "g", Kind: BotGateRunKind, Args: args})
	}
	res, err := gate(`echo checking; printf '%s\n' '{"wakeAgent": false, "summary": "nothing new"}'`)
	if err != nil || res.Gate == nil || res.Gate.WakeAgent || !res.Gate.ValidJSON || !res.Gate.OK() || res.Gate.Summary != "nothing new" {
		t.Fatalf("quiet gate = %+v (%v)", res.Gate, err)
	}
	if !strings.Contains(res.Gate.Stdout, "checking") {
		t.Fatalf("quiet gate's stdout = %q", res.Gate.Stdout)
	}
	res, err = gate(`pwd > where; echo '{"wakeAgent":true,"summary":"2 new PRs","data":{"prs":[1,2]}}'; echo`)
	if err != nil || !res.Gate.WakeAgent || !res.Gate.OK() || res.Gate.Summary != "2 new PRs" || string(res.Gate.Data) != `{"prs":[1,2]}` {
		t.Fatalf("waking gate = %+v (%v)", res.Gate, err)
	}
	where, err := os.ReadFile(filepath.Join(w.BotsDir, testBotID, "where"))
	if err != nil || strings.TrimSpace(string(where)) != filepath.Join(w.BotsDir, testBotID) {
		t.Fatalf("gate ran in %q (%v)", where, err)
	}
	// Fail closed: a gate that says nothing, or fails, never wakes the agent.
	res, err = gate(`true`)
	if err != nil || res.Gate.WakeAgent || res.Gate.OK() || !strings.Contains(res.Gate.Error, "no output") {
		t.Fatalf("a silent passing gate must not wake: %+v (%v)", res.Gate, err)
	}
	res, err = gate(`echo no >&2; echo '{"wakeAgent": true}'; exit 3`)
	if err != nil || res.Gate.WakeAgent || res.Gate.OK() || res.Gate.ExitCode != 3 || !res.Gate.ValidJSON ||
		!strings.Contains(res.Gate.Error, "exited 3") || !strings.Contains(res.Gate.Stderr, "no") {
		t.Fatalf("a failing gate must not wake: %+v (%v)", res.Gate, err)
	}
	res, err = gate(`echo '{"wakeAgent": "yes"'`)
	if err != nil || res.Gate.WakeAgent || res.Gate.OK() || res.Gate.ValidJSON {
		t.Fatalf("a malformed JSON verdict passed: %+v (%v)", res.Gate, err)
	}
	res, err = gate(`head -c 2000000 /dev/zero | tr '\0' x`)
	if err != nil || res.Gate.WakeAgent || res.Gate.OK() || !strings.Contains(res.Gate.Error, "1 MiB") {
		t.Fatalf("oversized output: %+v (%v)", res.Gate, err)
	}
	// The broken quoting seen in production: sh fails, the output is no verdict.
	res, err = gate(`echo '{"wakeAgent": false}`)
	if err != nil || res.Gate.WakeAgent || res.Gate.OK() || res.Gate.Stderr == "" {
		t.Fatalf("a gate with broken quoting: %+v (%v)", res.Gate, err)
	}
}

// ParseBotGate is the verdict's whole contract: exit 0 and a last non-empty stdout line that is a
// JSON object with a boolean wakeAgent; anything else fails closed.
func TestParseBotGateFailsClosed(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name      string
		exit      int
		stdout    string
		ok, wake  bool
		validJSON bool
		errHas    string
	}{
		{"exit 0, empty stdout", 0, "", false, false, false, "no output"},
		{"exit 0, blank lines", 0, "\n  \n", false, false, false, "no output"},
		{"exit 0, not JSON", 0, "all good\n", false, false, false, "not a JSON object"},
		{"exit 0, a JSON array", 0, `[{"wakeAgent":true}]`, false, false, false, "not a JSON object"},
		{"exit 0, wakeAgent missing", 0, `{"summary":"x"}`, false, false, false, "wakeAgent"},
		{"exit 0, wakeAgent a string", 0, `{"wakeAgent":"true"}`, false, false, false, "wakeAgent"},
		{"exit 0, wakeAgent null", 0, `{"wakeAgent":null}`, false, false, false, "wakeAgent"},
		{"exit 0, summary not a string", 0, `{"wakeAgent":true,"summary":5}`, false, false, false, "summary"},
		{"exit 1 with a waking verdict", 1, `{"wakeAgent":true}`, false, false, true, "exited 1"},
		{"exit 0, valid false", 0, "log line\n{\"wakeAgent\": false, \"summary\": \"quiet\"}\n", true, false, true, ""},
		{"exit 0, valid true", 0, `{"wakeAgent": true, "summary": "go", "data": {"n": 1}}`, true, true, true, ""},
	} {
		g := ParseBotGate(c.exit, c.stdout, "")
		if g.OK() != c.ok || g.WakeAgent != c.wake || g.ValidJSON != c.validJSON || !strings.Contains(g.Error, c.errHas) ||
			(c.ok && g.Error != "") {
			t.Errorf("%s: %+v", c.name, g)
		}
	}
	g := ParseBotGate(0, `{"wakeAgent": true, "summary": "go", "data": {"n": 1}}`, "")
	if g.Summary != "go" || string(g.Data) != `{"n":1}` {
		t.Fatalf("valid verdict = %+v", g)
	}
}

func TestBotGateRunTimesOut(t *testing.T) {
	t.Parallel()
	w := &Watcher{BotsDir: t.TempDir(), botGateTimeout: 200 * time.Millisecond}
	args, _ := json.Marshal(BotGateRunArgs{BotID: testBotID, Command: "echo early; sleep 5; echo late"})
	start := time.Now()
	res, err := w.Execute(context.Background(), Command{ID: "g", Kind: BotGateRunKind, Args: args})
	if err != nil || res.Gate == nil || res.Gate.WakeAgent || res.Gate.OK() || !strings.Contains(res.Gate.Error, "timed out") {
		t.Fatalf("gate = %+v (%v), want a timeout", res.Gate, err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("gate took %v to time out", d)
	}
}

// A message's attachments (README, Bots: attachments) reach the bot's directory before its agent
// starts, or before the warm agent is steered, at the paths its prompt names.
func TestBotTurnStartDeliversAttachmentsIntoTheBotDirectory(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	w := botWatcher(t, d)
	dir := filepath.Join(w.BotsDir, testBotID)
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	img := attachment.Image{ID: "00000000-0000-4000-8000-000000000001", Data: data.Bytes(), MediaType: "image/png", Name: "shot.png"}
	doc := attachment.Image{ID: "00000000-0000-4000-8000-000000000002", Data: []byte("a,b\n1,2\n"), MediaType: "text/csv", Name: "numbers.csv"}
	first, err := execute(t, w, BotTurnStartKind, botStartArgs(t, map[string]string{"MEMORY.md": "m"},
		map[string]any{"attachments": []attachment.Image{img}, "turnPrompt": "See " + img.Path()}))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, img.Path())); err != nil || !bytes.Equal(got, img.Data) {
		t.Fatalf("delivered image: %v", err)
	}
	eventually(t, w, "the bot agent", func(s PaseoStatus) bool {
		for _, a := range s.Agents {
			if a.ID == first.AgentID {
				return true
			}
		}
		return false
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := w.Execute(ctx, Command{ID: "turn-2", Kind: BotTurnStartKind, Args: json.RawMessage(botStartArgs(t, map[string]string{"MEMORY.md": "m"},
		map[string]any{"reuseAgentId": first.AgentID, "turnPrompt": "Read " + doc.Path(), "attachments": []attachment.Image{doc}}))})
	if err != nil || !res.Reused {
		t.Fatalf("warm turn = %+v (%v)", res, err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, doc.Path())); err != nil || !bytes.Equal(got, doc.Data) {
		t.Fatalf("delivered file to the warm agent: %v", err)
	}
	// The collect never takes them back as bot files.
	r, err := collectBotWorkspace(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Changed {
		if strings.Contains(c.Path, "attachments") {
			t.Fatalf("collected an attachment as a bot file: %s", c.Path)
		}
	}
}

func TestBotTurnStartRefusesTooManyAttachments(t *testing.T) {
	t.Parallel()
	var atts []attachment.Image
	for i := range attachment.MaxCount + 1 {
		atts = append(atts, attachment.Image{ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i), Data: []byte("x"), MediaType: "text/plain", Name: "x.txt"})
	}
	raw := botStartArgs(t, nil, map[string]any{"attachments": atts})
	if _, err := ParseCommand(BotTurnStartKind, json.RawMessage(raw)); err == nil {
		t.Fatal("a turn with too many attachments parsed")
	}
}

// A file that stops an agent loading AGENTS.md (BotInstructionShadows) is in the bot's directory
// only when the turn sends it: one left from an earlier turn, a deleted bot file or one the agent
// wrote itself, is removed. Any other file there stays.
func TestMaterializeBotFilesRemovesLeftoverInstructionShadows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range append([]string{"scratch.txt"}, BotInstructionShadows...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("left from an earlier turn"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := materializeBotFiles(dir, []BotFile{{Path: "AGENTS.md", Content: "Example rules."}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range BotInstructionShadows {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("leftover %s was not removed: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "scratch.txt")); err != nil {
		t.Errorf("an unrelated file was removed: %v", err)
	}

	// Sent, they are written and kept.
	var sent []BotFile
	for _, name := range BotInstructionShadows {
		sent = append(sent, BotFile{Path: name, Content: "Sent " + name})
	}
	if err := materializeBotFiles(dir, sent, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range BotInstructionShadows {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != "Sent "+name {
			t.Errorf("sent %s = %q, %v", name, b, err)
		}
	}
}

// A directory at a shadow's name is no instruction file: it stays, and the turn still starts.
func TestMaterializeBotFilesLeavesADirectoryAtAShadowsName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "CLAUDE.md", "notes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := materializeBotFiles(dir, nil, nil); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if st, err := os.Stat(filepath.Join(dir, "CLAUDE.md")); err != nil || !st.IsDir() {
		t.Fatalf("the directory went: %v", err)
	}
}
