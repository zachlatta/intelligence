package bot

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// engineFixture is a fixture with an engine and ann's connected host-1.
type engineFixture struct {
	*fixture
	e    *Engine
	dead []string // hosts that report no more (die)
}

func newEngineFixture(t *testing.T) *engineFixture {
	t.Helper()
	f := &engineFixture{fixture: newFixture(t)}
	f.e = NewEngine(f.s)
	f.e.Logf = t.Logf
	f.host(f.ann, "host-1")
	return f
}

func (f *engineFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.d.Owner.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

// testCatalog is the provider catalog a fixture's host reports: the models the tests' bots run on.
const testCatalog = `[
	{"name": "claude", "available": true, "models": [{"id": "claude-opus-5-5"}, {"id": "claude-haiku-5-5"}, {"id": "claude-sonnet-5-5"}, {"id": "opus"}, {"id": "example-model"}]},
	{"name": "example-provider", "available": true, "models": [{"id": "example-model"}]}]`

// host enrolls a connected host that may run bots.
func (f *engineFixture) host(account int64, name string) {
	f.t.Helper()
	f.enroll(account, name)
	f.exec(`UPDATE hosts SET bot_turns_allowed = true WHERE name = $1`, name)
}

func (f *engineFixture) enroll(account int64, name string) {
	f.t.Helper()
	f.exec(`INSERT INTO hosts (name, last_seen, connected, providers) VALUES ($1, $2, true, $3)
		ON CONFLICT (name) DO UPDATE SET last_seen = $2, connected = true, providers = $3`, name, f.clock.Now(), json.RawMessage(testCatalog))
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, $1 || '-h', now())`, name, account)
}

func (f *engineFixture) pass() {
	f.t.Helper()
	// hosts stay connected and go on reporting as the clock moves
	f.exec(`UPDATE hosts SET last_seen = $1, report_received_at = $1 WHERE NOT name = ANY(coalesce($2::text[], '{}'))`, f.clock.Now(), f.dead)
	if err := f.e.Pass(f.ctx); err != nil {
		f.t.Fatal(err)
	}
}

type cmd struct {
	ID   string
	Host string
	Kind string
	Args json.RawMessage
}

// commands are the host commands of kind, oldest first. Their arguments are read as text: scanned as
// JSON they are parsed once more, and a gate's or a turn's can hold megabytes of files.
func (f *engineFixture) commands(kind string) []cmd {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT id::text, host, kind, args::text FROM commands WHERE kind = $1 ORDER BY created_at, id`, kind)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []cmd
	for rows.Next() {
		var c cmd
		var args string
		if err := rows.Scan(&c.ID, &c.Host, &c.Kind, &args); err != nil {
			f.t.Fatal(err)
		}
		c.Args = json.RawMessage(args)
		out = append(out, c)
	}
	return out
}

// finish reports the host's result for command id and lets the engine follow it.
func (f *engineFixture) finish(id, status string, result any, errText string) {
	f.t.Helper()
	b, _ := json.Marshal(result)
	f.exec(`UPDATE commands SET status = $2, result = $3, error = $4, finished_at = $5 WHERE id = $1`, id, status, b, errText, f.clock.Now())
	if err := f.e.CommandUpdated(f.ctx, id); err != nil {
		f.t.Fatal(err)
	}
}

// agent has host-1 report agent id now, with status, once its transcript has the messages it was sent
// and, unless text is "", its answer text at seq.
func (f *engineFixture) agent(id, status string, seq int, text string) {
	f.t.Helper()
	now := f.clock.Now()
	f.heard(id, now)
	if text != "" {
		f.entry(id, seq, now, map[string]any{"type": "assistant_message", "text": text})
	}
	f.report(id, status, &now)
	if status == "idle" || status == "error" {
		f.synced(id)
	}
}

