package web

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

const examplePDW = "https://pdw.example.com"

func pdwReviewServer(t *testing.T, origin string) (*testServer, dbtest.DB) {
	t.Helper()
	h, d := dbServerWithPublicURL(t, "https://intelligence.example.com", func(c *Config) { c.PDWReviewOrigin, c.PDWAccount = origin, "someone" })
	return h.(*testServer), d
}

// What a PDW request link is: what the chat shows as a link, to exactly PDW's origin and the page of one request.
func TestPDWRequestLinks(t *testing.T) {
	t.Parallel()
	const a, b = examplePDW + "/mutation-review/requests/req_a1", examplePDW + "/mutation-review/requests/req-b2"
	for body, want := range map[string]string{
		"Please look: " + a:                                           "req_a1",
		"Please look (" + a + ").":                                    "req_a1",
		"Ready: " + a + ", and " + b + "!":                            "req_a1 req-b2",
		"Twice " + a + " and [again](" + a + "/)":                     "req_a1",
		"[Review it](" + a + " \"the request\")":                      "req_a1",
		"<" + a + ">":                                                 "req_a1",
		"**" + a + "**":                                               "req_a1",
		"| a | b |\n|---|---|\n| x | " + a + " |":                     "req_a1",
		"[ref]\n\n[ref]: " + a:                                        "req_a1",
		a + "?from=chat#top":                                          "req_a1",
		"https://PDW.example.com:443/mutation-review/requests/req_a1": "req_a1",
		// in code it is no link
		"`" + a + "`":                 "",
		"```\n" + a + "\n```":         "",
		"    " + a:                    "",
		"<a href=\"" + a + "\">x</a>": "", // raw HTML is shown as the text it is
		// another address
		"http://pdw.example.com/mutation-review/requests/req_a1":                                                  "",
		"https://pdw.example.com.evil.example/mutation-review/requests/req_a1":                                    "",
		"https://evil.example/https://pdw.example.com/mutation-review/requests/req_a1":                            "",
		"https://pdw.example.com" + "@evil.example/mutation-review/requests/req_a1":                               "",
		"[x](https://someone" + "@pdw.example.com/mutation-review/requests/req_a1)":                               "",
		"https://xpdw.example.com/mutation-review/requests/req_a1":                                                "",
		"https://pdw.example.com:8443/mutation-review/requests/req_a1":                                            "",
		"https://pdw.example.com./mutation-review/requests/req_a1":                                                "",
		"[x](//pdw.example.com/mutation-review/requests/req_a1)":                                                  "",
		"[x](/mutation-review/requests/req_a1)":                                                                   "",
		"[pdw.example.com/mutation-review/requests/req_a1](https://evil.example/mutation-review/requests/req_a1)": "",
		// another page of PDW's
		examplePDW + "/mutation-review":                                "",
		examplePDW + "/mutation-review/requests/":                      "",
		examplePDW + "/mutation-review/requests/req_a1/card":           "",
		examplePDW + "/mutation-review/other/requests/req_a1?x=1":      "",
		"[x](" + examplePDW + "/mutation-review/requests/..%2Freq_a1)": "",
		"[x](" + examplePDW + "/x/../mutation-review/requests/req_a1)": "",
	} {
		if got := strings.Join(pdwRequestLinks(body, examplePDW), " "); got != want {
			t.Errorf("%q: %q, want %q", body, got, want)
		}
	}
}

func chatOf(t *testing.T, h http.Handler, d dbtest.DB, slug string) (thread string) {
	t.Helper()
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"`+slug+`","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	return webtest.Value[string](t, d, `SELECT t.id::text FROM bot_threads t JOIN bots b ON b.id = t.bot_id WHERE b.slug = $1 AND t.is_default`, slug)
}

func messagesOf(t *testing.T, h *testServer, thread string) []botStreamMessage {
	t.Helper()
	v, err := h.srv.viewerOf(signedInRequest(h))
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := h.srv.readBotMessages(t.Context(), httptest.NewRequest(http.MethodGet, "/", nil), v, thread, 0, 1<<60, 100)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

func signedInRequest(h http.Handler) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/bots", nil)
	signedIn(h, r)
	return r
}

