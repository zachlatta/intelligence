package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

// TestBotOwnerMainOverTheAPI: with the switch on (PUT /api/bots/{id} {"ownerMain"}), what another bot asks goes
// to the background thread; `bot notify` with a reason posts in the main chat; the stream says what each side
// shows; the owner's answer reaches the thread that asked; and a post is dismissed or taken back.
func TestBotOwnerMainOverTheAPI(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	srv := serve(t, h)
	key := keyOf(t, h, "host-1")
	host := map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json"}
	owner := func(method, path, body string, want int, into any) {
		t.Helper()
		rec := call(t, h, method, path, body, sameOriginFetch)
		if rec.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, rec.Code, rec.Body, want)
		}
		if into != nil {
			decodeBotBody(t, rec.Body.Bytes(), into)
		}
	}
	turn := func(id, path, body string, want int, into any) {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+id+path, body, host)
		if rec.Code != want {
			t.Fatalf("%s = %d %s, want %d", path, rec.Code, rec.Body, want)
		}
		if into != nil {
			decodeBotBody(t, rec.Body.Bytes(), into)
		}
	}
	start := func(id string) {
		t.Helper()
		if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, id, "host-1", "a-"+id[:8]); err != nil {
			t.Fatal(err)
		}
	}
	stream := func(query string) (botStreamState, map[string]botStreamMessage, botStreamHistory) {
		t.Helper()
		_, r := openBotStream(t, srv, ts.cookie, "/api/bots/ops/stream"+query, "")
		var log runStreamLog
		log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
		msgs := map[string]botStreamMessage{}
		for _, f := range log.of("message") {
			m := decodeFrame[botStreamMessage](t, f)
			msgs[m.Body] = m
		}
		return decodeFrame[botStreamState](t, log.of("ready")[0]), msgs, decodeFrame[botStreamHistory](t, log.of("history")[0])
	}

	owner(http.MethodPost, "/api/bots", `{"slug":"chief","name":"Chief","primary":true,"provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, http.StatusCreated, nil)
	var ops bot.Bot
	owner(http.MethodPost, "/api/bots", `{"slug":"ops","name":"Ops","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, http.StatusCreated, &ops)
	owner(http.MethodPut, "/api/bots/ops", `{"ownerMain":true}`, http.StatusOK, &ops)
	if !ops.OwnerMain || ops.BackgroundThreadID == "" {
		t.Fatalf("ops = %+v, want the switch on and a background thread", ops)
	}
	var asked, work bot.Message
	owner(http.MethodPost, "/api/bots/chief/messages", `{"text":"Have ops book the van."}`, http.StatusCreated, &asked)
	start(asked.TurnID)
	turn(asked.TurnID, "/delegate", `{"to":"ops","text":"Book the van.","noAnswer":true,"urgent":true}`, http.StatusCreated, &work)
	if work.ThreadID != ops.BackgroundThreadID {
		t.Fatalf("another bot's message went to %s, want the background %s", work.ThreadID, ops.BackgroundThreadID)
	}
	start(work.TurnID)

	turn(work.TurnID, "/notify", `{"title":"Which day?","body":"Friday or Monday?"}`, http.StatusBadRequest, nil) // no reason
	var n bot.Notified
	turn(work.TurnID, "/notify", `{"title":"Which day?","body":"Friday or Monday?","reason":"decision"}`, http.StatusOK, &n)
	if n.PostID == "" || n.Post != bot.PostPosted {
		t.Fatalf("notify = %+v, want an open post", n)
	}

	st, msgs, hist := stream("")
	post := msgs["**Which day?**\n\nFriday or Monday?"].Post
	if post == nil || post.Reason != "decision" || post.Status != "posted" || len(post.About) != 1 || post.About[0].ThreadID != ops.BackgroundThreadID ||
		post.About[0].ID != work.ID || post.About[0].Text != "Book the van." {
		t.Fatalf("the post in the main chat = %+v", post)
	}
	if !st.OwnerMain || len(st.Posts) != 1 || st.Posts[0].ID != n.PostID || st.Background == nil || *st.Background != (botStreamBackground{ThreadID: ops.BackgroundThreadID, Working: 1}) {
		t.Fatalf("state = %+v, background %+v", st, st.Background)
	}
	if hist.LatestID != post.MessageID || hist.UnreadID != post.MessageID {
		t.Fatalf("history = %+v, want the post as the newest and first unread", hist)
	}
	if _, bg, h := stream("?thread=" + ops.BackgroundThreadID); bg["Book the van."].BetweenBots || h.UnreadID != 0 || len(bg) != 1 {
		t.Fatalf("background = %+v %+v, want its message as it is and nothing unread", bg, h)
	}
	_, r := openBotStream(t, srv, ts.cookie, "/api/bots/stream", "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "roster" })
	for _, b := range decodeFrame[botRoster](t, log.of("roster")[0]).Bots {
		if b.Slug == "ops" && (b.Label != "Idle" || b.Unread != 1 || !strings.HasPrefix(b.Preview, "Which day?")) {
			t.Fatalf("roster row = %+v, want only the main chat's", b)
		}
	}

	// it waits in Needs you too, one row with how many wait behind it
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body) VALUES ($1, $2, 'decision', 'waiting', 'Which color?', 'Blue or white?')`, ts.acct.ID, ops.ID); err != nil {
		t.Fatal(err)
	}
	rows := needsRows(t, h)
	if len(rows) != 1 || rows[0].Kind != "decision" || rows[0].ID != n.PostID || rows[0].Action != "answer_post" || rows[0].ThreadID != ops.DefaultThreadID ||
		rows[0].Asker != "Ops" || rows[0].Text != "Which day? Friday or Monday?" || rows[0].Waiting != 1 {
		t.Fatalf("Needs you = %+v, want the open decision, and that one more waits", rows)
	}

	// words just typed are an ordinary message; an answer names the post, and starts nothing in the main chat
	var said, chat bot.Message
	owner(http.MethodPost, "/api/bots/ops/messages", `{"text":"Is it raining?"}`, http.StatusCreated, &chat)
	if st, _, _ = stream(""); chat.TurnID == "" || st.Posts[0].Status != "posted" {
		t.Fatalf("an ordinary message: turn %q, posts %+v, want a turn and the decision open", chat.TurnID, st.Posts)
	}
	owner(http.MethodPost, "/api/bots/ops/messages", `{"text":"Friday.","postId":"`+n.PostID+`"}`, http.StatusCreated, &said)
	_, msgs, _ = stream("?thread=" + ops.BackgroundThreadID)
	if c := msgs["Friday."]; c.CopyOf == nil || c.CopyOf.ID != said.ID || c.CopyOf.ThreadID != ops.DefaultThreadID || !c.FromOwner {
		t.Fatalf("the answer in the background = %+v, want the owner's words, linked", c)
	}
	if st, _, _ = stream(""); said.TurnID != "" || st.Posts[0].Status != "answered" || st.Posts[0].AnswerID != said.ID {
		t.Fatalf("turn %q, posts = %+v, want it answered and no turn", said.TurnID, st.Posts)
	}
	if err := ts.srv.botEngine.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rows = needsRows(t, h); len(rows) != 1 || rows[0].Text != "Which color? Blue or white?" || rows[0].Waiting != 0 {
		t.Fatalf("Needs you = %+v, want the next decision", rows)
	}
	owner(http.MethodPost, "/api/bots/ops/posts/"+rows[0].ID+"/dismiss", `{}`, http.StatusNoContent, nil)

	// what is answered stays so; another is taken back by the bot, and one more dismissed by the owner
	owner(http.MethodPost, "/api/bots/ops/posts/"+n.PostID+"/dismiss", `{}`, http.StatusConflict, nil)
	turn(work.TurnID, "/notify", `{"title":"The van is broken","body":"Rent one?","reason":"urgent"}`, http.StatusOK, &n)
	turn(work.TurnID, "/notify", `{"withdraw":"`+n.PostID+`"}`, http.StatusOK, nil)
	owner(http.MethodPost, "/api/bots/ops/posts/"+n.PostID+"/dismiss", `{}`, http.StatusConflict, nil)
	owner(http.MethodPost, "/api/bots/chief/posts/"+n.PostID+"/dismiss", `{}`, http.StatusNotFound, nil)
	if st, _, _ = stream(""); len(st.Posts) != 3 || st.Posts[0].Status != "withdrawn" {
		t.Fatalf("posts = %+v, want it taken back", st.Posts)
	}
}