// synced is host-1's word that all of agent id's transcript is here, as of its status now. A host with an older
// client never gives it: report and entry alone are such a host.
func (f *engineFixture) synced(id string) {
	f.t.Helper()
	f.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at, whole_at) SELECT host, id, 'e1', now(), updated_at FROM agents WHERE host = 'host-1' AND id = $1
		ON CONFLICT (host, agent_id) DO UPDATE SET whole_at = excluded.whole_at`, id)
}

// report has host-1 report agent id with status, as Paseo last changed it at updated (nil: it does not say).
func (f *engineFixture) report(id, status string, updated *time.Time) {
	f.t.Helper()
	f.exec(`INSERT INTO workspaces (host, id, name, kind, status, directory) VALUES ('host-1', 'wks-bot', 'Bot', 'directory', 'done', '/b')
		ON CONFLICT DO NOTHING`)
	f.exec(`INSERT INTO agents (host, id, workspace_id, status, provider, model, updated_at) VALUES ('host-1', $1, 'wks-bot', $2, 'claude', 'm', $3)
		ON CONFLICT (host, id) DO UPDATE SET status = $2, updated_at = $3`, id, status, updated)
	f.exec(`UPDATE hosts SET report_received_at = $1 WHERE name = 'host-1'`, f.clock.Now())
}

// entry copies item, written at at, to agent id's transcript as its entry seq, or in place of it.
func (f *engineFixture) entry(id string, seq int, at time.Time, item map[string]any) {
	f.t.Helper()
	f.exec(`INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', $1, 'e1', now()) ON CONFLICT DO NOTHING`, id)
	f.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, at, item, received_at) VALUES ('host-1', $1, $2, $2, $3, $4, $5)
		ON CONFLICT (host, agent_id, seq_start) DO UPDATE SET at = $3, item = $4, received_at = $5`, id, seq, at, item, f.clock.Now())
}

// heard copies to agent id's transcript, as sent at at, the messages delivered to it that are not there
// yet, before all else in it: the tests number what the agent says from 1.
func (f *engineFixture) heard(id string, at time.Time) {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT c.id::text FROM commands c WHERE c.host = 'host-1' AND c.status = 'succeeded'
			AND (c.kind = 'send_message' AND c.args->>'agentId' = $1 OR c.kind = 'bot_turn_start' AND c.result->>'agentId' = $1)
			AND NOT EXISTS (SELECT 1 FROM transcript_entries e WHERE e.host = c.host AND e.agent_id = $1 AND e.item->>'clientMessageId' = c.id::text)
		ORDER BY c.created_at`, id)
	if err != nil {
		f.t.Fatal(err)
	}
	sent, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	for _, c := range sent {
		seq := f.count(`SELECT coalesce(min(seq_start), 0) - 1 FROM transcript_entries WHERE host = 'host-1' AND agent_id = $1 AND seq_start < 0`, id)
		f.entry(id, seq, at, map[string]any{"type": "user_message", "text": "said", "clientMessageId": c})
	}
}

