package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/cli"
)

// commsDemo is a server with alpha-bot and beta-bot let in to Channels, bots' wakes let go, and
// alpha-bot in a turn of host-1's.
func commsDemo(t *testing.T) (h http.Handler, turn string, host map[string]string) {
	t.Helper()
	return commsDemoOf(t, "")
}

// commsDemoInBothChats runs fn with a commsDemo of its own for each kind of main chat: only the owner's
// (ownerMain on), and one chat for all (off).
func commsDemoInBothChats(t *testing.T, fn func(t *testing.T, h http.Handler, turn string, host map[string]string, on bool)) {
	t.Helper()
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("ownerMain=%t", on), func(t *testing.T) {
			t.Parallel()
			h, turn, host := commsDemoOf(t, fmt.Sprintf(`,"ownerMain":%t`, on))
			fn(t, h, turn, host, on)
		})
	}
}

// commsDemoOf is commsDemo with bots made with settings too, more of the JSON that creates one.
func commsDemoOf(t *testing.T, settings string) (h http.Handler, turn string, host map[string]string) {
	t.Helper()
	h, _ = dbServer(t)
	ts := h.(*testServer)
	for _, slug := range []string{"alpha-bot", "beta-bot"} {
		body := fmt.Sprintf(`{"slug":%q,"name":%q,"provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"%s}`, slug, slug, settings)
		if rec := call(t, h, http.MethodPost, "/api/bots", body, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", rec.Code, rec.Body)
		}
		if rec := call(t, h, http.MethodPut, "/api/bots/"+slug, `{"commsWakesEnabled":true}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("let in = %d %s", rec.Code, rec.Body)
		}
	}
	if rec := call(t, h, http.MethodPut, "/api/comms/settings", `{"paused":false}`, sameOriginFetch); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"paused":false`) {
		t.Fatalf("let go = %d %s", rec.Code, rec.Body)
	}
	rec := call(t, h, http.MethodPost, "/api/bots/alpha-bot/messages", `{"text":"You may restart the parser."}`, sameOriginFetch)
	var m bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &m)
	if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, m.TurnID, "host-1", "a-1"); err != nil {
		t.Fatal(err)
	}
	return h, m.TurnID, hostJSON(keyOf(t, h, "host-1"))
}

// ownerPosts posts body as the owner and returns the answer.
func ownerPosts(t *testing.T, h http.Handler, path, body string) commsPosted {
	t.Helper()
	rec := call(t, h, http.MethodPost, path, body, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("%s %s = %d %s", path, body, rec.Code, rec.Body)
	}
	var p commsPosted
	decodeBotBody(t, rec.Body.Bytes(), &p)
	return p
}

