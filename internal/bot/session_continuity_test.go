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
	if !strings.Contains(a2.TurnPrompt, "## Updated core files (read these first)") ||
		!strings.Contains(a2.TurnPrompt, "`SOUL.md` (changed)") ||
		!strings.Contains(a2.TurnPrompt, "## Other changed bot files (read only if needed)") ||
		!strings.Contains(a2.TurnPrompt, "`"+hostclient.BotSkillPath("triage")+"` (added)") {
		t.Errorf("turn 2 TurnPrompt missing split core/other changed files notice:\n%s", a2.TurnPrompt)
	}
	if strings.Contains(a2.Prompt, "## Updated core files (read these first)") {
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

func TestContinuingSessionAwayNoteGoalsRosterAndNeverFalselyDeleted(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief-z")
	// Make b the primary bot so its Roster is populated.
	f.exec(`UPDATE bots SET is_primary = true WHERE id = $1`, b.ID)
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, "SOUL.md", "v1 soul", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, "pages/week.md", "v1 week", ""); err != nil {
		t.Fatal(err)
	}

	// Turn 1
	m1, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Morning check")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c1, _ := f.turnStartArgs(t, m1.TurnID)
	f.finish(c1, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-z1"}, "")
	f.agent("agent-z1", "idle", 1, "Good morning.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// Turn 2 within 1 hour (30m later): awayNote MUST be omitted, but updated OpenGoals & Roster appear (Z1 + Z2).
	f.clock.Add(30 * time.Minute)
	// Add a second specialist bot and an open goal between turns.
	_ = f.bot(f.ann, "specialist-z")
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{
		Title: "Ship release", Objective: "Verify release checklist", Criteria: "All checks green",
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Quick follow-up")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c2, a2 := f.turnStartArgs(t, m2.TurnID)
	if a2.ReuseAgentID != "agent-z1" {
		t.Fatalf("turn 2 ReuseAgentID = %q, want agent-z1", a2.ReuseAgentID)
	}
	if strings.Contains(a2.TurnPrompt, "since your last turn") {
		t.Errorf("Z1: TurnPrompt should omit awayNote at 30m:\n%s", a2.TurnPrompt)
	}
	if !strings.Contains(a2.TurnPrompt, "### Your current open goals") || !strings.Contains(a2.TurnPrompt, g.Title) {
		t.Errorf("Z2: TurnPrompt missing fresh OpenGoals:\n%s", a2.TurnPrompt)
	}
	if !strings.Contains(a2.TurnPrompt, "## Your Bot Roster (live)") || !strings.Contains(a2.TurnPrompt, "specialist-z") {
		t.Errorf("Z2: TurnPrompt missing fresh Roster:\n%s", a2.TurnPrompt)
	}
	f.finish(c2, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-z1", Reused: true}, "")
	f.agent("agent-z1", "idle", 2, "Noted.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	// Z4a: Leave Turn 2's collect failed / end_files NULL while updating pages/week.md in bot_files.
	f.exec(`UPDATE bot_turns SET end_files = NULL, collected_at = $2 WHERE id = $1`, m2.TurnID, f.clock.Now())
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, "pages/week.md", "v2 week", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, "SOUL.md", "v2 soul", ""); err != nil {
		t.Fatal(err)
	}

	// Turn 3 after >1 hour (2h 15m later): awayNote MUST appear (Z1), core vs non-core split (Z3),
	// and pages/week.md with NULL end_files is "changed", NEVER "deleted" (Z4a).
	f.clock.Add(2*time.Hour + 15*time.Minute)
	m3, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Back after lunch")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	_, a3 := f.turnStartArgs(t, m3.TurnID)
	if !strings.Contains(a3.TurnPrompt, "since your last turn") || !strings.Contains(a3.TurnPrompt, "check it again before relying on it") {
		t.Errorf("Z1: TurnPrompt missing awayNote after >1h:\n%s", a3.TurnPrompt)
	}
	if !strings.Contains(a3.TurnPrompt, "## Updated core files (read these first)") ||
		!strings.Contains(a3.TurnPrompt, "`SOUL.md` (changed)") {
		t.Errorf("Z3: TurnPrompt missing core read-first section:\n%s", a3.TurnPrompt)
	}
	if !strings.Contains(a3.TurnPrompt, "## Other changed bot files (read only if needed)") ||
		!strings.Contains(a3.TurnPrompt, "`pages/week.md` (changed)") {
		t.Errorf("Z3/Z4a: TurnPrompt missing non-core changed section for pages/week.md:\n%s", a3.TurnPrompt)
	}
	if strings.Contains(a3.TurnPrompt, "(deleted)") {
		t.Errorf("Z4a: existing file falsely reported as deleted when end_files was NULL:\n%s", a3.TurnPrompt)
	}
}

func TestOmittedFileDueToAttachmentBudgetNeverReportedDeleted(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "budget-z")
	chunk := strings.Repeat("x", 220<<10)
	for _, name := range []string{"pages/a.md", "pages/b.md", "pages/c.md", "pages/d.md", "pages/e.md", "pages/f.md", "pages/z-large.md"} {
		if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, name, chunk, ""); err != nil {
			t.Fatal(err)
		}
	}
	m1, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Turn 1")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c1, _ := f.turnStartArgs(t, m1.TurnID)
	f.finish(c1, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-b1"}, "")
	f.agent("agent-b1", "idle", 1, "Done.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// Attach two 4 MiB images (8 MiB raw -> ~10.67 MiB base64, leaving ~1.33 MiB file budget)
	// so pages/z-large.md is omitted from args.Files for budget.
	blob := make([]byte, 4<<20)
	var refs []string
	for i := 0; i < 2; i++ {
		var id string
		if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO attachments (account_id, name, media_type, data) VALUES ($1, 'huge.png', 'image/png', $2) RETURNING id::text`,
			f.ann, blob).Scan(&id); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, "[attachment:"+id+"]")
	}
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Look at "+strings.Join(refs, " "))
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	_, a2 := f.turnStartArgs(t, m2.TurnID)
	// Confirm pages/z-large.md was omitted from args.Files, yet NOT called deleted in TurnPrompt.
	for _, bf := range a2.Files {
		if bf.Path == "pages/z-large.md" {
			t.Fatalf("expected pages/z-large.md to be omitted from args.Files under tight attachment budget")
		}
	}
	if strings.Contains(a2.TurnPrompt, "pages/z-large.md") || strings.Contains(a2.TurnPrompt, "(deleted)") {
		t.Errorf("Z4b: budget-omitted file was falsely reported as deleted:\n%s", a2.TurnPrompt)
	}
}

func TestContinuingEmptyGoalsAttachmentResolutionAndNeutralization(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief-b")
	f.exec(`UPDATE bots SET is_primary = true WHERE id = $1`, b.ID)
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, "SOUL.md", "v1 soul", ""); err != nil {
		t.Fatal(err)
	}
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{
		Title: "Initial goal", Objective: "Finish task", Criteria: "Done",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Turn 1 starts with an open goal.
	m1, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Start")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c1, _ := f.turnStartArgs(t, m1.TurnID)
	f.finish(c1, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-b1"}, "")
	f.agent("agent-b1", "idle", 1, "Started.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// Cancel the goal, change SOUL.md, wait 3 hours, and attach a real image on Turn 2.
	f.exec(`UPDATE bot_goals SET status = 'canceled' WHERE id = $1`, g.ID)
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, b.ID, "SOUL.md", "v2 soul", ""); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(3 * time.Hour)
	var attID string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO attachments (account_id, name, media_type, data) VALUES ($1, 'shot.png', 'image/png', $2) RETURNING id::text`,
		f.ann, []byte("fakepng")).Scan(&attID); err != nil {
		t.Fatal(err)
	}
	attRef := "[attachment:" + attID + "]"
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Please check "+attRef)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c2, a2 := f.turnStartArgs(t, m2.TurnID)

	// B1: Continuing turn explicitly reports no open goals ("None.").
	if !strings.Contains(a2.TurnPrompt, "### Your current open goals (avoid creating duplicates)\n\nNone.") {
		t.Errorf("B1: continuing TurnPrompt should explicitly report empty open goals:\n%s", a2.TurnPrompt)
	}
	// B2: Both TurnPrompt and Prompt (fallback/new-session) resolved the attachment to a file path.
	if len(a2.Attachments) != 1 || a2.Attachments[0].ID != attID {
		t.Fatalf("B2: expected 1 resolved attachment %s, got %+v", attID, a2.Attachments)
	}
	wantPath := a2.Attachments[0].Path()
	if !strings.Contains(a2.TurnPrompt, wantPath) || strings.Contains(a2.TurnPrompt, attRef) {
		t.Errorf("B2: TurnPrompt did not resolve attachment:\n%s", a2.TurnPrompt)
	}
	turnMarker := "--- Turn " + m2.TurnID + " ("
	idx := strings.LastIndex(a2.Prompt, turnMarker)
	if idx < 0 || !strings.Contains(a2.Prompt[idx:], wantPath) || strings.Contains(a2.Prompt[idx:], attRef) {
		t.Errorf("B2: Prompt turn section did not resolve attachment:\n%s", a2.Prompt)
	}

	f.finish(c2, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-b1", Reused: true}, "")
	f.agent("agent-b1", "idle", 2, "Checked.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// B2 (new session after rules change): attachment still resolves in Prompt.
	f.exec(`UPDATE bot_turns SET prompt_rules_hash = 'oldruleshash0000' WHERE id = $1`, m2.TurnID)
	m3, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "After deploy "+attRef)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c3, a3 := f.turnStartArgs(t, m3.TurnID)
	if a3.ReuseAgentID != "" {
		t.Fatalf("expected fresh session after rules change, got ReuseAgentID=%q", a3.ReuseAgentID)
	}
	idx3 := strings.LastIndex(a3.Prompt, "--- Turn "+m3.TurnID+" (")
	if idx3 < 0 || !strings.Contains(a3.Prompt[idx3:], wantPath) || strings.Contains(a3.Prompt[idx3:], attRef) {
		t.Errorf("B2: new-session Prompt after rules change did not resolve attachment:\n%s", a3.Prompt)
	}
	f.finish(c3, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-b2"}, "")
	f.agent("agent-b2", "idle", 1, "OK.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collectAll(t)

	// B3: Unavailable [attachment:...] in a paused goal's progress or a roster bot's role must not
	// block an unrelated chat turn or trigger attachment resolution.
	g2, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{
		Title: "Paused goal", Objective: "Wait", Criteria: "Done",
	})
	if err != nil {
		t.Fatal(err)
	}
	badGoalRef := "[attachment:99999999-9999-4999-8999-999999999999]"
	badRosterRef := "[attachment:88888888-8888-4888-8888-888888888888]"
	f.exec(`UPDATE bot_goals SET status = 'paused', last_progress = $2 WHERE id = $1`, g2.ID, "Saw "+badGoalRef)
	spec := f.bot(f.ann, "spec-b")
	f.exec(`UPDATE bots SET role = $2 WHERE id = $1`, spec.ID, "Handles "+badRosterRef)

	m4, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, "", "Hello again")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	_, a4 := f.turnStartArgs(t, m4.TurnID)
	if len(a4.Attachments) != 0 {
		t.Errorf("B3: unrelated turn resolved unexpected attachments: %+v", a4.Attachments)
	}
	if strings.Contains(a4.TurnPrompt, badGoalRef) || strings.Contains(a4.TurnPrompt, badRosterRef) {
		t.Errorf("B3: TurnPrompt kept raw [attachment:...] in goal/roster:\n%s", a4.TurnPrompt)
	}
	if !strings.Contains(a4.TurnPrompt, "[attachment, not sent again:") {
		t.Errorf("B3: TurnPrompt missing neutralized attachment note:\n%s", a4.TurnPrompt)
	}
}
