package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// postRig is a bot whose main chat is only the owner and it, on host-1, and what it asks for.
type postRig struct {
	t    *testing.T
	h    http.Handler
	d    dbtest.DB
	host *rawHost
	key  string
	bot  bot.Bot
	wf   string
}

func newPostRig(t *testing.T) *postRig {
	t.Helper()
	h, d := dbServer(t)
	r := &postRig{t: t, h: h, d: d, host: sendReport(t, h, wfReport()), key: keyOf(t, h, "host-1")}
	r.bot = r.ownerMain("fern", "Fern")
	r.wf = fixedWorkflow(t, h)
	return r
}

func (r *postRig) ownerMain(slug, name string) bot.Bot {
	r.t.Helper()
	var b bot.Bot
	r.owner(http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"`+name+`","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, http.StatusCreated, &b)
	r.owner(http.MethodPut, "/api/bots/"+slug, `{"ownerMain":true}`, http.StatusOK, &b)
	return b
}

func (r *postRig) owner(method, path, body string, want int, into any) {
	r.t.Helper()
	rec := call(r.t, r.h, method, path, body, sameOriginFetch)
	if rec.Code != want {
		r.t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body, want)
	}
	if into != nil {
		decodeBotBody(r.t, rec.Body.Bytes(), into)
	}
}

// turn is a turn of b's background thread at work, the only one.
func (r *postRig) turn(b bot.Bot) string {
	r.t.Helper()
	ts := r.h.(*testServer)
	needsExec(r.t, r.d, `UPDATE bot_turns SET status = 'succeeded', finished_at = now(), host = 'host-1' WHERE bot_id = $1 AND status <> 'succeeded'`, b.ID)
	m, _, err := ts.srv.bots.Post(r.t.Context(), ts.acct.ID, bot.Owner("owner"), b.ID, bot.NewMessage{Text: "Look after the garden.", ThreadID: b.BackgroundThreadID})
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := ts.srv.bots.StartTurn(r.t.Context(), ts.acct.ID, m.TurnID, "host-1", "agent-"+m.TurnID[:8]); err != nil {
		r.t.Fatal(err)
	}
	return m.TurnID
}

func (r *postRig) notify(turn string, body map[string]any, want int) bot.Notified {
	r.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		r.t.Fatal(err)
	}
	rec := call(r.t, anon(r.h), http.MethodPost, "/api/bot-turns/"+turn+"/notify", string(b), hostJSON(r.key))
	if rec.Code != want {
		r.t.Fatalf("notify = %d %s, want %d", rec.Code, rec.Body, want)
	}
	var n bot.Notified
	if want == http.StatusOK {
		decodeBotBody(r.t, rec.Body.Bytes(), &n)
	}
	return n
}

// asks posts a decision of b's and returns the post.
func (r *postRig) asks(b bot.Bot, title, body, request string) bot.Notified {
	r.t.Helper()
	req := map[string]any{"title": title, "body": body, "reason": "decision", "new": true, "kind": "cannot_be_undone"}
	if request != "" {
		req["request"] = request
	}
	return r.notify(r.turn(b), req, http.StatusOK)
}

func (r *postRig) proposal(summary string) string {
	r.t.Helper()
	return needsProposal(r.t, r.h, r.key, r.wf, summary, nil, nil)
}

func (r *postRig) permission() string {
	r.t.Helper()
	return requestAgentToken(r.t, r.h, r.key, `{"scope":"all","actions":["input"],"ttl":"1h","reason":"Answer while you garden"}`).ID
}

func (r *postRig) signoff(what, agent string) string {
	r.t.Helper()
	run := launchedRun(r.t, r.h, r.host, agentTokenSignoffWorkflow(r.t, r.h, "/w/app"), what, agent)
	needsExec(r.t, r.d, `UPDATE workflow_runs SET step = 1 WHERE id = $1`, run)
	if code, msg := move(r.t, r.h, r.key, run, map[string]string{"move": "ask", "note": "Go ahead with " + what + "?"}); code != http.StatusOK {
		r.t.Fatalf("ask = %d %s", code, msg)
	}
	return run
}