// The owner's routes, as the page uses them; then what they refuse: anyone else's session, an agent
// token, a host.
func TestChannelsOwnerRoutes(t *testing.T) {
	t.Parallel()
	h, _, host := commsDemo(t)
	ts := h.(*testServer)
	if rec := call(t, h, http.MethodPost, "/api/comms/channels", `{"name":"Garden Plans","description":"What grows"}`, sameOriginFetch); rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"slug":"garden-plans"`) {
		t.Fatalf("channel = %d %s", rec.Code, rec.Body)
	}
	p := ownerPosts(t, h, "/api/comms/topics", `{"channel":"garden-plans","topic":"Beans","text":"@beta-bot when? cc @_alpha-bot @nobody-here"}`)
	if len(p.Wakes) != 1 || p.Wakes[0].Status != bot.WakeQueued || !slices.Equal(p.Unknown, []string{"nobody-here"}) || p.Topic.Channel != "garden-plans" {
		t.Fatalf("posted = %+v", p)
	}
	topic := "/api/comms/topics/" + p.Topic.ID
	if again := ownerPosts(t, h, topic+"/messages", `{"text":"Soon?"}`); again.Topic.ID != p.Topic.ID || again.Topic.Messages != 2 {
		t.Fatalf("second = %+v", again)
	}
	react := fmt.Sprintf("/api/comms/messages/%d/reactions", p.MessageID)
	steps := []struct {
		method, path, body string
		code               int
		has                string
	}{
		{http.MethodPost, react, `{"emoji":"✅"}`, 200, `"reacted":true`},
		{http.MethodPost, react, `{"emoji":"✅","remove":true}`, 200, `"reacted":false`},
		{http.MethodPost, topic + "/read", `{}`, 200, `"read":true`},
		{http.MethodPost, topic + "/resolve", `{"decision":"In May"}`, 200, `"status":"resolved"`},
		{http.MethodPost, topic + "/reopen", `{}`, 200, `"status":"open"`},
		{http.MethodPost, "/api/comms/channels", `{"name":"General"}`, 409, "general"},
		{http.MethodPost, "/api/comms/topics", `{"channel":"none","topic":"x","text":"y"}`, 404, ""},
		{http.MethodPost, "/api/comms/topics", `{"channel":"general","topic":"x","text":" "}`, 400, ""},
		{http.MethodPost, "/api/comms/topics/not-an-id/messages", `{"text":"y"}`, 404, ""},
		{http.MethodPost, "/api/comms/topics/not-an-id/resolve", `{}`, 404, ""},
		{http.MethodPost, "/api/comms/messages/x/reactions", `{"emoji":"✅"}`, 404, ""},
		{http.MethodPost, react, `{"emoji":"far too long for one reaction"}`, 400, ""},
		{http.MethodPost, react, `{"emoji":"owner;"}`, 400, "one emoji"},
		{http.MethodPut, "/api/comms/settings", `{}`, 400, ""},
		{http.MethodPost, "/api/bots", `{"slug":"channels","name":"C","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, 400, "Channels"},
	}
	for _, s := range steps {
		if rec := call(t, h, s.method, s.path, s.body, sameOriginFetch); rec.Code != s.code || !strings.Contains(rec.Body.String(), s.has) {
			t.Errorf("%s %s %s = %d %s, want %d", s.method, s.path, s.body, rec.Code, rec.Body, s.code)
		}
	}

	other := sessionFor(t, ts.store, extraAccountFor(t, h, "someone-else"))
	token := tokenJSON(botToken(t, h, ts.acct.ID, "create", "bot_edit", "input"))
	for _, s := range []struct{ method, path, body string }{
		{http.MethodPost, topic + "/messages", `{"text":"hi"}`}, {http.MethodPost, topic + "/resolve", `{}`}, {http.MethodPost, topic + "/reopen", `{}`},
		{http.MethodPost, topic + "/read", `{}`}, {http.MethodPost, react, `{"emoji":"✅"}`},
	} {
		if rec := call(t, anon(h), s.method, s.path, s.body, sameOriginFetch, other); rec.Code != http.StatusNotFound {
			t.Errorf("another account: %s = %d %s, want 404", s.path, rec.Code, rec.Body)
		}
	}
	for _, s := range []struct{ method, path, body string }{
		{http.MethodPost, topic + "/messages", `{"text":"hi"}`}, {http.MethodPut, "/api/comms/settings", `{"paused":true}`},
		{http.MethodPost, "/api/comms/topics", `{"channel":"general","topic":"x","text":"y"}`},
	} {
		for who, headers := range map[string]map[string]string{"an agent's token": token, "a host": host} {
			if rec := call(t, anon(h), s.method, s.path, s.body, headers); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
				t.Errorf("%s: %s = %d %s, want it refused", who, s.path, rec.Code, rec.Body)
			}
		}
	}
	// nor may a token let a bot in
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/beta-bot", `{"commsWakesEnabled":false}`, token); rec.Code != http.StatusForbidden {
		t.Errorf("a token turned a bot's switch: %d %s", rec.Code, rec.Body)
	}
}

