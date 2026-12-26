package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// Allowing emergency notices is said in plain words and is the owner's alone, for one bot and for a
// group, also beside another change. Taking them away is no grant: the card does not say Owner only, and
// a token that may approve changes to bots may approve it.
func TestBotUpdateEmergencyNoticesArePlainAndOwnerOnly(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	for _, slug := range []string{"fern", "maple", "clover"} {
		createLegacyBotForTest(t, h, slug, strings.ToUpper(slug[:1])+slug[1:], "", false)
	}
	_, tok := issueAgentTokenGranting(t, h, key,
		`{"scope":"all","actions":["proposal-approve","proposal-approve-privileged","proposal-reject"],"ttl":"2h","reason":"Review proposals"}`, `{}`)
	knownApprover(t, d)
	filer := map[string]string{workflow.AgentHeader: knownFiler}
	tokHdr := map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "application/json", workflow.AgentHeader: "reviewer-agent"}
	allowed := func() int {
		return needsValue[int](t, d, `SELECT count(*)::int FROM bots WHERE allow_emergency_notices`)
	}
	ownerOnly := func(id string) bool {
		return needsValue[bool](t, d, `SELECT owner_only FROM bot_update_proposal_groups WHERE proposal_id = $1`, id)
	}
	change := func(on bool) map[string]any { return map[string]any{"allowEmergencyNotices": on} }

	p1 := proposeBotUpdateForTest(t, h, key, "fern", "Let Fern wake you", change(true), nil, filer)
	p2 := proposeBotUpdateForTest(t, h, key, "maple", "Let Maple wake you", change(true), nil, filer)
	card := drawnGroup(t, h, p1, p2)
	row := needsRows(t, h)[0]
	if !row.BotUpdate.OwnerOnly || !ownerOnly(p1) || !ownerOnly(p2) {
		t.Errorf("the group's OwnerOnly = %v, in SQL %v and %v, want true", row.BotUpdate.OwnerOnly, ownerOnly(p1), ownerOnly(p2))
	}
	if len(row.BotUpdate.Changes) != 1 {
		t.Fatalf("changes = %+v, want one", row.BotUpdate.Changes)
	}
	if ch := row.BotUpdate.Changes[0]; ch.Key != "allowEmergencyNotices" || ch.Label != "Emergency notices" || ch.Old != "false" || ch.New != "true" || !ch.OwnerOnly ||
		!strings.HasPrefix(ch.Effect, "Lets the bot send emergency notices") || !strings.Contains(ch.Effect, "day and night") {
		t.Errorf("change = %+v, want it in plain words, false to true, owner only", ch)
	}
	if !strings.Contains(row.Text, "Lets the bot send emergency notices") {
		t.Errorf("the row says %q", row.Text)
	}
	if page := call(t, h, http.MethodGet, "/workflow-proposals/"+p1, "", nil).Body.String(); !strings.Contains(page, "Owner only") || !strings.Contains(page, "Lets the bot send emergency notices") {
		t.Error("the proposal's page does not say what it does and that it is the owner's only")
	}

	// no agent's token approves it, as a group or one by one
	batch, _ := json.Marshal(card)
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals/approve-batch", string(batch), tokHdr); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Errorf("token on approve-batch = %d %s, want 401 or 403", rec.Code, rec.Body)
	}
	// nor beside a change that it may approve
	p3 := proposeBotUpdateForTest(t, h, key, "clover", "More turns, and wake you", map[string]any{"allowEmergencyNotices": true, "maxTurns": 3}, nil, filer)
	if !ownerOnly(p3) {
		t.Error("emergency notices beside another change are not owner only")
	}
	for _, id := range []string{p1, p2, p3} {
		if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/approve", `{}`, tokHdr); rec.Code != http.StatusForbidden {
			t.Errorf("token on proposal %s = %d %s, want 403", id, rec.Code, rec.Body)
		} else if !strings.Contains(rec.Body.String(), "only the owner can approve a proposal that grants emergency notice permission") {
			t.Errorf("token on proposal %s is refused for another reason: %s", id, rec.Body)
		}
	}
	if n := allowed(); n != 0 {
		t.Fatalf("%d bots may send emergency notices after a token was refused", n)
	}
	rec := call(t, h, http.MethodPost, "/api/workflow-proposals/approve-batch", string(batch), sameOriginFetch)
	if rec.Code != http.StatusOK || allowed() != 2 {
		t.Fatalf("the owner's approval = %d %s, and %d bots allowed, want 2", rec.Code, rec.Body, allowed())
	}

	off := proposeBotUpdateForTest(t, h, key, "fern", "Let the owner sleep", change(false), nil, filer)
	n := needOf(needsRows(t, h), off)
	if n == nil || n.BotUpdate == nil || n.BotUpdate.OwnerOnly || ownerOnly(off) || !strings.HasPrefix(n.BotUpdate.Changes[0].Effect, "Stops the bot from sending emergency notices") {
		t.Fatalf("taking them away = %+v", n)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+off+"/approve", `{}`, tokHdr); rec.Code != http.StatusOK || allowed() != 1 {
		t.Errorf("a token takes them away = %d %s, and %d bots allowed, want 1", rec.Code, rec.Body, allowed())
	}
}

