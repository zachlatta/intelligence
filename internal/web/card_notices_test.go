package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/webpush"
)

func (r *postRig) wantNotice(id int64, closed bool) {
	r.t.Helper()
	if id == 0 {
		r.t.Fatal("notice was not sent")
	}
	if got := needsValue[bool](r.t, r.d, `SELECT card_closed_at IS NOT NULL FROM notification_events WHERE id=$1`, id); got != closed {
		r.t.Fatalf("notice %d closed=%v want %v", id, got, closed)
	}
}

func TestCardNoticeDecision(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"answer", "dismiss", "withdraw", "archive", "off"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := newPostRig(t)
			turn := r.turn(r.bot)
			p := r.notify(turn, map[string]any{"reason": "decision", "new": true, "kind": "money", "title": "Which bed?", "body": "North or south?"}, 200)
			r.wantNotice(p.EventID, false)
			other := needsValue[int64](t, r.d, `INSERT INTO notification_events(account_id,kind,conversation_id,conversation_title,title,body,url,created_at)
   SELECT account_id,kind,conversation_id,conversation_title,title,body,url,created_at FROM notification_events WHERE id=$1 RETURNING id`, p.EventID)
			switch how {
			case "dismiss":
				r.owner("POST", "/api/bots/fern/posts/"+p.PostID+"/dismiss", `{}`, 204, nil)
			case "answer":
				r.owner("POST", "/api/bots/fern/messages", `{"text":"The south bed","postId":"`+p.PostID+`"}`, 201, nil)
			case "withdraw":
				r.notify(turn, map[string]any{"withdraw": p.PostID, "withdrawReason": "Already planted"}, 200)
				if needsValue[string](t, r.d, `SELECT withdraw_reason FROM bot_owner_posts WHERE id=$1`, p.PostID) != "Already planted" {
					t.Fatal("lost withdrawal reason")
				}
			case "archive":
				needsExec(t, r.d, `UPDATE bots SET status='archived',deleted_at=now() WHERE id=$1`, r.bot.ID)
			case "off":
				r.owner("PUT", "/api/bots/fern", `{"ownerMain":false}`, 200, nil)
			}
			r.pass()
			if how == "off" {
				r.owner("PUT", "/api/bots/fern", `{"ownerMain":true}`, 200, nil)
			}
			if needOf(needsRows(t, r.h), p.PostID) != nil || r.state(p.PostID) == "posted " {
				t.Fatal("decision still open")
			}
			r.wantNotice(p.EventID, true)
			r.wantNotice(other, false)
		})
	}
}

func TestCardNoticeProposalRevision(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	id := r.fileRun(nil)
	p := r.asks(r.bot, "Review the plan", "Look at the paths.", id)
	r.owner("POST", "/api/workflow-proposals/"+id+"/edit", `{"summary":"Review new layout","input":"Check paths"}`, 204, nil)
	r.pass()
	if n := needOf(needsRows(t, r.h), id); n == nil || n.Revision != 2 || n.PostID != "" || r.state(p.PostID) == "posted " {
		t.Fatal("stale question attached to new revision")
	}
	r.wantNotice(p.EventID, true)
	q := r.asks(r.bot, "Review paths", "Which layout?", id)
	next := r.fileRun(map[string]any{"replacesId": id})
	r.pass()
	r.wantNotice(q.EventID, true)
	if needOf(needsRows(t, r.h), id) != nil || needOf(needsRows(t, r.h), next) == nil {
		t.Fatal("replacement lost")
	}
}