func TestReflectionCommsCLIReadsWithoutHandlingPosts(t *testing.T) {
	t.Parallel()
	h, _, _ := commsDemo(t)
	ts := h.(*testServer)
	ctx, store := t.Context(), ts.srv.bots
	first := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Report","text":"Initial request"}`)
	topic := first.Topic.ID
	id, _, err := store.Reflect(ctx, ts.acct.ID, bot.Owner(ts.acct.Username), "beta-bot")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := store.StartTurn(ctx, ts.acct.ID, id, "host-1", "agent-review")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RunTurn(ctx, ts.acct.ID, id, "host-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.Exec(ctx, `INSERT INTO comms_reads (account_id, topic_id, reader_type, reader_bot_id, last_read_message_id)
		VALUES ($1, $2, 'bot', $3, $4)`, ts.acct.ID, topic, turn.BotID, first.MessageID); err != nil {
		t.Fatal(err)
	}
	ownerPosts(t, h, "/api/comms/topics/"+topic+"/messages", `{"text":"Still unread"}`)
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, []byte(keyOf(t, h, "host-1")), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": key, "HOME": dir, "PASEO_AGENT_ID": "agent-review"}
	cli := func(op string, args ...string) (int, string) {
		var out strings.Builder
		code := cli.BotCLI(ctx, append([]string{"comms", op, "--turn", id}, args...),
			func(k string) string { return env[k] }, strings.NewReader(""), &out, &out, srv.Client())
		return code, out.String()
	}
	if code, out := cli("read", topic); code != 0 || !strings.Contains(out, "Still unread") {
		t.Fatalf("reflection read = %d %s", code, out)
	}
	var cursor int64
	if err := store.DB.QueryRow(ctx, `SELECT last_read_message_id FROM comms_reads
		WHERE topic_id = $1 AND reader_type = 'bot' AND reader_bot_id = $2`, topic, turn.BotID).Scan(&cursor); err != nil || cursor != first.MessageID {
		t.Fatalf("cursor after reflection read = %d, %v, want %d", cursor, err, first.MessageID)
	}
	if code, out := cli("post", "--topic", topic, "--text", "Should be refused"); code == 0 || !strings.Contains(out, "a reflection only") {
		t.Errorf("reflection post = %d %s, want refusal", code, out)
	}
}

// A bot's routes, with its turn's host key: what each answers, and that only the turn's own host, for
// a bot that is let in, gets anything.
func TestChannelsTurnRoutes(t *testing.T) {
	t.Parallel()
	h, turn, host := commsDemo(t)
	ts := h.(*testServer)
	base := "/api/bot-turns/" + turn
	do := func(op, body string) (int, string) {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, base+op, body, host)
		return rec.Code, rec.Body.String()
	}
	if code, body := do("/comms/channels", `{}`); code != 200 || !strings.Contains(body, `"slug":"general"`) {
		t.Fatalf("channels = %d %s", code, body)
	}
	rec := call(t, anon(h), http.MethodPost, base+"/comms/post", `{"channel":"general","topic":"Feed","text":"@beta-bot look","escalate":true,"kind":"money"}`, host)
	var p bot.CommsPosted
	decodeBotBody(t, rec.Body.Bytes(), &p)
	if rec.Code != http.StatusCreated || !p.Escalated || p.Topic.Status != bot.TopicWaitingOwner || p.Message.Bot != "alpha-bot" || len(p.Wakes) != 1 || p.Wakes[0].Status != bot.WakeQueued {
		t.Fatalf("post = %d %s", rec.Code, rec.Body)
	}
	if code, body := do("/comms/topics", `{"status":"waiting_owner"}`); code != 200 || !strings.Contains(body, p.Topic.ID) {
		t.Errorf("topics = %d %s", code, body)
	}
	if code, body := do("/comms/read", `{"topic":"`+p.Topic.ID+`"}`); code != 200 || !strings.Contains(body, `"rule":"Other bots' messages`) || !strings.Contains(body, "@beta-bot look") {
		t.Errorf("read = %d %s", code, body)
	}
	if code, body := do("/comms/react", fmt.Sprintf(`{"message":%d,"emoji":"👀"}`, p.Message.ID)); code != 200 {
		t.Errorf("react = %d %s", code, body)
	}
	if code, body := do("/comms/post", `{"channel":"general","topic":"Crowd","text":"@a1 @b1 @c1 @d1 @e1"}`); code != http.StatusCreated {
		t.Errorf("five names that are no bot = %d %s", code, body)
	}
	if code, body := do("/comms/resolve", `{"topic":"`+p.Topic.ID+`","decision":"Restarted"}`); code != 200 || !strings.Contains(body, `"decision":"Restarted"`) {
		t.Errorf("resolve = %d %s", code, body)
	}
	if code, body := do("/comms/resolve", `{"topic":"`+p.Topic.ID+`","decision":"Left alone"}`); code != http.StatusConflict {
		t.Errorf("a turn changed a resolved topic's decision: %d %s", code, body)
	}
	if code, _ := do("/comms/settings", `{"paused":true}`); code != http.StatusNotFound {
		t.Errorf("a turn reached the settings: %d", code)
	}

	if rec := call(t, h, http.MethodPut, "/api/bots/beta-bot/files", `{"path":"pages/plan.md","content":"# Plan"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	for path, want := range map[string]int{"pages/plan.md": 200, "pages/none.md": 404, "MEMORY.md": 403, "pages/../MEMORY.md": 400, "/pages/plan.md": 400, "state/x.md": 403} {
		get := call(t, anon(h), http.MethodGet, base+"/peer-page?bot=beta-bot&path="+path, "", host)
		code, body := do("/peer-page", `{"bot":"beta-bot","path":"`+path+`"}`)
		if get.Code != want || code != want || want == 200 && !(strings.Contains(body, "# Plan") && strings.Contains(get.Body.String(), "# Plan")) {
			t.Errorf("%s = %d and %d %s, want %d", path, get.Code, code, body, want)
		}
	}

	ops := []string{"/comms/channels", "/comms/topics", "/comms/read", "/comms/post", "/comms/react", "/comms/resolve", "/comms/withdraw", "/comms/settle", "/comms/turns", "/peer-page"}
	bodies := map[string]string{"/comms/read": `{"topic":"` + p.Topic.ID + `"}`, "/comms/resolve": `{"topic":"` + p.Topic.ID + `"}`, "/comms/post": `{"channel":"general","topic":"x","text":"y"}`,
		"/comms/react": fmt.Sprintf(`{"message":%d,"emoji":"👀"}`, p.Message.ID), "/peer-page": `{"bot":"beta-bot","path":"pages/plan.md"}`,
		"/comms/withdraw": `{"topic":"` + p.Topic.ID + `","why":"x"}`, "/comms/settle": `{"topic":"` + p.Topic.ID + `","ref":{"kind":"owner_message","id":"1"}}`, "/comms/turns": `{"topic":"` + p.Topic.ID + `"}`}
	refused := func(who string, headers map[string]string, want ...int) {
		t.Helper()
		for _, op := range ops {
			body := bodies[op]
			if body == "" {
				body = `{}`
			}
			if rec := call(t, anon(h), http.MethodPost, base+op, body, headers); !slices.Contains(want, rec.Code) {
				t.Errorf("%s: %s = %d %s, want one of %v", who, op, rec.Code, rec.Body, want)
			}
		}
	}
	refused("nobody", map[string]string{"Content-Type": "application/json"}, 401)
	refused("another host", hostJSON(keyOf(t, h, "host-2")), 403, 404, 409)
	refused("an agent's token", tokenJSON(botToken(t, h, ts.acct.ID, "input")), 401, 403)
	if rec := call(t, h, http.MethodPut, "/api/bots/alpha-bot", `{"commsWakesEnabled":false}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	refused("a bot that is not let in", host, 403)
}

// The page opens at a channel and a topic there are; the stream has the whole of Channels and the open
// topic, sends them again when they change, and is the account's own.
func TestChannelsPagesAndStream(t *testing.T) {
	t.Parallel()
	h, turn, host := commsDemo(t)
	p := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Feed","text":"@beta-bot look"}`)
	page := "/bots/channels/general/" + p.Topic.ID
	for path, want := range map[string]int{"/bots/channels": 200, "/bots/channels/general": 200, page: 200, "/bots/channels/none": 404, "/bots/channels/engineering/" + p.Topic.ID: 404,
		"/bots/channels/general/x": 404, "/bots/alpha-bot/general/" + p.Topic.ID: 404, "/bots/alpha-bot": 200} {
		rec := get(t, h, path, nil)
		if rec.Code != want || want == 200 && !strings.Contains(rec.Body.String(), `<div id="bots-next"`) {
			t.Errorf("%s = %d, want %d", path, rec.Code, want)
		}
	}
	srv, cookie := serve(t, h), h.(*testServer).cookie
	_, r := openBotStream(t, srv, cookie, "/api/comms/stream?topic="+p.Topic.ID, "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	first := decodeFrame[commsOverview](t, log.of("overview")[0])
	if first.Paused || !slices.Equal(first.Enabled, []string{"alpha-bot", "beta-bot"}) || len(first.Channels) != 4 || len(first.Topics) != 1 || first.Topics[0].ID != p.Topic.ID {
		t.Fatalf("overview = %+v", first)
	}
	if th := decodeFrame[commsThread](t, log.of("topic")[0]); len(th.Messages) != 1 || th.Messages[0].Sender != "owner" || !slices.Equal(th.Messages[0].Mentions, []string{"beta-bot"}) {
		t.Fatalf("topic = %+v", th)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/comms/post", `{"topic":"`+p.Topic.ID+`","text":"It is late.","refs":[{"kind":"owner_message","id":"1"}]}`, host); rec.Code != http.StatusCreated {
		t.Fatalf("post = %d %s", rec.Code, rec.Body)
	}
	th := decodeFrame[commsThread](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "topic" && strings.Contains(f.Data, "It is late.") }))
	if m := th.Messages[len(th.Messages)-1]; m.Bot != "alpha-bot" || len(m.Refs) != 1 || !m.Refs[0].Verified || m.Refs[0].Body != "You may restart the parser." {
		t.Fatalf("live = %+v", m)
	}

	if resp, _ := openBotStream(t, srv, nil, "/api/comms/stream", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("signed out = %d", resp.StatusCode)
	}
	other := sessionFor(t, h.(*testServer).store, extraAccountFor(t, h, "someone-else"))
	if resp, _ := openBotStream(t, srv, other, "/api/comms/stream?topic="+p.Topic.ID, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("another account's topic = %d", resp.StatusCode)
	}
	_, r2 := openBotStream(t, srv, other, "/api/comms/stream", "")
	var log2 runStreamLog
	// its first look at Channels, come to from /bots with no page load: the default channels are there
	if o := decodeFrame[commsOverview](t, log2.read(t, r2, func(f sseFrame) bool { return f.Event == "overview" })); len(o.Topics) != 0 || len(o.Channels) != 4 || !o.Paused {
		t.Fatalf("another account sees %+v", o)
	}
}

