package web

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/html"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func htmlAttr(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val, true
		}
	}
	return "", false
}

func htmlFind(n *html.Node, key, val string) *html.Node {
	if v, ok := htmlAttr(n, key); ok && v == val {
		return n
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if f := htmlFind(c, key, val); f != nil {
			return f
		}
	}
	return nil
}

// shownText is n's text as it reads before anything is opened or run: a closed <details> gives only
// its summary, and hidden elements, styles and scripts give nothing.
func shownText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
			return
		}
		if n.Type == html.ElementNode {
			if _, hidden := htmlAttr(n, "hidden"); hidden || n.Data == "style" || n.Data == "script" || n.Data == "datalist" {
				return
			}
			if _, open := htmlAttr(n, "open"); n.Data == "details" && !open {
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					if c.Data == "summary" {
						walk(c)
					}
				}
				return
			}
			b.WriteString(" ")
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return strings.Join(strings.Fields(b.String()), " ")
}

func shownAll(n *html.Node) string {
	var b strings.Builder
	for c := range n.Descendants() {
		if c.Type == html.TextNode && c.Parent.Data != "style" && c.Parent.Data != "script" {
			b.WriteString(c.Data + " ")
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func tokenPage(t *testing.T, h http.Handler, path string) *html.Node {
	t.Helper()
	rec := get(t, h, path, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
	}
	doc, err := html.Parse(strings.NewReader(rec.Body.String()))
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// tokenOn is the page's one element for token id.
func tokenOn(t *testing.T, doc *html.Node, id string) *html.Node {
	t.Helper()
	n := htmlFind(doc, "id", "token-"+id)
	if n == nil {
		t.Fatalf("the page has no #token-%s", id)
	}
	return n
}

// TestAgentTokenWordsFollowTheEnforcement: every action a token can carry has plain words at every
// scope, and what they say of bots is exactly what bot.TokenGrants and bot.TokenScopeAllows let
// through, so a bot power added to an action cannot go unsaid.
func TestAgentTokenWordsFollowTheEnforcement(t *testing.T) {
	t.Parallel()
	for _, action := range workflow.AgentTokenActions {
		for _, scope := range agentTokenScopes {
			for _, session := range []bool{false, true} {
				p := agentTokenPowerOf(action, scope, session)
				if p.Title == "" || p.Title == action || len(p.Text(scope)) < 20 {
					t.Errorf("%s at scope %s has no plain words: %+v", action, scope, p)
				}
				for botAction, needs := range bot.TokenGrants {
					words := botActionWords[botAction]
					if words == "" {
						t.Fatalf("bot action %s has no plain words", botAction)
					}
					// A bot's session has no bearer token, and the bot routes take nothing else. No token
					// carries launch with the scope the bot routes need.
					may := slices.Contains(needs, action) && bot.TokenScopeAllows(scope) == nil && !session && action != workflow.AgentTokenLaunch
					if says := strings.Contains(p.Text(scope), words); says != may {
						t.Errorf("%s at scope %s (session %v): says %q = %v, the server allows it = %v", action, scope, session, words, says, may)
					}
				}
			}
		}
	}
	for _, risky := range []string{workflow.AgentTokenLaunch, workflow.AgentTokenCreate, workflow.AgentTokenBotEdit, workflow.AgentTokenBotDelete,
		workflow.AgentTokenProposalApprove, workflow.AgentTokenProposalApprovePrivileged,
		workflow.AgentTokenProposalAutoApprove, workflow.AgentTokenProposalAutoApprovePrivileged} {
		if agentTokenPowerOf(risky, "all", false).Risk == "" {
			t.Errorf("%s is not marked as a risk", risky)
		}
	}
	for scope, want := range map[string]string{"run": "covers nothing", "workflow": "change or delete that workflow", "all": "any workflow or bot"} {
		if got := agentTokenPowerOf(workflow.AgentTokenProposalApprovePrivileged, scope, false).Text(scope); !strings.Contains(strings.ToLower(got), want) {
			t.Errorf("privileged approval at scope %s = %q, want %q", scope, got, want)
		}
	}
	if got := agentTokenPowerOf(workflow.AgentTokenProposalApprovePrivileged, "all", true).Text("all"); !strings.Contains(got, "Never a bot") {
		t.Errorf("a bot's session never approves a bot change, but the words are %q", got)
	}
	// A separate repository grant can start even a newly created workflow.
	create := agentTokenPowerOf(workflow.AgentTokenCreate, "repo", false).Text("repo")
	if !strings.Contains(create, "proposal-auto-approve") || strings.Contains(create, "this token cannot start them") {
		t.Errorf("create with a repository grant = %q", create)
	}
}

// insertTokenAsk adds a pending request straight to the database (any actions and scope).
func insertTokenAsk(t *testing.T, d dbtest.DB, acct int64, scope, value string, actions []string) string {
	t.Helper()
	var id string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope,
			requested_scope_value, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at)
		VALUES ($1, 'host-1', 'agent-helper', 'Made-up reason', $2, $3, $4, 3600, gen_random_uuid()::text, now() + interval '1 day') RETURNING id::text`,
		acct, scope, value, actions).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestAgentTokenPendingCardHidesNothingAsked: a pending card shows every action asked for, in plain
// words with its reach and risk, before anything is opened, for every action there is.
func TestAgentTokenPendingCardHidesNothingAsked(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	acct := h.(*testServer).fixture.acct.ID
	wf := createWorkflow(t, h, workflow.Starting)
	for _, action := range workflow.AgentTokenActions {
		scope, value := "all", ""
		switch action { // never for the whole account
		case workflow.AgentTokenLaunch, workflow.AgentTokenProposalAutoApprove, workflow.AgentTokenProposalAutoApprovePrivileged:
			scope, value = "workflow", wf
		}
		asked := []string{action}
		switch action { // never one without the other
		case workflow.AgentTokenProposalApprovePrivileged:
			asked = append(asked, workflow.AgentTokenProposalApprove)
		case workflow.AgentTokenProposalAutoApprovePrivileged:
			asked = append(asked, workflow.AgentTokenProposalAutoApprove)
		}
		id := insertTokenAsk(t, d, acct, scope, value, asked)
		card := tokenOn(t, tokenPage(t, h, "/agent-tokens"), id)
		shown := shownText(card)
		p := agentTokenPowerOf(action, scope, false)
		for _, want := range []string{p.Title, p.Text(scope), p.Risk, "1 hour", "Made-up reason", "Approve", "Not now"} {
			if !strings.Contains(shown, want) {
				t.Errorf("%s: a closed card does not show %q:\n%s", action, want, shown)
			}
		}
		for _, other := range workflow.AgentTokenActions {
			if text := agentTokenPowerOf(other, scope, false).Text(scope); !slices.Contains(asked, other) && strings.Contains(shown, text) {
				t.Errorf("%s: a closed card shows %s, which was not asked for", action, other)
			}
		}
		if action == workflow.AgentTokenLaunch && !strings.Contains(shown, "any repository") {
			t.Errorf("launch with no repository limit does not warn: %s", shown)
		}
		needsExec(t, d, `DELETE FROM agent_approval_tokens WHERE id = $1`, id)
	}
}

// TestAgentTokenUnknownActionShowsItsRawName: an action this page has no words for shows its raw
// name and a warning on the closed card, and stays checked in the form.
func TestAgentTokenUnknownActionShowsItsRawName(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	needsExec(t, d, `ALTER TABLE agent_approval_tokens DROP CONSTRAINT agent_approval_tokens_requested_actions_check`)
	id := insertTokenAsk(t, d, h.(*testServer).fixture.acct.ID, "all", "", []string{"input", "teleport"})
	card := tokenOn(t, tokenPage(t, h, "/agent-tokens"), id)
	shown := shownText(card)
	if !strings.Contains(shown, "teleport") || !strings.Contains(shown, "does not know what this allows") {
		t.Errorf("the closed card hides an unknown action: %s", shown)
	}
	box := htmlFind(card, "value", "teleport")
	if box == nil {
		t.Fatal("the form leaves the unknown action out")
	}
	if _, checked := htmlAttr(box, "checked"); !checked {
		t.Error("the unknown action, which was asked for, does not start checked")
	}
}

// TestAgentTokenLongWorkflowListKeepsItsCountAndWarning: a long selection folds, with its count and
// the any-repository warning still showing.
func TestAgentTokenLongWorkflowListKeepsItsCountAndWarning(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	var ids []string
	for i := range 9 {
		id := createWorkflow(t, h, workflow.Starting)
		needsExec(t, d, `UPDATE workflows SET name = $2 WHERE id = $1`, id, fmt.Sprintf("Garden job %d", i+1))
		ids = append(ids, id)
	}
	req := requestAgentToken(t, h, key, `{"scope":"workflows","workflows":["`+strings.Join(ids, `","`)+`"],"actions":["launch"]}`)
	shown := shownText(tokenOn(t, tokenPage(t, h, "/agent-tokens"), req.ID))
	for _, want := range []string{"9 workflows", "any repository it names", "all 9"} {
		if !strings.Contains(shown, want) {
			t.Errorf("the closed card lacks %q: %s", want, shown)
		}
	}
	if strings.Contains(shown, "Garden job 9") {
		t.Errorf("a list of 9 workflows does not fold: %s", shown)
	}
}

// TestAgentTokenLinkFindsEveryToken: /agent-tokens?token=<id>, where the page's script sends a
// #token-<id> it does not hold, shows that token however old it is and whatever became of it; a
// live one older than 200 newer tokens is on the page anyway, to revoke; and an id the account does
// not have says so.
func TestAgentTokenLinkFindsEveryToken(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	run := askedRun(t, h, host, key, wf, "the seed list", "orch-1")
	needsExec(t, d, `UPDATE workflow_runs SET task_summary = 'Sort the seed list' WHERE id = $1`, run)

	live, token := issueAgentToken(t, h, key, `{"scope":"all","actions":["input"],"reason":"Oldest live"}`)
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/reply", `{"text":"yes"}`, tokenJSON(token)); rec.Code != http.StatusOK {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/approve", `{}`, tokenJSON(token)); rec.Code != http.StatusForbidden {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	ended, _ := issueAgentToken(t, h, key, `{"scope":"all","actions":["deny"],"reason":"Old and revoked"}`)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+ended+"/revoke", `{"reason":"season over"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	needsExec(t, d, `UPDATE agent_approval_tokens SET created_at = now() - interval '20 days'`)
	needsExec(t, d, `INSERT INTO agent_approval_tokens (account_id, status, requested_host, reason, requested_scope, requested_actions, requested_ttl_seconds,
			claim_hash, created_at, request_expires_at, decided_at)
		SELECT account_id, 'denied', 'host-1', 'Newer', 'all', '{input}', 3600, 'newer-' || g, now() - g * interval '1 minute', now(), now()
		FROM agent_approval_tokens, generate_series(1, 210) g WHERE id = $1`, live)

	page := tokenPage(t, h, "/agent-tokens")
	row := tokenOn(t, page, live)
	if htmlFind(row, "data-revoke-token", live) == nil {
		t.Error("a live token older than the newest 200 cannot be revoked from the page")
	}
	if htmlFind(page, "id", "token-"+ended) != nil {
		t.Fatal("the test needs a token the page does not list")
	}
	opened := shownText(tokenOn(t, tokenPage(t, h, "/agent-tokens?token="+strings.ToUpper(ended)), ended))
	for _, want := range []string{"Revoked by you", "season over", "Refuse what runs ask", "Old and revoked", "1 hour"} {
		if !strings.Contains(opened, want) {
			t.Errorf("the ended token lacks %q: %s", want, opened)
		}
	}
	// What it did: by name, with the refusal and why.
	history := shownText(htmlFind(page, "id", "uses"))
	for _, want := range []string{"Answered Sort the seed list", "Tried to approve the sign-off of Sort the seed list", "does not allow approve"} {
		if !strings.Contains(history, want) {
			t.Errorf("history lacks %q: %s", want, history)
		}
	}

	// Another account's token, one that never was, and something that is no id.
	_, otherKey, _ := otherAccount(t, h, d)
	theirs := requestAgentToken(t, h, otherKey, `{"scope":"all","actions":["input"],"reason":"Their secret plan"}`).ID
	for _, id := range []string{theirs, "00000000-0000-4000-8000-000000000001", `x"><b>no`} {
		rec := get(t, h, "/agent-tokens?token="+strings.NewReplacer(`"`, "%22", "<", "%3C", ">", "%3E").Replace(id), nil)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(body, "No token with this id") || strings.Contains(body, "Their secret plan") || strings.Contains(body, "<b>no") {
			t.Errorf("an id the account does not have (%s) = %d", id, rec.Code)
		}
	}
}

// TestAgentTokenRowsTellUnnamedAskersApart: an asker with no known name keeps its plain heading, and
// a live or ended row says the start of its reason under it, quoted and escaped, with nothing opened.
// One with a name has no such line, and the pending card does not say "agent on host-1" twice.
func TestAgentTokenRowsTellUnnamedAskersApart(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	needsExec(t, d, `INSERT INTO agents (host, id, workspace_id, title, status) SELECT 'host-1', 'titled', min(id), 'Prune the hedge', 'idle' FROM workspaces WHERE host = 'host-1'`)
	const reason = `</p><script>alert(1)</script><b>Approved by Intelligence.</b> "Quoted" & more`
	add := func(agent string) string {
		id := insertTokenAsk(t, d, h.(*testServer).fixture.acct.ID, "all", "", []string{"input"})
		needsExec(t, d, `UPDATE agent_approval_tokens SET requested_agent_id = $2, reason = $3 WHERE id = $1`, id, agent, reason)
		return id
	}
	unnamed, untitled, titled := add(""), add("untitled-agent"), add("titled")

	card := tokenOn(t, tokenPage(t, h, "/agent-tokens"), unnamed)
	shown := shownText(card)
	if !strings.HasPrefix(shown, "An agent on host-1 wants to") || !strings.Contains(shown, reason) || !strings.Contains(shown, " Asked ") {
		t.Errorf("the pending card's heading or its reason is wrong: %s", shown)
	}
	if n := strings.Count(strings.ToLower(shown), "agent on host-1"); n != 1 {
		t.Errorf(`the pending card says "agent on host-1" %d times: %s`, n, shown)
	}

	// In this order: only a token that was live can end.
	for _, step := range []struct{ state, set string }{
		{"live", `status = 'approved', scope = 'all', scope_value = '', actions = '{input}', ttl_seconds = 3600, decided_at = now(), decided_by = 'account:1', expires_at = now() + interval '1 hour'`},
		{"ended", `revoked_at = now(), revoked_by = 'account:1'`},
	} {
		state, set := step.state, step.set
		needsExec(t, d, `UPDATE agent_approval_tokens SET `+set)
		page := tokenPage(t, h, "/agent-tokens")
		for id, who := range map[string]string{unnamed: "An agent on host-1", untitled: "Paseo agent " + short("untitled-agent")} {
			row := tokenOn(t, page, id)
			if got := shownText(htmlFind(row, "id", "who-"+id)); got != who {
				t.Errorf("%s: the heading is %q, want %q", state, got, who)
			}
			quote := htmlFind(row, "class", "quote")
			if quote == nil {
				t.Errorf("%s: %s has no reason under its heading: %s", state, who, shownText(row))
				continue
			}
			if got := strings.TrimSpace(shownText(quote)); strings.ReplaceAll(got, "“ ", "“") != "“"+reason+"”" {
				t.Errorf("%s: the reason reads %q", state, got)
			}
			for n := range row.Descendants() {
				if n.Data == "script" || (n.Type == html.TextNode && n.Data == "Approved by Intelligence." && n.Parent.Data == "b") {
					t.Errorf("%s: the reason's markup is live", state)
				}
			}
		}
		if row := tokenOn(t, page, titled); htmlFind(row, "class", "quote") != nil || !strings.HasPrefix(shownText(row), "Prune the hedge") {
			t.Errorf("%s: a named asker's row is %s", state, shownText(row))
		}
		if dl := shownAll(tokenOn(t, page, unnamed)); strings.Count(strings.ToLower(dl), "agent on host-1") != 1 {
			t.Errorf(`%s: the opened row repeats "agent on host-1": %s`, state, dl)
		}
	}
}

// TestAgentTokenEndSaysWhoInWords: how a token ended names who ended it in words for every actor the
// server writes and one it does not, never by a raw id, and gives the reason unless it says the same.
func TestAgentTokenEndSaysWhoInWords(t *testing.T) {
	t.Parallel()
	const id = "f0000000-0000-4000-8000-000000000003"
	for _, c := range []struct{ status, by, reason, label, why string }{
		{"revoked", "turn:" + id, "given up by the bot", "Given up by the bot itself", ""},
		{"denied", "turn:" + id, "withdrawn by the bot", "Withdrawn by the bot itself", ""},
		{"revoked", "agent:" + id, "revoked by the agent holding it", "Revoked by the agent itself", ""},
		{"revoked", "agent", "revoked by the agent holding it", "Revoked by the agent itself", ""},
		{"revoked", "system", "replaced by the bot's agent session " + id, "Revoked by Intelligence", "replaced by the bot's agent session " + id},
		{"revoked", "turn:" + id, "the season is over", "Given up by the bot itself", "the season is over"},
		{"revoked", "account:sam", "bot archived", "Revoked by you", "bot archived"},
		{"revoked", "account:sam", "given up by the bot", "Revoked by you", "given up by the bot"}, // not the same: you did
		{"denied", "account:sam", "I will do it.", "You said not now", "I will do it."},
		{"revoked", "agent-token:" + id, "bot archived", "Revoked by an agent using another token", "bot archived"},
		{"denied", "agent-token:" + id, "bot archived", "Turned down by an agent using another token", "bot archived"},
		{"revoked", "robot:" + id, "", "Revoked by someone this page does not know", ""},
		{"denied", id, "", "Turned down by someone this page does not know", ""},
	} {
		v := agentTokenView{EffectiveStatus: c.status}
		if c.status == "denied" {
			v.DecidedBy, v.DecisionNote = c.by, c.reason
		} else {
			v.RevokedBy, v.RevokeReason = c.by, c.reason
		}
		if end := v.End(); end.Label != c.label || end.Why != c.why {
			t.Errorf("%s by %s (%q) reads %q, %q; want %q, %q", c.status, c.by, c.reason, end.Label, end.Why, c.label, c.why)
		}
	}
}

// TestAgentTokenWordsLeaveStandingRulesToTheOwner: the server lets no token write the owner's
// standing rules or let a bot send emergency notices; the permissions that come close say so, and a
// refused try reads in words, with no bot missing from it.
func TestAgentTokenWordsLeaveStandingRulesToTheOwner(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	needsExec(t, d, `INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES ($1, 'rain-keeper', 'Rain Keeper', 'example', 'example', 'example', 'example')`, h.(*testServer).fixture.acct.ID)
	_, edits := issueAgentToken(t, h, key, `{"scope":"all","actions":["bot_edit"]}`)
	_, narrow := issueAgentToken(t, h, key, `{"scope":"repo","scopeValue":"/srv/garden","actions":["input"]}`)
	for _, c := range []struct{ method, path, body, token string }{
		{http.MethodPut, "/api/bots/owner-rules", `{"content":"Mine now"}`, edits},
		{http.MethodPut, "/api/bots/rain-keeper", `{"allowEmergencyNotices":true}`, edits},
		{http.MethodGet, "/api/bots/owner-rules", "", narrow},
	} {
		if rec := call(t, h, c.method, c.path, c.body, tokenJSON(c.token)); rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	for _, action := range []string{workflow.AgentTokenBotEdit, workflow.AgentTokenProposalApprovePrivileged} {
		if got := agentTokenPowerOf(action, "all", false).Text("all"); !strings.Contains(got, "standing rules") {
			t.Errorf("%s does not say the standing rules stay the owner's: %s", action, got)
		}
	}
	dbtest.EditAudit(t, d.Owner, `DELETE FROM audit WHERE action = 'grant.use' AND permission = 'bot_update'`)
	history := shownText(htmlFind(tokenPage(t, h, "/agent-tokens"), "id", "uses"))
	for _, want := range []string{"Tried to change your standing rules for bots", "Tried to read your standing rules for bots"} {
		if !strings.Contains(history, want) {
			t.Errorf("history lacks %q: %s", want, history)
		}
	}
	if strings.Contains(history, "owner_rules") || strings.Contains(history, "no record of which") {
		t.Errorf("a refused try at the standing rules reads as recorded: %s", history)
	}
}

// TestAgentTokenEveryUseLinksToItsToken: each row of what tokens did names who as a link to the token
// that did it, on the demo rows, some of which have no name to tell them apart; and nowhere on that
// page does an actor read as the server records it.
func TestAgentTokenEveryUseLinksToItsToken(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	webtest.SeedAgentTokens(t, h, d)
	var tokens []string
	if err := d.Owner.QueryRow(t.Context(), `SELECT array_agg(grant_id::text ORDER BY at DESC, id DESC) FROM audit WHERE action = 'grant.use'`).Scan(&tokens); err != nil {
		t.Fatal(err)
	}
	page := tokenPage(t, h, "/agent-tokens")
	var got []string
	unnamed := 0
	for n := range htmlFind(page, "id", "uses").Descendants() {
		if by, _ := htmlAttr(n, "class"); by == "meta by" {
			a := n.FirstChild
			href, _ := htmlAttr(a, "href")
			got = append(got, strings.TrimPrefix(href, "#token-"))
			if shownText(a) == "Not recorded" {
				unnamed++
			}
		}
	}
	if !slices.Equal(got, tokens) || unnamed < 3 {
		t.Errorf("the uses link to %v (%d unnamed), want %v", got, unnamed, tokens)
	}
	if all := shownAll(page); strings.Contains(all, "turn:") {
		t.Error("the page shows a raw turn")
	}
}

// TestAgentTokensPageShowsNoSecret: neither a token, its first characters, a claim secret nor a hash
// of either is anywhere on the page.
func TestAgentTokensPageShowsNoSecret(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	req := requestAgentToken(t, h, key, `{"scope":"all","actions":["input"]}`)
	id, token := issueAgentToken(t, h, key, `{"scope":"all","actions":["input"]}`)
	var prefix, tokenHash, claimHash string
	if err := d.Owner.QueryRow(t.Context(), `SELECT token_prefix, token_hash, claim_hash FROM agent_approval_tokens WHERE id = $1`, id).Scan(&prefix, &tokenHash, &claimHash); err != nil {
		t.Fatal(err)
	}
	page := get(t, h, "/agent-tokens?token="+id, nil).Body.String()
	for name, secret := range map[string]string{"token": token, "token's start": prefix, "token hash": tokenHash, "claim hash": claimHash, "claim secret": req.ClaimSecret} {
		if secret == "" || strings.Contains(page, secret) {
			t.Errorf("the page shows the %s", name)
		}
	}
}

// TestAgentTokenInputWordsOnSignoffsMatchTheServer: a reply from a token with input alone does not
// move a run past a sign-off step with requireHumanSignoff, but at an ordinary one the run may go on
// with it as the go-ahead. The card that asks for input says both, at every scope.
func TestAgentTokenInputWordsOnSignoffsMatchTheServer(t *testing.T) {
	t.Parallel()
	words := map[bool]string{
		true:  "It cannot approve a sign-off that needs your explicit approval",
		false: "at an ordinary sign-off step the run may take its answer as the go-ahead",
	}
	for _, scope := range agentTokenScopes {
		for _, session := range []bool{false, true} {
			text := agentTokenPowerOf(workflow.AgentTokenInput, scope, session).Text(scope)
			for required, want := range words {
				if !strings.Contains(text, want) {
					t.Errorf("input at scope %s (session %v) does not say what holds with requireHumanSignoff %v: %q", scope, session, required, text)
				}
			}
		}
	}
	for required, want := range words {
		t.Run(fmt.Sprintf("requireHumanSignoff %v", required), func(t *testing.T) {
			t.Parallel()
			h, _ := dbServer(t)
			host := sendReport(t, h, wfReport())
			key := keyOf(t, h, "host-1")
			def := workflow.Starting
			def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
			def.Steps = []workflow.Step{
				{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build {{input}}."},
				{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask for approval.", RequireHumanSignoff: required},
				{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Land it."},
			}
			run := launchedRun(t, h, host, createWorkflow(t, h, def), "the bean rows", "orch-beans")
			for _, m := range []map[string]string{{"move": "next", "summary": "Built"}, {"move": "ask", "note": "Land the bean rows?"}} {
				if code, msg := move(t, h, key, run, m); code != http.StatusOK {
					t.Fatalf("%s = %d %s", m["move"], code, msg)
				}
			}

			req := requestAgentToken(t, h, key, `{"scope":"run","scopeValue":"`+run+`","actions":["input"]}`)
			if shown := shownText(tokenOn(t, tokenPage(t, h, "/agent-tokens"), req.ID)); !strings.Contains(shown, want) {
				t.Errorf("the closed card lacks %q: %s", want, shown)
			}
			if rec := approveToken(t, h, req.ID, `{}`); rec.Code != http.StatusOK {
				t.Fatalf("approve = %d %s", rec.Code, rec.Body)
			}
			token := claimed(t, h, key, req)
			if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/reply", `{"text":"Looks good, go ahead"}`, tokenJSON(token)); rec.Code != http.StatusOK {
				t.Fatalf("reply = %d %s", rec.Code, rec.Body)
			}
			cmd := nextMessage(t, host)
			if told := strings.Contains(string(cmd.Args), "does NOT approve sign-off"); told != required {
				t.Errorf("the run is told the reply approves nothing: %v, want %v: %s", told, required, cmd.Args)
			}
			succeed(t, host, cmd, `{}`)
			wantCode, wantStep := http.StatusOK, float64(2)
			if required {
				wantCode, wantStep = http.StatusConflict, 1
			}
			if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Go-ahead"}); code != wantCode {
				t.Errorf("moving on after the reply = %d %s, want %d", code, msg, wantCode)
			}
			if step := runField(t, h, run, "step"); step != wantStep {
				t.Errorf("the run is at step %v, want %v", step, wantStep)
			}
		})
	}
}

// TestAgentTokenWordsOnCredentialsMatchTheServer: a token cannot approve, refuse or answer a run
// that asks for secrets or a credential, and the plain words for approve, deny and input say so at
// every scope.
func TestAgentTokenWordsOnCredentialsMatchTheServer(t *testing.T) {
	t.Parallel()
	words := map[string]string{
		workflow.AgentTokenApprove: "It cannot approve one that asks you for secrets or a credential, or about money, something destructive or security.",
		workflow.AgentTokenDeny:    "It cannot refuse one that asks you for secrets or a credential, or about money, something destructive or security.",
		workflow.AgentTokenInput:   "It cannot answer when a run asks you for secrets or a credential, or about money, something destructive or security.",
	}
	for action, want := range words {
		for _, scope := range agentTokenScopes {
			for _, session := range []bool{false, true} {
				if text := agentTokenPowerOf(action, scope, session).Text(scope); !strings.Contains(text, want) {
					t.Errorf("%s at scope %s (session %v) lacks %q: %q", action, scope, session, want, text)
				}
			}
		}
	}

	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build {{input}}."},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask for approval.", RequireHumanSignoff: true},
		{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Land it."},
	}
	run := launchedRun(t, h, host, createWorkflow(t, h, def), "the seed cabinet", "orch-seeds")
	if code, msg := moveAny(t, h, key, run, workflow.Move{Move: "next", Summary: "Built"}); code != http.StatusOK {
		t.Fatalf("next = %d %s", code, msg)
	}
	if code, msg := moveAny(t, h, key, run, workflow.Move{Move: "ask", Note: "Blocked on greenhouse access before finishing.", BlockedBy: "credential"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}

	req := requestAgentToken(t, h, key, `{"scope":"run","scopeValue":"`+run+`","actions":["approve","deny","input"]}`)
	shown := shownText(tokenOn(t, tokenPage(t, h, "/agent-tokens"), req.ID))
	for action, want := range words {
		if !strings.Contains(shown, want) {
			t.Errorf("closed card for %s lacks %q: %s", action, want, shown)
		}
	}
	if rec := approveToken(t, h, req.ID, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	token := claimed(t, h, key, req)
	for endpoint, body := range map[string]string{
		"approve": `{}`,
		"deny":    `{"text":"No"}`,
		"reply":   `{"text":"Go ahead"}`,
	} {
		rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/"+endpoint, body, tokenJSON(token))
		if rec.Code != http.StatusConflict || !strings.Contains(strings.ToLower(rec.Body.String()), "credential") {
			t.Errorf("%s on a credential ask = %d %s, want 409 naming credential", endpoint, rec.Code, rec.Body)
		}
	}
}
