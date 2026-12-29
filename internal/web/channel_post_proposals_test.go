package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func postProposal(post map[string]any) map[string]any {
	return map[string]any{"operation": "channel_post", "summary": "Ask about the feed", "proposedBy": "Example Agent", "post": post}
}

func decideProposalAs(t *testing.T, h http.Handler, id, action, body string, code int) string {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/"+action, body, sameOriginFetch)
	if rec.Code != code {
		t.Fatalf("%s %s = %d %s, want %d", action, id, rec.Code, rec.Body, code)
	}
	return rec.Body.String()
}

func (s *testServer) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	if err := s.d.Owner.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The whole of it, filed by MCP: nothing is posted before the owner approves; then the message is there once, in
// their name, says who wrote it, wakes whom it mentions and tells whom it tells.
func TestChannelPostProposal(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.com")
	ts := h.(*testServer)
	for _, slug := range []string{"alpha-bot", "beta-bot", "gamma-bot"} {
		body := fmt.Sprintf(`{"slug":%q,"name":%q,"provider":"claude","model":"m","bgProvider":"claude","bgModel":"m","commsWakesEnabled":%t}`, slug, slug, slug != "gamma-bot")
		if rec := call(t, h, http.MethodPost, "/api/bots", body, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", rec.Code, rec.Body)
		}
	}
	_, token := mintMCP(t, h)
	var filed struct{ ID, ApprovalURL, EmbedURL string }
	decodeBotBody(t, []byte(mcpOK(t, h, token, "propose_mutation", postProposal(map[string]any{"channel": "#general", "topic": "Feed is late",
		"text": "@alpha-bot and @gamma-bot: why is the **feed** late? FYI @_beta-bot, @nobody-here"}))), &filed)

	if n := ts.count(t, `SELECT count(*) FROM comms_messages`) + ts.count(t, `SELECT count(*) FROM comms_topics`) + ts.count(t, `SELECT count(*) FROM bot_turns`); n != 0 {
		t.Fatalf("before approval there are %d messages, topics and turns", n)
	}
	// every review says what it is, whole
	embed, err := url.Parse(filed.EmbedURL)
	if err != nil {
		t.Fatal(err)
	}
	page := call(t, h, http.MethodGet, "/workflow-proposals/"+filed.ID, "", nil).Body.String()
	panel := call(t, anon(h), http.MethodGet, embed.RequestURI(), "", nil).Body.String()
	for name, body := range map[string]string{"page": page, "panel": panel} {
		for _, want := range []string{"#general", "Feed is late", "in your name", "why is the **feed** late?", "Wakes @alpha-bot to answer.", "Tells @beta-bot without waking.",
			"Does not wake @gamma-bot: its topic wakes are off in its settings.", "Names no bot of yours: @nobody-here.", "Example Agent"} {
			if !strings.Contains(body, want) {
				t.Errorf("the %s does not say %q", name, want)
			}
		}
	}
	for _, want := range []string{"Approve and post", `id="edit-post-form"`, "Start a topic in #general"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page does not have %q", want)
		}
	}
	if list := call(t, h, http.MethodGet, "/workflow-proposals", "", nil).Body.String(); !strings.Contains(list, "#general") || strings.Contains(list, "new workflow") {
		t.Error("the list takes it for a workflow")
	}
	var title, action string
	if err := d.Owner.QueryRow(t.Context(), `SELECT title, action FROM needs_you WHERE id = $1`, filed.ID).Scan(&title, &action); err != nil || title != "Post in #general for you: Ask about the feed" || action != "review" {
		t.Errorf("needs you = %q %q %v", title, action, err)
	}

	// approved by several taps at once, and again: one post
	codes := make([]int, 4)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() {
			codes[i] = call(t, h, http.MethodPost, "/api/workflow-proposals/"+filed.ID+"/approve", `{"revision":1}`, sameOriginFetch).Code
		})
	}
	wg.Wait()
	slices.Sort(codes)
	if !slices.Equal(codes, []int{200, 409, 409, 409}) {
		t.Errorf("four approvals = %v, want one to count", codes)
	}
	decideProposalAs(t, h, filed.ID, "approve", `{}`, http.StatusConflict)
	decideProposalAs(t, h, filed.ID, "undo", `{}`, http.StatusConflict)
	var after bot.PostOutcome
	var raw []byte
	if err := d.Owner.QueryRow(t.Context(), `SELECT after_state FROM workflow_proposal_status WHERE id = $1 AND effective_status = 'applied'`, filed.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	decodeBotBody(t, raw, &after)
	v, err := bot.ReadTopic(t.Context(), d.Owner, ts.acct.ID, after.TopicID, 0)
	if err != nil {
		t.Fatal(err)
	}
	m := v.Messages[0]
	if m.ID != after.MessageID || m.Sender != bot.SenderOwner || !slices.Equal(m.Mentions, []string{"alpha-bot", "gamma-bot"}) || !slices.Equal(m.Silent, []string{"beta-bot"}) ||
		v.Topic.Channel != "general" || v.Topic.Title != "Feed is late" {
		t.Errorf("posted = %+v in %+v", m, v.Topic)
	}
	if p := m.Proposed; p == nil || p.ID != filed.ID || p.By != "Example Agent" || !p.Claimed || p.ApprovedBy != ts.acct.Username {
		t.Errorf("it came from %+v", p)
	}
	if n := ts.count(t, `SELECT count(*) FROM comms_messages WHERE proposal_id = $1`, filed.ID); n != 1 {
		t.Errorf("posted %d times", n)
	}
	if n, all := ts.count(t, `SELECT count(*) FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE b.slug = 'alpha-bot' AND t.kind = 'comms' AND t.topic_id = $1::uuid`, after.TopicID), ts.count(t, `SELECT count(*) FROM bot_turns`); n != 1 || all != 1 {
		t.Errorf("woke alpha-bot %d times, and %d bots in all", n, all)
	}
	page = call(t, h, http.MethodGet, "/workflow-proposals/"+filed.ID, "", nil).Body.String()
	if !strings.Contains(page, `href="`+after.Link+`"`) || strings.Contains(page, `data-action="undo"`) || strings.Contains(page, `id="edit-post-form"`) {
		t.Error("the page of a posted one has no link to it, or still offers Undo or an edit")
	}
	if rec := call(t, h, http.MethodGet, after.Link, "", nil); rec.Code != http.StatusOK {
		t.Errorf("its link = %d", rec.Code)
	}
	// the database itself keeps to one, whatever approves it
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO comms_messages (account_id, topic_id, sender_type, body, proposal_id) SELECT account_id, topic_id, 'owner', 'again', proposal_id FROM comms_messages WHERE id = $1`, m.ID); err == nil {
		t.Error("a second message of the proposal was taken")
	}
}

// A reply goes in its topic, and the panel framed in a chat approves it too.
func TestChannelPostReplyFromThePanel(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "https://intel.example.com")
	ts := h.(*testServer)
	at := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Plan","text":"Thoughts?"}`)
	_, token := mintMCP(t, h)
	var filed struct{ ID, EmbedURL string }
	decodeBotBody(t, []byte(mcpOK(t, h, token, "propose_mutation", postProposal(map[string]any{"topicId": at.Topic.ID, "text": "Start on Monday.",
		"refs": []any{map[string]any{"kind": "owner_message", "id": fmt.Sprintf("m%d", at.MessageID)}}}))), &filed)
	u, err := url.Parse(filed.EmbedURL)
	if err != nil {
		t.Fatal(err)
	}
	rec := call(t, anon(h), http.MethodPost, "/embed/api/workflow-proposals/"+filed.ID+"/approve", `{"revision":1}`, map[string]string{"Content-Type": "application/json", "Origin": "http://example.com", embedTokenHeader: u.Query().Get("token")})
	if rec.Code != http.StatusOK {
		t.Fatalf("approve in the panel = %d %s", rec.Code, rec.Body)
	}
	v, err := bot.ReadTopic(t.Context(), d.Owner, ts.acct.ID, at.Topic.ID, 0)
	if err != nil || len(v.Messages) != 2 || v.Messages[1].Body != "Start on Monday." || len(v.Messages[1].Refs) != 1 || !v.Messages[1].Refs[0].Verified {
		t.Fatalf("topic = %+v %v", v, err)
	}
	// a bot that cites it is not told that these are the owner's own words
	next := ownerPosts(t, h, "/api/comms/topics/"+at.Topic.ID+"/messages", fmt.Sprintf(`{"text":"As said","refs":[{"kind":"owner_message","id":"m%d"}]}`, v.Messages[1].ID))
	v, err = bot.ReadTopic(t.Context(), d.Owner, ts.acct.ID, next.Topic.ID, 0)
	if err != nil || !v.Messages[2].Refs[0].Approved || v.Messages[1].Refs[0].Approved {
		t.Errorf("refs = %+v %v", v.Messages, err)
	}
}

