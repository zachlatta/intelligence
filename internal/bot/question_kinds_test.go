package bot

import (
	"strings"
	"testing"
)

// Four kinds (question_kinds.go).

// kinds is each decision's "title kind", by title.
func (f *engineFixture) kinds() string {
	f.t.Helper()
	return f.count1(`SELECT coalesce(string_agg(title || ' ' || coalesce(decision_kind, '-'), '; ' ORDER BY title), '') FROM bot_owner_posts`)
}

// A decision without one of the four kinds is sent back once, with what to do instead. The second is taken as it is.
func TestADecisionWithoutAKindIsSentBackOnce(t *testing.T) {
	t.Parallel()
	for name, kind := range map[string]string{"none": "", "no such kind": "taste"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, _ := ownerFixture(t)
			turn := f.background("alpha-bot")
			ask := Notice{Title: "Which boat?", Body: "The red one or the blue one.", Reason: ReasonDecision, Kind: kind}
			_, err := f.tryNotify(turn, ask)
			wantStatus(t, err, 422)
			has(t, "the refusal", err.Error(), "decide, do it, say what you did", "--kind", "money", "message", "new_access", "cannot_be_undone")
			hasNot(t, "the refusal", err.Error(), "--join")
			f.wantPosts("sent back", "")
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE id = $1::uuid AND asked_owner`, turn); n != 0 {
				t.Error("the turn is taken to have asked")
			}
			if n, err := f.tryNotify(turn, ask); err != nil || n.Post != PostPosted {
				t.Fatalf("the second try = %+v, %v", n, err)
			}
			if got := f.kinds(); got != "Which boat? none" {
				t.Errorf("the kinds are %q", got)
			}
		})
	}
}

// Each of the four is asked at once, and recorded, in the main chat and in a topic.
func TestADecisionHasItsKind(t *testing.T) {
	t.Parallel()
	for _, kind := range decisionKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f, _, _ := ownerFixture(t)
			turn := f.background("alpha-bot")
			if _, err := f.tryNotify(turn, Notice{Title: "Go?", Body: "I would.", Reason: ReasonDecision, Kind: kind}); err != nil {
				t.Fatal(err)
			}
			beta := f.working("beta-bot")
			if _, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", beta, CommsPost{Channel: "general", Topic: "Boats", Text: "@owner go?", New: true, Kind: kind}); err != nil {
				t.Fatal(err)
			}
			if got := f.kinds(); got != "Boats "+kind+"; Go? "+kind {
				t.Errorf("the kinds are %q", got)
			}
		})
	}
}

// A topic's question needs one too, with a notice or without, and nothing is posted until then.
func TestATopicsQuestionNeedsAKind(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	turn := f.working("alpha-bot")
	post := func() error {
		_, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", turn, CommsPost{Channel: "general", Topic: "Boats", Text: "@owner red or blue?"})
		return err
	}
	err := post()
	wantStatus(t, err, 422)
	has(t, "the refusal", err.Error(), "decide, do it, say what you did", "--kind")
	if n := f.count(`SELECT count(*) FROM comms_messages`); n != 0 {
		t.Errorf("%d messages of a question that was sent back", n)
	}
	if err := post(); err != nil {
		t.Fatal(err)
	}
	p := f.asks("Budget", "@beta-bot see to it")
	f.atWork(p.Wakes[0].TurnID, "agent-b")
	_, err = f.tryNotify(p.Wakes[0].TurnID, Notice{Title: "Spend 20?", Body: "I would.", Reason: ReasonDecision, New: true})
	wantStatus(t, err, 422)
	if _, err := f.tryNotify(p.Wakes[0].TurnID, Notice{Title: "Spend 20?", Body: "I would.", Reason: ReasonDecision, Kind: "money"}); err != nil {
		t.Fatal(err)
	}
	if got := f.kinds(); got != "Boats none; Spend 20? money" {
		t.Errorf("the kinds are %q", got)
	}
}

// What there is to join and the missing kind are said together: a turn is sent back once for both.
func TestOneSendBackSaysBoth(t *testing.T) {
	t.Parallel()
	f, park := joinFixture(t)
	turn := f.background("alpha-bot")
	ask := Notice{Title: "Which boat?", Body: "Red or blue.", Reason: ReasonDecision}
	_, err := f.tryNotify(turn, ask)
	wantStatus(t, err, 422)
	has(t, "the refusal", err.Error(), park, "--join", "decide, do it, say what you did")
	if strings.Count(err.Error(), "This is said once") != 1 {
		t.Errorf("the refusal is %q", err)
	}
	if _, err := f.tryNotify(turn, ask); err != nil {
		t.Fatal(err)
	}
}

// What cannot wait is never held back for a kind, nor is a bot with its old prompt, or one with a single chat for all
// more than once.
func TestAKindNeverHoldsBackWhatCannotWait(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	f.exec(`UPDATE bots SET allow_emergency_notices = true WHERE slug = 'alpha-bot'`)
	turn := f.background("alpha-bot")
	for _, urgency := range []string{UrgencyUrgent, UrgencyEmergency} {
		if n, err := f.tryNotify(turn, Notice{Title: urgency, Body: "Shut the water off?", Reason: ReasonDecision, Urgency: urgency}); err != nil || !n.Notified {
			t.Errorf("%s = %+v, %v", urgency, n, err)
		}
	}
	f.says(turn, "Asked.")
	f.exec(`UPDATE bots SET legacy_prompt = true WHERE slug = 'beta-bot'`)
	if _, err := f.tryNotify(f.background("beta-bot"), Notice{Title: "old", Body: "Red or blue.", Reason: ReasonDecision}); err != nil {
		t.Errorf("a bot with its old prompt: %v", err)
	}
	if got := f.kinds(); got != "emergency none; old none; urgent none" {
		t.Errorf("the kinds are %q", got)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE decision_sent_back_at IS NOT NULL`); n != 0 {
		t.Errorf("%d turns were sent back", n)
	}
	f.ownerMain("gamma-bot", false)
	gamma := f.working("gamma-bot")
	_, err := f.tryNotify(gamma, Notice{Title: "Which boat?", Body: "Red or blue.", Reason: ReasonDecision, New: true})
	wantStatus(t, err, 422)
	if n, err := f.tryNotify(gamma, Notice{Title: "Which boat?", Body: "Red or blue.", Reason: ReasonDecision}); err != nil || !n.Notified {
		t.Errorf("the second = %+v, %v", n, err)
	}
	// what is no decision has none to name
	if _, err := f.tryNotify(f.background("alpha-bot"), Notice{Title: "Storm", Body: "Roads are closed.", Reason: ReasonUrgent}); err != nil {
		t.Error(err)
	}
}

