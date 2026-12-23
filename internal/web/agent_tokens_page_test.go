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
				if p.Unknown || p.Title == "" || p.Title == action || len(p.Text(scope)) < 20 {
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
		workflow.AgentTokenProposalApprove, workflow.AgentTokenProposalApprovePrivileged} {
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
		if action == workflow.AgentTokenLaunch {
			scope, value = "workflow", wf
		}
		asked := []string{action}
		if action == workflow.AgentTokenProposalApprovePrivileged {
			asked = append(asked, workflow.AgentTokenProposalApprove) // never one without the other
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
