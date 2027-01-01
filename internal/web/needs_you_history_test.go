package web

import (
	"fmt"
	"testing"
	"time"
)

func (r *postRig) shown(kind, id string, rev int64) {
	r.t.Helper()
	r.owner("POST", "/api/bots/needs-shown", fmt.Sprintf(`{"cards":[{"kind":%q,"id":%q,"revision":%d}]}`, kind, id, rev), 204, nil)
}
func TestNeedsHistoryPresentation(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	id := r.fileRun(nil)
	r.fileRun(nil)
	r.shown("proposal", id, 2)
	r.pass()
	if needsValue[int](t, r.d, "SELECT count(*) FROM needs_you_history") != 0 {
		t.Fatal("unseen or stale")
	}
	done := make(chan int, 2)
	for range 2 {
		go func() {
			done <- call(t, r.h, "POST", "/api/bots/needs-shown", fmt.Sprintf(`{"cards":[{"kind":"proposal","id":%q,"revision":1}]}`, id), sameOriginFetch).Code
		}()
	}
	for range 2 {
		if code := <-done; code != 204 {
			t.Fatal(code)
		}
	}
	stamp := needsValue[time.Time](t, r.d, "SELECT shown_at FROM needs_you_history WHERE id=$1 AND NOT phone_told", id)
	r.shown("proposal", id, 1)
	r.asks(r.bot, "Review", "Which path?", id)
	r.pass()
	if !needsValue[bool](t, r.d, "SELECT shown_at=$2 AND phone_told AND closed_at IS NULL FROM needs_you_history WHERE id=$1", id, stamp) {
		t.Fatal("lost earliest display or phone")
	}
	path := "/api/workflow-proposals/" + id
	r.owner("POST", path+"/reject", "{}", 200, nil)
	r.pass()
	r.owner("POST", path+"/reopen", "{}", 200, nil)
	r.shown("proposal", id, 1)
	r.pass()
	if needsValue[int](t, r.d, `SELECT count(*) FROM needs_you_history WHERE closed_by='owner' AND close_reason='decided'`) != 1 {
		t.Fatal("lost owner decision")
	}
	if needsValue[int](t, r.d, "SELECT sum(closed_without_owner) FROM needs_you_weekly") != 0 {
		t.Fatal("wrong owner count")
	}
}
func TestNeedsHistoryPhoneAndClamp(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	turn := r.turn(r.bot)
	p := r.notify(turn, map[string]any{"reason": "decision", "new": true, "kind": "money", "title": "Which bed?", "body": "Choose a bed"}, 200)
	r.notify(turn, map[string]any{"withdraw": p.PostID, "withdrawReason": "Already planted"}, 200)
	needsExec(t, r.d, "UPDATE bot_owner_posts SET closed_at=posted_at-interval '1 second' WHERE id=$1", p.PostID)
	r.pass()
	r.pass()
	if !needsValue[bool](t, r.d, `SELECT phone_told AND closed_at=shown_at AND closed_by='bot' AND close_reason='withdrawn' FROM needs_you_history WHERE id=$1`, p.PostID) {
		t.Fatal("withdrawal or timestamp clamp")
	}
	if needsValue[int](t, r.d, "SELECT sum(closed_without_owner) FROM needs_you_weekly") != 1 {
		t.Fatal("duplicate")
	}
}
func TestNeedsHistoryGroup(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover")
	ids := r.filed("maple", "clover")
	first := needsRows(t, r.h)[0]
	r.shown("proposal", first.ID, int64(first.Revision))
	r.asks(r.bot, "Review", "Check the beds", first.ID)
	slug := "maple"
	if first.ID == ids["clover"] {
		slug = "clover"
	}
	r.owner("PUT", "/api/bots/"+slug, `{"role":"Trees"}`, 200, nil)
	r.pass()
	next := needsRows(t, r.h)[0]
	if first.ID == next.ID {
		t.Fatal("lead did not change")
	}
	r.shown("proposal", next.ID, int64(next.Revision))
	if !needsValue[bool](t, r.d, "SELECT count(*)=1 AND bool_and(closed_at IS NULL AND phone_told AND cardinality(member_ids)=2) FROM needs_you_history") {
		t.Fatal("lost group")
	}
	r.batch("approve", next.ID)
	r.pass()
	if needsValue[int](t, r.d, "SELECT count(*) FROM needs_you_history WHERE closed_by='owner'") != 1 {
		t.Fatal("group owner")
	}
}
func TestNeedsHistoryGroupMemberRevisions(t *testing.T) {
	t.Parallel()
	for _, phoneFirst := range []bool{false, true} {
		t.Run(map[bool]string{true: "phone first", false: "browser first"}[phoneFirst], func(t *testing.T) {
			r := newGroupRig(t, "maple", "clover")
			ids := r.filed("maple", "clover")
			first := needsRows(t, r.h)[0]
			other := ids["maple"]
			if first.ID == other {
				other = ids["clover"]
			}
			editor := r.reviewer(r.ownerMain("mint", "Mint"), `"scope":"all"`)
			r.proposalAction(editor, other, "edit", `{"summary":"Updated group summary"}`, 200)
			if rows := needsRows(t, r.h); len(rows) != 1 || rows[0].ID != first.ID || rows[0].Revision != 1 {
				t.Fatalf("expected a single original lead")
			}
			if !phoneFirst {
				r.shown("proposal", first.ID, 1)
			}
			r.asks(r.bot, "Review", "Look at both", other)
			r.shown("proposal", first.ID, 1)
			r.pass()
			if !needsValue[bool](t, r.d, `SELECT count(*)=1 AND bool_and(phone_told AND closed_at IS NULL AND cardinality(member_ids)=2) FROM needs_you_history WHERE kind='proposal'`) {
				t.Error("expected one open group with a phone notice")
			}
			for _, id := range []string{first.ID, other} {
				if id == other {
					// The unchanged second member is now the whole card.
					r.pass()
					if rows := needsRows(t, r.h); len(rows) != 1 || rows[0].ID != other || rows[0].Revision != 2 {
						t.Fatal("expected the original revision of the surviving member")
					}
					r.shown("proposal", other, 2)
					if !needsValue[bool](t, r.d, `SELECT count(*)=1 AND bool_and(closed_at IS NULL AND phone_told)
 FROM needs_you_history WHERE kind='proposal'`) {
						t.Error("the surviving member must keep the original group open")
					}
				}
				if rec := call(t, anon(r.h), "POST", "/api/workflow-proposals/"+id+"/withdraw", `{"reason":"Already done"}`, hostJSON(r.key)); rec.Code/100 != 2 {
					t.Fatal(rec.Code)
				}
			}
			r.pass()
			r.pass()
			if n := needsValue[int](t, r.d, "SELECT coalesce(sum(closed_without_owner),0) FROM needs_you_weekly"); n != 1 {
				t.Errorf("weekly count = %d, want one group", n)
			}
			if got := needsValue[string](t, r.d, "SELECT close_reason FROM needs_you_history WHERE kind='proposal'"); got != "withdrawn" {
				t.Errorf("group closure = %q, want withdrawn", got)
			}
		})
	}
}