func requestsOf(cards []botStreamCard) string {
	var ids []string
	for _, c := range cards {
		ids = append(ids, c.Server+":"+pdwRequestOf(c))
	}
	return strings.Join(ids, " ")
}

// A PDW request that a bot links to has its card, whoever filed it and wherever the message came from; one
// that the message's turn proposed itself, or named twice, has one card. With the setting off there is none, and
// the message keeps its link.
func TestPDWRequestLinkMakesTheCard(t *testing.T) {
	t.Parallel()
	const link = examplePDW + "/mutation-review/requests/"
	for name, origin := range map[string]string{"on": examplePDW, "off": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := pdwReviewServer(t, origin)
			thread := chatOf(t, h, d, "chief")
			say := func(role, body string) int64 {
				return webtest.Value[int64](t, d, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body)
					SELECT account_id, bot_id, id, $2, CASE $2 WHEN 'user' THEN 'owner' ELSE $2 END, $3 FROM bot_threads WHERE id = $1 RETURNING id`, thread, role, body)
			}
			invoked := func(message int64, request string) {
				webtest.Exec(t, d, `INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
					SELECT account_id, bot_id, thread_id, id, 'pdw', 'ui://pdw/mutation-review', 'propose_mutation', jsonb_build_object('request_id', $2::text, 'secret', 'kept out') FROM bot_messages WHERE id = $1`, message, request)
			}
			linked := say("bot", "Someone else asks: "+link+"req_other. Also "+link+"req_two")
			mine := say("user", "What of "+link+"req_other ?")
			both := say("bot", "I proposed "+link+"req_mine and saw "+link+"req_other")
			invoked(both, "req_mine")
			invoked(both, "req_mine")
			plain := say("bot", "Nothing to review.")
			posted := say("bot", "From the background: "+link+"req_late") // the bot's background work, brought to this chat
			webtest.Exec(t, d, `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body, message_id, posted_at)
				SELECT account_id, bot_id, 'decision', 'posted', 'Review it', body, id, now() FROM bot_messages WHERE id = $1`, posted)
			// a line of the server's own on a request's runs, with a title that has a link: plain text, so no card
			step := say("system", "Live: “See "+link+"req_title”. 1 of 2 parts done, 1 still open.")
			want := map[int64]string{linked: "pdw:req_other pdw:req_two", mine: "", both: "pdw:req_mine pdw:req_other", plain: "", posted: "pdw:req_late", step: ""}
			seen := 0
			for _, m := range messagesOf(t, h, thread) {
				w := want[m.ID]
				seen++
				if m.ID == posted && m.Post == nil {
					t.Error("the message is no background post")
				}
				if origin == "" {
					w = ""
				}
				if got := requestsOf(m.Cards); got != w {
					t.Errorf("%q has the cards %q, want %q", m.Body, got, w)
				}
				if m.ID == linked && !strings.Contains(m.HTML, `href="`+link+`req_other"`) {
					t.Errorf("the message lost its link: %s", m.HTML)
				}
				if m.ID == step && strings.Contains(m.HTML, "href") {
					t.Errorf("the server's line has a link, and so should have a card: %s", m.HTML)
				}
				if b, _ := json.Marshal(m.Cards); strings.Contains(string(b), "kept out") {
					t.Errorf("a card has more than its request: %s", b)
				}
			}
			if seen != len(want) {
				t.Errorf("%d messages, want %d", seen, len(want))
			}
			topic := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Requests","text":"Mine: `+link+`req_owner"}`).Topic.ID
			webtest.Exec(t, d, `INSERT INTO comms_messages (account_id, topic_id, sender_type, sender_bot_id, body)
				SELECT account_id, $1, 'bot', id, $2 FROM bots WHERE slug = 'chief'`, topic, "See "+link+"req_channel")
			v, err := h.srv.viewerOf(signedInRequest(h))
			if err != nil {
				t.Fatal(err)
			}
			th, err := h.srv.readCommsThread(t.Context(), httptest.NewRequest(http.MethodGet, "/", nil), v, topic)
			if err != nil || len(th.Messages) != 2 {
				t.Fatalf("the topic has %d messages: %v", len(th.Messages), err)
			}
			wantTopic := "pdw:req_channel"
			if origin == "" {
				wantTopic = ""
			}
			if mine, theirs := requestsOf(th.Messages[0].Cards), requestsOf(th.Messages[1].Cards); mine != "" || theirs != wantTopic {
				t.Errorf("in a channel the cards are %q and %q, want none and %q", mine, theirs, wantTopic)
			}
		})
	}
}

