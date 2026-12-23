package bot

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func (f *engineFixture) turnStartArgs(t *testing.T, turnID string) (string, hostclient.BotTurnStartArgs) {
	t.Helper()
	cmdID := f.startCmd(turnID)
	var raw []byte
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT args FROM commands WHERE id = $1`, cmdID).Scan(&raw); err != nil {
		t.Fatalf("commands(%s): %v", cmdID, err)
	}
	var a hostclient.BotTurnStartArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatal(err)
	}
	return cmdID, a
}

func (f *engineFixture) collectAll(t *testing.T) {
	t.Helper()
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		var status string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT status FROM commands WHERE id = $1`, c.ID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != hostclient.CommandSucceeded {
			f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{Changed: []hostclient.BotFileChange{}}}, "")
		}
	}
}

func TestSessionContinuityChangedFilesAndHandoff(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "cont-bot")
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, "SOUL.md", "v1 soul", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, "MEMORY.md", "v1 memory", ""); err != nil {
		t.Fatal(err)
	}

	// Turn 1: first turn of thread.
	m1, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "First question")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c1, a1 := f.turnStartArgs(t, m1.TurnID)
	if a1.ReuseAgentID != "" {
		t.Fatalf("turn 1 ReuseAgentID = %q, want empty", a1.ReuseAgentID)
	}
	f.finish(c1, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
	f.agent("agent-1", "idle", 2, "Checked engine.go and found the idle close path.")
	f.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item) VALUES ('host-1', 'agent-1', 1, 1, $1)`,
		map[string]any{
			"type": "tool_call", "name": "Read", "status": "completed",
			"detail": map[string]any{"type": "read", "filePath": "internal/bot/engine.go"},
		})
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	var breakReason string
	var handoffInc bool
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT session_break_reason, handoff_included FROM bot_turns WHERE id = $1`, m1.TurnID).Scan(&breakReason, &handoffInc); err != nil {
		t.Fatal(err)
	}
	if breakReason != "no_prior_session" || handoffInc {
		t.Fatalf("turn 1 breakReason=%q handoff=%v, want no_prior_session false", breakReason, handoffInc)
	}

	// Owner edits SOUL.md and adds a skill between turns.
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, "SOUL.md", "v2 soul", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, hostclient.BotSkillPath("triage"), "triage skill", ""); err != nil {
		t.Fatal(err)
	}

	// Turn 2: continues warm agent-1; TurnPrompt names the changed files, Prompt carries handoff in case host falls back.
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Follow-up after quiet hour")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c2, a2 := f.turnStartArgs(t, m2.TurnID)
	if a2.ReuseAgentID != "agent-1" {
		t.Fatalf("turn 2 ReuseAgentID = %q, want agent-1", a2.ReuseAgentID)
	}
	if !strings.Contains(a2.TurnPrompt, "## Updated bot files (read these first)") ||
		!strings.Contains(a2.TurnPrompt, "`SOUL.md` (changed)") ||
		!strings.Contains(a2.TurnPrompt, "`"+hostclient.BotSkillPath("triage")+"` (added)") {
		t.Errorf("turn 2 TurnPrompt missing changed files notice:\n%s", a2.TurnPrompt)
	}
	if strings.Contains(a2.Prompt, "## Updated bot files (read these first)") {
		t.Errorf("turn 2 full Prompt should not duplicate changed files notice")
	}
	if !strings.Contains(a2.Prompt, "## Handoff from previous session") || !strings.Contains(a2.Prompt, "Checked engine.go") {
		t.Errorf("turn 2 full Prompt missing handoff for fallback:\n%s", a2.Prompt)
	}

	// Host succeeds continuing agent-1: session_break_reason stays empty and handoff_included becomes false.
	f.finish(c2, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1", Reused: true}, "")
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT session_break_reason, handoff_included FROM bot_turns WHERE id = $1`, m2.TurnID).Scan(&breakReason, &handoffInc); err != nil {
		t.Fatal(err)
	}
	if breakReason != "" || handoffInc {
		t.Fatalf("turn 2 reused: breakReason=%q handoff=%v, want \"\" false", breakReason, handoffInc)
	}

	// Reconciler grace: if agents.status still lags as "closed" right after reopen, turn 2 is NOT failed.
	f.agent("agent-1", "closed", 0, "")
	f.clock.Add(2 * time.Second)
	f.pass()
	got2, _ := f.turn(m2.TurnID)
	if got2.Status != TurnRunning {
		t.Fatalf("turn 2 status = %q after 2s closed lag, want running", got2.Status)
	}
	// Agent reports idle with answer and finishes cleanly.
	f.agent("agent-1", "idle", 3, "All set.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// Turn 3: simulate host-side fallback with ReuseSkipReason = "refresh_failed".
	m3, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Another follow-up")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c3, _ := f.turnStartArgs(t, m3.TurnID)
	f.finish(c3, hostclient.CommandSucceeded, hostclient.CommandResult{
		WorkspaceID: "wks-bot", AgentID: "agent-2", Reused: false, ReuseSkipReason: "refresh_failed",
	}, "")
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT session_break_reason, handoff_included FROM bot_turns WHERE id = $1`, m3.TurnID).Scan(&breakReason, &handoffInc); err != nil {
		t.Fatal(err)
	}
	if breakReason != "refresh_failed" || !handoffInc {
		t.Fatalf("turn 3 host fallback: breakReason=%q handoff=%v, want refresh_failed true", breakReason, handoffInc)
	}
	f.agent("agent-2", "idle", 1, "Recovered in agent-2.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// Turn 4: simulate a deploy that changed shared rules (prev turn has an older prompt_rules_hash).
	f.exec(`UPDATE bot_turns SET prompt_rules_hash = 'oldruleshash0000' WHERE id = $1`, m3.TurnID)
	m4, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "After deploy")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c4, a4 := f.turnStartArgs(t, m4.TurnID)
	if a4.ReuseAgentID != "" {
		t.Fatalf("turn 4 ReuseAgentID = %q after rules change, want empty", a4.ReuseAgentID)
	}
	if !strings.Contains(a4.Prompt, "## Handoff from previous session") || !strings.Contains(a4.Prompt, "Recovered in agent-2.") {
		t.Errorf("turn 4 Prompt missing handoff after rules change:\n%s", a4.Prompt)
	}
	f.finish(c4, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-3"}, "")
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT session_break_reason, handoff_included FROM bot_turns WHERE id = $1`, m4.TurnID).Scan(&breakReason, &handoffInc); err != nil {
		t.Fatal(err)
	}
	if breakReason != "rules_changed" || !handoffInc {
		t.Fatalf("turn 4 rules changed: breakReason=%q handoff=%v, want rules_changed true", breakReason, handoffInc)
	}
	f.agent("agent-3", "idle", 1, "Updated rules applied.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// Isolated routine stays isolated: no ReuseAgentID, no handoff, reason isolated_session.
	iso := true
	rName, rInst, rEvery := "Isolated check", "Check things", "1h"
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, b.ID, RoutineSpec{
		Name: &rName, Instructions: &rInst, Every: &rEvery, IsolatedSession: &iso,
	})
	if err != nil {
		t.Fatal(err)
	}
	rTurnID, err := f.s.RunRoutine(f.ctx, f.ann, owner, b.ID, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	cR, aR := f.turnStartArgs(t, rTurnID)
	if !aR.IsolatedSession || aR.ReuseAgentID != "" || strings.Contains(aR.Prompt, "## Handoff from previous session") {
		t.Fatalf("isolated routine got ReuseAgentID=%q handoff=%v", aR.ReuseAgentID, strings.Contains(aR.Prompt, "## Handoff from previous session"))
	}
	f.finish(cR, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-iso"}, "")
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT session_break_reason, handoff_included FROM bot_turns WHERE id = $1`, rTurnID).Scan(&breakReason, &handoffInc); err != nil {
		t.Fatal(err)
	}
	if breakReason != "isolated_session" || handoffInc {
		t.Fatalf("isolated routine: breakReason=%q handoff=%v, want isolated_session false", breakReason, handoffInc)
	}
	f.agent("agent-iso", "idle", 1, HeartbeatOK)
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// M1: Non-isolated routine whose previous agent is idle-closed starts a fresh session (agent_closed).
	notIso := false
	r2Name, r2Inst, r2Every := "Non-isolated check", "Check things", "3h"
	r2, err := f.s.CreateRoutine(f.ctx, f.ann, owner, b.ID, RoutineSpec{
		Name: &r2Name, Instructions: &r2Inst, Every: &r2Every, IsolatedSession: &notIso,
	})
	if err != nil {
		t.Fatal(err)
	}
	r2t1, err := f.s.RunRoutine(f.ctx, f.ann, owner, b.ID, r2.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	cR21, _ := f.turnStartArgs(t, r2t1)
	f.finish(cR21, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-rout-1"}, "")
	f.agent("agent-rout-1", "idle", 1, HeartbeatOK)
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// Idle-close agent-rout-1; the next firing must NOT reuse it.
	f.agent("agent-rout-1", "closed", 0, "")
	r2t2, err := f.s.RunRoutine(f.ctx, f.ann, owner, b.ID, r2.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	cR22, aR22 := f.turnStartArgs(t, r2t2)
	if aR22.ReuseAgentID != "" {
		t.Fatalf("non-isolated routine with closed agent got ReuseAgentID=%q, want empty", aR22.ReuseAgentID)
	}
	if aR22.Labels["intelligence.bot-turn-kind"] != "routine" {
		t.Fatalf("routine turn kind label = %q, want routine", aR22.Labels["intelligence.bot-turn-kind"])
	}
	f.finish(cR22, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-rout-2"}, "")
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT session_break_reason FROM bot_turns WHERE id = $1`, r2t2).Scan(&breakReason); err != nil {
		t.Fatal(err)
	}
	if breakReason != "agent_closed" {
		t.Fatalf("closed non-isolated routine breakReason=%q, want agent_closed", breakReason)
	}
}

func TestPreMigrationRulesUntrackedAndFailedSessionHandoff(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "handoff-chain")

	// Turn 1: agent-work does real work.
	m1, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Investigate issue")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c1, _ := f.turnStartArgs(t, m1.TurnID)
	f.finish(c1, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-work"}, "")
	f.agent("agent-work", "idle", 2, "Found root cause in internal/bot/engine.go and prepared the fix.")
	f.exec(`INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item) VALUES ('host-1', 'agent-work', 1, 1, $1)`,
		map[string]any{
			"type": "tool_call", "name": "Read", "status": "completed",
			"detail": map[string]any{"type": "read", "filePath": "internal/bot/engine.go"},
		})
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// M5: Clear prompt_rules_hash on Turn 1 to simulate a pre-migration session.
	f.exec(`UPDATE bot_turns SET prompt_rules_hash = '' WHERE id = $1`, m1.TurnID)
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Continue please")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c2, a2 := f.turnStartArgs(t, m2.TurnID)
	if a2.ReuseAgentID != "" {
		t.Fatalf("pre-migration turn got ReuseAgentID=%q, want empty", a2.ReuseAgentID)
	}
	f.finish(c2, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-503"}, "")
	var breakReason string
	var handoffInc bool
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT session_break_reason, handoff_included FROM bot_turns WHERE id = $1`, m2.TurnID).Scan(&breakReason, &handoffInc); err != nil {
		t.Fatal(err)
	}
	if breakReason != "rules_untracked" || !handoffInc {
		t.Fatalf("pre-migration turn: breakReason=%q handoff=%v, want rules_untracked true", breakReason, handoffInc)
	}

	// M4: Turn 2 (agent-503) fails immediately with a provider 503 error and no useful work.
	f.agent("agent-503", "error", 1, `API Error: 503 {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)
	// Let the automatic retry (or next user turn) start.
	f.pass()

	// Find the retry turn queued for m2.
	var retryID string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE retry_of_turn_id = $1`, m2.TurnID).Scan(&retryID); err != nil {
		t.Fatalf("expected automatic retry turn for 503: %v", err)
	}
	_, aRetry := f.turnStartArgs(t, retryID)
	if !strings.Contains(aRetry.Prompt, "agent `agent-work`") ||
		!strings.Contains(aRetry.Prompt, "Found root cause in internal/bot/engine.go") ||
		!strings.Contains(aRetry.Prompt, "agent_id = 'agent-work'") {
		t.Errorf("retry handoff did not preserve earlier useful session agent-work:\n%s", aRetry.Prompt)
	}
	if !strings.Contains(aRetry.Prompt, "### Recent failed attempt(s)") || !strings.Contains(aRetry.Prompt, "agent-503") {
		t.Errorf("retry handoff did not mention failed attempt agent-503:\n%s", aRetry.Prompt)
	}
}
