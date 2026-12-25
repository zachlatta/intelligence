package bot

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// runGoalTurnToEnd dispatches the next queued turn for botSlug, marks it running on host-1,
// runs hook(turnID) while the turn is running, finishes it with Done (or Fail if failMsg != ""),
// and runs a settle + collect cycle.
func (f *engineFixture) runGoalTurnToEnd(botID string, hook func(turnID string), failMsg string) Turn {
	f.t.Helper()
	f.pass()
	cmds := f.commands(hostclient.BotTurnStartKind)
	if len(cmds) == 0 {
		f.t.Fatalf("expected bot_turn_start command")
	}
	last := cmds[len(cmds)-1]
	var args hostclient.BotTurnStartArgs
	if err := json.Unmarshal(last.Args, &args); err != nil {
		f.t.Fatal(err)
	}
	f.finish(last.ID, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-" + args.TurnID[:8], WorkspaceID: "wks-bot"}, "")
	f.clock.Add(2 * time.Second)
	if hook != nil {
		hook(args.TurnID)
	}
	var err error
	if failMsg != "" {
		_, err = f.s.Fail(f.ctx, f.ann, "host-1", args.TurnID, failMsg)
	} else {
		_, err = f.s.Done(f.ctx, f.ann, "host-1", args.TurnID, "round finished")
	}
	if err != nil {
		f.t.Fatalf("finish turn %s: %v", args.TurnID, err)
	}
	// Advance past settle window and run pass so settleTurn runs.
	f.clock.Add(2 * time.Second)
	f.pass()
	// Finish any workspace collect command so the next turn is unblocked.
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		var st string
		_ = f.d.Owner.QueryRow(f.ctx, `SELECT status FROM commands WHERE id = $1`, c.ID).Scan(&st)
		if st != hostclient.CommandSucceeded && st != hostclient.CommandFailed && st != hostclient.CommandExpired {
			f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
		}
	}
	t, err := f.s.GetTurn(f.ctx, f.ann, args.TurnID)
	if err != nil {
		f.t.Fatal(err)
	}
	return t
}