func (f *engineFixture) turn(id string) (Turn, map[string]any) {
	f.t.Helper()
	t, err := f.s.GetTurn(f.ctx, f.ann, id)
	if err != nil {
		f.t.Fatal(err)
	}
	var extra map[string]any
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT to_jsonb(t) FROM bot_turns t WHERE id = $1`, id).Scan(&extra); err != nil {
		f.t.Fatal(err)
	}
	return t, extra
}

func (f *engineFixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(f.ctx, sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func startArgs(t *testing.T, c cmd) hostclient.BotTurnStartArgs {
	t.Helper()
	var a hostclient.BotTurnStartArgs
	if err := json.Unmarshal(c.Args, &a); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestEngineRunsAChatTurnPostsItsAnswerAndSyncsItsWorkspace(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", hostclient.BotSkillPath("triage"), "Triage the inbox.", ""); err != nil {
		t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "What is on this week?")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 1 || starts[0].Host != "host-1" {
		t.Fatalf("starts = %+v", starts)
	}
	a := startArgs(t, starts[0])
	if a.BotID != b.ID || a.TurnID != m.TurnID || a.Provider != "claude" || a.Model != "claude-opus-5-5" || a.Thinking != "high" || a.ReuseAgentID != "" {
		t.Fatalf("start args = %+v", a)
	}
	for _, want := range []string{"Chief", b.ID, m.TurnID, "What is on this week?", hostclient.BotSkillPath("triage"), "Shared skills",
		"Individual skills", "provenance", "bot/chief", "skills__skill_search", "intelligence bot reply", "## MEMORY.md"} {
		if !strings.Contains(a.Prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if !strings.Contains(a.TurnPrompt, m.TurnID) || strings.Contains(a.TurnPrompt, "## Rules") {
		t.Errorf("turn prompt = %q", a.TurnPrompt)
	}
	files := map[string]bool{}
	for _, fl := range a.Files {
		files[fl.Path] = true
	}
	if !files["MEMORY.md"] || !files["SOUL.md"] || !files[hostclient.BotSkillPath("triage")] {
		t.Fatalf("files sent = %v", files)
	}
	turn, extra := f.turn(m.TurnID)
	if turn.Status != TurnStarting || turn.Host != "host-1" || extra["runtime"] != "paseo" {
		t.Fatalf("turn = %+v %v", turn, extra)
	}
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	if turn, _ = f.turn(m.TurnID); turn.Status != TurnRunning || turn.AgentID != "agent-1" {
		t.Fatalf("after start = %+v", turn)
	}
	// The agent has not reported running yet. A second message waits.
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "And next week?")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	if n := len(f.commands(hostclient.BotTurnStartKind)); n != 1 {
		t.Fatalf("starts while one runs = %d", n)
	}
	f.agent("agent-1", "running", 1, "Working on it")
	f.pass()
	f.agent("agent-1", "idle", 2, "Three meetings and a launch on Thursday.")
	f.pass()
	if turn, _ = f.turn(m.TurnID); turn.Status != TurnRunning {
		t.Fatalf("finished before the agent settled: %+v", turn)
	}
	f.clock.Add(15 * time.Second)
	f.pass()
	turn, extra = f.turn(m.TurnID)
	if turn.Status != TurnSucceeded || turn.Outcome != "replied" || !turn.Replied {
		t.Fatalf("after idle = %+v", turn)
	}
	var replyID int64
	var body, origin string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id, body, origin_class FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, m.TurnID).Scan(&replyID, &body, &origin); err != nil ||
		body != "Three meetings and a launch on Thursday." || origin != OriginBot {
		t.Fatalf("reply %q %s (%v)", body, origin, err)
	}
	wantURL := fmt.Sprintf("/bots/chief?message=%d", replyID)
	var kind, conv, url string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT kind, conversation_id, url FROM notification_events WHERE account_id = $1`, f.ann).Scan(&kind, &conv, &url); err != nil ||
		kind != "bot_reply" || conv != "bot-"+b.ID || url != wantURL {
		t.Fatalf("notice %s %s %s (want %s; %v)", kind, conv, url, wantURL, err)
	}
	if len(f.push.msgs) != 1 || f.push.msgs[0].URL != wantURL {
		t.Fatalf("pushes = %+v", f.push.msgs)
	}
	if extra["settled_at"] == nil || extra["collect_command_id"] == nil {
		t.Fatalf("not settled: %v", extra)
	}

	// The workspace sync writes what the agent changed, as the turn, with revisions; a file the
	// owner changed meanwhile keeps the owner's change.
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	if len(collects) != 1 {
		t.Fatalf("collects = %d", len(collects))
	}
	var ca hostclient.BotWorkspaceCollectArgs
	if err := json.Unmarshal(collects[0].Args, &ca); err != nil || ca.Base["MEMORY.md"] == "" || ca.TurnID != m.TurnID {
		t.Fatalf("collect args = %+v (%v)", ca, err)
	}
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", "SOUL.md", "The owner's soul edit.", ""); err != nil {
		t.Fatal(err)
	}
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{Changed: []hostclient.BotFileChange{
		{Path: "MEMORY.md", Kind: "memory", Content: "# Memory\n\nLaunch is Thursday.\n", SHA256: SHA256("# Memory\n\nLaunch is Thursday.\n")},
		{Path: "pages/week.md", Kind: "page", Content: "# Week\n", SHA256: SHA256("# Week\n")},
		{Path: hostclient.BotSkillPath("launch"), Kind: "skill", Content: "Launch checklist.", SHA256: SHA256("Launch checklist.")},
		{Path: "SOUL.md", Kind: "soul", Content: "The agent's soul edit.", SHA256: SHA256("The agent's soul edit.")},
	}, Deleted: []string{hostclient.BotSkillPath("triage")}}}, "")
	for p, want := range map[string]string{"MEMORY.md": "# Memory\n\nLaunch is Thursday.\n", "pages/week.md": "# Week\n",
		hostclient.BotSkillPath("launch"): "Launch checklist.", "SOUL.md": "The owner's soul edit."} {
		fl, err := f.s.ReadFile(f.ctx, f.ann, "chief", p)
		if err != nil || fl.Content != want {
			t.Errorf("%s = %q (%v), want %q", p, fl.Content, err, want)
		}
		if p != "SOUL.md" && (fl.Origin != OriginBot || fl.UpdatedBy != "turn:"+m.TurnID) {
			t.Errorf("%s by %s %s", p, fl.Origin, fl.UpdatedBy)
		}
	}
	if _, err := f.s.ReadFile(f.ctx, f.ann, "chief", hostclient.BotSkillPath("triage")); Status(err) != 404 {
		t.Errorf("deleted skill: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM bot_file_revisions WHERE path = 'MEMORY.md' AND turn_id = $1`, m.TurnID); n != 1 {
		t.Errorf("MEMORY.md revisions by the turn = %d", n)
	}

	// The next turn continues the warm agent on the same host.
	f.pass()
	starts = f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 2 {
		t.Fatalf("starts = %d", len(starts))
	}
	a2 := startArgs(t, starts[1])
	if a2.TurnID != m2.TurnID || a2.ReuseAgentID != "agent-1" || !strings.Contains(a2.TurnPrompt, "And next week?") {
		t.Fatalf("second start = %+v", a2)
	}
	if _, extra = f.turn(m2.TurnID); extra["transcript_seq"] != float64(2) {
		t.Fatalf("baseline = %v", extra["transcript_seq"])
	}
	// A reply the bot posted itself is not posted again when its final text repeats it.
	f.finish(starts[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1", Reused: true}, "")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m2.TurnID, "Next week is quiet."); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 3, "Next week is quiet.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, m2.TurnID); n != 1 {
		t.Fatalf("bot messages for the second turn = %d", n)
	}
}

func TestEngineGatesRoutinesAndKeepsHeartbeatsQuiet(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("PRs"), Instructions: str("Check new PRs."),
		Every: str("1h"), GateCommand: str("./check-prs")})
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Hour + time.Minute)
	f.pass()
	gates := f.commands(hostclient.BotGateRunKind)
	if len(gates) != 1 {
		t.Fatalf("gates = %d", len(gates))
	}
	var ga hostclient.BotGateRunArgs
	if err := json.Unmarshal(gates[0].Args, &ga); err != nil || ga.Command != "./check-prs" {
		t.Fatalf("gate args %+v (%v)", ga, err)
	}
	f.finish(gates[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{WakeAgent: false, Summary: "no new PRs"}}, "")
	var status, reason string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, reason FROM bot_routine_firings WHERE routine_id = $1`, r.ID).Scan(&status, &reason); err != nil ||
		status != "gate_skipped" || reason != "no new PRs" {
		t.Fatalf("firing %s %q (%v)", status, reason, err)
	}
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE routine_id = $1`, r.ID); n != 0 || len(f.commands(hostclient.BotTurnStartKind)) != 0 {
		t.Fatalf("a skipped gate queued %d turns", n)
	}

	// The next slot's gate wakes the agent, with what it found.
	f.clock.Add(time.Hour)
	f.pass()
	gates = f.commands(hostclient.BotGateRunKind)
	f.finish(gates[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{WakeAgent: true, ValidJSON: true,
		Summary: "2 new PRs", Data: json.RawMessage(`{"prs":[41,42]}`)}}, "")
	var turnID string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT turn_id::text FROM bot_routine_firings WHERE routine_id = $1 AND status = 'fired'`, r.ID).Scan(&turnID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 1 {
		t.Fatalf("starts = %d", len(starts))
	}
	a := startArgs(t, starts[0])
	if a.Model != "claude-haiku-5-5" || !strings.Contains(a.TurnPrompt, "2 new PRs") || !strings.Contains(a.TurnPrompt, `"prs": [41, 42]`) ||
		!strings.Contains(a.TurnPrompt, "Check new PRs.") || !strings.Contains(a.TurnPrompt, HeartbeatOK) {
		t.Fatalf("routine start = %+v", a)
	}
	f.finish(starts[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-r"}, "")
	f.agent("agent-r", "idle", 1, "Looked at both. HEARTBEAT_OK")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	turn, _ := f.turn(turnID)
	if turn.Status != TurnSucceeded || turn.Outcome != "no_change" || turn.Replied {
		t.Fatalf("quiet routine turn = %+v", turn)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1`, turnID); n != 0 {
		t.Fatalf("a quiet turn posted %d messages", n)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 || len(f.push.msgs) != 0 {
		t.Fatalf("a quiet turn notified %d times", n)
	}
}