// Talk between bots is folded in a chat, and a card would open it: a request that one bot names to another has
// none there. The same words to the owner have it.
func TestPDWLinkBetweenBotsMakesNoCard(t *testing.T) {
	t.Parallel()
	h, d := pdwReviewServer(t, examplePDW)
	thread := chatOf(t, h, d, "chief")
	const link = examplePDW + "/mutation-review/requests/"
	// a turn that another bot's message started, and the reply to it; and one that the owner's did
	turn := func(origin, reply string) int64 {
		id := webtest.Value[int64](t, d, `WITH t AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, created_by, created_at, started_at, finished_at, host)
				SELECT account_id, bot_id, id, gen_random_uuid(), 'message', 'succeeded', 'test', now(), now(), now(), 'host-1' FROM bot_threads WHERE id = $1 RETURNING *),
			u AS (INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id)
				SELECT account_id, bot_id, thread_id, 'user', $2, CASE $2 WHEN 'bot' THEN 'bot:helper' ELSE 'someone' END, 'Is it ready?', id FROM t)
			INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id)
			SELECT account_id, bot_id, thread_id, 'bot', 'bot', 'chief', $3, id FROM t RETURNING id`, thread, origin, reply)
		webtest.Exec(t, d, `UPDATE bot_turns t SET trigger_message_id = m.id FROM bot_messages m WHERE m.turn_id = t.id AND m.role = 'user'`)
		return id
	}
	between := turn("bot", "Not ready, do not approve "+link+"req_x yet.")
	named := turn("bot", "Someone, please approve "+link+"req_y")
	owners := turn("owner", "Not ready, do not approve "+link+"req_x yet.")
	want := map[int64]struct {
		between bool
		cards   string
	}{between: {true, ""}, named: {false, "pdw:req_y"}, owners: {false, "pdw:req_x"}}
	for _, m := range messagesOf(t, h, thread) {
		w, ok := want[m.ID]
		if !ok {
			continue
		}
		if m.BetweenBots != w.between || requestsOf(m.Cards) != w.cards {
			t.Errorf("%q: between bots %v with the cards %q, want %v and %q", m.Body, m.BetweenBots, requestsOf(m.Cards), w.between, w.cards)
		}
		// what the stream sends when it looks at the cards again
		v, err := h.srv.viewerOf(signedInRequest(h))
		if err != nil {
			t.Fatal(err)
		}
		again, _, err := h.srv.hydrateBotMessageCards(t.Context(), signedInRequest(h), v, []int64{m.ID})
		if err != nil || requestsOf(again[m.ID]) != w.cards {
			t.Errorf("%q, looked at again: %q %v, want %q", m.Body, requestsOf(again[m.ID]), err, w.cards)
		}
		delete(want, m.ID)
	}
	if len(want) != 0 {
		t.Errorf("not in the chat: %v", want)
	}
}