// An approved reply wakes the bot it mentions, in the topic it answers: once, and not before the approval.
func TestChannelPostReplyWakesTheBotItMentions(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.com")
	ts := h.(*testServer)
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"alpha-bot","name":"Alpha","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m","commsWakesEnabled":true}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	at := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Plan","text":"Thoughts?"}`)
	_, token := mintMCP(t, h)
	var filed struct{ ID string }
	decodeBotBody(t, []byte(mcpOK(t, h, token, "propose_mutation", postProposal(map[string]any{"topicId": at.Topic.ID, "text": "@alpha-bot: can it start on Monday?"}))), &filed)
	check := func(when string, want int) {
		t.Helper()
		for what, n := range map[string][2]int{
			"messages of the proposal":              {ts.count(t, `SELECT count(*) FROM comms_messages WHERE proposal_id = $1`, filed.ID), want},
			"of them in its topic, whole":           {ts.count(t, `SELECT count(*) FROM comms_messages WHERE proposal_id = $1 AND topic_id = $2::uuid AND body = '@alpha-bot: can it start on Monday?'`, filed.ID, at.Topic.ID), want},
			"messages in all":                       {ts.count(t, `SELECT count(*) FROM comms_messages`), 1 + want},
			"topics":                                {ts.count(t, `SELECT count(*) FROM comms_topics`), 1},
			"comms turns of alpha-bot in the topic": {ts.count(t, `SELECT count(*) FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE b.slug = 'alpha-bot' AND t.kind = 'comms' AND t.topic_id = $1::uuid`, at.Topic.ID), want},
			"turns in all":                          {ts.count(t, `SELECT count(*) FROM bot_turns`), want},
		} {
			if n[0] != n[1] {
				t.Errorf("%s: %s = %d, want %d", when, what, n[0], n[1])
			}
		}
	}
	check("before approval", 0)
	decideProposalAs(t, h, filed.ID, "approve", `{"revision":1}`, http.StatusOK)
	check("approved", 1)
	decideProposalAs(t, h, filed.ID, "approve", `{"revision":1}`, http.StatusConflict)
	check("approved again", 1)
}