func TestEngineAutoPausesARoutineAfterFailuresAndSaysSo(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("Digest"), Instructions: str("Digest."),
		Every: str("1h"), MaxConsecutiveFailures: new(2)})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		f.clock.Add(time.Hour)
		f.pass()
		starts := f.commands(hostclient.BotTurnStartKind)
		if len(starts) != i+1 {
			t.Fatalf("round %d: starts = %d", i, len(starts))
		}
		f.finish(starts[i].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: fmt.Sprintf("agent-%d", i)}, "")
		f.agent(fmt.Sprintf("agent-%d", i), "error", 1, "")
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()
		f.landCollects()
	}
	var status, reason string
	var failures int
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status, status_reason, consecutive_failures FROM bot_routines WHERE id = $1`, r.ID).
		Scan(&status, &reason, &failures); err != nil || status != RoutineAutoPaused || failures != 2 || !strings.Contains(reason, "2 failed turns") {
		t.Fatalf("routine %s %q %d (%v)", status, reason, failures, err)
	}
	var turnErr string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT error FROM bot_turns WHERE routine_id = $1 ORDER BY created_at LIMIT 1`, r.ID).Scan(&turnErr); err != nil ||
		!strings.Contains(turnErr, "its agent error") {
		t.Fatalf("turn error %q (%v)", turnErr, err)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE kind = 'bot_routine_paused' AND account_id = $1`, f.ann); n != 1 {
		t.Fatalf("pause notices = %d", n)
	}
	f.clock.Add(3 * time.Hour)
	f.pass()
	if n := len(f.commands(hostclient.BotTurnStartKind)); n != 2 {
		t.Fatalf("an auto-paused routine fired again: %d starts", n)
	}

	// A failing gate counts too.
	g, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("Gated"), Instructions: str("x"), Every: str("1h"),
		GateCommand: str("false"), MaxConsecutiveFailures: new(1)})
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Hour)
	f.pass()
	gates := f.commands(hostclient.BotGateRunKind)
	f.finish(gates[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ExitCode: -1, Error: "gate command timed out after 30s"}}, "")
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT status FROM bot_routines WHERE id = $1`, g.ID).Scan(&status); err != nil || status != RoutineAutoPaused {
		t.Fatalf("gated routine %s (%v)", status, err)
	}
}