// A topic that waits on the owner is one row of Needs you, whatever is posted in it, with where it is read: the
// topic's own, with every question, or with a main chat for the owner the open question's, which counts the next
// and opens that chat. The next comes up once the first is answered.
func TestNeedsYouHasATopicThatWaits(t *testing.T) {
	t.Parallel()
	commsDemoInBothChats(t, func(t *testing.T, h http.Handler, turn string, host map[string]string, on bool) {
		ts := h.(*testServer)
		var id string
		for _, text := range []string{"@owner may I restart it?", "@owner still waiting"} {
			rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/comms/post", `{"channel":"general","topic":"Restart","text":"`+text+`","new":true,"kind":"money"}`, host)
			if rec.Code != http.StatusCreated {
				t.Fatalf("post = %d %s", rec.Code, rec.Body)
			}
			var p bot.CommsPosted
			decodeBotBody(t, rec.Body.Bytes(), &p)
			id = p.Topic.ID
		}
		needs, err := readNeedsYou(t.Context(), ts.d.Owner)
		if err != nil {
			t.Fatal(err)
		}
		if on {
			first := wantTopicsDecision(t, ts, needs, "Restart: @owner may I restart it?", "@owner may I restart it?", 1)
			if rec := call(t, h, http.MethodPost, "/api/bots/alpha-bot/messages", `{"text":"Yes, now.","postId":"`+first.ID+`"}`, sameOriginFetch); rec.Code != http.StatusCreated {
				t.Fatalf("answer = %d %s", rec.Code, rec.Body)
			}
			if err := ts.srv.botEngine.Pass(t.Context()); err != nil {
				t.Fatal(err)
			}
			if needs, err = readNeedsYou(t.Context(), ts.d.Owner); err != nil {
				t.Fatal(err)
			}
			if second := wantTopicsDecision(t, ts, needs, "Restart: @owner still waiting", "@owner still waiting", 0); second.ID == first.ID {
				t.Fatalf("the first is asked again: %+v", second)
			}
		} else if len(needs.Items) != 1 || needs.Items[0].Kind != "topic" || needs.Items[0].Link != "/bots/channels/general/"+id || !strings.Contains(needs.Items[0].Text, "alpha-bot: @owner may I restart it?") || !strings.Contains(needs.Items[0].Text, "alpha-bot: @owner still waiting") {
			t.Fatalf("needs you = %+v", needs)
		}
		ownerPosts(t, h, "/api/comms/topics/"+id+"/messages", `{"text":"Yes."}`)
		if needs, err = readNeedsYou(t.Context(), ts.d.Owner); err != nil || len(needs.Items) != 0 {
			t.Fatalf("answered, still needs you: %+v (%v)", needs, err)
		}
		wantTopicsRecords(t, ts, id, "answered answered")
	})
}