// A decision about a request has the kind of that, as its filer said it, whatever the bot names, and is not sent back.
func TestADecisionAboutARequestHasItsKind(t *testing.T) {
	t.Parallel()
	for need, want := range map[string]string{"money": "money", "message": "message", "access": "new_access", "security": "new_access", "destructive": "cannot_be_undone",
		"other": "request", "": "request", "no route": "request", "permission": "new_access", "sign-off": "request"} {
		t.Run(need, func(t *testing.T) {
			t.Parallel()
			f, _, _ := ownerFixture(t)
			id, run, _, permission := f.seedPendingTargets(f.ann)
			switch need {
			case "permission":
				id = permission
			case "sign-off":
				id = run
			case "no route":
			default:
				f.exec(`INSERT INTO workflow_proposal_routes (account_id, proposal_id, revision, first_filed_at, owner_need) VALUES ($1, $2, 1, now(), 'other'), ($1, $2, 2, now(), $3)`, f.ann, id, need)
			}
			if _, err := f.tryNotify(f.background("alpha-bot"), Notice{Title: "May I?", Body: "I would.", Reason: ReasonDecision, Request: id}); err != nil {
				t.Fatal(err)
			}
			if got := f.kinds(); got != "May I? "+want {
				t.Errorf("the kinds are %q, want %s", got, want)
			}
		})
	}
}

// A bot whose files or owner have it ask first is told that they come before the rule on kinds, in its prompt and when
// it is sent back: one that may not change something without a yes would else take the rule for one.
func TestTheRuleOnKindsLeavesABotsOwnRulesStanding(t *testing.T) {
	t.Parallel()
	system, _ := BuildPrompt(PromptInput{Bot: Bot{Runtime: RuntimePaseo}})
	has(t, "the rules", system, "else, if your files allow, do it")
	has(t, "the refusal", kindNote, "If your files or the owner say to ask them this, send it again as it is, and do nothing until they answer")
	old, _ := BuildPrompt(PromptInput{Bot: Bot{Runtime: RuntimePaseo, LegacyPrompt: true}})
	hasNot(t, "the legacy rules", old, "--kind")
}

// A goal's question is its checkpoint's, and has no kind.
func TestAGoalsQuestionIsAskedWithoutAKind(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	goal, round := f.goalRound("alpha-bot", "Sort the shed", "agent-3")
	if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", round, CheckpointInput{GoalID: goal.ID, Decision: "needs_input", Progress: "Shelves", Reason: "Which shelf?"}); err != nil {
		t.Fatal(err)
	}
	f.says(round, "Which shelf?")
	if got := f.count1(`SELECT status || ' ' || coalesce(decision_kind, '-') FROM bot_owner_posts`); got != "posted -" {
		t.Errorf("the question is %q", got)
	}
}