func TestEngineTimesOutAndHonorsNotifyPolicy(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	sp := spec("hush")
	sp.NotifyPolicy = NotifyNone
	if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
		t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "hush", "", "Hello?")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.finish(f.commands(hostclient.BotTurnStartKind)[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-h", WorkspaceID: "wks-bot"}, "")
	f.agent("agent-h", "idle", 0, "Hi.")
	f.pass()
	f.clock.Add(time.Minute)
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Outcome != "replied" {
		t.Fatalf("turn = %+v", turn)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 || len(f.push.msgs) != 0 {
		t.Fatalf("notify policy none still notified %d", n)
	}

	// A turn that runs too long fails, and its agent is told to stop. (The first turn's
	// workspace sync lands first: until then the next turn waits.)
	f.finish(f.commands(hostclient.BotWorkspaceCollectKind)[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, "hush", "", "Think forever.")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.finish(f.commands(hostclient.BotTurnStartKind)[1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-h", WorkspaceID: "wks-bot", Reused: true}, "")
	f.agent("agent-h", "running", 0, "")
	f.clock.Add(3 * time.Hour)
	f.pass()
	if turn, _ := f.turn(m2.TurnID); turn.Status != TurnFailed || !strings.Contains(turn.Error, "timed out") {
		t.Fatalf("long turn = %+v", turn)
	}
	if n := len(f.commands(hostclient.CancelAgentKind)); n != 1 {
		t.Fatalf("cancels = %d", n)
	}
}

func TestEngineRuntimesAndHosts(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	sp := spec("boxed")
	sp.Runtime = RuntimeContainer
	if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
		t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Hi")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnFailed || !strings.Contains(turn.Error, "container runtime for bots is wired in V2") {
		t.Fatalf("container turn = %+v", turn)
	}

	// No connected host: the turn waits, then starts on the host that connects.
	f.bot(f.bob, "solo")
	mb, err := f.s.PostMessage(f.ctx, f.bob, owner, "solo", "", "Hi")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	if turn, _ := f.s.GetTurn(f.ctx, f.bob, mb.TurnID); turn.Status != TurnQueued {
		t.Fatalf("hostless turn = %+v", turn)
	}
	f.host(f.bob, "host-b")
	f.pass()
	if turn, _ := f.s.GetTurn(f.ctx, f.bob, mb.TurnID); turn.Status != TurnStarting || turn.Host != "host-b" {
		t.Fatalf("bob's turn = %+v, want it on his own host", turn)
	}

	// A start that no host took is tried again.
	f.clock.Add(startTTL + time.Minute)
	f.pass()
	if turn, _ := f.s.GetTurn(f.ctx, f.bob, mb.TurnID); turn.Status != TurnQueued || turn.StartFailures != 1 || !strings.Contains(turn.Error, "expired") {
		t.Fatalf("expired start = %+v", turn)
	}
}

func TestQuietTokens(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"HEARTBEAT_OK": true, "  NO_REPLY\n": true, "HEARTBEAT_OK - nothing new": true, "Checked all three. HEARTBEAT_OK": true,
		"HEARTBEAT_OKAY": false, "Found a bug in NO_REPLY_HANDLER": false, "Two new PRs need you.": false, "": false,
	} {
		if got := isQuiet(text); got != want {
			t.Errorf("isQuiet(%q) = %v, want %v", text, got, want)
		}
	}
}

// runTurn takes the bot's next turn from start to an idle agent that answered text, and returns its id.
func (f *engineFixture) runTurn(agent string, seq int, text string) string {
	f.t.Helper()
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) == 0 {
		f.t.Fatal("no turn started")
	}
	last := starts[len(starts)-1]
	f.finish(last.ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: agent}, "")
	f.agent(agent, "idle", seq, text)
	return startArgs(f.t, last).TurnID
}

func TestEngineWaitsForTheLastTurnsWorkspaceSyncBeforeTheNext(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "First."); err != nil {
		t.Fatal(err)
	}
	first := f.runTurn("agent-1", 1, "First answer.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass() // reconciled and settled: its workspace sync is queued
	if turn, _ := f.turn(first); turn.Status != TurnSucceeded {
		t.Fatalf("first turn = %+v", turn)
	}
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Second.")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.pass()
	}
	if turn, _ := f.turn(m2.TurnID); turn.Status != TurnQueued || len(f.commands(hostclient.BotTurnStartKind)) != 1 {
		t.Fatalf("the next turn started before the last one's files came back: %+v", turn)
	}
	// startTurn itself refuses too, whoever calls it
	if err := f.e.startTurn(f.ctx, f.ann, m2.TurnID); err != nil {
		t.Fatal(err)
	}
	if turn, _ := f.turn(m2.TurnID); turn.Status != TurnQueued {
		t.Fatalf("startTurn started it: %+v", turn)
	}
	collects := f.commands(hostclient.BotWorkspaceCollectKind)
	f.finish(collects[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{Changed: []hostclient.BotFileChange{
		{Path: "MEMORY.md", Kind: "memory", Content: "Learned something.", SHA256: SHA256("Learned something.")}}}}, "")
	f.pass()
	if turn, _ := f.turn(m2.TurnID); turn.Status != TurnStarting {
		t.Fatalf("after the sync the next turn = %+v", turn)
	}
	a := startArgs(t, f.commands(hostclient.BotTurnStartKind)[1])
	for _, fl := range a.Files {
		if fl.Path == "MEMORY.md" && fl.Content != "Learned something." {
			t.Fatalf("the next turn got the stale MEMORY.md %q", fl.Content)
		}
	}
}