// A decision about one bot's change is the row of the group that change is in, whichever of its proposals
// the row goes by, and says which bot it is about. Deciding the others leaves the post open; deciding that
// one closes it.
func TestAPostAboutOneOfAGroupIsTheGroupsRow(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	turn := r.turn(r.bot)
	filer := map[string]string{workflow.AgentHeader: "agent-" + turn[:8]}
	ids := map[string]string{}
	for _, slug := range []string{"maple", "clover", "cedar"} {
		createLegacyBotForTest(t, r.h, slug, strings.ToUpper(slug[:1])+slug[1:], "", true)
		ids[slug] = proposeBotUpdateForTest(t, r.h, r.key, slug, "Move "+slug, map[string]any{"legacyPrompt": false}, nil, filer)
	}
	card := drawnGroup(t, r.h, ids["maple"], ids["clover"], ids["cedar"])
	lead := needsRows(t, r.h)[0].ID
	about := "maple"
	if ids[about] == lead {
		about = "clover"
	}
	post := r.asks(r.bot, "May I move it?", "Its old prompt is long.", ids[about])
	next := r.asks(r.bot, "Which day?", "Friday or Monday?", "")
	rows := needsRows(t, r.h)
	if len(rows) != 1 || rows[0].ID != lead || rows[0].GroupCount != 3 || needOf(rows, post.PostID) != nil {
		t.Fatalf("rows = %+v, want the group's one, by the same proposal", rows)
	}
	if n := rows[0]; n.PostID != post.PostID || n.PostRequestID != ids[about] || n.PostBotName != "Fern" || !strings.HasPrefix(n.PostText, "May I move it? Its old") || n.Waiting != 1 ||
		n.Asker != "Fern" || n.AskerKind != "bot" || !n.AskerVerified || n.BotID != r.bot.ID {
		t.Fatalf("row = %+v, want Fern's words about %s, and that one more waits", n, about)
	}
	if n := needsValue[int](t, r.d, `SELECT count(*) FROM needs_you WHERE NOT older`); n != 1 {
		t.Errorf("the count = %d, want 1", n)
	}

	others := approveProposalsBatchRequest{Revisions: map[string]int{}}
	for _, id := range card.IDs {
		if id != ids[about] {
			others.IDs, others.Revisions[id] = append(others.IDs, id), card.Revisions[id]
		}
	}
	batch, _ := json.Marshal(others)
	r.owner(http.MethodPost, "/api/workflow-proposals/approve-batch", string(batch), http.StatusOK, nil)
	if got := r.state(post.PostID); got != "posted " {
		t.Errorf("the others approved, the post is %q, want it open", got)
	}
	r.pass()
	r.wantNotice(post.EventID, false)
	rows = needsRows(t, r.h)
	if len(rows) != 1 || rows[0].ID != ids[about] || rows[0].GroupCount != 1 || rows[0].PostID != post.PostID {
		t.Fatalf("rows = %+v, want the one left, with the words", rows)
	}
	batch, _ = json.Marshal(map[string]any{"ids": []string{ids[about]}, "reason": "Not now"})
	r.owner(http.MethodPost, "/api/workflow-proposals/reject-batch", string(batch), http.StatusOK, nil)
	if got := r.state(post.PostID); got != "withdrawn not_now" {
		t.Errorf("turned down, the post is %q", got)
	}
	r.pass()
	r.wantNotice(post.EventID, true)
	if n := needOf(needsRows(t, r.h), next.PostID); n == nil || n.Kind != "decision" {
		t.Errorf("the next decision's row = %+v", n)
	}
}