func TestNeedsHistoryGroupAfterClosedRevision(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover")
	first := r.filed("maple")["maple"]
	r.shown("proposal", first, 1)
	editor := r.reviewer(r.ownerMain("mint", "Mint"), `"scope":"all"`)
	edit := func(id string) {
		t.Helper()
		r.proposalAction(editor, id, "edit", `{"summary":"Updated planting plan"}`, 200)
	}
	edit(first)
	r.pass()
	if !needsValue[bool](t, r.d, "SELECT closed_at IS NOT NULL FROM needs_you_history WHERE id=$1 AND revision=1", first) {
		t.Fatal("original revision still open")
	}
	second := r.filed("clover")["clover"]
	edit(second)
	rows := needsRows(t, r.h)
	if len(rows) != 1 || rows[0].Revision != 2 {
		t.Fatal("expected a single group at revision 2")
	}
	r.shown("proposal", rows[0].ID, 2)
	r.pass()
	if n := needsValue[int](t, r.d, "SELECT count(*) FROM needs_you_history WHERE kind='proposal' AND revision=2 AND closed_at IS NULL"); n != 1 {
		t.Errorf("open groups = %d, want 1", n)
	}
	for _, id := range []string{first, second} {
		if rec := call(t, anon(r.h), "POST", "/api/workflow-proposals/"+id+"/withdraw", `{"reason":"Already done"}`, hostJSON(r.key)); rec.Code/100 != 2 {
			t.Fatal(rec.Code)
		}
	}
	r.pass()
	if n := needsValue[int](t, r.d, "SELECT count(*) FROM needs_you_history WHERE kind='proposal' AND close_reason='withdrawn'"); n != 1 {
		t.Errorf("withdrawals = %d, want 1", n)
	}
}

func TestNeedsHistoryIndependentRevisionAfterGroup(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover")
	ids := r.filed("maple", "clover")
	first := needsRows(t, r.h)[0]
	r.shown("proposal", first.ID, 1)
	slug := "maple"
	if first.ID == ids["clover"] {
		slug = "clover"
	}
	r.owner("PUT", "/api/bots/"+slug, `{"role":"Trees"}`, 200, nil)
	r.pass()
	survivor := needsRows(t, r.h)[0]
	editor := r.reviewer(r.ownerMain("mint", "Mint"), `"scope":"all"`)
	r.proposalAction(editor, survivor.ID, "edit", `{"summary":"Updated planting plan"}`, 200)
	rows := needsRows(t, r.h)
	if len(rows) != 1 || rows[0].ID != survivor.ID || rows[0].Revision != 2 {
		t.Fatal("expected an independent revision")
	}
	r.shown("proposal", survivor.ID, 2)
	r.pass()
	if !needsValue[bool](t, r.d, `SELECT count(*)=2
 AND count(*) FILTER(WHERE closed_at IS NOT NULL AND revision=1)=1
 AND count(*) FILTER(WHERE closed_at IS NULL AND id=$1 AND revision=2 AND cardinality(member_ids)=1)=1
 FROM needs_you_history WHERE kind='proposal'`, survivor.ID) {
		t.Error("expected the original group to close and the separate revision to stay open")
	}
}