func TestCardNoticeFailed(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"dismiss", "reply", "thread", "followup", "retry", "source", "deferred"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := newPostRig(t)
			b, id := startedBotTurn(t, r.h, "mint")
			needsExec(t, r.d, `UPDATE bot_turns SET status='failed',outcome='failed',error='Unable to continue',finished_at=now(),settled_at=now() WHERE id=$1`, id)
			if how != "deferred" {
				r.pass()
			}
			if needOf(needsRows(t, r.h), id) == nil {
				t.Fatal("missing failed message")
			}
			switch how {
			case "deferred", "dismiss":
				r.owner("POST", "/api/bots/mint/turns/"+id+"/dismiss", `{}`, 200, nil)
			case "thread":
				needsExec(t, r.d, `UPDATE bot_threads SET archived_at=now() WHERE id=$1`, b.DefaultThreadID)
			case "reply":
				needsExec(t, r.d, `INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body,created_at,turn_id,ack) SELECT account_id,bot_id,thread_id,'bot','bot','Checking',now(),id,true FROM bot_turns WHERE id=$1`, id)
				r.pass()
				if needOf(needsRows(t, r.h), id) == nil {
					t.Fatal("ack cleared the failure")
				}
				needsExec(t, r.d, `UPDATE bot_messages SET ack=false WHERE turn_id=$1 AND role='bot'`, id)
			case "followup":
				r.owner("POST", "/api/bots/mint/messages", `{"text":"Check again"}`, 201, nil)
			case "retry", "source":
				r.owner("POST", "/api/bots/mint/turns/"+id+"/retry", `{}`, 200, nil)
				if how == "source" {
					old := id
					id = needsValue[string](t, r.d, "SELECT id::text FROM bot_turns WHERE retry_of_turn_id=$1", old)
					needsExec(t, r.d, "UPDATE bot_turns SET status='failed',outcome='failed',finished_at=now(),settled_at=now() WHERE id=$1", id)
					r.pass()
					if needOf(needsRows(t, r.h), id) == nil {
						t.Fatal("retry missing")
					}
					needsExec(t, r.d, `INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,body,created_at,turn_id) SELECT account_id,bot_id,thread_id,'bot','bot','All done',now(),id FROM bot_turns WHERE id=$1`, old)
				}
			}
			r.pass()
			if needOf(needsRows(t, r.h), id) != nil {
				t.Fatal("failed card remained")
			}
			if how == "deferred" {
				if needsValue[int](t, r.d, `SELECT count(*) FROM notification_events WHERE conversation_id=$1`, "bot-"+b.ID) != 0 {
					t.Fatal("late notice for settled failure")
				}
			} else if needsValue[int](t, r.d, `SELECT count(*) FROM notification_events WHERE card_kind='failed' AND card_id=$1 AND card_closed_at IS NOT NULL`, id) != 1 {
				t.Fatal("failed alert not closed")
			}
		})
	}
}

func TestCardNoticeDirectReopened(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	id := r.fileRun(nil)
	direct := func(slug string) int64 {
		_, turn := startedBotTurn(t, r.h, slug)
		n := r.notify(turn, map[string]any{"reason": "decision", "request": id, "title": "Check paths"}, 200)
		if n.PostID != "" {
			t.Fatal("expected a direct notice")
		}
		return n.EventID
	}
	old := direct("mint")
	path := "/api/workflow-proposals/" + id
	r.owner("POST", path+"/reject", "{}", 200, nil)
	r.owner("POST", path+"/reopen", "{}", 200, nil)
	fresh := direct("basil")
	r.pass()
	r.wantNotice(old, true)
	r.wantNotice(fresh, false)
}

func TestCardNoticeReopened(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	id := r.fileRun(nil)
	p := r.asks(r.bot, "Review", "Which layout?", id)
	path := "/api/workflow-proposals/" + id
	r.owner("POST", path+"/reject", `{}`, 200, nil)
	r.owner("POST", path+"/reopen", `{}`, 200, nil)
	q := r.asks(r.bot, "Review again", "Which paths?", id)
	r.pass()
	r.wantNotice(p.EventID, true)
	r.wantNotice(q.EventID, false)
	if n := needOf(needsRows(t, r.h), id); n == nil || n.PostID != q.PostID {
		t.Fatal("wrong question after reopening")
	}
}

func TestCardNoticeSupersededPermission(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	id := r.permission()
	p := r.asks(r.bot, "Review", "May I help?", id)
	needsExec(t, r.d, `UPDATE agent_approval_tokens SET status='denied',decided_at=now(),decided_by='bot:helper' WHERE id=$1`, id)
	next := r.permission()
	q := r.asks(r.bot, "Another review", "May I help today?", next)
	r.pass()
	r.wantNotice(p.EventID, true)
	r.wantNotice(q.EventID, false)
	if needOf(needsRows(t, r.h), id) != nil || needOf(needsRows(t, r.h), next) == nil {
		t.Fatal("wrong request after replacement")
	}
}

