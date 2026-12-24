package bot

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Newly created bots default to two parallel turns (one always kept for chat), while explicit
// maxTurns: 1 still makes a single-lane bot and existing bots with max_turns NULL or 1 stay at 1.
func TestNewBotDefaultsToTwoMaxTurnsWithoutChangingExistingBots(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.laneHosts()

	// Simulate an existing live bot created before this change (max_turns IS NULL) and one at 1.
	var existingNullID, existingOneID string
	var existingUpdatedAt time.Time
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, max_turns, created_at, updated_at)
		VALUES ($1, 'legacy-null', 'Legacy Null', 'claude', 'claude-opus-5-5', 'claude', 'claude-haiku-5-5', NULL, $2, $2)
		RETURNING id::text, updated_at`, f.ann, t0).Scan(&existingNullID, &existingUpdatedAt); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO bot_threads (account_id, bot_id, title, is_default) VALUES ($1, $2, 'Main', true)`, f.ann, existingNullID)
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model, max_turns, created_at, updated_at)
		VALUES ($1, 'legacy-one', 'Legacy One', 'claude', 'claude-opus-5-5', 'claude', 'claude-haiku-5-5', 1, $2, $2)
		RETURNING id::text`, f.ann, t0).Scan(&existingOneID); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO bot_threads (account_id, bot_id, title, is_default) VALUES ($1, $2, 'Main', true)`, f.ann, existingOneID)

	// Newly created bot without MaxTurns defaults to NewBotDefaultMaxTurns (2).
	fresh, err := f.s.Create(f.ctx, f.ann, owner, spec("fresh"))
	if err != nil {
		t.Fatal(err)
	}
	if fresh.MaxTurns != NewBotDefaultMaxTurns || fresh.turnsAtOnce() != 2 {
		t.Fatalf("fresh bot maxTurns = %d (turnsAtOnce %d), want 2", fresh.MaxTurns, fresh.turnsAtOnce())
	}
	var stored int
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(max_turns, 0) FROM bots WHERE id = $1`, fresh.ID).Scan(&stored); err != nil || stored != 2 {
		t.Fatalf("fresh bot stored max_turns = %d (%v), want 2", stored, err)
	}

	// Explicit MaxTurns: 1 still creates a single-lane bot (e.g., canary).
	singleSpec := spec("canary")
	singleSpec.MaxTurns = 1
	canary, err := f.s.Create(f.ctx, f.ann, owner, singleSpec)
	if err != nil {
		t.Fatal(err)
	}
	if canary.MaxTurns != 1 || !canary.oneAtATime() {
		t.Fatalf("canary bot maxTurns = %d, oneAtATime = %v, want 1 and true", canary.MaxTurns, canary.oneAtATime())
	}

	// Explicit MaxTurns: 4 is honored; out-of-range values are rejected.
	fourSpec := spec("busy")
	fourSpec.MaxTurns = 4
	busy, err := f.s.Create(f.ctx, f.ann, owner, fourSpec)
	if err != nil || busy.MaxTurns != 4 {
		t.Fatalf("busy bot maxTurns = %d (%v), want 4", busy.MaxTurns, err)
	}
	for _, badVal := range []int{-1, 21} {
		bs := spec("bad-turns")
		bs.MaxTurns = badVal
		_, err := f.s.Create(f.ctx, f.ann, owner, bs)
		wantStatus(t, err, 400)
		if !strings.Contains(err.Error(), "2 for new bots") {
			t.Errorf("bad maxTurns error = %q, want mention of new-bot default 2", err)
		}
	}

	// A brand-new bot can answer chat while a goal round runs.
	_, freshRound := f.goalRound("fresh", "Audit everything", "agent-fresh-goal")
	freshChat := f.say("fresh", "", "Quick status?")
	f.pass()
	if _, _, ok := f.started(freshChat); !ok {
		t.Fatal("fresh bot with default max_turns=2 did not start chat beside a running goal")
	}
	f.end(freshRound, nil)

	// Existing NULL and 1 bots stay at 1 (and updated_at untouched): chat waits while a goal runs.
	for _, slug := range []string{"legacy-null", "legacy-one"} {
		b, err := f.s.Get(f.ctx, f.ann, slug)
		if err != nil {
			t.Fatal(err)
		}
		if b.turnsAtOnce() != 1 || !b.oneAtATime() {
			t.Fatalf("%s: turnsAtOnce=%d oneAtATime=%v, want 1 and true", slug, b.turnsAtOnce(), b.oneAtATime())
		}
		_, round := f.goalRound(slug, "Work", "agent-"+slug)
		chat := f.say(slug, "", "Hi")
		f.pass()
		if _, _, ok := f.started(chat); ok {
			t.Fatalf("%s started chat beside a running goal", slug)
		}
		f.end(round, nil)
	}
	var afterUpdatedAt time.Time
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT updated_at FROM bots WHERE id = $1`, existingNullID).Scan(&afterUpdatedAt); err != nil {
		t.Fatal(err)
	}
	if !afterUpdatedAt.Equal(existingUpdatedAt) {
		t.Errorf("existing bot updated_at changed from %v to %v", existingUpdatedAt, afterUpdatedAt)
	}

	// bot_create proposal defaults to 2 and honors explicit 1; bot_update on an existing NULL bot
	// leaves it at NULL (1).
	if err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
		_, before, proposed, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_create", "", "",
			json.RawMessage(`{"slug":"prop-default","name":"Prop Default","provider":"claude","model":"claude-opus-5-5"}`))
		if err != nil {
			return err
		}
		id, _, stale, err := f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_create", "", before, proposed)
		if err != nil || stale {
			t.Fatalf("apply default create: stale=%v err=%v", stale, err)
		}
		if b, err := loadBot(f.ctx, tx, f.ann, id, false); err != nil || b.MaxTurns != 2 {
			t.Fatalf("proposed default bot maxTurns = %d (%v), want 2", b.MaxTurns, err)
		}

		_, before1, proposed1, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_create", "", "",
			json.RawMessage(`{"slug":"prop-one","name":"Prop One","provider":"claude","model":"claude-opus-5-5","maxTurns":1}`))
		if err != nil {
			return err
		}
		id1, _, stale1, err := f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_create", "", before1, proposed1)
		if err != nil || stale1 {
			t.Fatalf("apply maxTurns=1 create: stale=%v err=%v", stale1, err)
		}
		if b, err := loadBot(f.ctx, tx, f.ann, id1, false); err != nil || b.MaxTurns != 1 {
			t.Fatalf("proposed single-lane bot maxTurns = %d (%v), want 1", b.MaxTurns, err)
		}

		_, ub, up, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_update", existingNullID, "",
			json.RawMessage(`{"role":"Updated role"}`))
		if err != nil {
			return err
		}
		if _, _, stale, err := f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_update", existingNullID, ub, up); err != nil || stale {
			t.Fatalf("apply role-only update on existing bot: stale=%v err=%v", stale, err)
		}
		if b, err := loadBot(f.ctx, tx, f.ann, existingNullID, false); err != nil || b.MaxTurns != 0 || b.turnsAtOnce() != 1 {
			t.Fatalf("existing bot after role-only update: maxTurns=%d turnsAtOnce=%d (%v)", b.MaxTurns, b.turnsAtOnce(), err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Non-legacy bots get first-turn onboarding guidance on their very first owner message and the
// fast-acknowledgment rule on owner-message turns only (never on routines, goals, heartbeats,
// other-bot messages, or legacy_prompt bots).
func TestPromptFirstTurnOnboardingAndFastAck(t *testing.T) {
	t.Parallel()
	bt := Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "scout", Name: "Scout", Runtime: RuntimePaseo, MaxTurns: 2}
	tr := Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"}
	msgs := []Message{{ID: 1, Role: "user", Origin: OriginOwner, Body: "Track weekly server backups and alert me if one fails."}}

	sys, firstTurn := BuildPrompt(PromptInput{Bot: bt, Turn: tr, Messages: msgs, FirstOwnerTurn: true})
	if strings.Contains(sys, ">20s") || strings.Contains(sys, "--ack") {
		t.Errorf("fast-ack rule must not be in shared system prompt:\n%s", sys)
	}
	for _, want := range []string{
		">20s",
		"intelligence bot reply --ack",
		"<30s",
		"## First-turn setup",
		"keep what is already specific",
		"SOUL.md",
		"USER.md",
		"AGENTS.md",
		hostclient.BotSkillPath("<name>"),
		"YAML",
		"PDW",
		"--gate",
	} {
		if !strings.Contains(firstTurn, want) {
			t.Errorf("first-turn prompt lacks %q:\n%s", want, firstTurn)
		}
	}

	// Subsequent owner-message turns keep fast-ack but omit first-turn setup.
	_, laterTurn := BuildPrompt(PromptInput{Bot: bt, Turn: tr, Messages: msgs, FirstOwnerTurn: false})
	if strings.Contains(laterTurn, "## First-turn setup") {
		t.Errorf("non-first turn should not include First-turn setup:\n%s", laterTurn)
	}
	if !strings.Contains(laterTurn, "intelligence bot reply --ack") {
		t.Errorf("owner-message turn missing fast-ack guidance:\n%s", laterTurn)
	}

	// Routine, goal, heartbeat, and other-bot turns never get fast-ack or first-turn setup.
	for name, in := range map[string]PromptInput{
		"routine":   {Bot: bt, Turn: Turn{ID: tr.ID, Kind: "routine"}, Routine: &Routine{Name: "Sweep", Instructions: "Check."}},
		"goal":      {Bot: bt, Turn: Turn{ID: tr.ID, Kind: "goal"}, Goal: &Goal{ID: "77777777-8888-4999-8aaa-000000000000", Title: "Audit"}},
		"heartbeat": {Bot: bt, Turn: Turn{ID: tr.ID, Kind: "heartbeat"}},
		"other bot": {Bot: bt, Turn: tr, Messages: []Message{{ID: 2, Role: "user", Origin: OriginBot, Author: "bot:chief", Body: "Status?"}}},
		"ext agent": {Bot: bt, Turn: tr, Messages: []Message{{ID: 3, Role: "user", Origin: OriginExternalUntrusted, Author: "agent:x", Body: "Ping"}}},
	} {
		s, tp := BuildPrompt(in)
		if strings.Contains(s, "--ack") || strings.Contains(tp, "--ack") || strings.Contains(tp, ">20s") || strings.Contains(tp, "## First-turn setup") {
			t.Errorf("%s turn unexpectedly included fast-ack or first-turn setup:\n%s", name, tp)
		}
	}

	// Legacy prompt bots omit both fast-ack and first-turn setup.
	legacy := bt
	legacy.LegacyPrompt = true
	legSys, legTurn := BuildPrompt(PromptInput{Bot: legacy, Turn: tr, Messages: msgs, FirstOwnerTurn: true})
	if strings.Contains(legSys, ">20s") || strings.Contains(legTurn, ">20s") || strings.Contains(legTurn, "--ack") || strings.Contains(legTurn, "## First-turn setup") {
		t.Errorf("legacy prompt bot should omit fast-ack and first-turn setup")
	}

	// All starter templates guide self-setup, YAML skill frontmatter, and the two-tier split.
	for _, tmpl := range Templates {
		files := templateFiles(tmpl, "Scout", "Watches weekly backups.")
		joined := ""
		for _, f := range files {
			joined += "\n" + f.Content
		}
		for _, want := range []string{"SOUL.md", "USER.md", "AGENTS.md", "YAML", "PDW", hostclient.BotSkillPath("<name>")} {
			if !strings.Contains(joined, want) {
				t.Errorf("template %s lacks %q", tmpl, want)
			}
		}
	}
}

// A brand-new unpinned bot (host == "") with a model group defaults to max_turns = 2, picks an
// always-on connected host eligible for its model group on message 1, gets first-turn onboarding
// once, and skips it on message 2.
func TestFreshUnpinnedBotFirstTurnPlacementOnboardingAndSecondTurn(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.exec(`UPDATE hosts SET archived_at = now() WHERE name = 'host-1'`)
	for _, h := range []string{"a-laptop", "offline-host", "draining-host", "ineligible-host", "ready-host"} {
		f.host(f.ann, h)
	}
	f.exec(`UPDATE hosts SET bot_lanes = true`)
	f.exec(`UPDATE hosts SET intermittent = true WHERE name = 'a-laptop'`)
	f.exec(`UPDATE hosts SET connected = false WHERE name = 'offline-host'`)
	f.exec(`UPDATE hosts SET draining = true WHERE name = 'draining-host'`)

	models := &fakeModels{t: t, hosts: map[string]workflow.ModelChoice{
		"a-laptop":        choice("claude", "claude-opus-5-5", "high"),
		"offline-host":    choice("claude", "claude-opus-5-5", "high"),
		"draining-host":   choice("claude", "claude-opus-5-5", "high"),
		"ineligible-host": {Message: "No eligible model on ineligible-host."},
		"ready-host":      choice("claude", "claude-opus-5-5", "high"),
	}}
	f.e.Models = models
	groupID := f.modelGroup(f.ann, "Frontier Models", "frontier_models_model")

	created, err := f.s.Create(f.ctx, f.ann, owner, Spec{
		Slug:       "ops-helper",
		Name:       "Ops Helper",
		Role:       "Tracks service health.",
		Template:   TemplateMonitor,
		ModelGroup: groupID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Host != "" || created.MaxTurns != 2 || created.LegacyPrompt {
		t.Fatalf("created bot = host:%q maxTurns:%d legacy:%v, want '', 2, false", created.Host, created.MaxTurns, created.LegacyPrompt)
	}

	m1 := f.post("ops-helper", "Watch the example API status page every hour and alert me on errors.")
	f.pass()
	host1, a1 := f.startedOn(m1.TurnID)
	if host1 != "ready-host" || a1.Provider != "claude" || a1.Model != "claude-opus-5-5" {
		t.Fatalf("first turn placed on %s with %s/%s, want ready-host claude/claude-opus-5-5", host1, a1.Provider, a1.Model)
	}
	if !strings.Contains(a1.TurnPrompt, "## First-turn setup") || !strings.Contains(a1.TurnPrompt, "intelligence bot reply --ack") {
		t.Errorf("first turn TurnPrompt missing First-turn setup or fast-ack:\n%s", a1.TurnPrompt)
	}
	if !strings.Contains(a1.Prompt, "several threads at once") {
		t.Errorf("first turn Prompt missing multi-turn guidance")
	}

	// Finish turn 1; turn 2 continues warm on ready-host and does not repeat First-turn setup.
	f.warm(m1.TurnID)
	f.pass()
	f.landCollects() // the main chat has a folder of its own, which must be back first
	m2 := f.post("ops-helper", "How does it look right now?")
	f.pass()
	host2, a2 := f.startedOn(m2.TurnID)
	if host2 != "ready-host" || a2.ReuseAgentID != "agent-1" {
		t.Fatalf("second turn on %s reusing %q, want ready-host agent-1", host2, a2.ReuseAgentID)
	}
	if strings.Contains(a2.TurnPrompt, "## First-turn setup") {
		t.Errorf("second turn unexpectedly repeated First-turn setup:\n%s", a2.TurnPrompt)
	}
	if !strings.Contains(a2.TurnPrompt, "intelligence bot reply --ack") {
		t.Errorf("second owner turn missing fast-ack guidance:\n%s", a2.TurnPrompt)
	}
}

// botSaid is what the bot posted for turn, oldest first.
func (f *engineFixture) botSaid(turn string) []string {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'bot' ORDER BY id`, turn)
	if err != nil {
		f.t.Fatal(err)
	}
	said, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	return said
}

// Sending an ack reply on a Paseo turn posts the short ack to the thread without marking the turn
// replied: an owner follow-up still steers into the running turn, the real final answer is posted
// when the agent finishes, and the phone notification carries the real final answer (not the ack).
func TestAckReplyPreservesFinalAnswerSteeringAndPhoneNotificationPaseo(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")

	m1 := f.post("chief", "Check all three backup servers and report status.")
	f.pass()
	f.run(m1.TurnID, "agent-1")

	ack, err := f.s.AckReply(f.ctx, f.ann, "host-1", m1.TurnID, "Checking the backup servers now.")
	if err != nil {
		t.Fatal(err)
	}
	if ack.Body != "Checking the backup servers now." {
		t.Fatalf("ack = %+v", ack)
	}
	turn, _ := f.turn(m1.TurnID)
	if turn.Replied || turn.Outcome != "" {
		t.Fatalf("turn after ack = replied:%v outcome:%q, want false and empty", turn.Replied, turn.Outcome)
	}
	if len(f.push.msgs) != 0 {
		t.Fatalf("ack triggered premature phone push: %+v", f.push.msgs)
	}

	// Owner sends a follow-up while the turn is working: it must steer into the running agent.
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Also check the archive host.")
	if err != nil {
		t.Fatal(err)
	}
	if m2.TurnID != m1.TurnID {
		t.Fatalf("follow-up queued new turn %s instead of steering into %s", m2.TurnID, m1.TurnID)
	}
	steers := f.commands(hostclient.SendMessageKind)
	if len(steers) != 1 {
		t.Fatalf("expected 1 steer command, got %d", len(steers))
	}
	if text := string(steers[0].Args); !strings.Contains(text, "an `--ack` is not one") {
		t.Errorf("the follow-up does not say that an ack is no answer: %s", text)
	}
	f.finish(steers[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")

	// Agent finishes and posts its real final answer via transcript; finalize + settleTurn must
	// post the final answer and notify the phone with it (not the ack).
	f.clock.Add(steerGrace + time.Second)
	f.agent("agent-1", "idle", 2, "All three backup servers and archive are green.")
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()

	turn, _ = f.turn(m1.TurnID)
	if turn.Status != TurnSucceeded || !turn.Replied || turn.Outcome != "replied" {
		t.Fatalf("finished turn = %+v, want succeeded and replied", turn)
	}
	bodies := f.botSaid(m1.TurnID)
	if len(bodies) != 2 || bodies[0] != "Checking the backup servers now." || bodies[1] != "All three backup servers and archive are green." {
		t.Fatalf("bot messages = %q, want ack then final answer", bodies)
	}
	if len(f.push.msgs) != 1 || !strings.Contains(f.push.msgs[0].Body, "All three backup servers and archive are green.") {
		t.Fatalf("phone push = %+v, want 1 push with real final answer", f.push.msgs)
	}

	// If a turn sends only an ack and then fails before answering, it still counts as unanswered
	// so the owner receives a failure notice instead of silently treating the ack as an answer.
	f.collect(m1.TurnID, nil)
	m3 := f.post("chief", "Check the secondary cluster.")
	f.pass()
	f.run(m3.TurnID, "agent-2")
	if _, err := f.s.AckReply(f.ctx, f.ann, "host-1", m3.TurnID, "Looking at secondary cluster."); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m3.TurnID, "connection reset"); err != nil {
		t.Fatal(err)
	}
	if len(f.push.msgs) != 2 || !strings.Contains(f.push.msgs[1].Body, "Your message was not answered") {
		t.Fatalf("failed ack-only turn push = %+v, want failure notice", f.push.msgs)
	}
	if n := f.count(`SELECT count(*) FROM needs_you WHERE kind = 'failed' AND id = $1`, m3.TurnID); n != 1 {
		t.Errorf("the message that only an ack was said to is in needs_you %d times, want 1", n)
	}
}

// Sending an ack reply on a container turn leaves replied=false so FinishContainer still posts the
// real final answer and notifies the phone with it.
func TestAckReplyPreservesFinalAnswerAndPhoneNotificationContainer(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.e.Container = ContainerLauncher{}
	f.publishImage()
	f.containerHost(f.ann, "box-1")

	sp := spec("box")
	sp.Runtime = RuntimeContainer
	if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
		t.Fatal(err)
	}
	m := f.post("box", "Audit the nightly logs.")
	f.pass()
	cmd, _ := f.turnStartArgs(t, m.TurnID)
	f.finish(cmd, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-box", AgentID: "agent-box"}, "")

	if _, err := f.s.AckReply(f.ctx, f.ann, "box-1", m.TurnID, "Reading the nightly logs now."); err != nil {
		t.Fatal(err)
	}
	turn, _ := f.turn(m.TurnID)
	if turn.Replied || turn.Outcome != "" {
		t.Fatalf("container turn after ack = replied:%v outcome:%q, want false and empty", turn.Replied, turn.Outcome)
	}
	if len(f.push.msgs) != 0 {
		t.Fatalf("container ack triggered premature push: %+v", f.push.msgs)
	}

	// A container's agent takes no message on the way: a follow-up waits for a turn of its own.
	m2 := f.post("box", "And the weekly ones.")
	if m2.TurnID == "" || m2.TurnID == m.TurnID {
		t.Fatalf("follow-up to a container turn = turn %q, want one of its own", m2.TurnID)
	}

	if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m.TurnID, hostclient.BotContainerFinish{Answer: "Nightly logs are clean: zero errors."}); err != nil {
		t.Fatal(err)
	}
	f.pass()

	turn, _ = f.turn(m.TurnID)
	if turn.Status != TurnSucceeded || !turn.Replied || turn.Outcome != "replied" {
		t.Fatalf("finished container turn = %+v, want succeeded and replied", turn)
	}
	bodies := f.botSaid(m.TurnID)
	if len(bodies) != 2 || bodies[0] != "Reading the nightly logs now." || bodies[1] != "Nightly logs are clean: zero errors." {
		t.Fatalf("container bot messages = %q, want ack then final answer", bodies)
	}
	if len(f.push.msgs) != 1 || !strings.Contains(f.push.msgs[0].Body, "Nightly logs are clean: zero errors.") {
		t.Fatalf("container phone push = %+v, want 1 push with real final answer", f.push.msgs)
	}

	// The follow-up is acked and answered in its turn.
	f.collect(m.TurnID, nil)
	f.pass()
	cmd, _ = f.turnStartArgs(t, m2.TurnID)
	f.finish(cmd, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-box", AgentID: "agent-box-2"}, "")
	if _, err := f.s.AckReply(f.ctx, f.ann, "box-1", m2.TurnID, "Reading the weekly logs."); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", m2.TurnID, hostclient.BotContainerFinish{Answer: "The weekly logs are clean too."}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if said := f.botSaid(m2.TurnID); len(said) != 2 || said[1] != "The weekly logs are clean too." {
		t.Fatalf("follow-up's messages = %q, want ack then answer", said)
	}
	if len(f.push.msgs) != 2 || !strings.Contains(f.push.msgs[1].Body, "The weekly logs are clean too.") {
		t.Fatalf("follow-up's phone push = %+v, want its answer", f.push.msgs)
	}
}

// FirstOwnerTurn triggers on the real first owner message even after routines or bot-to-bot turns
// already succeeded, runs only once when two first owner messages start concurrently, and retries
// if the first owner-message turn fails before succeeding.
func TestFirstOwnerTurnScopingAndConcurrency(t *testing.T) {
	t.Parallel()

	t.Run("after routine and bot-to-bot turns", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.laneHosts()
		f.botOff(f.ann, "helper") // its main chat takes other agents' messages too

		// 1. A routine turn succeeds first.
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "helper", RoutineSpec{Name: str("Warmup"), Instructions: str("Check."), Every: str("1h")})
		if err != nil {
			t.Fatal(err)
		}
		rt, err := f.s.RunRoutine(f.ctx, f.ann, owner, "helper", r.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.run(rt, "agent-r")
		f.end(rt, nil)

		// 2. A bot-to-bot message turn succeeds next.
		agent := Token(f.token(f.ann, "input"), "")
		bm, err := f.s.PostMessage(f.ctx, f.ann, agent, "helper", "", "Ping from another agent.")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		_, ba := f.turnStartArgs(t, bm.TurnID)
		if strings.Contains(ba.TurnPrompt, "## First-turn setup") {
			t.Errorf("non-owner turn should not get First-turn setup:\n%s", ba.TurnPrompt)
		}
		f.run(bm.TurnID, "agent-b")
		f.end(bm.TurnID, nil)

		// 3. Real first owner message STILL gets First-turn setup.
		om := f.post("helper", "Own our weekly vendor renewals.")
		f.pass()
		_, oa := f.turnStartArgs(t, om.TurnID)
		if !strings.Contains(oa.TurnPrompt, "## First-turn setup") {
			t.Errorf("real first owner message missed First-turn setup after routine/bot turns:\n%s", oa.TurnPrompt)
		}
		if oa.ReuseAgentID != "agent-b" {
			t.Errorf("first owner turn continues %q, want the warm agent-b, which must be told too", oa.ReuseAgentID)
		}
		f.run(om.TurnID, "agent-b")
		f.end(om.TurnID, nil)
		next := f.post("helper", "And the monthly ones.")
		f.pass()
		if _, na := f.turnStartArgs(t, next.TurnID); strings.Contains(na.TurnPrompt, "## First-turn setup") {
			t.Errorf("second owner message got First-turn setup again:\n%s", na.TurnPrompt)
		}
	})

	t.Run("joined another bot's turn first", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.botOff(f.ann, "helper") // its main chat takes other agents' messages too
		bm, err := f.s.PostMessage(f.ctx, f.ann, Token(f.token(f.ann, "input"), ""), "helper", "", "Ping from another agent.")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.run(bm.TurnID, "agent-b")
		if m := f.post("helper", "Hello there."); m.TurnID != bm.TurnID {
			t.Fatalf("owner message went to turn %s, want it steered into %s", m.TurnID, bm.TurnID)
		}
		f.finish(f.commands(hostclient.SendMessageKind)[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
		f.end(bm.TurnID, nil)
		om := f.post("helper", "Own our weekly vendor renewals.")
		f.pass()
		if _, a := f.turnStartArgs(t, om.TurnID); !strings.Contains(a.TurnPrompt, "## First-turn setup") {
			t.Errorf("owner's first turn missed First-turn setup:\n%s", a.TurnPrompt)
		}
	})

	t.Run("concurrent first owner messages", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.laneHosts()
		f.bot(f.ann, "helper") // max_turns = 2 by default
		side := f.thread("helper", "Side")
		t1 := f.say("helper", "", "First message in main.")
		t2 := f.say("helper", side, "Simultaneous message in side.")
		f.pass()
		_, a1, ok1 := f.started(t1)
		_, a2, ok2 := f.started(t2)
		if !ok1 || !ok2 {
			t.Fatalf("expected both turns to start with max_turns=2 (ok1=%v ok2=%v)", ok1, ok2)
		}
		has1 := strings.Contains(a1.TurnPrompt, "## First-turn setup")
		has2 := strings.Contains(a2.TurnPrompt, "## First-turn setup")
		if has1 == has2 {
			t.Fatalf("expected exactly one concurrent first owner turn to get First-turn setup, got has1=%v has2=%v", has1, has2)
		}
	})

	t.Run("retries after failed first owner turn", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "helper")
		m1 := f.post("helper", "Track home energy bills.")
		f.pass()
		f.run(m1.TurnID, "agent-1")
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m1.TurnID, "network error"); err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.collect(m1.TurnID, nil)

		m2 := f.post("helper", "Try again: track home energy bills.")
		f.pass()
		_, a2 := f.turnStartArgs(t, m2.TurnID)
		if !strings.Contains(a2.TurnPrompt, "## First-turn setup") {
			t.Errorf("owner turn after failed first turn missed First-turn setup:\n%s", a2.TurnPrompt)
		}
	})
}