// Of several posts about a group the open one's words are shown, not those of one that waits behind it.
func TestTheOpenPostOfAGroupIsItsWords(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	turn := r.turn(r.bot)
	filer := map[string]string{workflow.AgentHeader: "agent-" + turn[:8]}
	var ids []string
	for _, slug := range []string{"maple", "clover"} {
		createLegacyBotForTest(t, r.h, slug, slug, "", true)
		ids = append(ids, proposeBotUpdateForTest(t, r.h, r.key, slug, "Move "+slug, map[string]any{"legacyPrompt": false}, nil, filer))
	}
	open := r.asks(r.bot, "May I move maple?", "Its old prompt is long.", ids[0])
	// a second one is the first now (TestAGroupHasOnePostAndOneNotice); a server from before that left it waiting
	needsExec(t, r.d, `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body, request_kind, request_id)
		SELECT account_id, id, 'decision', 'waiting', 'May I move clover?', 'It is like maple.', 'proposal', $2::uuid FROM bots WHERE id = $1`, r.bot.ID, ids[1])
	rows := needsRows(t, r.h)
	if len(rows) != 1 || rows[0].PostID != open.PostID || rows[0].PostRequestID != ids[0] || rows[0].Waiting != 0 {
		t.Fatalf("rows = %+v, want the open post's words, and no other said to wait: the group is its row too", rows)
	}
}

// A change to a bot that was filed without a name is the bot's whose post asks for it, as for any request;
// an equal one that no post names stays the unknown asker's, in a row of its own. One filed under another
// name is not the bot's.
func TestAPostSaysWhoAsksForABotChange(t *testing.T) {
	t.Parallel()
	r := newPostRig(t)
	ids := map[string]string{}
	for slug, by := range map[string]string{"maple": "", "clover": "", "cedar": "Garden helper"} {
		createLegacyBotForTest(t, r.h, slug, slug, "", true)
		ids[slug] = proposeBotUpdateForTest(t, r.h, r.key, slug, "Move "+slug, map[string]any{"legacyPrompt": false}, map[string]any{"proposedBy": by}, nil)
	}
	r.asks(r.bot, "May I move maple?", "Its old prompt is long.", ids["maple"])
	r.asks(r.bot, "And cedar?", "Someone else asks for it, and I agree.", ids["cedar"])
	rows := needsRows(t, r.h)
	if len(rows) != 3 {
		t.Fatalf("rows = %+v, want three", rows)
	}
	for slug, want := range map[string]string{"maple": "Fern bot true", "clover": "Unknown asker unknown false", "cedar": "Garden helper claimed false"} {
		n := needOf(rows, ids[slug])
		if n == nil {
			t.Fatalf("no row for %s", slug)
		}
		got := n.Asker + " " + n.AskerKind + " " + map[bool]string{true: "true", false: "false"}[n.AskerVerified]
		if got != want || (n.BotID == r.bot.ID) != (slug == "maple") {
			t.Errorf("%s is asked by %q (bot %q), want %q", slug, got, n.BotID, want)
		}
	}
}