// wantTopicsDecision is the only row of needs: alpha-bot's open question of a topic, shown as text, with more behind
// it. It has no link of its own, as the page then opens its bot's chat: that is the main one, where the post has
// the whole question.
func wantTopicsDecision(t *testing.T, ts *testServer, needs needsYou, text, question string, more int) needsYouRow {
	t.Helper()
	if len(needs.Items) != 1 {
		t.Fatalf("needs you = %+v, want one row", needs)
	}
	row := needs.Items[0]
	if row.Kind != "decision" || row.Action != "answer_post" || row.Asker != "alpha-bot" || row.Text != text || row.Waiting != more {
		t.Fatalf("row = %+v, want the decision %q and %d more", row, text, more)
	}
	main := needsValue[string](t, ts.d, `SELECT h.id::text FROM bot_threads h JOIN bots b ON b.id = h.bot_id WHERE b.slug = 'alpha-bot' AND h.is_default`)
	if row.Link != "" || row.BotID == "" || row.ThreadID != main {
		t.Errorf("row = %+v, want it to open the main chat %s", row, main)
	}
	if body := needsValue[string](t, ts.d, `SELECT coalesce((SELECT m.body FROM bot_owner_posts o JOIN bot_messages m ON m.id = o.message_id
		WHERE o.id = $1 AND m.thread_id = $2), '')`, row.ID, main); !strings.HasSuffix(body, "\n\n"+question) {
		t.Errorf("the main chat has %q, want the whole of %q", body, question)
	}
	return row
}