// state reads the row itself: the chat shows a post that closed with its request in other words.
func (r *postRig) state(post string) string {
	r.t.Helper()
	return needsValue[string](r.t, r.d, `SELECT status || ' ' || request_outcome FROM bot_owner_posts WHERE id = $1`, post)
}

func (r *postRig) pass() {
	r.t.Helper()
	if err := r.h.(*testServer).srv.botEngine.Pass(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

// chatPost is the post as b's main chat shows it.
func (r *postRig) chatPost(b bot.Bot, id string) botStreamPost {
	r.t.Helper()
	_, s := openBotStream(r.t, serve(r.t, r.h), r.h.(*testServer).cookie, "/api/bots/"+b.Slug+"/stream", "")
	var log runStreamLog
	log.read(r.t, s, func(f sseFrame) bool { return f.Event == "ready" })
	for _, p := range decodeFrame[botStreamState](r.t, log.of("ready")[0]).Posts {
		if p.ID == id {
			return p
		}
	}
	r.t.Fatalf("no post %s in the chat", id)
	return botStreamPost{}
}

// A decision about a request that waits by itself is one row, the request's own, with its own buttons and
// the bot's words, whether the bot names it or the post links to it.
func TestADecisionAboutARequestIsItsRow(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	prop, perm, run := r.proposal("Print the garden signs"), r.permission(), r.signoff("the new gate", "agent-gate")
	before := map[string]string{}
	for _, n := range needsRows(t, r.h) {
		before[n.ID] = n.Kind + " " + n.Action + " " + n.Text
	}
	for name, c := range map[string]struct{ kind, id, link string }{
		"proposal":   {"proposal", prop, "https://example.com/workflow-proposals/" + prop},
		"permission": {"permission", perm, "https://example.com/agent-tokens#token-" + perm},
		"run":        {"run", run, "https://example.com/workflow-runs/" + strings.ToUpper(run)},
	} {
		for _, named := range []bool{true, false} {
			what, request, body := name+" linked", "", "The old ones faded. [Look at it]("+c.link+")"
			if named {
				what, request, body = name+" named", c.id, "The old ones faded."
			}
			post := r.asks(r.bot, "May I?", body, request)
			if post.Post != bot.PostPosted {
				t.Fatalf("%s: post = %+v", what, post)
			}
			rows := needsRows(t, r.h)
			if len(rows) != 3 || needOf(rows, post.PostID) != nil {
				t.Fatalf("%s: rows = %+v, want the three requests' own", what, rows)
			}
			n := needOf(rows, c.id)
			if n == nil || n.Kind+" "+n.Action+" "+n.Text != before[c.id] {
				t.Fatalf("%s: row = %+v, want it as it was: %s", what, n, before[c.id])
			}
			if n.PostID != post.PostID || n.PostBotName != "Fern" || !strings.HasPrefix(n.PostText, "May I? The old ones faded.") || strings.Contains(n.PostText, "http") {
				t.Errorf("%s: the bot's words = %q by %q", what, n.PostText, n.PostBotName)
			}
			p := r.chatPost(r.bot, post.PostID)
			if p.Status != "posted" || p.Request == nil || *p.Request != (botStreamPostRequest{Kind: c.kind, ID: c.id}) {
				t.Errorf("%s: in the chat = %+v %+v", what, p, p.Request)
			}
			r.owner(http.MethodPost, "/api/bots/fern/posts/"+post.PostID+"/dismiss", `{}`, http.StatusNoContent, nil) // as an older page does
			if got := r.state(post.PostID); got != "dismissed " {
				t.Errorf("%s: dismissed = %q", what, got)
			}
			if n := needOf(needsRows(t, r.h), c.id); n == nil {
				t.Errorf("%s: dismissing the post settled the request", what)
			}
		}
	}
}

// A post with links to two requests that wait, or to none, is a decision of its own, as before.
func TestADecisionAboutNoOneRequestIsItsOwnRow(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	one, two, settled := r.proposal("Print the garden signs"), r.proposal("Paint the fence"), r.proposal("Mow the lawn")
	r.owner(http.MethodPost, "/api/workflow-proposals/"+settled+"/reject", `{"reason":"Not now"}`, http.StatusOK, nil)
	link := func(id string) string { return "https://example.com/workflow-proposals/" + id }
	plain := askedRun(t, r.h, r.host, r.key, r.wf, "the pond", "agent-pond") // waits for an answer, not for a sign-off
	for name, body := range map[string]string{
		"two":                "Which first? " + link(one) + " or " + link(two),
		"none":               "Which day suits you?",
		"one that is over":   "As before? " + link(settled),
		"an id and no link":  "It is " + one,
		"no such request":    link("00000000-0000-4000-8000-000000000001"),
		"a run's question":   "https://example.com/workflow-runs/" + plain,
		"another page of it": "https://example.com/somewhere/" + one,
	} {
		post := r.asks(r.bot, "Tell me", body, "")
		n := needOf(needsRows(t, r.h), post.PostID)
		if n == nil || n.Kind != "decision" || n.Action != "answer_post" {
			t.Errorf("%s: row = %+v, want the decision's own", name, n)
		}
		if p := r.chatPost(r.bot, post.PostID); p.Request != nil {
			t.Errorf("%s: in the chat it is about %+v", name, p.Request)
		}
		r.owner(http.MethodPost, "/api/bots/fern/posts/"+post.PostID+"/dismiss", `{}`, http.StatusNoContent, nil)
	}
	// one of two that is over leaves one
	post := r.asks(r.bot, "Tell me", link(settled)+" is over; now "+link(one)+" ("+link(one)+")", "")
	if needOf(needsRows(t, r.h), post.PostID) != nil || needOf(needsRows(t, r.h), one).PostID != post.PostID {
		t.Error("a post with one link that waits is not about it")
	}

	// what the bot names must be one that waits, of the owner's, and only a decision is about one
	turn := r.turn(r.bot)
	_, _, foreign := otherAccount(t, r.h, r.d)
	for name, c := range map[string]struct {
		request, reason string
		want            int
	}{
		"over":        {settled, "decision", http.StatusConflict},
		"a question":  {plain, "decision", http.StatusConflict},
		"unknown":     {"00000000-0000-4000-8000-000000000001", "decision", http.StatusNotFound},
		"another's":   {foreign, "decision", http.StatusNotFound},
		"not an id":   {"the signs", "decision", http.StatusBadRequest},
		"no decision": {two, "urgent", http.StatusBadRequest},
	} {
		t.Log(name)
		r.notify(turn, map[string]any{"title": "May I?", "body": "Please.", "reason": c.reason, "request": c.request}, c.want)
	}
}

// The post closes in the same moment as its request, whoever settles that and wherever, and the bot's next
// decision then goes out.
func TestASettledRequestClosesItsPost(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		request func(r *postRig) string
		settle  func(r *postRig, id string)
		want    string
	}{
		"approved": {func(r *postRig) string { return r.proposal("Print the garden signs") },
			func(r *postRig, id string) {
				r.owner(http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, http.StatusOK, nil)
			}, "approved"},
		"undone": {func(r *postRig) string {
			body := map[string]any{"operation": "update", "baseVersion": 1, "input": "", "workflow": json.RawMessage(wfBody(r.t, "Revised plan", workflow.Starting))}
			return needsProposal(r.t, r.h, r.key, r.wf, "Revise the plan", body, nil)
		},
			func(r *postRig, id string) {
				r.owner(http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, http.StatusOK, nil)
				r.owner(http.MethodPost, "/api/workflow-proposals/"+id+"/undo", `{}`, http.StatusOK, nil)
			}, "approved"},
		"turned down": {func(r *postRig) string { return r.proposal("Print the garden signs") },
			func(r *postRig, id string) {
				r.owner(http.MethodPost, "/api/workflow-proposals/"+id+"/reject", `{"reason":"Not now"}`, http.StatusOK, nil)
			}, "not_now"},
		"approved by an agent": {func(r *postRig) string {
			return needsProposal(r.t, r.h, r.key, r.wf, "Print the garden signs", nil, map[string]string{workflow.AgentHeader: knownFiler})
		},
			func(r *postRig, id string) {
				other := r.turn(r.ownerMain("moss", "Moss"))
				knownTurn(r.t, r.d, other, "agent-of-moss")
				grantBotSession(r.t, r.h, r.key, other, `{"op":"request","scope":"all","actions":["proposal-approve"],"ttl":"1d","reason":"Look after the signs"}`)
				if rec := call(r.t, anon(r.h), http.MethodPost, "/api/bot-turns/"+other+"/proposals/"+id+"/approve", `{}`, hostJSON(r.key)); rec.Code != http.StatusOK {
					r.t.Fatalf("approve as an agent = %d %s", rec.Code, rec.Body)
				}
			}, "approved"},
		"withdrawn": {func(r *postRig) string { return r.proposal("Print the garden signs") },
			func(r *postRig, id string) {
				if rec := call(r.t, anon(r.h), http.MethodPost, "/api/workflow-proposals/"+id+"/withdraw", `{"reason":"No longer"}`, hostJSON(r.key)); rec.Code/100 != 2 {
					r.t.Fatalf("withdraw = %d %s", rec.Code, rec.Body)
				}
			}, "withdrawn"},
		"expired": {func(r *postRig) string { return r.proposal("Print the garden signs") },
			func(r *postRig, id string) {
				needsExec(r.t, r.d, `UPDATE workflow_proposals SET expires_at = now() - interval '1 second' WHERE id = $1`, id)
			}, "expired"},
		"a permission given": {(*postRig).permission,
			func(r *postRig, id string) {
				r.owner(http.MethodPost, "/api/agent-tokens/"+id+"/approve", `{}`, http.StatusOK, nil)
			}, "approved"},
		"a permission refused": {(*postRig).permission,
			func(r *postRig, id string) {
				r.owner(http.MethodPost, "/api/agent-tokens/"+id+"/deny", `{"note":"Not now"}`, http.StatusOK, nil)
			}, "not_now"},
		"a permission that expired": {(*postRig).permission,
			func(r *postRig, id string) {
				needsExec(r.t, r.d, `UPDATE agent_approval_tokens SET request_expires_at = now() - interval '1 second' WHERE id = $1`, id)
			}, "expired"},
		"a sign-off": {func(r *postRig) string { return r.signoff("the new gate", "agent-gate") },
			func(r *postRig, id string) {
				r.owner(http.MethodPost, "/api/workflow-runs/"+id+"/reply", `{"text":"Ship it","approve":true}`, http.StatusNoContent, nil)
			}, "approved"},
		"a sign-off answered": {func(r *postRig) string { return r.signoff("the new gate", "agent-gate") },
			func(r *postRig, id string) {
				r.owner(http.MethodPost, "/api/workflow-runs/"+id+"/reply", `{"text":"Make it green first"}`, http.StatusNoContent, nil)
			}, "answered"},
		"a sign-off denied": {func(r *postRig) string { return r.signoff("the new gate", "agent-gate") },
			func(r *postRig, id string) {
				needsExec(r.t, r.d, `INSERT INTO workflow_run_events(run_id,account_id,kind,at) SELECT id,account_id,'denied',now() FROM workflow_runs WHERE id=$1`, id)
				needsExec(r.t, r.d, "UPDATE workflow_runs SET status='running' WHERE id=$1", id)
			}, "not_now"},
		"a terminated run": {func(r *postRig) string { return r.signoff("the new gate", "agent-gate") },
			func(r *postRig, id string) {
				needsExec(r.t, r.d, "UPDATE workflow_runs SET status='failed' WHERE id=$1", id)
			}, "withdrawn"},
		"a sign-off canceled": {func(r *postRig) string { return r.signoff("the new gate", "agent-gate") },
			func(r *postRig, id string) {
				r.owner(http.MethodPost, "/api/workflow-runs/"+id+"/cancel", `{}`, http.StatusNoContent, nil)
			}, "canceled"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPostRig(t)
			id := c.request(r)
			post := r.asks(r.bot, "May I?", "The old ones faded.", id)
			next := r.asks(r.bot, "Which day?", "Friday or Monday?", "")
			if next.Post != bot.PostWaiting {
				t.Fatalf("the next decision = %+v, want it to wait", next)
			}
			if rows := needsRows(t, r.h); len(rows) != 1 || rows[0].ID != id || rows[0].Waiting != 1 {
				t.Fatalf("rows = %+v, want the request's, and that one more waits", rows)
			}
			r.wantNotice(post.EventID, false)
			c.settle(r, id)
			if c.want != "expired" { // the clock writes nothing: the engine's next pass sees it
				if got := r.state(post.PostID); got != "withdrawn "+c.want {
					t.Errorf("at once the post is %q, want it closed as %s", got, c.want)
				}
			}
			if rows := needsRows(t, r.h); needOf(rows, id) != nil || needOf(rows, post.PostID) != nil {
				t.Errorf("still listed: %+v", rows)
			}
			r.pass()
			if got := r.state(post.PostID); got != "withdrawn "+c.want {
				t.Errorf("the post is %q, want it closed as %s", got, c.want)
			}
			r.wantNotice(post.EventID, true)
			if needOf(needsRows(t, r.h), id) != nil {
				t.Error("closed card reappeared")
			}
			if got := r.state(next.PostID); got != "posted " {
				t.Errorf("the next decision is %q, want it posted", got)
			}
			if p := r.chatPost(r.bot, post.PostID); p.Request == nil || p.Request.Outcome != c.want {
				t.Errorf("in the chat = %+v", p.Request)
			}
			if n := needOf(needsRows(t, r.h), next.PostID); n == nil || n.Kind != "decision" {
				t.Errorf("the next decision's row = %+v", n)
			}
		})
	}
}

