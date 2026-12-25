package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func archivable(t *testing.T, h http.Handler, slug, name string, primary bool) bot.Bot {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"slug": slug, "name": name, "primary": primary, "provider": "claude", "model": "claude-opus-5-5",
		"bgProvider": "claude", "bgModel": "claude-haiku-5-5", "files": map[string]string{"NOTES.md": "The ferry leaves at nine."}})
	rec := call(t, h, http.MethodPost, "/api/bots", string(body), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create %s = %d %s", slug, rec.Code, rec.Body)
	}
	var b bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &b)
	return b
}

func archiveOf(t *testing.T, h http.Handler, b bot.Bot) {
	t.Helper()
	if rec := call(t, h, http.MethodDelete, "/api/bots/"+b.ID, "", sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("archive = %d %s", rec.Code, rec.Body)
	}
}

// proposeBot files a bot proposal with host key key, as agent agentID, and answers its id.
func proposeBot(t *testing.T, h http.Handler, key, agentID string, body map[string]any) string {
	t.Helper()
	b, _ := json.Marshal(body)
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(b),
		map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json", workflow.AgentHeader: agentID})
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose %v = %d %s", body, rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &out)
	return out.ID
}

func (s *testServer) botIs(t *testing.T, id string) (state string) {
	t.Helper()
	if err := s.d.Owner.QueryRow(t.Context(), `SELECT concat_ws(' ', slug, status, CASE WHEN is_primary THEN 'primary' END, CASE WHEN deleted_at IS NOT NULL THEN 'deleted' END) FROM bots WHERE id = $1`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func (s *testServer) proposalIs(t *testing.T, id string) (state string) {
	t.Helper()
	if err := s.d.Owner.QueryRow(t.Context(), `SELECT effective_status FROM workflow_proposal_status WHERE id = $1`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestUnarchiveRoute(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	b := archivable(t, h, "scout", "Scout", true)
	archiveOf(t, h, b)
	url := "/api/bots/" + b.ID + "/unarchive"

	// a token for archiving, whenever approved, does not bring bots back
	for _, actions := range [][]string{{"bot_delete"}, {"bot_edit", "bot_delete", "create", "input"}} {
		if rec := call(t, anon(h), http.MethodPost, url, `{}`, tokenJSON(botToken(t, h, ts.acct.ID, actions...))); rec.Code != http.StatusForbidden {
			t.Errorf("unarchive with %v = %d %s, want 403", actions, rec.Code, rec.Body)
		}
	}
	if rec := call(t, anon(h), http.MethodPost, url, `{}`, hostJSON(keyOf(t, h, "host-1"))); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Errorf("unarchive with a host key = %d %s", rec.Code, rec.Body)
	}
	other := extraAccountFor(t, h, "other")
	if rec := call(t, anon(h), http.MethodPost, url, `{}`, tokenJSON(botToken(t, h, other.ID, "bot_unarchive"))); rec.Code != http.StatusNotFound {
		t.Errorf("another account's unarchive = %d %s, want 404", rec.Code, rec.Body)
	}
	if got := ts.botIs(t, b.ID); got != "scout archived deleted" {
		t.Fatalf("after refusals the bot is %q", got)
	}

	for i, want := range []bool{false, true} { // the second tap changes nothing
		rec := call(t, h, http.MethodPost, url, `{}`, sameOriginFetch)
		var out bot.Unarchived
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Already != want || out.Bot.ID != b.ID || out.Notes == nil {
			t.Fatalf("tap %d = %d %s", i, rec.Code, rec.Body)
		}
	}
	if got := ts.botIs(t, b.ID); got != "scout active primary" {
		t.Errorf("back it is %q", got)
	}

	// its short name taken: refused as it is, taken under another
	archiveOf(t, h, b)
	archivable(t, h, "scout", "New Scout", false)
	if rec := call(t, h, http.MethodPost, url, `{}`, sameOriginFetch); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "“New Scout” has the short name scout now, so nothing was changed.") {
		t.Errorf("taken = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, url, `{"slug":"scout-2"}`, tokenJSON(botToken(t, h, ts.acct.ID, "bot_unarchive"))); rec.Code != http.StatusOK {
		t.Errorf("under another name = %d %s", rec.Code, rec.Body)
	}
	if got := ts.botIs(t, b.ID); got != "scout-2 active primary" {
		t.Errorf("back it is %q", got)
	}
}

func TestUnarchiveProposal(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport()) // its agents, one of which files
	key := keyOf(t, h, "host-1")
	b := archivable(t, h, "scout", "Scout", false)
	if rec := call(t, h, http.MethodPost, "/api/bots/scout/routines", `{"name":"Hourly","instructions":"Check.","every":"1h"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("routine = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/scout/goals", `{"objective":"Watch the ferry"}`, sameOriginFetch); rec.Code >= 300 {
		t.Fatalf("goal = %d %s", rec.Code, rec.Body)
	}
	ask := map[string]any{"operation": "bot_unarchive", "botId": "scout", "summary": "Bring Scout back"}
	raw, _ := json.Marshal(ask)
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(raw), hostJSON(key)); rec.Code != http.StatusConflict {
		t.Errorf("propose for a live bot = %d %s, want 409", rec.Code, rec.Body)
	}
	archiveOf(t, h, b)

	stale := proposeBot(t, h, key, "agent-1", ask)
	page := call(t, h, http.MethodGet, "/workflow-proposals/"+stale, "", nil)
	for _, want := range []string{"What comes back", "Its chat, files and settings", "1 routine: 1 active", "What does not", "Its goals must be given again.", "/bots/" + b.ID} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("the card does not say %q", want)
		}
	}
	// brought back and archived again: the card is out of date
	if rec := call(t, h, http.MethodPost, "/api/bots/scout/unarchive", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("unarchive = %d %s", rec.Code, rec.Body)
	}
	if got := ts.proposalIs(t, stale); got != "stale" {
		t.Errorf("once it is back the proposal is %s, want stale", got)
	}
	archiveOf(t, h, b)
	if got := ts.proposalIs(t, stale); got != "stale" {
		t.Errorf("once it is archived again the proposal is %s, want stale", got)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+stale+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Errorf("approve the stale one = %d %s, want 409", rec.Code, rec.Body)
	}

	// neither the agent that filed it nor a token without the privileged permission approves it
	id := proposeBot(t, h, key, "agent-helper", ask)
	for _, actions := range [][]string{{"proposal-approve"}, {"proposal-approve", "bot_unarchive", "bot_delete"}, {"proposal-approve", "proposal-approve-privileged"}} {
		if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/approve", `{}`, tokenJSON(botToken(t, h, ts.acct.ID, actions...))); rec.Code != http.StatusForbidden {
			t.Errorf("approve with %v = %d %s, want 403", actions, rec.Code, rec.Body)
		}
	}
	if got := ts.botIs(t, b.ID); got != "scout archived deleted" {
		t.Fatalf("after refusals the bot is %q", got)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	if got := ts.botIs(t, b.ID); got != "scout active" {
		t.Errorf("approved it is %q", got)
	}
	if rec := call(t, h, http.MethodGet, "/workflow-proposals/"+id, "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "The bot is back.") {
		t.Errorf("the applied card = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("undo = %d %s", rec.Code, rec.Body)
	}
	if got := ts.botIs(t, b.ID); got != "scout archived deleted" {
		t.Errorf("undone it is %q", got)
	}

	// another agent's token with the privileged permission may, as for bot_delete
	id = proposeBot(t, h, key, knownFiler, ask)
	approver := botToken(t, h, ts.acct.ID, "proposal-approve", "proposal-approve-privileged")
	knownApprover(t, ts.d)
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/approve", `{}`, tokenJSON(approver)); rec.Code != http.StatusOK {
		t.Errorf("approve with the privileged permission = %d %s", rec.Code, rec.Body)
	}

	// a taken short name: refused when proposed, or as it is approved; proposed under another it works
	archiveOf(t, h, b)
	id = proposeBot(t, h, key, knownFiler, ask)
	archivable(t, h, "scout", "New Scout", false)
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "New Scout") {
		t.Errorf("approve with its name taken = %d %s, want 409", rec.Code, rec.Body)
	}
	if got := ts.botIs(t, b.ID); got != "scout archived deleted" {
		t.Errorf("refused it is %q", got)
	}
	ask["bot"] = map[string]any{"slug": "scout-2"}
	id = proposeBot(t, h, key, knownFiler, ask)
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Errorf("approve under another name = %d %s", rec.Code, rec.Body)
	}
	if got := ts.botIs(t, b.ID); got != "scout-2 active" {
		t.Errorf("approved it is %q", got)
	}
}

// TestBotNeverBringsABotBackAlone: a bot may ask, but neither its session nor its turn decides.
func TestBotNeverBringsABotBackAlone(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := archivable(t, h, "scout", "Scout", false)
	archiveOf(t, h, b)
	_, turn := startedBotTurn(t, h, "asking-bot")
	turnURL := "/api/bot-turns/" + turn
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/agent-session", `{"op":"request","scope":"all","actions":["bot_unarchive"],"ttl":"1d","reason":"Bring bots back"}`, hostJSON(key)); rec.Code != http.StatusBadRequest {
		t.Errorf("a session with bot_unarchive = %d %s, want 400", rec.Code, rec.Body)
	}
	grantBotSession(t, h, key, turn, `{"op":"request","scope":"all","actions":["proposal-approve","proposal-approve-privileged"],"ttl":"1d","reason":"Approve proposals"}`)
	for _, agent := range []string{"bot:asking-bot", "agent-other"} { // its own, and another's
		id := proposeBot(t, h, key, agent, map[string]any{"operation": "bot_unarchive", "botId": b.ID, "summary": "Bring Scout back", "proposedBy": agent})
		if rec := call(t, anon(h), http.MethodPost, turnURL+"/proposals/"+id+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusForbidden {
			t.Errorf("a bot approves the proposal of %s = %d %s, want 403", agent, rec.Code, rec.Body)
		}
	}
	if got := ts.botIs(t, b.ID); got != "scout archived deleted" {
		t.Errorf("the bot is %q", got)
	}
}

// TestUndoBotDeleteKeepsTheNewPrimary: Undo of an archive takes the title from no bot that has it now.
func TestUndoBotDeleteKeepsTheNewPrimary(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	key := keyOf(t, h, "host-1")
	for _, newOne := range []bool{false, true} {
		b := archivable(t, h, "first", "First", true)
		id := proposeBot(t, h, key, "agent-1", map[string]any{"operation": "bot_delete", "botId": b.ID, "summary": "Archive First"})
		if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("approve = %d %s", rec.Code, rec.Body)
		}
		want := "first active primary"
		var next bot.Bot
		if newOne {
			next, want = archivable(t, h, "second", "Second", true), "first active"
		}
		if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("undo = %d %s", rec.Code, rec.Body)
		}
		if got := ts.botIs(t, b.ID); got != want {
			t.Errorf("after Undo it is %q, want %q", got, want)
		}
		if newOne && ts.botIs(t, next.ID) != "second active primary" {
			t.Errorf("the new primary is %q", ts.botIs(t, next.ID))
		}
		archiveOf(t, h, b)
	}
}

// TestUndoBotDeleteSaysWhatDidNotComeBack: the undone card names what is not as it was, and only then.
func TestUndoBotDeleteSaysWhatDidNotComeBack(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	key := keyOf(t, h, "host-1")
	const whole, heading = "The prior bot state is back.", "What did not come back"
	undone := func(b bot.Bot, meanwhile func()) string {
		t.Helper()
		id := proposeBot(t, h, key, "agent-1", map[string]any{"operation": "bot_delete", "botId": b.ID, "summary": "Archive it"})
		if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("approve = %d %s", rec.Code, rec.Body)
		}
		meanwhile()
		if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("undo = %d %s", rec.Code, rec.Body)
		}
		rec := call(t, h, http.MethodGet, "/workflow-proposals/"+id, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("card = %d", rec.Code)
		}
		return rec.Body.String()
	}

	first := archivable(t, h, "first", "First", true)
	page := undone(first, func() {})
	if !strings.Contains(page, whole) || strings.Contains(page, heading) {
		t.Errorf("nothing was lost, yet the card says so")
	}

	if rec := call(t, h, http.MethodPost, "/api/bots/first/goals", `{"objective":"Watch the ferry"}`, sameOriginFetch); rec.Code >= 300 {
		t.Fatalf("goal = %d %s", rec.Code, rec.Body)
	}
	page = undone(first, func() { archivable(t, h, "second", "Second", true) })
	for _, want := range []string{heading, "“Second” is the primary bot now, and stays it.", "Its goals must be given again."} {
		if !strings.Contains(page, want) {
			t.Errorf("the undone card does not say %q", want)
		}
	}
	if strings.Contains(page, whole) {
		t.Errorf("the undone card says %q", whole)
	}
	if got := ts.botIs(t, first.ID); got != "first active" {
		t.Errorf("the bot is %q", got)
	}
}