// wantTopicsRecords checks the status of each question that the topic asked, oldest first.
func wantTopicsRecords(t *testing.T, ts *testServer, topic, want string) {
	t.Helper()
	if got := needsValue[string](t, ts.d, `SELECT coalesce(string_agg(status, ' ' ORDER BY topic_message_id), '') FROM bot_owner_posts WHERE topic_id = $1`, topic); got != want {
		t.Errorf("its questions are %q, want %q", got, want)
	}
}

// An MCP App a topic's turn opened shows in the topic, on that turn's message.
func TestATopicShowsItsTurnsCards(t *testing.T) {
	t.Parallel()
	h, turn, host := commsDemo(t)
	ts := h.(*testServer)
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/comms/post", `{"channel":"general","topic":"Access","text":"Please look."}`, host)
	var p bot.CommsPosted
	decodeBotBody(t, rec.Body.Bytes(), &p)
	_, _, _, tokID := seedCardTestTargets(t, ts, ts.acct.ID)
	if _, err := ts.d.Owner.Exec(t.Context(), `WITH th AS (INSERT INTO bot_threads (account_id, bot_id, title, archived_at, topic_id) SELECT account_id, bot_id, 'x', now(), $2::uuid FROM bot_turns WHERE id = $1 RETURNING id, bot_id, account_id),
			q AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, topic_id, kind, status, host, started_at) SELECT account_id, bot_id, id, $2::uuid, $2::uuid, 'comms', 'running', 'host-1', now() FROM th RETURNING id, account_id, bot_id, thread_id),
			m AS (UPDATE comms_messages SET turn_id = (SELECT id FROM q) WHERE topic_id = $2::uuid)
		INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, turn_id, server, resource_uri, tool_name, tool_result)
		SELECT account_id, bot_id, thread_id, id, 'intelligence', 'ui://intelligence/review', 'show_agent_token', $3::jsonb FROM q`,
		turn, p.Topic.ID, `{"id":"`+tokID+`","agentTokenURL":"https://example.com/agent-tokens#token-`+tokID+`"}`); err != nil {
		t.Fatal(err)
	}
	_, r := openBotStream(t, serve(t, h), ts.cookie, "/api/comms/stream?topic="+p.Topic.ID, "")
	var log runStreamLog
	th := decodeFrame[commsThread](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "topic" }))
	if len(th.Messages) != 1 || len(th.Messages[0].Cards) != 1 {
		t.Fatalf("topic = %+v", th)
	}
}