// Words sent as an answer to the post go to the bot and settle nothing else, not even "approve".
func TestAnAnswerToAPostApprovesNothing(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	id := r.proposal("Print the garden signs")
	post := r.asks(r.bot, "May I?", "The old ones faded.", id)
	r.owner(http.MethodPost, "/api/bots/fern/messages", `{"text":"Yes, approve it","postId":"`+post.PostID+`"}`, http.StatusCreated, nil)
	if n := needsValue[int](t, r.d, `SELECT count(*) FROM bot_messages WHERE thread_id = $1 AND body = 'Yes, approve it' AND copy_of_message_id IS NOT NULL`, r.bot.BackgroundThreadID); n != 1 {
		t.Errorf("the bot heard it %d times", n)
	}
	if got := r.state(post.PostID); got != "answered " {
		t.Errorf("the post is %q", got)
	}
	if got := needsValue[string](t, r.d, `SELECT status FROM workflow_proposals WHERE id = $1`, id); got != "pending" {
		t.Errorf("the proposal is %s", got)
	}
	if n := needOf(needsRows(t, r.h), id); n == nil || n.PostText == "" {
		t.Errorf("its row = %+v, want it to stay, with the bot's words", n)
	}
	r.owner(http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, http.StatusOK, nil)
	if got := r.state(post.PostID); got != "answered " {
		t.Errorf("approved later, the post is %q, want the owner's answer to stand", got)
	}
}

