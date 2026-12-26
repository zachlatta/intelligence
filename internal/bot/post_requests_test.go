package bot

import (
	"context"
	"testing"
	"time"
)

// promptOf starts turn id and returns what it was started with.
func (f *engineFixture) promptOf(id string) string {
	f.t.Helper()
	if _, _, ok := f.started(id); !ok {
		f.pass()
	}
	_, a, ok := f.started(id)
	if !ok {
		f.t.Fatalf("turn %s has not started", id)
	}
	return a.Prompt
}

// A goal that asked the owner about a request goes on once that is settled, though they did not answer the
// goal, and the bot's next decision is posted. Until then it is not listed as a question of its own.
func TestAGoalGoesOnAsItsRequestIsSettled(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		settle, outcome string
		wait            bool // whoever settled it tells the bot first
		says            string
	}{
		"expired":             {`UPDATE workflow_proposals SET expires_at = now() - interval '1 second' WHERE id = $1`, "expired", false, "expired before the owner decided"},
		"out of date":         {`UPDATE workflows SET version = version, name = 'Another name' WHERE id = (SELECT workflow_id FROM workflow_proposals WHERE id = $1)`, "stale", false, "is out of date"},
		"withdrawn":           {`UPDATE workflow_proposals SET status = 'withdrawn', withdraw_reason = 'r' WHERE id = $1`, "withdrawn", false, "was withdrawn"},
		"turned down":         {`UPDATE workflow_proposals SET status = 'rejected', decided_at = now() WHERE id = $1`, "not_now", true, "was not approved: not now"},
		"a sign-off approved": {`INSERT INTO workflow_run_events (run_id, account_id, kind, at) SELECT id, account_id, 'signoff_approved', now() FROM workflow_runs WHERE id = $1`, "approved", false, "the sign-off of run"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			b := f.onBot("helper", "Helper")
			id, run, _, _ := f.seedPendingTargets(f.ann)
			link := "https://example.com/workflow-proposals/" + id
			if name == "a sign-off approved" {
				id, link = run, "https://example.com/workflow-runs/"+run
			}
			g := f.askingGoal(b, "Paint the shed", "", "May I start? "+link)
			post := f.openPost(b)
			next := f.asksOwner("helper", "Where do we meet?")
			f.exec(c.settle, id)
			f.pass()
			state := func(id string) string {
				return f.count1(`SELECT status || ' ' || request_outcome FROM bot_owner_posts WHERE id = '` + id + `'`)
			}
			if f.count(`SELECT count(*) FROM notification_events WHERE card_post_id=$1 AND card_closed_at IS NOT NULL`, post) != 1 {
				t.Error("linked notice remained")
			}
			if f.count(`SELECT count(*) FROM notification_events WHERE card_post_id=$1 AND card_closed_at IS NULL`, next) != 1 {
				t.Error("promoted notice missing")
			}
			if got := state(post); got != "withdrawn "+c.outcome {
				t.Fatalf("its post is %q", got)
			}
			if got := state(next); got != "posted " {
				t.Errorf("the next decision is %q", got)
			}
			if c.wait {
				f.goal(b, g.ID, GoalNeedsInput)
				if n := f.count(`SELECT count(*) FROM needs_you WHERE kind = 'goal'`); n != 0 {
					t.Error("the settled question is asked again, as the goal's own")
				}
				f.exec(`UPDATE bot_owner_posts SET closed_at = now() - interval '2 minutes' WHERE id = $1`, post)
				f.pass()
			}
			f.goal(b, g.ID, GoalActive)
			for range 2 {
				f.clock.Add(time.Minute)
				f.pass()
			}
			if n := f.count(`SELECT count(*) FROM bot_messages WHERE thread_id = $1 AND origin_class = 'system' AND body LIKE '%' || $2 || '%'`,
				g.ThreadID, id); n != 1 {
				t.Errorf("the goal heard of it %d times", n)
			}
			has(t, "what it heard", f.count1(`SELECT body FROM bot_messages WHERE thread_id = '`+g.ThreadID+`' AND origin_class = 'system' ORDER BY id DESC LIMIT 1`), c.says, id)
		})
	}
}