// A post that a topic's turn brings to the main chat names the topic's page, and the owner's reply to it,
// by the chat's own route, is posted there.
func TestAPostFromATopicLinksToIt(t *testing.T) {
	t.Parallel()
	h, _, host := commsDemo(t)
	ts := h.(*testServer)
	if _, err := ts.d.Owner.Exec(t.Context(), `UPDATE hosts SET features = array_append(features, 'bot_lanes')`); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, h, http.MethodPut, "/api/bots/beta-bot", `{"ownerMain":true}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("switch = %d %s", rec.Code, rec.Body)
	}
	p := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Feed","text":"@beta-bot look"}`)
	turn := p.Wakes[0].TurnID
	if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, turn, "host-1", "b-1"); err != nil {
		t.Fatal(err)
	}
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/notify", `{"title":"It stops tonight","reason":"urgent"}`, host)
	var n bot.Notified
	decodeBotBody(t, rec.Body.Bytes(), &n)
	if rec.Code != http.StatusOK || n.PostID == "" {
		t.Fatalf("notify = %d %s", rec.Code, rec.Body)
	}
	_, r := openBotStream(t, serve(t, h), ts.cookie, "/api/bots/beta-bot/stream", "")
	var log runStreamLog
	st := decodeFrame[botStreamState](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "bot" }))
	if want := "/bots/channels/general/" + p.Topic.ID; len(st.Posts) != 1 || st.Posts[0].Topic != want {
		t.Fatalf("posts = %+v, want one from %s", st.Posts, want)
	}
	if st.Background == nil || st.Background.Working != 0 || st.QueuedTurns != 0 || st.ActiveTurnID != "" {
		t.Errorf("a topic's turn shows as the chat's or the background's: %+v, %+v", st, st.Background)
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/beta-bot/messages", `{"text":"Move it","postId":"`+n.PostID+`"}`, sameOriginFetch); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	var last string
	if err := ts.d.Owner.QueryRow(t.Context(), `SELECT sender_type || ': ' || body FROM comms_messages WHERE topic_id = $1::uuid ORDER BY id DESC LIMIT 1`, p.Topic.ID).Scan(&last); err != nil || last != "owner: Move it" {
		t.Errorf("the topic ends with %q (%v)", last, err)
	}
}