// A run that waits on its own bot is the owner's to settle once the bot brings its sign-off to them.
func TestASignoffABotBringsToTheOwnerIsListed(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	run := r.signoff("the new gate", "agent-gate")
	needsExec(t, r.d, `UPDATE workflow_runs SET owner_bot_id = $2, owner_bot_slug = 'fern' WHERE id = $1`, run, r.bot.ID)
	needsExec(t, r.d, `INSERT INTO agent_approval_tokens (account_id, status, requested_host, requested_scope, requested_actions,
		requested_ttl_seconds, claim_hash, request_expires_at, scope, scope_value, actions, ttl_seconds, decided_at, expires_at, claimed_at, token_hash, bot_id)
		SELECT account_id, 'approved', 'host-1', 'all', '{approve}', 3600, 'c-1', now() + interval '1 day', 'all', '', '{approve}', 3600,
		now(), now() + interval '1 hour', now(), 't-1', id FROM bots WHERE id = $1`, r.bot.ID)
	if rows := needsRows(t, r.h); len(rows) != 0 {
		t.Fatalf("rows = %+v, want the run to wait on its bot", rows)
	}
	post := r.asks(r.bot, "Shall it go live?", "I would, but it is your gate.", run)
	rows := needsRows(t, r.h)
	if len(rows) != 1 || rows[0].Kind != "run" || rows[0].Action != "review" || rows[0].PostID != post.PostID {
		t.Fatalf("rows = %+v, want the run's own", rows)
	}
	r.notify(r.turn(r.bot), map[string]any{"withdraw": post.PostID}, http.StatusOK)
	if rows := needsRows(t, r.h); len(rows) != 0 {
		t.Errorf("rows = %+v, want none once the bot took it back", rows)
	}
}

