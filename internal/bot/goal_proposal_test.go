package bot

import "testing"

func (f *engineFixture) assignedProposal() string {
	f.t.Helper()
	other := f.onBot("reviewer", "Reviewer")
	id, _, _, _ := f.seedPendingTargets(f.ann)
	session := f.token(f.ann, "proposal-approve")
	f.exec("UPDATE agent_approval_tokens SET bot_id=$1,expires_at=now()+interval '1 hour' WHERE id=$2", other.ID, session)
	f.exec("INSERT INTO workflow_proposal_routes(account_id,proposal_id,revision,first_filed_at,bot_id,session_id) VALUES($1,$2,1,now(),$3,$4)", f.ann, id, other.ID, session)
	if f.count("SELECT count(*) FROM workflow_proposal_bot_waits WHERE proposal_id=$1", id) != 1 {
		f.t.Fatal("expected an assigned proposal")
	}
	return id
}

func TestGoalWaitsForProposalHandoff(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.onBot("helper", "Helper")
	id := f.assignedProposal()
	g := f.askingGoal(b, "Plant seeds", "", "Please review https://example.com/workflow-proposals/"+id)
	check := func(want int) {
		t.Helper()
		n := f.count("SELECT count(*) FROM notification_events WHERE conversation_id=$1 AND kind='bot_alert'", "bot-"+b.ID)
		p := f.count("SELECT count(*) FROM bot_owner_posts WHERE request_id=$1 AND status='posted'", id)
		if n != want || p != want {
			t.Fatalf("got %d notices and %d posted questions, want %d each", n, p, want)
		}
	}
	check(0)
	f.pass()
	check(0)
	f.exec("UPDATE workflow_proposal_routes SET released_at=now() WHERE proposal_id=$1", id)
	f.pass()
	check(1)
	f.post1(b.Slug, owner, NewMessage{Text: "Use the blue tray.", PostID: f.openPost(b)})
	f.goal(b, g.ID, GoalActive)
	if f.count("SELECT count(*) FROM bot_owner_posts WHERE goal_id=$1 AND status='answered'", g.ID) != 1 {
		t.Fatal("answer did not reach the goal")
	}
}

func TestGoalProposalSettledBeforeTurnEnds(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "helper")
	id := f.assignedProposal()
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Title: "Plant seeds", Objective: "Plant seeds"})
	if err != nil {
		t.Fatal(err)
	}
	f.runGoalTurnToEnd(b.ID, func(turn string) {
		_, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", turn, CheckpointInput{
			GoalID: g.ID, Decision: GoalDecisionNeedsInput, Progress: "Asked", Reason: "Review /workflow-proposals/" + id,
		})
		if err != nil {
			t.Fatal(err)
		}
		f.exec("UPDATE workflow_proposals SET status='applied',decided_at=now() WHERE id=$1", id)
	}, "")
	f.pass()
	if f.count("SELECT count(*) FROM bot_goal_events WHERE goal_id=$1 AND kind='needs_input'", g.ID) != 0 ||
		f.count("SELECT count(*) FROM notification_events WHERE conversation_id=$1", "bot-"+b.ID) != 0 {
		t.Fatal("published a question that was settled before the goal turn ended")
	}
	f.goal(b, g.ID, GoalActive)
}

func TestGoalProposalReview(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"ordinary", "owner main", "in main chat"} {
		for _, end := range []string{"handoff", "settled"} {
			t.Run(mode+"/"+end, func(t *testing.T) {
				t.Parallel()
				f := newEngineFixture(t)
				var b Bot
				if mode == "ordinary" {
					b = f.botOff(f.ann, "helper")
				} else {
					b = f.onBot("helper", "Helper")
				}
				thread := ""
				if mode == "in main chat" {
					thread = b.DefaultThreadID
				}
				id := f.assignedProposal()
				question := "Please review https://example.com/workflow-proposals/" + id
				g := f.askingGoal(b, "Plant seeds", thread, question)
				hidden := func() {
					t.Helper()
					if f.count("SELECT count(*) FROM needs_you WHERE id IN ($1,$2)", g.ID, id) != 0 ||
						f.count("SELECT count(*) FROM bot_messages WHERE bot_id=$1 AND strpos(body,$2)>0", b.ID, question) != 0 ||
						f.count("SELECT count(*) FROM bot_owner_posts WHERE goal_id=$1", g.ID) != 0 ||
						f.count("SELECT count(*) FROM bot_goal_events WHERE goal_id=$1 AND kind='needs_input'", g.ID) != 0 ||
						f.count("SELECT count(*) FROM notification_events WHERE conversation_id=$1", "bot-"+b.ID) != 0 {
						t.Fatal("exposed a goal question while a bot was deciding it")
					}
				}
				hidden()
				f.pass()
				hidden()
				f.goal(b, g.ID, GoalPaused)
				if end == "settled" {
					f.exec("UPDATE workflow_proposals SET status='rejected',decided_at=now() WHERE id=$1", id)
					f.pass()
					f.goal(b, g.ID, GoalActive)
					hidden()
					if f.count("SELECT count(*) FROM bot_messages WHERE goal_id=$1 AND origin_class='owner'", g.ID) != 0 {
						t.Fatal("manufactured an owner answer")
					}
					return
				}
				f.exec("UPDATE workflow_proposal_routes SET first_filed_at=now()-interval '2 hours' WHERE proposal_id=$1", id)
				f.pass()
				f.pass()
				if got := f.goal(b, g.ID, GoalNeedsInput); got.BlockedReason != question || got.RoundCount != 1 || got.PauseReason != "" {
					t.Fatalf("wrong question after timeout: %+v", got)
				}
				if f.count("SELECT count(*) FROM notification_events WHERE conversation_id=$1 AND kind='bot_alert'", "bot-"+b.ID) != 1 {
					t.Fatal("expected a single handoff notice")
				}
				if mode == "owner main" {
					f.post1(b.Slug, owner, NewMessage{Text: "Use the blue tray.", PostID: f.openPost(b)})
				} else {
					if f.count("SELECT count(*) FROM needs_you WHERE kind='goal' AND id=$1 AND detail=$2", g.ID, question) != 1 {
						t.Fatal("goal missing at handoff")
					}
					if _, err := f.s.PostMessage(f.ctx, f.ann, owner, b.ID, g.ThreadID, "Use the blue tray."); err != nil {
						t.Fatal(err)
					}
				}
				f.goal(b, g.ID, GoalActive)
				if f.count("SELECT count(*) FROM bot_messages WHERE goal_id=$1 AND body='Use the blue tray.'", g.ID) != 1 {
					t.Fatal("answer did not reach the waiting goal exactly once")
				}
			})
		}
	}
}