func TestEngineWaitsForAnUnsettledTurnBeforeTheNext(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "First.")
	if err != nil {
		t.Fatal(err)
	}
	f.runTurn("agent-1", 1, "First answer.")
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", m.TurnID, ""); err != nil {
		t.Fatal(err)
	}
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Second.")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.dispatch(f.ctx); err != nil {
		t.Fatal(err)
	}
	if turn, _ := f.turn(m2.TurnID); turn.Status != TurnQueued {
		t.Fatalf("the next turn started before the last one settled: %+v", turn)
	}
}

func TestEnginePostsTheAnswerOfATurnEndedWithDone(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Summarize.")
	if err != nil {
		t.Fatal(err)
	}
	f.runTurn("agent-1", 1, "Here is the summary.")
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", m.TurnID, ""); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(15 * time.Second)
	f.pass()
	turn, _ := f.turn(m.TurnID)
	if turn.Status != TurnSucceeded || !turn.Replied || turn.Outcome != "replied" {
		t.Fatalf("turn ended with done = %+v", turn)
	}
	var body string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, m.TurnID).Scan(&body); err != nil || body != "Here is the summary." {
		t.Fatalf("reply %q (%v)", body, err)
	}
	var kind, conv string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT kind, conversation_id FROM notification_events WHERE account_id = $1`, f.ann).Scan(&kind, &conv); err != nil ||
		kind != "bot_reply" || conv != "bot-"+b.ID || len(f.push.msgs) != 1 {
		t.Fatalf("notice %s %s, %d pushes (%v)", kind, conv, len(f.push.msgs), err)
	}

	// A routine that answers HEARTBEAT_OK and then calls done posts nothing.
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Check"), Instructions: str("Check."), Every: str("1h")})
	if err != nil {
		t.Fatal(err)
	}
	f.finish(f.commands(hostclient.BotWorkspaceCollectKind)[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
	f.clock.Add(time.Hour)
	rt := f.runTurn("agent-1", 2, "HEARTBEAT_OK")
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", rt, ""); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(15 * time.Second)
	f.pass()
	turn, _ = f.turn(rt)
	if turn.RoutineID == nil || *turn.RoutineID != r.ID || turn.Outcome != "no_change" || turn.Replied {
		t.Fatalf("quiet routine ended with done = %+v", turn)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1`, rt); n != 0 || len(f.push.msgs) != 1 {
		t.Fatalf("a quiet routine posted %d messages, %d pushes", n, len(f.push.msgs))
	}
}