// The owner edits before approving; what was reviewed before the edit is not approved, and only the edit is posted.
func TestChannelPostEdit(t *testing.T) {
	t.Parallel()
	h, _, host := commsDemo(t)
	ts := h.(*testServer)
	key := strings.TrimPrefix(host["Authorization"], "Bearer ")
	at := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Taken","text":"Hello"}`)
	id := proposeBot(t, h, key, "agent-1", postProposal(map[string]any{"channel": "general", "title": "Beans", "text": "First words"}))
	for body, want := range map[string]string{
		`{"post":{"text":" "}}`:                                 "empty",
		`{"post":{"text":"x","channel":"none"}}`:                "no channel",
		`{"post":{"text":"x","topic":"Taken"}}`:                 "open already",
		`{"post":{"text":"x"},"input":"y"}`:                     "only post and summary",
		`{"input":"y","summary":"z"}`:                           "can be edited",
		`{"post":{"text":"x","topicId":"` + at.Topic.ID + `"}}`: "unknown field",
	} {
		if got := decideProposalAs(t, h, id, "edit", body, http.StatusBadRequest); !strings.Contains(got, want) {
			t.Errorf("edit %s = %s, want %q", body, got, want)
		}
	}
	decideProposalAs(t, h, id, "edit", `{"post":{"text":"@alpha-bot better words","topic":"Runner beans","channel":"home"},"summary":"Ask about beans"}`, http.StatusNoContent)
	if got := decideProposalAs(t, h, id, "approve", `{"revision":1}`, http.StatusConflict); !strings.Contains(got, "revision 2") {
		t.Errorf("approve what was seen before = %s", got)
	}
	decideProposalAs(t, h, id, "approve", `{"revision":2}`, http.StatusOK)
	if n := ts.count(t, `SELECT count(*) FROM comms_messages m JOIN comms_topics t ON t.id = m.topic_id JOIN comms_channels c ON c.id = t.channel_id
		WHERE m.proposal_id = $1 AND m.body = '@alpha-bot better words' AND t.title = 'Runner beans' AND c.slug = 'home'`, id); n != 1 {
		t.Errorf("the edited message is there %d times", n)
	}
	if n := ts.count(t, `SELECT count(DISTINCT proposed_state->>'text') FROM workflow_proposal_revisions WHERE proposal_id = $1`, id); n != 2 {
		t.Errorf("%d revisions kept, want both", n)
	}
	decideProposalAs(t, h, id, "edit", `{"post":{"text":"later"}}`, http.StatusConflict)

	reply := proposeBot(t, h, key, "agent-1", postProposal(map[string]any{"topicId": at.Topic.ID, "text": "One"}))
	decideProposalAs(t, h, reply, "edit", `{"post":{"text":"Two","channel":"home"}}`, http.StatusBadRequest)
	decideProposalAs(t, h, reply, "edit", `{"post":{"text":"Two"}}`, http.StatusNoContent)
}