// A question keeps its quick replies under a link's card. A card that the bot's own turn made settles the
// message, as any other does.
func TestPDWLinkCardKeepsQuickReplies(t *testing.T) {
	t.Parallel()
	const body = "It waits at " + examplePDW + "/mutation-review/requests/req_1\n\nShall I go on?\n\n1. Yes\n2. No"
	if len(botChoices(body)) == 0 {
		t.Fatal("the message offers no answers, so this test shows nothing")
	}
	h, d := pdwReviewServer(t, examplePDW)
	thread := chatOf(t, h, d, "chief")
	id := webtest.Value[int64](t, d, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body)
		SELECT account_id, bot_id, id, 'bot', 'bot', $2 FROM bot_threads WHERE id = $1 RETURNING id`, thread, body)
	if m := messagesOf(t, h, thread)[0]; len(m.Choices) != 2 || requestsOf(m.Cards) != "pdw:req_1" {
		t.Errorf("with the link's card: answers %q, cards %q", m.Choices, requestsOf(m.Cards))
	}
	webtest.Exec(t, d, `INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
		SELECT account_id, bot_id, thread_id, id, 'pdw', 'ui://pdw/mutation-review', 'propose_mutation', '{"request_id": "req_1"}' FROM bot_messages WHERE id = $1`, id)
	if m := messagesOf(t, h, thread)[0]; len(m.Choices) != 0 {
		t.Errorf("with the turn's own card: answers %q", m.Choices)
	}
}

// The review app is for the named account alone, signed in here in a browser: no other account, no host key,
// no agent token and nobody signed out gets its frame, its address or a card.
func TestPDWReviewIsForTheNamedAccount(t *testing.T) {
	t.Parallel()
	h, d := pdwReviewServer(t, examplePDW)
	const frame = "/api/bots/mcp/resource?server=pdw&uri=ui://pdw/mutation-review"
	rec := get(t, h, frame, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Security-Policy") != botMCPResourceCSP([]string{examplePDW}) {
		t.Errorf("the frame = %d, policy %q", rec.Code, rec.Header().Get("Content-Security-Policy"))
	}
	bob := extraAccountFor(t, h, "bob")
	bobs := sessionFor(t, h.store, bob)
	if page := call(t, h, http.MethodGet, "/bots", "", nil, bobs).Body.String(); strings.Contains(page, "pdwReview") {
		t.Error("another account's page has PDW's address for its cards")
	}
	if page := get(t, h, "/bots", nil).Body.String(); !strings.Contains(page, `"pdwReview":"`+examplePDW+`"`) {
		t.Error("the named account's page lacks PDW's address")
	}
	thread := chatOf(t, h, d, "chief")
	webtest.Exec(t, d, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body)
		SELECT account_id, bot_id, id, 'bot', 'bot', $2 FROM bot_threads WHERE id = $1`, thread, examplePDW+"/mutation-review/requests/req_1")
	if got := requestsOf(messagesOf(t, h, thread)[0].Cards); got != "pdw:req_1" {
		t.Errorf("the named account's card: %q", got)
	}
	if got := h.srv.pdwReviewFor(bob); got != "" {
		t.Errorf("another account may use %q", got)
	}
	key := keyOf(t, h, "host-1")
	for who, c := range map[string]struct {
		header map[string]string
		cookie []*http.Cookie
		want   int
	}{
		"another account": {nil, []*http.Cookie{bobs}, http.StatusNotFound},
		"signed out":      {nil, nil, http.StatusUnauthorized},
		"a host key":      {map[string]string{"Authorization": "Bearer " + key}, nil, http.StatusUnauthorized},
		"an agent token":  {map[string]string{"Authorization": "Bearer " + botToken(t, h, h.acct.ID, "approve")}, nil, http.StatusUnauthorized},
	} {
		if rec := call(t, anon(h), http.MethodGet, frame, "", c.header, c.cookie...); rec.Code != c.want {
			t.Errorf("%s: the frame = %d, want %d", who, rec.Code, c.want)
		}
	}
}

// The page PDW's sign-in returns to works signed out here too, and never sends the code on to /login. With the
// setting off there is no such page.
func TestPDWSignInReturnPage(t *testing.T) {
	t.Parallel()
	log := webtest.CaptureServerLog(t)
	h, _ := pdwReviewServer(t, examplePDW)
	const back = pdwSigninPath + "?code=example-code&state=example-state"
	for who, h := range map[string]http.Handler{"signed in": h, "signed out": anon(h)} {
		rec := get(t, h, back, nil)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, `<meta name="pdw-origin" content="`+examplePDW+`">`) || strings.Contains(body, "example-code") {
			t.Errorf("%s: %d %s", who, rec.Code, body)
		}
		if strings.Index(body, `<script src="/pdw_signin.js">`) > strings.Index(body, "<link") {
			t.Errorf("%s: something loads before the script that clears the address", who)
		}
		for name, want := range map[string]string{"Cache-Control": "no-store", "Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY"} {
			if got := rec.Header().Get(name); got != want {
				t.Errorf("%s: %s = %q", who, name, got)
			}
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s: X-Content-Type-Options = %q", who, got)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'none'; script-src 'self'; ") || !strings.HasSuffix(csp, "frame-ancestors 'none'") {
			t.Errorf("%s: policy %q", who, csp)
		}
	}
	if said := log(); strings.Contains(said, "example-code") || strings.Contains(said, "example-state") {
		t.Errorf("the log has the code: %s", said)
	}
	off, _ := pdwReviewServer(t, "")
	if rec := get(t, off, back, nil); rec.Code != http.StatusNotFound {
		t.Errorf("with the setting off: %d, want 404", rec.Code)
	}
}