func TestCardNoticeRun(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	run := r.signoff("garden", "plant")
	second := startRun(t, r.h, r.wf, "trees")
	needsExec(t, r.d, `INSERT INTO workflow_run_events(run_id,account_id,kind,at) SELECT id,account_id,'ask',now() FROM workflow_runs WHERE id=$1`, second)
	id := needsValue[int64](t, r.d, `SELECT id FROM notification_events WHERE kind='workflow_ask' AND conversation_id=$1`, "workflow-"+run)
	r.pass()
	r.wantNotice(id, false)
	other := needsValue[int64](t, r.d, `INSERT INTO notification_events(account_id,kind,conversation_id,conversation_title,title,body,url,created_at)
 SELECT account_id,'workflow_failed',conversation_id,conversation_title,title,body,url,created_at FROM notification_events WHERE id=$1 RETURNING id`, id)
	needsExec(t, r.d, `INSERT INTO workflow_run_events(run_id,account_id,kind,at) SELECT id,account_id,'ask',now() FROM workflow_runs WHERE id=$1`, run)
	r.pass()
	r.wantNotice(id, true)
	r.wantNotice(other, false)
	needsExec(t, r.d, `UPDATE workflow_runs SET status='parked_signoff' WHERE id=$1 OR id=$2`, run, second)
	digest := needsValue[int64](t, r.d, `INSERT INTO signoff_digests(account_id,run_ids,sent_at) SELECT account_id,ARRAY[id,$2::uuid],now() FROM workflow_runs WHERE id=$1 RETURNING id`, run, second)
	for i, ask := range []string{run, second} {
		needsExec(t, r.d, `INSERT INTO workflow_run_events(run_id,account_id,kind,at) SELECT id,account_id,'signoff_approved',now() FROM workflow_runs WHERE id=$1`, ask)
		r.pass()
		if got := needsValue[bool](t, r.d, "SELECT closed_at IS NOT NULL FROM signoff_digests WHERE id=$1", digest); got != (i == 1) {
			t.Fatal("digest lost original ask identity")
		}
	}
}

type closeRecorder struct {
	account int64
	keys    []string
}

func (s *closeRecorder) SendAccount(_ context.Context, account int64, msg webpush.Message) (int, int, error) {
	s.account = account
	s.keys = append(s.keys, msg.CloseCards...)
	return 1, 0, nil
}

func TestCardNoticeStream(t *testing.T) {
	t.Parallel()
	p := newPhoneStream(t)
	p.exec(`WITH other AS (INSERT INTO accounts(username,password_hash,role_name) VALUES('example','unused','example_role') RETURNING id)
 INSERT INTO notification_events(account_id,kind,conversation_id,conversation_title,title,body,url,card_kind,card_id,card_revision,card_closed_at)
 SELECT id,'bot_alert','bot-other','','','','/','decision',gen_random_uuid(),0,now() FROM other`)
	b := p.bot("maple")
	th := p.mainThread(b)
	id := p.urgent(b, webpush.NotificationEvent{MessageID: p.says(b, th, "bot", "")})
	live := p.open("")
	p.exec(`UPDATE notification_events SET card_kind='decision', card_id=gen_random_uuid(),card_revision=0,card_post_id=gen_random_uuid() WHERE id=$1`, id)
	var sent closeRecorder
	for range 2 {
		if err := webpush.CloseCards(t.Context(), p.d.Owner, &sent); err != nil {
			t.Fatal(err)
		}
	}
	if sent.account != p.account || len(sent.keys) != 1 || sent.keys[0] != fmt.Sprintf("event:%d", id) {
		t.Fatal("wrong close packet")
	}
	other := p.urgent(b, webpush.NotificationEvent{MessageID: p.says(b, th, "bot", "")})
	check := func(br *bufio.Reader) {
		t.Helper()
		closed, shown := 0, 0
		for closed == 0 || shown == 0 {
			f := readSSEEvent(t, br, 5*time.Second)
			switch f.Event {
			case "card_closed":
				var data struct {
					EventIDs     []int64 `json:"eventIds"`
					Conversation string  `json:"conversationId"`
				}
				if err := json.Unmarshal([]byte(f.Data), &data); err != nil || len(data.EventIDs) != 1 || data.EventIDs[0] != id || data.Conversation != "bot-"+b {
					t.Fatalf("bad closure %s", f.Data)
				}
				closed++
			case "notification":
				var ev webpush.NotificationEvent
				if err := json.Unmarshal([]byte(f.Data), &ev); err != nil || ev.ID != other {
					t.Fatalf("replayed closed event %s", f.Data)
				}
				shown++
			}
		}
		if closed != 1 || shown != 1 {
			t.Fatal("duplicate")
		}
	}
	check(live)
	check(p.open(fmt.Sprintf("&lastEventId=%d", id-1)))
	p.wantReplayed("after closure", other)
}