// A request that a bot filed without its name is said to be the bot's once its post names it. One that
// another bot or agent filed is not, nor one that the bot was only asked about.
func TestAPostSaysWhoseItsRequestIs(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	other := r.ownerMain("moss", "Moss")
	agent := map[string]string{"X-Paseo-Agent-Id": "a2000000-0000-4000-8000-000000000002"}
	for name, c := range map[string]struct {
		by, asker string
		more      map[string]string
		during    bool // a turn of the bot's was at work as it was filed
	}{
		"unnamed":                        {"", "Fern", nil, false},
		"by what it runs on":             {"claude/example-model run 12", "Fern", nil, false},
		"by its name":                    {"Fern", "Fern", nil, false},
		"under a label while at work":    {"Garden helper", "Fern", nil, true},
		"under another name":             {"Garden helper", "Garden helper", nil, false},
		"by another bot":                 {"bot/moss", "Moss", nil, true},
		"by an agent known on that host": {"", needsValue[string](t, r.d, `SELECT title FROM agents WHERE id = 'a2000000-0000-4000-8000-000000000002'`), agent, true},
	} {
		turn := r.turn(r.bot)
		if !c.during {
			needsExec(t, r.d, `UPDATE bot_turns SET created_at = now() + interval '1 minute', started_at = now() + interval '1 minute' WHERE id = $1`, turn)
			needsExec(t, r.d, `UPDATE bot_turns SET started_at = now() - interval '9 days', finished_at = now() - interval '9 days' WHERE bot_id = $1 AND finished_at IS NOT NULL`, r.bot.ID)
		}
		id := needsProposal(t, r.h, r.key, r.wf, "Print the garden signs", map[string]any{"proposedBy": c.by}, c.more)
		post := r.notify(turn, map[string]any{"title": "May I?", "body": "The old ones faded.", "reason": "decision", "request": id}, http.StatusOK)
		n := needOf(needsRows(t, r.h), id)
		if n == nil || n.Asker != c.asker || (c.asker == "Fern") != (n.BotID == r.bot.ID) {
			t.Errorf("%s: row = %+v, want it asked by %s", name, n, c.asker)
		}
		r.owner(http.MethodPost, "/api/workflow-proposals/"+id+"/reject", `{"reason":"Not now"}`, http.StatusOK, nil)
		heard := needsValue[int](t, r.d, `SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND origin_class = 'system' AND body LIKE '%' || $2 || '%'`, r.bot.ID, id)
		if want := map[bool]int{true: 1, false: 0}[c.asker == "Fern"]; heard != want {
			t.Errorf("%s: %s heard the decision %d times, want %d", name, "Fern", heard, want)
		}
		if got := r.state(post.PostID); got != "withdrawn not_now" {
			t.Errorf("%s: post = %q", name, got)
		}
	}
	// a permission too
	perm := r.permission()
	r.asks(other, "May I answer?", "So you can garden.", perm)
	if n := needOf(needsRows(t, r.h), perm); n == nil || n.Asker != "Moss" || n.BotID != other.ID {
		t.Errorf("the permission's row = %+v", n)
	}
}