func TestNeedsHistoryRevision(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	id := r.fileRun(nil)
	r.shown("proposal", id, 1)
	r.owner("POST", "/api/workflow-proposals/"+id+"/edit", `{"summary":"Review new layout","input":"Check paths"}`, 204, nil)
	r.shown("proposal", id, 2)
	r.fileRun(map[string]any{"replacesId": id})
	r.pass()
	if needsValue[string](t, r.d, "SELECT string_agg(close_reason,',' ORDER BY revision) FROM needs_you_history") != "revised,replaced" {
		t.Fatal("merged revisions")
	}
}
func TestNeedsHistoryMoreSources(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	b, turn := startedBotTurn(t, r.h, "mint")
	needsExec(t, r.d, "UPDATE bot_turns SET status='failed',outcome='failed',finished_at=now(),settled_at=now() WHERE id=$1", turn)
	r.shown("failed", turn, 0)
	r.owner("POST", "/api/bots/mint/turns/"+turn+"/dismiss", "{}", 200, nil)
	token := r.permission()
	r.shown("permission", token, 0)
	needsExec(t, r.d, "UPDATE agent_approval_tokens SET request_expires_at=now() WHERE id=$1", token)
	id := needsValue[string](t, r.d, `INSERT INTO bot_goals (account_id,bot_id,thread_id,title,objective,status,blocked_reason,created_by)
 SELECT account_id,id,$2,'Garden','Plant seeds','needs_input','When?','owner' FROM bots WHERE id=$1 RETURNING id::text`, b.ID, b.DefaultThreadID)
	ask := func() int64 {
		return needsValue[int64](t, r.d, `INSERT INTO bot_goal_events(account_id,goal_id,bot_id,kind)
 SELECT account_id,id,bot_id,'needs_input' FROM bot_goals WHERE id=$1 RETURNING id`, id)
	}
	first := ask()
	r.shown("goal", id, first)
	needsExec(t, r.d, `INSERT INTO bot_goal_events(account_id,goal_id,bot_id,kind,caller)
 SELECT account_id,id,bot_id,'resumed','{"kind":"browser"}' FROM bot_goals WHERE id=$1`, id)
	r.shown("goal", id, ask())
	r.pass()
	if got := needsValue[string](t, r.d, `SELECT string_agg(kind||' '||coalesce(closed_by||' '||close_reason,'open'),',' ORDER BY kind,revision) FROM needs_you_history`); got != "failed owner dismissed,goal owner answered,goal open,permission state expired" {
		t.Fatal(got)
	}
}

func TestNeedsHistoryHidden(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	r.reviewer(r.bot, `"scope":"all"`)
	id := r.fileRun(nil)
	r.shown("proposal", id, 1)
	r.owner("POST", "/api/bots/needs-shown", `{"cards":[{"id":"anything","phoneTold":true}]}`, 400, nil)
	if needsValue[int](t, r.d, "SELECT count(*) FROM needs_you_history") != 0 {
		t.Fatal("hidden proposal counted")
	}
}

func TestNeedsHistoryRetry(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	_, turn := startedBotTurn(t, r.h, "mint")
	needsExec(t, r.d, "UPDATE bot_turns SET status='failed',outcome='failed',finished_at=now(),settled_at=now() WHERE id=$1", turn)
	r.shown("failed", turn, 0)
	r.owner("POST", "/api/bots/mint/turns/"+turn+"/retry", "{}", 200, nil)
	if !needsValue[bool](t, r.d, "SELECT coalesce(closed_by='owner' AND close_reason='retried',false) FROM needs_you_history WHERE id=$1", turn) {
		t.Fatal("retry actor lost before next pass")
	}
}

func TestNeedsHistoryRun(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	id := r.signoff("garden", "plant")
	r.pass()
	needsExec(t, r.d, `INSERT INTO workflow_run_events(run_id,account_id,kind,at) SELECT id,account_id,'ask',now() FROM workflow_runs WHERE id=$1`, id)
	needsExec(t, r.d, `INSERT INTO notices(account_id,kind,status,sent_at,data) SELECT account_id,'signoff_digest','sent',now(),jsonb_build_object('run_ids',ARRAY[id]) FROM workflow_runs WHERE id=$1`, id)
	r.pass()
	if !needsValue[bool](t, r.d, "SELECT count(*)=2 AND count(closed_at)=1 AND bool_and(phone_told) FROM needs_you_history WHERE id=$1", id) {
		t.Fatal("asks")
	}
}