// The request's timing, the one thing kept of every request, has the route and never the query.
func TestPDWSignInCodeIsNotStored(t *testing.T) {
	t.Parallel()
	h, d := pdwReviewServer(t, examplePDW)
	get(t, h, pdwSigninPath+"?code=example-code&state=example-state", nil)
	if err := h.srv.cfg.Timing.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := webtest.Value[int](t, d, `SELECT count(*)::int FROM http_requests WHERE route = $1`, pdwSigninPath); n != 1 {
		t.Errorf("%d timings of the page, so this test shows nothing", n)
	}
	tables := webtest.Value[[]string](t, d, `SELECT array_agg(table_name::text) FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE'`)
	for _, name := range tables {
		if n := webtest.Value[int](t, d, `SELECT count(*)::int FROM "`+name+`" x WHERE x::text LIKE '%example-code%' OR x::text LIKE '%example-state%'`); n != 0 {
			t.Errorf("%s has the code", name)
		}
	}
}

// No frame of this origin has allow-same-origin: each keeps its opaque origin. Only the Outliner's frame has it,
// which is on another origin (mountOutlinerCard refuses this one). Every source that can make a frame is read:
// scripts, templates, Go and the Android app.
func TestNoFrameOfThisOriginHasAllowSameOrigin(t *testing.T) {
	t.Parallel()
	const outliner = `iframe.setAttribute("sandbox", "allow-scripts allow-forms allow-same-origin"); // no popups`
	read, found := map[string]int{}, 0
	for _, root := range []struct {
		name  string
		files fs.FS
	}{{"", sourceFiles}, {"ts", os.DirFS("ts")}, {"android", os.DirFS("../../android/app/src/main")}} {
		err := fs.WalkDir(root.files, ".", func(file string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			path := filepath.Join(root.name, file)
			ext := filepath.Ext(path)
			if e.IsDir() || strings.HasSuffix(path, "_test.go") || strings.Contains(path, ".test.ts") || !slices.Contains([]string{".ts", ".tsx", ".js", ".html", ".go", ".kt", ".xml"}, ext) {
				return nil
			}
			read[ext]++
			b, err := fs.ReadFile(root.files, file)
			if err != nil {
				return err
			}
			for line := range strings.Lines(joinedStrings(string(b))) {
				code := strings.TrimSpace(line)
				if !sameOriginSandbox.MatchString(code) || strings.HasPrefix(code, "//") || strings.HasPrefix(code, "*") {
					continue
				}
				if found++; path != filepath.Join("ts", "bots", "mcp_host.ts") || code != outliner {
					t.Errorf("%s: %s", path, code)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if found != 1 {
		t.Errorf("%d frames with allow-same-origin, want the Outliner's alone", found)
	}
	for _, ext := range []string{".ts", ".tsx", ".js", ".html", ".go", ".kt"} {
		if read[ext] == 0 {
			t.Errorf("no %s file was read", ext)
		}
	}
	// Put together from parts, or by its property, it is found too.
	for _, bad := range []string{`f.sandbox.add("allow-same-origin")`, `sandbox="allow-scripts allow-same-origin"`, `"allow-" + "same-origin"`, "`allow-${'same-origin'}`", `"allow-same" + "-origin"`, "'allow-sam' +\n  'e-origin'", `"allow-same-orig" + 'in'`} {
		if !sameOriginSandbox.MatchString(joinedStrings(bad)) {
			t.Errorf("%s is not found", bad)
		}
	}
}

// joinedStrings is source with each string that is put together with + in one piece.
func joinedStrings(source string) string {
	return stringJoint.ReplaceAllString(source, "")
}

var stringJoint = regexp.MustCompile("[\"'`]\\s*\\+\\s*[\"'`]")

var sameOriginSandbox = regexp.MustCompile("(?i)allow-same-origin|allow-[\"'`$]|[\"'`]\\s*\\+\\s*[\"'`]same-origin")