// What it was proposed for has changed: stale wherever it is read, and nothing is posted.
func TestChannelPostStaleAndRejected(t *testing.T) {
	t.Parallel()
	h, _, host := commsDemo(t)
	ts := h.(*testServer)
	key := strings.TrimPrefix(host["Authorization"], "Bearer ")
	at := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Plan","text":"Hello"}`)
	fresh := proposeBot(t, h, key, "agent-1", postProposal(map[string]any{"channel": "general", "topic": "Beans", "text": "Hi"}))
	reply := proposeBot(t, h, key, "agent-1", postProposal(map[string]any{"topicId": at.Topic.ID, "text": "Hi"}))

	decideProposalAs(t, h, fresh, "reject", `{"reason":"Not now"}`, http.StatusOK)
	decideProposalAs(t, h, fresh, "approve", `{}`, http.StatusConflict)
	decideProposalAs(t, h, fresh, "reopen", `{}`, http.StatusOK)

	ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"beans","text":"Mine"}`)
	if rec := call(t, h, http.MethodPost, "/api/comms/topics/"+at.Topic.ID+"/resolve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("resolve = %d", rec.Code)
	}
	for _, id := range []string{fresh, reply} {
		if got := ts.proposalIs(t, id); got != "stale" {
			t.Errorf("proposal is %s, want stale", got)
		}
		if got := decideProposalAs(t, h, id, "approve", `{}`, http.StatusConflict); !strings.Contains(got, "channel or topic changed") {
			t.Errorf("approve a stale one = %s", got)
		}
	}
	if n := ts.count(t, `SELECT count(*) FROM comms_messages WHERE proposal_id IS NOT NULL`); n != 0 {
		t.Errorf("%d messages posted", n)
	}
}

func TestChannelPostRefusals(t *testing.T) {
	t.Parallel()
	h, turn, host := commsDemo(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	at := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Plan","text":"Hello"}`)
	other := extraAccountFor(t, h, "someone-else")
	if err := ts.srv.bots.EnsureComms(t.Context(), other.ID); err != nil {
		t.Fatal(err)
	}
	theirs, err := ts.srv.bots.PostTopic(t.Context(), other.ID, bot.Actor{Name: "account:someone-else"}, bot.CommsPost{Channel: "general", Topic: "Theirs", Text: "Hi"})
	if err != nil {
		t.Fatal(err)
	}
	const missing = "00000000-0000-4000-8000-000000000000"
	for _, c := range []struct {
		body map[string]any
		code int
		has  string
	}{
		{map[string]any{"operation": "channel_post", "summary": "x"}, 400, "post is required"},
		{map[string]any{"operation": "run", "workflowId": missing, "input": "x", "summary": "x", "post": map[string]any{"text": "x"}}, 400, "only supported for channel_post"},
		{map[string]any{"operation": "channel_post", "summary": "x", "input": "x", "post": map[string]any{"channel": "general", "topic": "T", "text": "x"}}, 400, "input"},
		{map[string]any{"operation": "channel_post", "summary": "x", "botId": "alpha-bot", "post": map[string]any{"channel": "general", "topic": "T", "text": "x"}}, 400, "botId"},
		{postProposal(map[string]any{"text": "x"}), 400, "topicId"},
		{postProposal(map[string]any{"channel": "general", "topic": "T", "text": " "}), 400, "empty"},
		{postProposal(map[string]any{"channel": "general", "topic": "T", "text": strings.Repeat("x", 65537)}), 400, "longer"},
		{postProposal(map[string]any{"channel": "general", "topic": "T", "text": "x", "escalate": true}), 400, "escalate"},
		{postProposal(map[string]any{"channel": "general", "topic": "T", "title": "U", "text": "x"}), 400, "not both"},
		{postProposal(map[string]any{"channel": "none", "topic": "T", "text": "x"}), 400, `no channel "none"`},
		{postProposal(map[string]any{"channel": "general", "topic": at.Topic.ID, "text": "x"}), 400, "post.topicId"},
		{postProposal(map[string]any{"channel": "general", "topic": "PLAN", "text": "x"}), 409, at.Topic.ID},
		{postProposal(map[string]any{"channel": "home", "topicId": at.Topic.ID, "text": "x"}), 400, "is in general"},
		{postProposal(map[string]any{"topicId": missing, "text": "x"}), 400, "no topic"},
		{postProposal(map[string]any{"topicId": theirs.Topic.ID, "text": "x"}), 400, "no topic"},
		{postProposal(map[string]any{"channel": "general", "topic": "T", "text": "x", "owner": "nobody"}), 400, "no bot"},
		{postProposal(map[string]any{"channel": "general", "topic": "T", "text": "x", "refs": []any{map[string]any{"kind": "run", "id": missing}}}), 400, "names nothing"},
	} {
		raw, _ := json.Marshal(c.body)
		if rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(raw), host); rec.Code != c.code || !strings.Contains(rec.Body.String(), c.has) {
			t.Errorf("propose %.200s = %d %s, want %d %q", raw, rec.Code, rec.Body, c.code, c.has)
		}
	}
	if n := ts.count(t, `SELECT count(*) FROM workflow_proposals`); n != 0 {
		t.Errorf("%d proposals of what was refused", n)
	}

	// no agent approves it, whatever it was given: it is posted in the owner's name
	key := strings.TrimPrefix(host["Authorization"], "Bearer ")
	id := proposeBot(t, h, key, knownFiler, postProposal(map[string]any{"channel": "general", "topic": "T", "text": "x"}))
	knownApprover(t, ts.d)
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/approve", `{}`, tokenJSON(botToken(t, h, ts.acct.ID, "proposal-approve", "proposal-approve-privileged"))); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "in their name") {
		t.Errorf("a token approves = %d %s, want 403", rec.Code, rec.Body)
	}
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve","proposal-approve-privileged"],"ttl":"1d","reason":"Approve proposals"}`)
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+id+"/approve", `{}`, host); rec.Code != http.StatusForbidden {
		t.Errorf("a bot approves = %d %s, want 403", rec.Code, rec.Body)
	}
	for _, hd := range []map[string]string{host, sameOriginFetch} { // a host's key, and no session
		if rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, hd); rec.Code == http.StatusOK {
			t.Errorf("approved with %v", hd)
		}
	}
	if got := ts.proposalIs(t, id); got != "pending" {
		t.Errorf("after refusals it is %s", got)
	}
	// a server from before channel_post would compare before_state with no workflow at all: never equal
	if n := ts.count(t, `SELECT count(*) FROM workflow_proposals WHERE id = $1 AND before_state = '{}'::jsonb`, id); n != 1 {
		t.Error("before_state is not an object")
	}
	if !strings.Contains(string(proposalSchema), workflow.ChannelPost) || !strings.Contains(proposalHelp, "operation=channel_post") {
		t.Error("propose_mutation does not document it")
	}
}