// A page or server from before this knows of no request: a post as it writes them is as it was.
func TestAPostFromAnOlderServer(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	id := r.proposal("Print the garden signs")
	post := needsValue[string](t, r.d, `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body, posted_at)
		SELECT account_id, id, 'decision', 'posted', 'May I?', 'See https://example.com/workflow-proposals/`+id+`', now() FROM bots WHERE id = $1 RETURNING id::text`, r.bot.ID)
	if rows := needsRows(t, r.h); len(rows) != 2 || needOf(rows, post) == nil || needOf(rows, id) == nil {
		t.Fatalf("rows = %+v", rows)
	}
	r.owner(http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, http.StatusOK, nil)
	if got := r.state(post); got != "posted " {
		t.Errorf("post = %q", got)
	}
}

// The bot's words on the row have no link to what the row opens.
func TestNeedsYouPostWords(t *testing.T) {
	t.Parallel()
	const u = "https://example.com/workflow-proposals/11111111-1111-4111-8111-111111111111"
	for body, want := range map[string]string{
		"They faded. [The proposal](" + u + ")":          "Print the signs? They faded.",
		"They faded.\n\n[The proposal](" + u + ").\n":    "Print the signs? They faded.",
		"They faded: " + u:                               "Print the signs? They faded:",
		"I would take [the cheap ones](" + u + ")":       "Print the signs? I would take the cheap ones",
		"[The proposal](" + u + ") has the price.":       "Print the signs? The proposal has the price.",
		"They faded. [Prices](https://example.com/shop)": "Print the signs? They faded. Prices",
		"[The proposal](" + u + ")":                      "Print the signs?",
	} {
		if got := needsYouPost("Print the signs?", body); got != want {
			t.Errorf("needsYouPost(%q) = %q, want %q", body, got, want)
		}
	}
}