// The bot's later work is told what became of a request it asked the owner about.
func TestLaterWorkIsToldThatADecisionIsSettled(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.onBot("helper", "Helper")
	id, _, _, _ := f.seedPendingTargets(f.ann)
	f.asksOwner("helper", "May I start? https://example.com/workflow-proposals/"+id)
	f.exec(`UPDATE workflow_proposals SET status = 'rejected', decided_at = now() WHERE id = $1`, id)
	f.pass()
	o := f.promptOf(f.post1("helper", Token(f.token(f.ann, "input"), ""), NewMessage{Text: "Go on"}).TurnID)
	has(t, "the background's prompt", o, "May I start?", "settled: the proposal "+id+" was not approved: not now", "--request <id>")
}

// A goal whose settled question was followed by another is told nothing of the first.
func TestAGoalWithANewerQuestionWaitsForThat(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.onBot("helper", "Helper")
	id, _, _, _ := f.seedPendingTargets(f.ann)
	g := f.askingGoal(b, "Paint the shed", "", "May I start? https://example.com/workflow-proposals/"+id)
	f.post1("helper", owner, NewMessage{Text: "First tell me the colour", PostID: f.openPost(b)})
	g = f.askGoalAgain(b, g, "Green. May I start?")
	f.exec(`UPDATE workflow_proposals SET expires_at = now() - interval '1 second' WHERE id = $1`, id)
	f.pass()
	f.goal(b, g.ID, GoalNeedsInput)
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE status = 'posted' AND request_id IS NULL AND body LIKE 'Green%'`); n != 1 {
		t.Error("the newer question is not open")
	}
}

// The main chat's turn is told that a decision about a request is settled by that one's own buttons.
func TestTheMainChatIsToldWhatADecisionIsAbout(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.onBot("helper", "Helper")
	id, _, _, _ := f.seedPendingTargets(f.ann)
	f.asksOwner("helper", "May I start? https://example.com/workflow-proposals/"+id)
	o := f.promptOf(f.post1("helper", owner, NewMessage{Text: "Yes, go"}).TurnID)
	has(t, "the main chat's prompt", o, "It is about the proposal "+id, "Their words approve nothing", "--pass-on")
}

// Run looks again as soon as a post closes with its request, not at its next tick.
func TestRunIsWokenByAPostThatClosed(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.onBot("helper", "Helper")
	id, _, _, _ := f.seedPendingTargets(f.ann)
	f.asksOwner("helper", "May I start? https://example.com/workflow-proposals/"+id)
	next := f.asksOwner("helper", "Where do we meet?")
	changes := &fakeChanges{}
	f.e.Changes = changes
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { defer close(done); f.e.Run(ctx, time.Hour) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(10 * time.Second)
	for !changes.wake("botposts") {
		if time.Now().After(deadline) {
			t.Fatal("the engine does not listen for posts that close")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.exec(`UPDATE workflow_proposals SET status = 'rejected', decided_at = now() WHERE id = $1`, id)
	changes.wake("botposts")
	for f.count(`SELECT count(*) FROM bot_owner_posts WHERE id = $1 AND status = 'posted'`, next) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the next decision was not posted")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The end of a run comes back to the bot whose post named its proposal, though that was filed without the bot's name.
func TestTheEndOfARunComesBackToTheBotWhosePostNamedIt(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.onBot("helper", "Helper")
	id, run, _, _ := f.seedPendingTargets(f.ann)
	turn := f.post1("helper", owner, NewMessage{Text: "Update the docs", ThreadID: b.BackgroundThreadID}).TurnID
	f.pass()
	f.run(turn, "agent-bg")
	f.notify(turn, Notice{Title: "May I start?", Body: "It is ready.", Reason: ReasonDecision, Request: id})
	f.says(turn, "Asked.")
	f.exec(`UPDATE workflow_proposals SET status = 'applied', decided_at = now(), started_run_id = $2 WHERE id = $1`, id, run)
	f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, run, f.clock.Now())
	f.clock.Add(runWakeQuiet)
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_run_outcomes WHERE run_id = $1`, run); n != 1 {
		t.Errorf("the bot heard of the run's end %d times, want once", n)
	}
}