// A question about a proposed post starts an agent that is given the whole of the post, as the default workflow's agent.
func TestChannelPostQuestion(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	_, token := mintMCP(t, h)
	var filed struct{ ID string }
	decodeBotBody(t, []byte(mcpOK(t, h, token, "propose_mutation", postProposal(map[string]any{"channel": "general", "topic": "Feed is late", "text": "Why is the feed late?"}))), &filed)
	ask := func(code int) string {
		t.Helper()
		rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+filed.ID+"/comments", `{"text":"Who reads this?"}`, sameOriginFetch)
		if rec.Code != code {
			t.Fatalf("ask = %d %s, want %d", rec.Code, rec.Body, code)
		}
		return rec.Body.String()
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflows SET is_default = false`); err != nil {
		t.Fatal(err)
	}
	if got := ask(http.StatusBadRequest); !strings.Contains(got, "default workflow") {
		t.Errorf("without a default workflow = %s", got)
	}
	def := workflow.Starting
	def.Host, def.Orchestrator.Provider, def.Orchestrator.Model = "host-1", "claude", "claude-opus-5-6"
	raw, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `WITH w AS (INSERT INTO workflows (account_id, name, version, created_at, updated_at, is_default) VALUES ($1, 'Example default', 1, now(), now(), true) RETURNING id)
		INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) SELECT id, 1, $1, $2, now() FROM w`, h.(*testServer).acct.ID, raw); err != nil {
		t.Fatal(err)
	}
	ask(http.StatusCreated)
	var prompt, provider string
	if err := d.Owner.QueryRow(t.Context(), `SELECT c.args->>'prompt', c.args->>'provider' FROM workflow_proposal_questions q JOIN commands c ON c.id = q.command_id`).Scan(&prompt, &provider); err != nil {
		t.Fatal(err)
	}
	if provider != "claude" || !strings.Contains(prompt, "Why is the feed late?") || !strings.Contains(prompt, "Feed is late") || strings.Contains(prompt, `\"orchestrator\"`) {
		t.Errorf("%s is asked %s", provider, prompt)
	}
}