func TestGoalLifecycleAuditAndFIFOPromotion(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Slug: "builder", Name: "Builder", Provider: "claude", Model: "opus",
	})
	if err != nil {
		t.Fatal(err)
	}

	f.maxGoals("builder", 1)

	// Create goal 1 (starts active + queues round 1) and goal 2 (starts queued behind goal 1).
	g1, err := f.s.CreateGoal(f.ctx, f.ann, Owner("ann"), b.ID, CreateGoalInput{
		Objective: "Write full documentation and verify examples",
		Criteria:  "All examples compile and pass",
		MaxRounds: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if g1.Status != GoalActive {
		t.Fatalf("g1.Status = %q, want active", g1.Status)
	}
	g2, err := f.s.CreateGoal(f.ctx, f.ann, Owner("ann"), b.ID, CreateGoalInput{
		Objective: "Follow up on metrics dashboard",
	})
	if err != nil {
		t.Fatal(err)
	}
	if g2.Status != GoalQueued {
		t.Fatalf("g2.Status = %q, want queued", g2.Status)
	}

	// Round 1 (work): bot claims complete prematurely -> mandatory audit gate forces status=auditing!
	// Also marks turn quiet so no intermediate chat noise or notification is emitted.
	t1 := f.runGoalTurnToEnd(b.ID, func(turnID string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{
			GoalID:   g1.ID,
			Decision: GoalDecisionComplete,
			Progress: "Drafted docs and ran examples",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", turnID, "quiet intermediate"); err != nil {
			t.Fatal(err)
		}
	}, "")
	if t1.Kind != "goal" || t1.GoalPhase != GoalPhaseWork || t1.GoalRound != 1 {
		t.Fatalf("t1 = (%s, %s, %d), want (goal, work, 1)", t1.Kind, t1.GoalPhase, t1.GoalRound)
	}
	got1, _, err := f.s.GetGoal(f.ctx, f.ann, b.ID, g1.ID[:8])
	if err != nil {
		t.Fatal(err)
	}
	if got1.Status != GoalAuditing || got1.RoundCount != 1 || got1.AuditDone {
		t.Fatalf("after premature complete: status=%s round=%d auditDone=%v", got1.Status, got1.RoundCount, got1.AuditDone)
	}
	var notifCount int
	_ = f.d.Owner.QueryRow(f.ctx, `SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann).Scan(&notifCount)
	if notifCount != 0 {
		t.Fatalf("quiet intermediate round sent %d notifications, want 0", notifCount)
	}

	// Round 2 (audit): audit finds a gap and checkpoints continue -> loops back to active!
	f.clock.Add(3 * time.Second)
	t2 := f.runGoalTurnToEnd(b.ID, func(turnID string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{
			GoalID:   g1.ID,
			Decision: GoalDecisionContinue,
			Progress: "Found broken code snippet in section 2",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", turnID, ""); err != nil {
			t.Fatal(err)
		}
	}, "")
	if t2.GoalPhase != GoalPhaseAudit {
		t.Fatalf("t2.GoalPhase = %q, want audit", t2.GoalPhase)
	}
	got1, _, _ = f.s.GetGoal(f.ctx, f.ann, b.ID, g1.ID)
	if got1.Status != GoalActive || got1.RoundCount != 2 || got1.AuditDone {
		t.Fatalf("after failed audit: status=%s round=%d auditDone=%v", got1.Status, got1.RoundCount, got1.AuditDone)
	}

	// Round 3 (work): fix snippet and request audit.
	f.clock.Add(4 * time.Second)
	f.runGoalTurnToEnd(b.ID, func(turnID string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{
			GoalID:   g1.ID,
			Decision: GoalDecisionAudit,
			Progress: "Fixed section 2 snippet and re-ran tests",
		}); err != nil {
			t.Fatal(err)
		}
	}, "")
	got1, _, _ = f.s.GetGoal(f.ctx, f.ann, b.ID, g1.ID)
	if got1.Status != GoalAuditing {
		t.Fatalf("after audit decision: status=%s, want auditing", got1.Status)
	}

	// Round 4 (audit): passes -> completes goal 1, notifies, and promotes goal 2 to active!
	f.clock.Add(3 * time.Second)
	f.runGoalTurnToEnd(b.ID, func(turnID string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{
			GoalID:   g1.ID,
			Decision: GoalDecisionComplete,
			Progress: "Verified all snippets compile and pass",
		}); err != nil {
			t.Fatal(err)
		}
	}, "")
	got1, events, _ := f.s.GetGoal(f.ctx, f.ann, b.ID, g1.ID)
	if got1.Status != GoalCompleted || !got1.AuditDone || got1.CompletedAt == nil || got1.ElapsedMs <= 0 {
		t.Fatalf("after audit pass: status=%s auditDone=%v completedAt=%v elapsed=%d", got1.Status, got1.AuditDone, got1.CompletedAt, got1.ElapsedMs)
	}
	if len(events) < 6 {
		t.Fatalf("expected rich goal event log, got %d events", len(events))
	}
	got2, _, _ := f.s.GetGoal(f.ctx, f.ann, b.ID, g2.ID)
	if got2.Status != GoalActive {
		t.Fatalf("g2 should have been promoted to active, got %q", got2.Status)
	}
	_ = f.d.Owner.QueryRow(f.ctx, `SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann).Scan(&notifCount)
	if notifCount < 1 {
		t.Fatalf("expected bot_alert notification on goal completion, got %d", notifCount)
	}
}

func TestGoalStallAndMaxRoundsAutoPause(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Slug: "watcher", Name: "Watcher", Provider: "claude", Model: "opus",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Stall limit = 2: one made_progress=false + one implicit no-checkpoint -> auto-pause stalled.
	g, err := f.s.CreateGoal(f.ctx, f.ann, Owner("ann"), b.ID, CreateGoalInput{
		Objective:  "Investigate flaky check",
		MaxRounds:  10,
		StallLimit: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.runGoalTurnToEnd(b.ID, func(turnID string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{
			GoalID:       g.ID,
			Decision:     GoalDecisionContinue,
			Progress:     "No change yet",
			MadeProgress: boolPtr(false),
		}); err != nil {
			t.Fatal(err)
		}
	}, "")
	got, _, _ := f.s.GetGoal(f.ctx, f.ann, b.ID, g.ID)
	if got.Status != GoalActive || got.StallCount != 1 {
		t.Fatalf("after 1 stall: status=%s stall=%d", got.Status, got.StallCount)
	}

	// Round 2: turn succeeds WITHOUT calling checkpoint -> implicit stall #2 -> paused!
	f.clock.Add(4 * time.Second)
	f.runGoalTurnToEnd(b.ID, nil, "")
	got, _, _ = f.s.GetGoal(f.ctx, f.ann, b.ID, g.ID)
	if got.Status != GoalPaused || got.PauseReason != "stalled" || got.StallCount != 2 {
		t.Fatalf("after 2 stalls: status=%s reason=%s stall=%d", got.Status, got.PauseReason, got.StallCount)
	}

	// 2. Max rounds = 1: one forward-progress continue -> paused with max_rounds_reached.
	gMax, err := f.s.CreateGoal(f.ctx, f.ann, Owner("ann"), b.ID, CreateGoalInput{
		Objective: "Bounded task",
		MaxRounds: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.runGoalTurnToEnd(b.ID, func(turnID string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{
			GoalID:   gMax.ID,
			Decision: GoalDecisionContinue,
			Progress: "Did step 1",
		}); err != nil {
			t.Fatal(err)
		}
	}, "")
	gotMax, _, _ := f.s.GetGoal(f.ctx, f.ann, b.ID, gMax.ID)
	if gotMax.Status != GoalPaused || gotMax.PauseReason != "max_rounds_reached" {
		t.Fatalf("after max rounds: status=%s reason=%s", gotMax.Status, gotMax.PauseReason)
	}
}

func TestGoalNeedsInputAutoResumesOnOwnerReply(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Slug: "helper", Name: "Helper", Provider: "claude", Model: "opus", OwnerMain: new(bool),
	})
	if err != nil {
		t.Fatal(err)
	}
	g, err := f.s.CreateGoal(f.ctx, f.ann, Owner("ann"), b.ID, CreateGoalInput{
		Objective: "Plan offsite venue",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.runGoalTurnToEnd(b.ID, func(turnID string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{
			GoalID:   g.ID,
			Decision: GoalDecisionNeedsInput,
			Progress: "Need budget ceiling",
			Reason:   "What is the maximum budget per person?",
		}); err != nil {
			t.Fatal(err)
		}
	}, "")
	got, _, _ := f.s.GetGoal(f.ctx, f.ann, b.ID, g.ID)
	if got.Status != GoalNeedsInput || got.BlockedReason == "" {
		t.Fatalf("status=%s blocked=%q", got.Status, got.BlockedReason)
	}

	if f.count(`SELECT count(*) FROM notification_events WHERE card_kind='goal' AND card_id=$1 AND card_closed_at IS NULL`, g.ID) != 1 {
		t.Fatal("missing goal notice")
	}
	// Owner sends a normal reply in the same thread -> auto-resumes goal and queues a goal turn!
	msg, err := f.s.PostMessage(f.ctx, f.ann, Owner("ann"), b.ID, g.ThreadID, "Keep it under $150 per person.")
	if err != nil {
		t.Fatal(err)
	}
	got, _, _ = f.s.GetGoal(f.ctx, f.ann, b.ID, g.ID)
	if got.Status != GoalActive || got.BlockedReason != "" {
		t.Fatalf("after owner reply: status=%s blocked=%q", got.Status, got.BlockedReason)
	}
	turn, err := f.s.GetTurn(f.ctx, f.ann, msg.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Kind != "goal" || turn.GoalID == nil || *turn.GoalID != g.ID {
		t.Fatalf("resumed turn = (%s, %v), want goal for %s", turn.Kind, turn.GoalID, g.ID)
	}
	// Dispatch the turn and verify the prompt carries BOTH the Active Goal and the owner's reply.
	f.pass()
	if f.count(`SELECT count(*) FROM notification_events WHERE card_kind='goal' AND card_id=$1 AND card_closed_at IS NOT NULL`, g.ID) != 1 {
		t.Fatal("goal notice still open")
	}
	cmds := f.commands(hostclient.BotTurnStartKind)
	var args hostclient.BotTurnStartArgs
	_ = json.Unmarshal(cmds[len(cmds)-1].Args, &args)
	if !strings.Contains(args.TurnPrompt, "Active Goal") || !strings.Contains(args.TurnPrompt, "$150 per person") {
		t.Fatalf("resumed goal turn prompt missing goal or owner reply:\n%s", args.TurnPrompt)
	}
}

func TestGoalSlashCommandsZeroTurns(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Slug: "slashbot", Name: "SlashBot", Provider: "claude", Model: "opus",
	})
	if err != nil {
		t.Fatal(err)
	}

	turnCount := func() int {
		var n int
		_ = f.d.Owner.QueryRow(f.ctx, `SELECT count(*) FROM bot_turns WHERE bot_id = $1`, b.ID).Scan(&n)
		return n
	}

	// /goal status and /goal list burn zero turns.
	for _, cmd := range []string{"/goal", "/goal status", "/goal list"} {
		m, err := f.s.PostMessage(f.ctx, f.ann, Owner("ann"), b.ID, "", cmd)
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		if m.TurnID != "" {
			t.Fatalf("%s queued turn %s, want none", cmd, m.TurnID)
		}
	}
	if turnCount() != 0 {
		t.Fatalf("turnCount = %d after status/list, want 0", turnCount())
	}

	// /goal <objective> creates an active goal and queues round 1.
	if _, err := f.s.PostMessage(f.ctx, f.ann, Owner("ann"), b.ID, "", "/goal Audit weekly release notes"); err != nil {
		t.Fatal(err)
	}
	goals, err := f.s.ListGoals(f.ctx, f.ann, b.ID, "open", 10)
	if err != nil || len(goals) != 1 || goals[0].Status != GoalActive {
		t.Fatalf("goals = %+v, err=%v", goals, err)
	}
	if turnCount() != 1 {
		t.Fatalf("turnCount = %d after /goal <objective>, want 1", turnCount())
	}

	// /goal pause and /goal cancel burn zero additional turns.
	if _, err := f.s.PostMessage(f.ctx, f.ann, Owner("ann"), b.ID, "", "/goal pause"); err != nil {
		t.Fatal(err)
	}
	g, _, _ := f.s.GetGoal(f.ctx, f.ann, b.ID, goals[0].ID)
	if g.Status != GoalPaused {
		t.Fatalf("after /goal pause: status=%s", g.Status)
	}
	if _, err := f.s.PostMessage(f.ctx, f.ann, Owner("ann"), b.ID, "", "/goal resume"); err != nil {
		t.Fatal(err)
	}
	g, _, _ = f.s.GetGoal(f.ctx, f.ann, b.ID, goals[0].ID)
	if g.Status != GoalActive {
		t.Fatalf("after /goal resume: status=%s", g.Status)
	}
	if _, err := f.s.PostMessage(f.ctx, f.ann, Owner("ann"), b.ID, "", "/goal cancel"); err != nil {
		t.Fatal(err)
	}
	g, _, _ = f.s.GetGoal(f.ctx, f.ann, b.ID, goals[0].ID)
	if g.Status != GoalCanceled {
		t.Fatalf("after /goal cancel: status=%s", g.Status)
	}
	if turnCount() != 1 {
		t.Fatalf("slash commands queued extra turns: got %d, want 1", turnCount())
	}
}

func TestGoalSelfCreateAndPrimaryDelegate(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	chief, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Slug: "chief", Name: "Chief", Primary: true, Provider: "claude", Model: "opus",
	})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Slug: "ops", Name: "Ops", Provider: "claude", Model: "opus",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Owner sends a broad request to Chief; mid-turn Chief self-creates a goal AND delegates a goal to Ops.
	if _, err := f.s.PostMessage(f.ctx, f.ann, Owner("ann"), chief.ID, "", "Coordinate Q4 migration across teams"); err != nil {
		t.Fatal(err)
	}
	var selfGoalID string
	var delegatedGoalID string
	f.runGoalTurnToEnd(chief.ID, func(turnID string) {
		sg, err := f.s.HostCreateGoal(f.ctx, f.ann, "host-1", turnID, CreateGoalInput{
			Title:     "Coordinate Q4 migration",
			Objective: "Track Q4 migration across teams",
			Criteria:  "All services migrated and verified",
		})
		if err != nil {
			t.Fatal(err)
		}
		selfGoalID = sg.ID
		res, err := f.s.DelegateWithOptions(f.ctx, f.ann, "host-1", turnID, spec.Slug, "Verify cluster health before migration", DelegateOptions{
			AsGoal:   true,
			Title:    "Cluster health check",
			Criteria: "All nodes healthy and zero alerts",
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Goal == nil || res.Goal.CreatedBy != GoalCreatedByDelegate {
			t.Fatalf("delegated goal = %+v", res.Goal)
		}
		delegatedGoalID = res.Goal.ID
	}, "")

	sg, _, err := f.s.GetGoal(f.ctx, f.ann, chief.ID, selfGoalID)
	if err != nil {
		t.Fatal(err)
	}
	if sg.CreatedBy != GoalCreatedByBot || sg.Status != GoalActive {
		t.Fatalf("self-created goal = (%s, %s), want (bot, active)", sg.CreatedBy, sg.Status)
	}
	dg, _, err := f.s.GetGoal(f.ctx, f.ann, spec.ID, delegatedGoalID)
	if err != nil {
		t.Fatal(err)
	}
	if dg.CreatedBy != GoalCreatedByDelegate || dg.CreatedByBotID == nil || *dg.CreatedByBotID != chief.ID {
		t.Fatalf("delegated goal = (%s, %v)", dg.CreatedBy, dg.CreatedByBotID)
	}
}

func TestGoalNotificationBehavior(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Slug: "notifier", Name: "Notifier", Provider: "claude", Model: "opus",
	})
	if err != nil {
		t.Fatal(err)
	}

	countKind := func(kind string) int {
		var n int
		_ = f.d.Owner.QueryRow(f.ctx, `SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = $2`, f.ann, kind).Scan(&n)
		return n
	}

	// 1. A kind='message' turn that self-creates a goal, checkpoints continue, and replies
	// MUST still emit a bot_reply notification.
	if _, err := f.s.PostMessage(f.ctx, f.ann, Owner("ann"), b.ID, "", "Please migrate the docs site"); err != nil {
		t.Fatal(err)
	}
	var goalID string
	tr1 := f.runGoalTurnToEnd(b.ID, func(turnID string) {
		g, err := f.s.HostCreateGoal(f.ctx, f.ann, "host-1", turnID, CreateGoalInput{Objective: "Migrate docs site"})
		if err != nil {
			t.Fatal(err)
		}
		goalID = g.ID
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{
			GoalID:   g.ID,
			Decision: GoalDecisionContinue,
			Progress: "Started migration",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", turnID, "On it: I created a goal and started step 1."); err != nil {
			t.Fatal(err)
		}
	}, "")
	if tr1.Kind != "message" || !tr1.Replied {
		t.Fatalf("tr1 = (%s, replied=%v), want (message, true)", tr1.Kind, tr1.Replied)
	}
	if got := countKind("bot_reply"); got != 1 {
		t.Fatalf("bot_reply notifications after message turn with goal checkpoint = %d, want 1", got)
	}

	// 2. A non-quiet continue goal round with no owner message and no bot notify sends 0 notices
	// and does not count as unread.
	f.clock.Add(4 * time.Second)
	tr2 := f.runGoalTurnToEnd(b.ID, func(turnID string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{
			GoalID:   goalID,
			Decision: GoalDecisionContinue,
			Progress: "Finished section 1",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", turnID, "Quick update: section 1 is live."); err != nil {
			t.Fatal(err)
		}
	}, "")
	if tr2.Kind != "goal" || !tr2.Replied {
		t.Fatalf("tr2 = (%s, replied=%v), want (goal, true)", tr2.Kind, tr2.Replied)
	}
	if got := countKind("bot_alert"); got != 0 {
		t.Fatalf("bot_alert notifications after non-quiet goal reply with no owner message = %d, want 0", got)
	}

	// 3. A quiet continue goal round sends 0 additional notifications.
	f.clock.Add(4 * time.Second)
	tr3 := f.runGoalTurnToEnd(b.ID, func(turnID string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turnID, CheckpointInput{
			GoalID:   goalID,
			Decision: GoalDecisionContinue,
			Progress: "Working on section 2 silently",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", turnID, "quiet intermediate"); err != nil {
			t.Fatal(err)
		}
	}, "")
	if tr3.Kind != "goal" || tr3.Replied {
		t.Fatalf("tr3 = (%s, replied=%v), want (goal, false)", tr3.Kind, tr3.Replied)
	}
	if got := countKind("bot_alert"); got != 0 {
		t.Fatalf("bot_alert notifications after quiet goal round = %d, want 0", got)
	}
}
