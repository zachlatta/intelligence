package web

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A change to several bots is one request (bot_update_proposal_groups): it is filed at once, the primary
// bot is asked of it once, a bot posts of it once, and whoever asked hears of the decision once.

// groupRig is a postRig whose bot Fern files one change for several bots.
type groupRig struct {
	*postRig
	turnID string
}

func newGroupRig(t *testing.T, slugs ...string) *groupRig {
	t.Helper()
	r := &groupRig{postRig: newPostRig(t)}
	r.turnID = r.turn(r.bot)
	for _, slug := range slugs {
		createBotForTest(t, r.h, slug, strings.ToUpper(slug[:1])+slug[1:], "")
	}
	return r
}

// file is the answer to a proposal of Fern's that patch goes for the bots refs name.
func (r *groupRig) file(refs []string, patch map[string]any, want int) proposedAnswer {
	r.t.Helper()
	rec := call(r.t, anon(r.h), http.MethodPost, "/api/workflow-proposals",
		jsonBody(r.t, map[string]any{"operation": "bot_update", "botIds": refs, "summary": "Let the garden bots wake you", "bot": patch}),
		map[string]string{"Authorization": "Bearer " + r.key, "Content-Type": "application/json", workflow.AgentHeader: "agent-" + r.turnID[:8]})
	if rec.Code != want {
		r.t.Fatalf("file for %v = %d %s, want %d", refs, rec.Code, rec.Body, want)
	}
	var out proposedAnswer
	if want == http.StatusCreated {
		decodeBotBody(r.t, rec.Body.Bytes(), &out)
	} else {
		out.Warning = rec.Body.String()
	}
	return out
}

// filed is file for a change only the owner may approve, by slug.
func (r *groupRig) filed(slugs ...string) map[string]string {
	r.t.Helper()
	ids := map[string]string{}
	for _, p := range r.file(slugs, map[string]any{"allowEmergencyNotices": true}, http.StatusCreated).Proposals {
		ids[p.Bot] = p.ID
	}
	return ids
}

// chief makes a primary bot with a turn at work and is that turn.
func (r *groupRig) chief() (bot.Bot, string) {
	r.t.Helper()
	b, turn := startedBotTurn(r.t, r.h, "chief")
	needsExec(r.t, r.d, `UPDATE bots SET name = 'Chief of Staff', is_primary = true WHERE id = $1`, b.ID)
	return b, turn
}

func (r *groupRig) advise(turn string, body map[string]any) bot.Advice {
	r.t.Helper()
	rec := call(r.t, anon(r.h), http.MethodPost, "/api/bot-turns/"+turn+"/advise", jsonBody(r.t, body), hostJSON(r.key))
	if rec.Code != http.StatusOK {
		r.t.Fatalf("advise %v = %d %s", body, rec.Code, rec.Body)
	}
	var a bot.Advice
	decodeBotBody(r.t, rec.Body.Bytes(), &a)
	return a
}

// advice is what the primary bot says of each proposal, by its id.
func (r *groupRig) advice() map[string]string {
	r.t.Helper()
	out := map[string]string{}
	for _, row := range needsRows(r.t, r.h) {
		if row.BotUpdate == nil {
			continue
		}
		for _, m := range row.BotUpdate.Members {
			out[m.ProposalID] = strings.TrimSpace(m.AdviceVerdict + " " + m.AdviceReason)
		}
	}
	return out
}