// A decision about a request goes out at both levels, at the ordinary one and, from a bot that may, as an
// emergency: each is posted and told at its own level, and is its request's row until that is settled.
func TestADecisionAboutARequestGoesOutAtEachLevel(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.onBot("helper", "Helper")
	allow := true
	if _, err := f.s.Update(f.ctx, f.ann, owner, "helper", Patch{AllowEmergencyNotices: &allow}); err != nil {
		t.Fatal(err)
	}
	proposal, _, _, permission := f.seedPendingTargets(f.ann)
	turn := f.post1("helper", owner, NewMessage{Text: "Watch the house", ThreadID: b.BackgroundThreadID}).TurnID
	f.pass()
	f.run(turn, "agent-bg")
	state := func(post string) string {
		return f.count1(`SELECT status || ' ' || urgency || ' ' || request_kind || ' ' || request_outcome FROM bot_owner_posts WHERE id = '` + post + `'`)
	}
	ask := func(title, urgency, request, event, posted string) string {
		t.Helper()
		n := f.notify(turn, Notice{Title: title, Body: "It cannot wait long.", Reason: ReasonDecision, Urgency: urgency, Request: request})
		if !n.Notified || n.Post != PostPosted {
			t.Fatalf("%s: %+v, want it posted and told", title, n)
		}
		if got := f.count1(`SELECT urgency || ' ' || alert_level FROM notification_events WHERE title LIKE '%` + title + `%'`); got != event {
			t.Errorf("%s: told as %q, want %q", title, got, event)
		}
		if got := state(n.PostID); got != posted {
			t.Errorf("%s: post = %q, want %q", title, got, posted)
		}
		if c := f.count(`SELECT count(*) FROM needs_you WHERE id = $1 AND post_id = $2 AND post_title = $3`, request, n.PostID, title); c != 1 {
			t.Errorf("%s: its request's row does not have its words", title)
		}
		return n.PostID
	}
	ordinary := ask("Start the repair?", UrgencyNormal, proposal, "normal ", "posted normal proposal ")
	emergency := ask("Let me open the door?", UrgencyEmergency, permission, "urgent emergency", "posted emergency permission ")
	if n := f.count(`SELECT count(*) FROM needs_you WHERE kind = 'decision'`); n != 0 {
		t.Errorf("%d decisions have a row beside their request's", n)
	}

	f.exec(`UPDATE agent_approval_tokens SET status = 'denied', decided_at = now(), decided_by = 'account:ann' WHERE id = $1`, permission)
	if got := state(emergency); got != "withdrawn emergency permission not_now" {
		t.Errorf("the emergency, settled = %q", got)
	}
	if got := state(ordinary); got != "posted normal proposal " {
		t.Errorf("the ordinary one, as the emergency is settled = %q", got)
	}
	f.exec(`UPDATE workflow_proposals SET status = 'rejected', decided_at = now() WHERE id = $1`, proposal)
	if got := state(ordinary); got != "withdrawn normal proposal not_now" {
		t.Errorf("the ordinary one, settled = %q", got)
	}
}

// An emergency about a request that an open decision is about already goes out too: it is one row still, with
// the newest words, and both posts close as the request is settled.
func TestAnEmergencyAboutTheSameRequestIsOneRow(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.onBot("helper", "Helper")
	allow := true
	if _, err := f.s.Update(f.ctx, f.ann, owner, "helper", Patch{AllowEmergencyNotices: &allow}); err != nil {
		t.Fatal(err)
	}
	proposal, _, _, _ := f.seedPendingTargets(f.ann)
	first := f.asksOwner("helper", "May I start? https://example.com/workflow-proposals/"+proposal)
	f.clock.Add(time.Minute)
	w := f.post1("helper", Token(f.token(f.ann, "input"), ""), NewMessage{Text: "The pipes"}).TurnID
	f.pass()
	f.run(w, "agent-pipes")
	n := f.notify(w, Notice{Title: "A pipe burst: start now?", Body: "The hall is wet.", Reason: ReasonDecision, Urgency: UrgencyEmergency, Request: proposal})
	if !n.Notified || n.Post != PostPosted {
		t.Fatalf("the emergency = %+v", n)
	}
	if c := f.count(`SELECT count(*) FROM needs_you WHERE kind = 'decision' OR id = $1 AND post_id <> $2`, proposal, n.PostID); c != 0 {
		t.Error("the request's row does not have the emergency's words, or a post has a row of its own")
	}
	f.exec(`UPDATE workflow_proposals SET status = 'rejected', decided_at = now() WHERE id = $1`, proposal)
	if c := f.count(`SELECT count(*) FROM bot_owner_posts WHERE id IN ($1::uuid, $2::uuid) AND status = 'withdrawn' AND request_outcome = 'not_now'`, first, n.PostID); c != 2 {
		t.Errorf("%d of the 2 posts closed with their request", c)
	}
}