// Beside "What you asked for" the chat quotes the owner's message, or, when that was an answer to a post or a
// word right after one, the title of that post. It links to their message either way.
func TestAnOutcomeQuotesWhatWasAsked(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	message := func(role, body string) int64 {
		return needsValue[int64](t, r.d, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
			SELECT account_id, bot_id, id, $2, CASE $2 WHEN 'user' THEN 'owner' ELSE 'bot' END, 'x', $3, now() FROM bot_threads WHERE bot_id = $1 AND is_default RETURNING id`, r.bot.ID, role, body)
	}
	post := func(title string, asked, answer int64) string {
		return needsValue[string](t, r.d, `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body, message_id, posted_at, asked_message_id, answer_message_id)
			SELECT account_id, id, 'asked', 'posted', $2, '', $3, now(), nullif($4, 0), nullif($5, 0) FROM bots WHERE id = $1 RETURNING id::text`, r.bot.ID, title, message("bot", title), asked, answer)
	}
	quotes := func(what, id string, asked int64, want string) {
		t.Helper()
		if p := r.chatPost(r.bot, id); p.Asked == nil || p.Asked.ID != asked || p.Asked.Text != want {
			t.Errorf("%s: quotes %+v, want %q of message %d", what, p.Asked, want, asked)
		}
	}
	first := message("user", "What would the boathouse cost?")
	quotes("a question", post("The boathouse costs 120.", first, 0), first, "What would the boathouse cost?")
	short := message("user", "Book it")
	quotes("a word after a post", post("It is booked.", short, 0), short, "The boathouse costs 120.")
	answer := message("user", "Yes, and ask for the second key as well")
	post("Shall I ask for the key?", 0, answer)
	quotes("an answer to a post", post("Two keys are ready.", answer, 0), answer, "Shall I ask for the key?")
	if p := r.chatPost(r.bot, post("The tap burst", 0, 0)); p.Asked != nil {
		t.Errorf("a post that nobody asked for quotes %+v", p.Asked)
	}
}
