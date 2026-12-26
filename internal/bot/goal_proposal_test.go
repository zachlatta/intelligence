package bot

import "testing"

func TestGoalWaitsForProposalHandoff(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.onBot("helper", "Helper")
	other := f.onBot("reviewer", "Reviewer")
	id, _, _, _ := f.seedPendingTargets(f.ann)
	session := f.token(f.ann, "proposal-approve")
	f.exec("UPDATE agent_approval_tokens SET bot_id=$1,expires_at=now()+interval '1 hour' WHERE id=$2", other.ID, session)
	f.exec("INSERT INTO workflow_proposal_routes(account_id,proposal_id,revision,first_filed_at,bot_id,session_id) VALUES($1,$2,1,now(),$3,$4)", f.ann, id, other.ID, session)
	if f.count("SELECT count(*) FROM workflow_proposal_bot_waits WHERE proposal_id=$1", id) != 1 {
		t.Fatal("expected an assigned proposal")
	}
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