// Asked again by another bot, a question is joined over the same route, or sent again as a new one.
func TestABotJoinsAQuestionOverItsRoute(t *testing.T) {
	t.Parallel()
	h, turn, host := commsDemo(t)
	do := func(path, body string, want int) string {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+path, body, host)
		if rec.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", path, body, rec.Code, rec.Body, want)
		}
		return rec.Body.String()
	}
	if _, err := h.(*testServer).d.Owner.Exec(t.Context(), `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body)
		SELECT account_id, id, 'decision', 'posted', 'Which park?', 'Maple Park or the boathouse.' FROM bots WHERE slug = 'beta-bot'`); err != nil {
		t.Fatal(err)
	}
	var post string
	if err := h.(*testServer).d.Owner.QueryRow(t.Context(), `SELECT id::text FROM bot_owner_posts`).Scan(&post); err != nil {
		t.Fatal(err)
	}
	const ask = `{"channel":"general","topic":"Boats","text":"@owner red or blue?"`
	if got := do("/comms/post", ask+`}`, http.StatusUnprocessableEntity); !strings.Contains(got, post) || !strings.Contains(got, "--new") {
		t.Errorf("sent back with %s", got)
	}
	do("/comms/post", ask+`,"new":true,"kind":"money"}`, http.StatusCreated)
	if got := do("/notify", `{"join":"`+post+`"}`, http.StatusOK); !strings.Contains(got, `"postStatus":"posted"`) {
		t.Errorf("joined: %s", got)
	}
	do("/notify", `{"join":"11111111-1111-4111-8111-111111111111"}`, http.StatusNotFound)
	// and closed with the owner's own message, which the server looks up
	do("/notify", `{"settle":"`+post+`","ref":{"kind":"owner_message","id":"999999"}}`, http.StatusConflict)
	var said int64
	if err := h.(*testServer).d.Owner.QueryRow(t.Context(), `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		SELECT b.account_id, b.id, (SELECT min(h.id::text)::uuid FROM bot_threads h WHERE h.bot_id = b.id), 'user', 'owner', 'account:ann', 'Maple Park.', now() + interval '1 minute' FROM bots b WHERE b.slug = 'beta-bot' RETURNING id`).Scan(&said); err != nil {
		t.Fatal(err)
	}
	if got := do("/notify", fmt.Sprintf(`{"settle":%q,"ref":{"kind":"owner_message","id":"%d"}}`, post, said), http.StatusOK); !strings.Contains(got, `"postStatus":"answered"`) {
		t.Errorf("settled: %s", got)
	}
}

// A question that a chat's turn asks in a topic is a post in the bot's main chat that names the topic's page.
func TestAQuestionAskedInATopicIsAPostThatLinksToIt(t *testing.T) {
	t.Parallel()
	h, turn, host := commsDemo(t)
	ts := h.(*testServer)
	if rec := call(t, h, http.MethodPut, "/api/bots/alpha-bot", `{"ownerMain":true}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("switch = %d %s", rec.Code, rec.Body)
	}
	var p bot.CommsPosted
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/comms/post", `{"channel":"general","topic":"Feed","text":"@owner may I restart it?","kind":"cannot_be_undone"}`, host)
	decodeBotBody(t, rec.Body.Bytes(), &p)
	_, r := openBotStream(t, serve(t, h), ts.cookie, "/api/bots/alpha-bot/stream", "")
	var log runStreamLog
	st := decodeFrame[botStreamState](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "bot" }))
	if want := "/bots/channels/general/" + p.Topic.ID; len(st.Posts) != 1 || st.Posts[0].Topic != want || st.Posts[0].Status != "posted" {
		t.Fatalf("posts = %+v, want one from %s", st.Posts, want)
	}
	needs, err := readNeedsYou(t.Context(), ts.d.Owner)
	if err != nil || len(needs.Items) != 1 || needs.Items[0].Kind != "decision" {
		t.Fatalf("needs you = %+v (%v)", needs, err)
	}
}