func (r *groupRig) wake() {
	r.t.Helper()
	if err := r.h.(*testServer).srv.wf.WakePrimaryBotForAdvice(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *groupRig) tell() {
	r.t.Helper()
	if err := r.h.(*testServer).srv.wf.TellAskers(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

// heard is what Intelligence said to b with word in it, oldest first.
func (r *groupRig) heard(b bot.Bot, word string) []string {
	r.t.Helper()
	return needsValue[[]string](r.t, r.d, `SELECT coalesce(array_agg(body ORDER BY id), '{}') FROM bot_messages
		WHERE bot_id = $1 AND origin_class = 'system' AND body LIKE '%' || $2 || '%'`, b.ID, word)
}

func (r *groupRig) batch(op string, ids ...string) {
	r.t.Helper()
	r.owner(http.MethodPost, "/api/workflow-proposals/"+op+"-batch", jsonBody(r.t, map[string]any{"ids": ids}), http.StatusOK, nil)
}

// One request files the change for each bot, with one summary, and it is one row; the link it answers with
// shows all of them.
func TestAChangeForSeveralBotsIsFiledAtOnce(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover", "cedar")
	got := r.file([]string{"maple", "clover", "cedar"}, map[string]any{"allowEmergencyNotices": true}, http.StatusCreated)
	if len(got.Proposals) != 3 || got.ID != got.Proposals[0].ID || got.ApprovalURL != got.Proposals[0].ApprovalURL || !strings.HasSuffix(got.ApprovalURL, "/workflow-proposals/"+got.ID) {
		t.Fatalf("answer = %+v, want the first of three", got)
	}
	var ids []string
	for i, slug := range []string{"maple", "clover", "cedar"} {
		p := got.Proposals[i]
		if p.Bot != slug || needsValue[string](t, r.d, `SELECT bot_slug || ': ' || summary FROM workflow_proposal_status WHERE id = $1`, p.ID) != slug+": Let the garden bots wake you" {
			t.Errorf("proposal %d = %+v, want %s's with the one summary", i, p, slug)
		}
		ids = append(ids, p.ID)
	}
	drawnGroup(t, r.h, ids...)
	if page := call(t, r.h, http.MethodGet, "/workflow-proposals/"+got.ID, "", nil).Body.String(); !strings.Contains(page, "Change 3 bots") {
		t.Error("the link does not show all three")
	}
	if n := needsValue[int](t, r.d, `SELECT count(*) FROM bot_update_proposal_groups WHERE group_key = bot_update_group_key(proposal_id)`); n != 3 {
		t.Errorf("bot_update_group_key is the view's group_key for %d of 3", n)
	}
}

// When one of them cannot be proposed none is, and the refusal names it.
func TestAChangeForSeveralBotsIsAllOrNone(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover")
	maple := needsValue[string](t, r.d, `SELECT id::text FROM bots WHERE slug = 'maple'`)
	many := make([]string, workflow.MaxBotsAtOnce+1)
	for i := range many {
		many[i] = fmt.Sprintf("bot-%d", i)
	}
	for name, c := range map[string]struct {
		refs  []string
		patch map[string]any
		code  int
		says  string
	}{
		"an unknown one":     {[]string{"maple", "clover", "nettle"}, map[string]any{"allowEmergencyNotices": true}, http.StatusBadRequest, "nettle"},
		"a bad value":        {[]string{"maple", "clover"}, map[string]any{"maxTurns": 99}, http.StatusBadRequest, "maple"},
		"one twice":          {[]string{"maple", "maple"}, map[string]any{"allowEmergencyNotices": true}, http.StatusBadRequest, "maple"},
		"one by both names":  {[]string{"maple", maple}, map[string]any{"allowEmergencyNotices": true}, http.StatusBadRequest, "twice"},
		"none":               {[]string{}, map[string]any{"allowEmergencyNotices": true}, http.StatusBadRequest, "botIds"},
		"an empty one":       {[]string{"maple", " "}, map[string]any{"allowEmergencyNotices": true}, http.StatusBadRequest, "botIds"},
		"more than one card": {many, map[string]any{"allowEmergencyNotices": true}, http.StatusBadRequest, fmt.Sprint(workflow.MaxBotsAtOnce)},
	} {
		if got := r.file(c.refs, c.patch, c.code); !strings.Contains(got.Warning, c.says) {
			t.Errorf("%s: %q, want it to say %q", name, got.Warning, c.says)
		}
	}
	for name, more := range map[string]string{
		"with botId":         `"operation":"bot_update","botId":"maple","bot":{"maxTurns":3}`,
		"with baseUpdatedAt": `"operation":"bot_update","baseUpdatedAt":"2026-01-02T03:04:05Z","bot":{"maxTurns":3}`,
		"with replacesId":    `"operation":"bot_update","replacesId":"` + maple + `","bot":{"maxTurns":3}`,
		"to archive":         `"operation":"bot_delete"`,
	} {
		if rec := call(t, anon(r.h), http.MethodPost, "/api/workflow-proposals", `{"botIds":["maple","clover"],"summary":"Tidy up",`+more+`}`, hostJSON(r.key)); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", name, rec.Code, rec.Body)
		}
	}
	if n := needsValue[int](t, r.d, `SELECT count(*) FROM workflow_proposals`); n != 0 {
		t.Errorf("%d proposals were filed, want none", n)
	}
}

// The primary bot is asked once of a group, by one id with the bots named, and what it says goes for all of it.
func TestThePrimaryBotIsAskedOnceOfAGroup(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover", "cedar", "sage")
	chief, turn := r.chief()
	ids := r.filed("maple", "clover", "cedar")
	other := r.proposal("Refresh the nursery inventory")
	r.wake()
	asked := r.heard(chief, "intelligence bot advise")
	if len(asked) != 1 || !strings.HasPrefix(asked[0], "2 new requests") || !strings.Contains(asked[0], "Cedar, Clover, Maple") || !strings.Contains(asked[0], other) {
		t.Fatalf("the primary bot was asked %q, want one line for the three and one for the other", asked)
	}
	named := slices.DeleteFunc([]string{ids["maple"], ids["clover"], ids["cedar"]}, func(id string) bool { return !strings.Contains(asked[0], id) })
	if len(named) != 1 {
		t.Fatalf("it was given the ids %v, want one", named)
	}

	// One more of the same, filed while it has yet to answer, is no new question.
	ids["sage"] = r.filed("sage")["sage"]
	r.wake()
	if n := len(r.heard(chief, "intelligence bot advise")); n != 1 {
		t.Fatalf("asked %d times of one group, want 1", n)
	}

	a := r.advise(turn, map[string]any{"id": named[0], "revision": 1, "verdict": "approve", "reason": "They all follow the same rules."})
	if len(a.Also) != 3 || slices.Contains(a.Also, named[0]) {
		t.Errorf("also = %v, want the three others", a.Also)
	}
	for slug, id := range ids {
		if got := r.advice()[id]; got != "approve They all follow the same rules." {
			t.Errorf("advice on %s = %q", slug, got)
		}
	}
	needsExec(t, r.d, `UPDATE workflow_proposals SET advisor_woken_at = now() - interval '10 minutes'`)
	needsExec(t, r.d, `UPDATE bot_turns SET status = 'succeeded', finished_at = now(), host = 'host-1' WHERE bot_id = $1 AND id <> $2`, chief.ID, turn)
	r.wake()
	if again := r.heard(chief, "intelligence bot advise"); len(again) != 2 || strings.Contains(again[1], "Maple") {
		t.Errorf("asked again: %q, want only of the other request", again)
	}
}

// Advice on one bot's change by itself stays beside the group's, whichever way the group's goes on.
func TestAdviceOnOneOfAGroupIsItsOwn(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover", "cedar", "sage")
	chief, turn := r.chief()
	ids := r.filed("maple", "clover", "cedar")
	want := func(when string, want map[string]string) {
		t.Helper()
		got := r.advice()
		for slug, words := range want {
			if got[ids[slug]] != words {
				t.Errorf("%s: advice on %s = %q, want %q", when, slug, got[ids[slug]], words)
			}
		}
	}
	say := func(slug, verdict, reason string) {
		t.Helper()
		r.advise(turn, map[string]any{"id": ids[slug], "revision": 1, "verdict": verdict, "reason": reason})
	}
	say("maple", "approve", "All ready.")
	say("clover", "look_first", "Read its own skill.")
	want("one apart", map[string]string{"maple": "approve All ready.", "clover": "look_first Read its own skill.", "cedar": "approve All ready."})
	say("maple", "look_first", "Two are away.")
	want("the group's changed", map[string]string{"maple": "look_first Two are away.", "clover": "look_first Read its own skill.", "cedar": "look_first Two are away."})

	// One more bot has the group's, and it is asked of none.
	ids["sage"] = r.filed("sage")["sage"]
	r.wake()
	want("one more", map[string]string{"sage": "look_first Two are away."})
	if asked := r.heard(chief, "intelligence bot advise"); len(asked) != 0 {
		t.Errorf("asked %q", asked)
	}
	r.advise(turn, map[string]any{"id": ids["maple"], "revision": 1, "withdraw": true})
	want("taken back", map[string]string{"maple": "", "clover": "look_first Read its own skill.", "cedar": "", "sage": ""})
}

// One filed after the group was advised on has that advice without a new question.
func TestALaterOneOfAGroupHasItsAdvice(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover", "cedar")
	chief, turn := r.chief()
	ids := r.filed("maple", "clover")
	r.advise(turn, map[string]any{"id": ids["maple"], "revision": 1, "verdict": "not_now", "reason": "Wait for the thaw."})
	later := r.filed("cedar")["cedar"]
	r.wake()
	r.tell()
	if got := r.advice()[later]; got != "not_now Wait for the thaw." {
		t.Errorf("advice on the later one = %q", got)
	}
	if asked := r.heard(chief, "intelligence bot advise"); len(asked) != 0 {
		t.Errorf("asked again: %q", asked)
	}
	// Fern hears of "not now" once, for all that it goes for.
	told := r.heard(r.bot, "Wait for the thaw.")
	if len(told) != 1 || !strings.Contains(told[0], "Clover") || !strings.Contains(told[0], "Maple") || !strings.Contains(told[0], "not Zach's decision") {
		t.Errorf("Fern was told %q, want once, of both", told)
	}
	r.advise(turn, map[string]any{"id": ids["maple"], "revision": 1, "withdraw": true})
	r.wake()
	if got, asked := r.advice()[later], r.heard(chief, "intelligence bot advise"); got != "" || len(asked) != 0 {
		t.Errorf("taken back, the later one has %q and the primary bot was asked %q", got, asked)
	}
}

// The bot that asked hears of what was decided together in one message that names each bot.
func TestTheAskerHearsOfAGroupOnce(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover", "cedar")
	ids := r.filed("maple", "clover", "cedar")
	r.batch("approve", ids["maple"], ids["clover"])
	r.tell()
	told := r.heard(r.bot, "Zach approved")
	if len(told) != 1 {
		t.Fatalf("told %d times: %q, want once", len(told), told)
	}
	for _, want := range []string{"2 bots", "Let the garden bots wake you", "Maple: " + ids["maple"], "Clover: " + ids["clover"], "applied"} {
		if !strings.Contains(told[0], want) {
			t.Errorf("told %q, want %q in it", told[0], want)
		}
	}
	if strings.Contains(told[0], ids["cedar"]) {
		t.Errorf("told %q of one that still waits", told[0])
	}
	r.batch("reject", ids["cedar"])
	r.tell()
	if told := r.heard(r.bot, ids["cedar"]); len(told) != 1 || !strings.Contains(told[0], "did not approve your proposal") {
		t.Errorf("told of the last one %q", told)
	}
	if n := needsValue[int](t, r.d, `SELECT count(*) FROM workflow_proposals WHERE asker_told_at IS NULL`); n != 0 {
		t.Errorf("%d decisions are untold", n)
	}
}

// An agent hears once too, of its own only: another agent's equal change is another's.
func TestAnAgentHearsOfItsOwnGroupOnce(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover", "cedar", "sage")
	agents := needsValue[[]string](t, r.d, `SELECT array_agg(id ORDER BY id) FROM agents WHERE host = 'host-1'`)
	if len(agents) < 2 {
		t.Fatalf("agents = %v, want two", agents)
	}
	file := func(slug, agent string) string {
		return proposeBotUpdateForTest(t, r.h, r.key, slug, "Move "+slug, map[string]any{"allowEmergencyNotices": true}, nil, map[string]string{workflow.AgentHeader: agent})
	}
	maple, clover, cedar := file("maple", agents[0]), file("clover", agents[0]), file("cedar", agents[1])
	r.batch("reject", maple, clover, cedar)
	r.tell()
	for i, want := range [][]string{{maple, clover}, {cedar}} {
		sent := needsValue[[]string](t, r.d, `SELECT coalesce(array_agg(args->>'text'), '{}') FROM commands WHERE kind = $1 AND args->>'agentId' = $2`, hostclient.SendMessageKind, agents[i])
		if len(sent) != 1 {
			t.Errorf("agent %d was told %q, want once", i, sent)
			continue
		}
		for _, id := range []string{maple, clover, cedar} {
			if strings.Contains(sent[0], id) != slices.Contains(want, id) {
				t.Errorf("agent %d was told %q, want of %v", i, sent[0], want)
			}
		}
		if i == 0 && (!strings.Contains(sent[0], "Move maple") || !strings.Contains(sent[0], "Move clover")) {
			t.Errorf("told %q, want each one's own summary", sent[0])
		}
	}
}

// A goal that waits for the decision goes on with it once, though another turn brought it to the owner.
func TestAGroupsDecisionAnswersTheGoalThatWaits(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover")
	ids := r.filed("maple", "clover")
	goal := needsValue[string](t, r.d, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, blocked_reason)
		SELECT account_id, bot_id, thread_id, 'New prompts', 'Move the garden bots', 'needs_input', 'Waits for Zach' FROM bot_turns WHERE id = $1 RETURNING id::text`, r.turnID)
	needsExec(t, r.d, `UPDATE bot_turns SET goal_id = $2 WHERE id = $1`, r.turnID, goal)
	r.batch("approve", ids["maple"], ids["clover"])
	r.tell()
	if told := r.heard(r.bot, "Zach approved"); len(told) != 1 || !strings.Contains(told[0], "2 bots") {
		t.Errorf("told %q, want once, of both", told)
	}
	if got := needsValue[string](t, r.d, `SELECT status FROM bot_goals WHERE id = $1`, goal); got == "needs_input" {
		t.Error("the goal still waits")
	}
}

// A bot has one post, and the owner one notice, for a group: a post that links to several of it is about the
// group, and a second one is the first.
func TestAGroupHasOnePostAndOneNotice(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover", "cedar")
	ids := r.filed("maple", "clover", "cedar")
	notices := func() int {
		return needsValue[int](t, r.d, `SELECT count(*) FROM notification_events WHERE conversation_id = $1`, "bot-"+r.bot.ID)
	}
	var links []string
	for _, slug := range []string{"maple", "clover", "cedar"} {
		links = append(links, "https://intelligence.example/workflow-proposals/"+ids[slug])
	}
	first := r.asks(r.bot, "May I move the garden bots?", strings.Join(links, "\n"), "")
	rows := needsRows(t, r.h)
	if first.Post != bot.PostPosted || len(rows) != 1 || rows[0].GroupCount != 3 || rows[0].PostID != first.PostID {
		t.Fatalf("post = %+v, rows = %+v, want the group's row with its words", first, rows)
	}
	if rows[0].PostRequestID != "" {
		t.Errorf("the words are said to be about %s alone", rows[0].PostRequestID)
	}
	for _, slug := range []string{"clover", "maple"} {
		again := r.asks(r.bot, "May I move "+slug+"?", "It is like the others.", ids[slug])
		if again.PostID != first.PostID || again.Post != bot.PostPosted || again.Notified || !strings.Contains(again.Reason, "already") {
			t.Errorf("asked again of %s = %+v, want the first post", slug, again)
		}
	}
	if n := needsValue[int](t, r.d, `SELECT count(*) FROM bot_owner_posts WHERE bot_id = $1`, r.bot.ID); n != 1 || notices() != 1 {
		t.Errorf("%d posts and %d notices, want one of each", n, notices())
	}
	// What is not of the group is another question.
	if other := r.asks(r.bot, "May I refresh it?", "The list is old.", r.proposal("Refresh the nursery inventory")); other.PostID == first.PostID || other.Post != bot.PostWaiting {
		t.Errorf("another question = %+v, want a post that waits", other)
	}
}

// One of a group going out of date does not end the question about the others that a post links to.
func TestAPostAboutAGroupOutlivesOneThatIsOutOfDate(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover")
	ids := r.filed("maple", "clover")
	post := r.asks(r.bot, "May I move the garden bots?", "/workflow-proposals/"+ids["maple"]+" and /workflow-proposals/"+ids["clover"], "")
	r.owner(http.MethodPut, "/api/bots/maple", `{"role":"Trees"}`, http.StatusOK, nil)
	r.pass()
	rows := needsRows(t, r.h)
	if got := r.state(post.PostID); got != "posted " || len(rows) != 1 || rows[0].ID != ids["clover"] || rows[0].PostID != post.PostID {
		t.Fatalf("the post is %q and the rows %+v, want it open about clover", got, rows)
	}
	r.batch("approve", ids["clover"])
	if got := r.state(post.PostID); got != "withdrawn approved" {
		t.Errorf("approved, the post is %q", got)
	}
}

// The proposal tool files for several bots as the route does.
func TestTheProposalToolFilesForSeveralBots(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	for _, slug := range []string{"maple", "clover"} {
		createBotForTest(t, h, slug, slug, "")
	}
	_, token := mintMCP(t, h)
	var got proposedAnswer
	decodeBotBody(t, []byte(mcpOK(t, h, token, "propose_mutation", map[string]any{
		"operation": "bot_update", "botIds": []string{"maple", "clover"}, "summary": "Move them", "bot": map[string]any{"maxTurns": 3}})), &got)
	if len(got.Proposals) != 2 || got.ID != got.Proposals[0].ID || got.Proposals[1].Bot != "clover" {
		t.Errorf("answer = %+v, want one for each", got)
	}
	if n := needsValue[int](t, d, `SELECT group_count FROM needs_you`); n != 2 {
		t.Errorf("a row for %d bots, want one for 2", n)
	}
}

// Any number of a group's proposals in one batch decision are told of after the last of them.
func TestABatchIsToldOfAsAWhole(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover")
	ids := r.filed("maple", "clover")
	r.batch("approve", ids["maple"], ids["clover"]) // no pass of the watchdog after it
	if told := r.heard(r.bot, "Zach approved"); len(told) != 1 {
		t.Errorf("told %q, want at once and once", told)
	}
}

// What the primary bot says of one bot apart is not a later bot's, when the group's own advice is gone with the
// proposal it was given on, or taken back: it is asked of that bot, alone.
func TestAdviceOnOneApartIsNotALaterOnes(t *testing.T) {
	t.Parallel()
	for name, over := range map[string]func(r *groupRig, turn, maple string){
		"decided": func(r *groupRig, _, maple string) { r.batch("approve", maple) },
		"taken back": func(r *groupRig, turn, maple string) {
			r.advise(turn, map[string]any{"id": maple, "revision": 1, "withdraw": true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newGroupRig(t, "maple", "clover", "cedar", "sage")
			chief, turn := r.chief()
			ids := r.filed("maple", "clover")
			r.wake()
			say := func(slug, reason string) bot.Advice {
				return r.advise(turn, map[string]any{"id": ids[slug], "revision": 1, "verdict": "look_first", "reason": reason})
			}
			say("maple", "Two are away.")
			say("clover", "Clover has its own skill.")
			over(r, turn, ids["maple"])
			ids["cedar"] = r.filed("cedar")["cedar"]
			say("clover", "Clover has two skills of its own.") // still of it alone
			needsExec(t, r.d, `UPDATE bot_turns SET status = 'succeeded', finished_at = now(), host = 'host-1' WHERE bot_id = $1 AND id <> $2`, chief.ID, turn)
			r.wake()
			if got := r.advice()[ids["cedar"]]; got != "" {
				t.Errorf("cedar was given %q", got)
			}
			asked := r.heard(chief, "intelligence bot advise")
			if len(asked) != 2 || !strings.Contains(asked[1], ids["cedar"]) || strings.Contains(asked[1], "goes for all of them") {
				t.Fatalf("asked %q, want of cedar alone", asked)
			}
			// What it says of cedar is the group's again: it goes for a later one, not for those it has spoken of.
			if a := say("cedar", "Read the plan."); len(a.Also) != 0 {
				t.Errorf("advice on cedar goes for %v too", a.Also)
			}
			ids["sage"] = r.filed("sage")["sage"]
			r.wake()
			got := r.advice()
			if got[ids["sage"]] != "look_first Read the plan." || got[ids["clover"]] != "look_first Clover has two skills of its own." || got[ids["maple"]] != "" {
				t.Errorf("advice = %v (%v)", got, ids)
			}
			if n := len(r.heard(chief, "intelligence bot advise")); n != 2 {
				t.Errorf("asked %d times, want 2", n)
			}
		})
	}
}

// The group's advice is a later bot's also once the proposal it was given on is decided, whatever was said apart.
func TestAGroupsAdviceOutlivesTheOneItWasGivenOn(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover", "sage", "cedar")
	chief, turn := r.chief()
	ids := r.filed("maple", "clover", "sage")
	r.advise(turn, map[string]any{"id": ids["maple"], "revision": 1, "verdict": "approve", "reason": "All ready."})
	r.advise(turn, map[string]any{"id": ids["sage"], "revision": 1, "verdict": "look_first", "reason": "Sage has its own skill."})
	r.batch("approve", ids["maple"])
	later := r.filed("cedar")["cedar"]
	r.wake()
	if got, asked := r.advice()[later], r.heard(chief, "intelligence bot advise"); got != "approve All ready." || len(asked) != 0 {
		t.Errorf("cedar has %q and the primary bot was asked %q", got, asked)
	}
}

// goalTurn is a turn of Fern's at work for a new goal, in a thread of the goal's own, and the goal.
func (r *groupRig) goalTurn(title string) (turn, goal string) {
	r.t.Helper()
	turn = r.turn(r.bot)
	thread := needsValue[string](r.t, r.d, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by)
		SELECT account_id, id, $2, false, 'owner' FROM bots WHERE id = $1 RETURNING id::text`, r.bot.ID, title)
	goal = needsValue[string](r.t, r.d, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status)
		SELECT account_id, id, $2::uuid, $3, 'Move the garden bots', 'active' FROM bots WHERE id = $1 RETURNING id::text`, r.bot.ID, thread, title)
	needsExec(r.t, r.d, `UPDATE bot_turns SET goal_id = $2, thread_id = $3, kind = 'goal' WHERE id = $1`, turn, goal, thread)
	r.turnID = turn
	return turn, goal
}

// waits ends turn with its goal waiting for the owner, and lets the engine see to it.
func (r *groupRig) waits(turn, goal string) {
	r.t.Helper()
	ts := r.h.(*testServer)
	if _, err := ts.srv.bots.CheckpointGoal(r.t.Context(), ts.acct.ID, "host-1", turn, bot.CheckpointInput{GoalID: goal, Decision: "needs_input", Progress: "Filed", Reason: "Please approve the new prompts."}); err != nil {
		r.t.Fatal(err)
	}
	if _, err := ts.srv.bots.Done(r.t.Context(), ts.acct.ID, "host-1", turn, "round finished"); err != nil {
		r.t.Fatal(err)
	}
	needsExec(r.t, r.d, `UPDATE bot_turns SET finished_at = finished_at - interval '1 minute' WHERE id = $1`, turn)
	r.pass()
	if got := r.goalIs(goal); got != "needs_input" {
		r.t.Fatalf("the goal is %q, want it to wait", got)
	}
}

func (r *groupRig) goalIs(goal string) string {
	r.t.Helper()
	return needsValue[string](r.t, r.d, `SELECT status FROM bot_goals WHERE id = $1`, goal)
}

// later has the engine look again once a goal has waited long enough for word from TellAskers.
func (r *groupRig) later() {
	r.t.Helper()
	r.pass()
	r.tell()
	needsExec(r.t, r.d, `UPDATE bot_owner_posts SET closed_at = closed_at - interval '3 minutes' WHERE closed_at IS NOT NULL`)
	needsExec(r.t, r.d, `UPDATE bot_turns SET created_at = created_at - interval '3 minutes'`)
	r.pass()
}

// count is how many posts and notices of Fern's there are, and rows in Needs you.
func (r *groupRig) count() [3]int {
	r.t.Helper()
	return [3]int{needsValue[int](r.t, r.d, `SELECT count(*) FROM bot_owner_posts WHERE bot_id = $1`, r.bot.ID),
		needsValue[int](r.t, r.d, `SELECT count(*) FROM notification_events WHERE conversation_id = $1`, "bot-"+r.bot.ID), len(needsRows(r.t, r.h))}
}

func (r *groupRig) asksOf(turn, slug, id string) bot.Notified {
	r.t.Helper()
	return r.notify(turn, map[string]any{"title": "May I move " + slug + "?", "body": "Its prompt is old.", "reason": "decision", "request": id}, http.StatusOK)
}

// A goal that asks about a group the owner has a post of already waits for that post: there is no second one, and
// the goal goes on with the decision, whichever turn filed what.
func TestAGoalJoinsTheOpenPostOfItsGroup(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]bool{"another turn filed it all": false, "the goal filed its own": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newGroupRig(t, "maple", "clover")
			ids := r.filed("maple")
			if !files {
				ids["clover"] = r.filed("clover")["clover"]
			}
			first := r.asksOf(r.turnID, "maple", ids["maple"])
			turn, goal := r.goalTurn("New prompts")
			if files {
				ids["clover"] = r.filed("clover")["clover"]
			}
			if again := r.asksOf(turn, "clover", ids["clover"]); again.PostID != first.PostID || again.Notified {
				t.Fatalf("asked again = %+v, want the first post", again)
			}
			r.pass() // while the goal is still at work the post stays
			r.waits(turn, goal)
			if got := r.count(); got != [3]int{1, 1, 1} || r.state(first.PostID) != "posted " {
				t.Fatalf("posts, notices, rows = %v and the post %q, want one of each, open", got, r.state(first.PostID))
			}
			r.batch("approve", ids["maple"], ids["clover"])
			r.later()
			if got := r.count(); got != [3]int{1, 1, 0} {
				t.Errorf("decided: posts, notices, rows = %v, want no more", got)
			}
			if got := r.goalIs(goal); got != "active" {
				t.Errorf("the goal is %q, want it to go on", got)
			}
			if n := needsValue[int](t, r.d, `SELECT count(*) FROM bot_turns WHERE goal_id = $1 AND created_by = 'intelligence'`, goal); n != 1 {
				t.Errorf("the goal was told of the decision %d times, want once", n)
			}
		})
	}
}

// A goal that joins a post older than an earlier question of its own, answered since, goes on with the decision.
func TestAGoalWithAnEarlierAnswerJoinsAnOlderPost(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover")
	ids := r.filed("maple", "clover")
	first := r.asksOf(r.turnID, "maple", ids["maple"])
	turn, goal := r.goalTurn("New prompts")
	r.waits(turn, goal) // a question of its own, behind the group's
	thread := needsValue[string](t, r.d, `SELECT thread_id::text FROM bot_goals WHERE id = $1`, goal)
	r.owner(http.MethodPost, "/api/bots/fern/messages", jsonBody(t, map[string]any{"text": "Go ahead.", "threadId": thread}), http.StatusCreated, nil)
	turn = needsValue[string](t, r.d, `SELECT id::text FROM bot_turns WHERE goal_id = $1 ORDER BY created_at DESC LIMIT 1`, goal)
	ts := r.h.(*testServer)
	if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, turn, "host-1", "agent-"+turn[:8]); err != nil {
		t.Fatal(err)
	}
	if again := r.asksOf(turn, "clover", ids["clover"]); again.PostID != first.PostID {
		t.Fatalf("asked of clover = %+v, want the group's post", again)
	}
	r.waits(turn, goal)
	if got := needsValue[string](t, r.d, `SELECT string_agg(status, ' ' ORDER BY created_at) FROM bot_owner_posts WHERE goal_id = $1`, goal); got != "posted answered" {
		t.Fatalf("the goal's posts are %q, want the older one open and its own answered", got)
	}
	r.batch("approve", ids["maple"], ids["clover"])
	r.later()
	if got, rows := r.goalIs(goal), needsRows(t, r.h); got != "active" || len(rows) != 0 {
		t.Errorf("the goal is %q with the rows %+v, want it to go on", got, rows)
	}
	if n := len(r.heard(r.bot, "in the post")); n != 1 {
		t.Errorf("the goal was told of the decision %d times, want once", n)
	}
}

// What the owner writes to a post that a goal joined goes to the goal and to the thread that asked in it.
func TestTheAnswerToAJoinedPostGoesToBoth(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover")
	ids := r.filed("maple", "clover")
	first := r.asksOf(r.turnID, "maple", ids["maple"])
	turn, goal := r.goalTurn("New prompts")
	r.asksOf(turn, "clover", ids["clover"])
	r.waits(turn, goal)
	r.owner(http.MethodPost, "/api/bots/fern/messages", jsonBody(t, map[string]any{"text": "After the frost.", "postId": first.PostID}), http.StatusCreated, nil)
	threads := needsValue[[]string](t, r.d, `SELECT array_agg(thread_id::text ORDER BY thread_id::text) FROM bot_messages WHERE body = 'After the frost.' AND copy_of_message_id IS NOT NULL`)
	want := []string{needsValue[string](t, r.d, `SELECT thread_id::text FROM bot_goals WHERE id = $1`, goal), r.bot.BackgroundThreadID}
	slices.Sort(want)
	if !slices.Equal(threads, want) || r.goalIs(goal) != "active" || r.state(first.PostID) != "answered " {
		t.Errorf("the answer is in %v (want %v), the goal %q, the post %q", threads, want, r.goalIs(goal), r.state(first.PostID))
	}
}

// A post that a goal joined is still the question of what asked in it when the goal no longer waits.
func TestAPostOutlivesTheGoalThatJoinedIt(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]string{"canceled": "canceled", "gone on": "active"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newGroupRig(t, "maple", "clover")
			ids := r.filed("maple", "clover")
			first := r.asksOf(r.turnID, "maple", ids["maple"])
			turn, goal := r.goalTurn("New prompts")
			r.asksOf(turn, "clover", ids["clover"])
			r.waits(turn, goal)
			needsExec(t, r.d, `UPDATE bot_goals SET status = $2 WHERE id = $1`, goal, status)
			r.pass()
			if got := r.state(first.PostID); got != "posted " {
				t.Errorf("the post is %q, want it open", got)
			}
		})
	}
}

// A post is one goal's: another goal that asks about the group waits by a post of its own, of which the owner is not
// told while the first is open, and both goals go on with the decision.
func TestTwoGoalsThatAskAboutOneGroupBothGoOn(t *testing.T) {
	t.Parallel()
	r := newGroupRig(t, "maple", "clover")
	ids := r.filed("maple", "clover")
	turn, goal := r.goalTurn("New prompts")
	first := r.asksOf(turn, "maple", ids["maple"])
	r.waits(turn, goal)
	turn2, goal2 := r.goalTurn("Old prompts")
	second := r.asksOf(turn2, "clover", ids["clover"])
	if second.PostID == first.PostID || second.Post != bot.PostWaiting || second.Notified {
		t.Fatalf("the second goal's post = %+v, want its own, that waits", second)
	}
	r.waits(turn2, goal2)
	if got := r.count(); got != [3]int{2, 1, 1} {
		t.Fatalf("posts, notices, rows = %v, want one notice and one row", got)
	}
	r.batch("approve", ids["maple"], ids["clover"])
	r.later()
	if got := r.count(); got != [3]int{2, 1, 0} {
		t.Errorf("decided: posts, notices, rows = %v, want no more", got)
	}
	for _, g := range []string{goal, goal2} {
		if got := r.goalIs(g); got == "needs_input" {
			t.Errorf("goal %s still waits", g)
		}
	}
}
