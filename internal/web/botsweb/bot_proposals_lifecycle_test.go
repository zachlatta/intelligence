package botsweb

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// proposeBotRenameForTest files a bot_update proposal renaming botID through the host API as Paseo
// agent agent-filer (so a token acting as agent-helper is not its filer) and returns its id.
func proposeBotRenameForTest(t *testing.T, h http.Handler, hostKey, botID, name string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"operation": "bot_update",
		"botId":     botID,
		"summary":   "Rename to " + name,
		"bot":       map[string]any{"name": name},
	})
	hdr := hostJSON(hostKey)
	hdr[workflow.AgentHeader] = knownFiler
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(body), hdr)
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose bot_update = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &out)
	return out.ID
}

// TestBotProposalsInProposalLifecycle covers bot lifecycle proposals inside the proposal
// lifecycle: they stay pending in workflow_proposal_status (no workflow to compare), approving one
// with an agent token needs proposal-approve-privileged and records the token as decider, a bot's
// agent session never approves one, an agent token may reject one, and human approve, undo,
// reject and reopen are in audit.
func TestBotProposalsInProposalLifecycle(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	acct := ts.Account.ID
	sendReport(t, h, wfReport()) // its agents, one of which files
	hostKey := keyOf(t, h, "host-1")

	rec := call(t, h, http.MethodPost, "/api/bots",
		`{"slug":"ops","name":"Ops","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	var ops bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &ops)

	status := func(id string) (eff, decidedBy, tokenID string) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), `SELECT effective_status, decided_by, coalesce(decided_agent_token_id::text, '')
			FROM workflow_proposal_status WHERE id = $1`, id).Scan(&eff, &decidedBy, &tokenID); err != nil {
			t.Fatal(err)
		}
		return eff, decidedBy, tokenID
	}
	events := func(id string) []string {
		t.Helper()
		rows, err := d.Owner.Query(t.Context(), `SELECT coalesce(data->>'decision', substr(action, 9)) || ':' || CASE WHEN (data->>'on_behalf_of')::boolean THEN 'token' ELSE 'owner' END
			FROM audit WHERE action LIKE 'request.%' AND request_id = $1 ORDER BY id`, id)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	botName := func() string {
		t.Helper()
		var name string
		if err := d.Owner.QueryRow(t.Context(), `SELECT name FROM bots WHERE id = $1`, ops.ID).Scan(&name); err != nil {
			t.Fatal(err)
		}
		return name
	}

	// A pending bot proposal is pending, not stale, in workflow_proposal_status.
	p1 := proposeBotRenameForTest(t, h, hostKey, ops.ID, "Ops One")
	if eff, _, _ := status(p1); eff != "pending" {
		t.Fatalf("bot proposal effective_status = %q, want pending", eff)
	}

	// proposal-approve alone does not cover a bot change.
	plain := botToken(t, h, acct, workflow.AgentTokenProposalApprove)
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+p1+"/approve", `{}`, tokenJSON(plain)); rec.Code != http.StatusForbidden {
		t.Fatalf("approve bot proposal without privileged = %d %s, want 403", rec.Code, rec.Body)
	}
	if eff, _, _ := status(p1); eff != "pending" || botName() != "Ops" {
		t.Fatalf("after refused approve: status %q name %q", eff, botName())
	}

	// A bot's agent session never approves a bot proposal, even with proposal-approve-privileged.
	_, turn := startedBotTurn(t, h, "helper")
	grantBotSession(t, h, hostKey, turn, `{"op":"request","scope":"all","actions":["proposal-approve","proposal-approve-privileged"],"ttl":"1d","reason":"Approve changes"}`)
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/proposals/"+p1+"/approve", `{}`, hostJSON(hostKey)); rec.Code != http.StatusForbidden {
		t.Fatalf("bot session approve bot proposal = %d %s, want 403", rec.Code, rec.Body)
	}

	// With proposal-approve-privileged an agent token applies it and is recorded as the decider.
	priv := botToken(t, h, acct, workflow.AgentTokenProposalApprove, workflow.AgentTokenProposalApprovePrivileged)
	knownApprover(t, d)
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+p1+"/approve", `{}`, tokenJSON(priv)); rec.Code != http.StatusOK {
		t.Fatalf("approve bot proposal with privileged = %d %s", rec.Code, rec.Body)
	}
	if eff, by, tok := status(p1); eff != "applied" || by != "agent-helper" || tok == "" {
		t.Fatalf("after token approve: status %q decided_by %q token %q", eff, by, tok)
	}
	if botName() != "Ops One" {
		t.Fatalf("bot name = %q, want Ops One", botName())
	}
	if got := events(p1); len(got) != 1 || got[0] != "approved:token" {
		t.Fatalf("events after token approve = %v", got)
	}
	var useBot string
	if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(bot_id::text, '') FROM audit WHERE action = 'grant.use'
		AND request_id = $1 AND result = 'done' AND permission = 'proposal-approve'`, p1).Scan(&useBot); err != nil || useBot != ops.ID {
		t.Fatalf("token use bot_id = %q err=%v, want %q", useBot, err, ops.ID)
	}

	// An agent token with proposal-reject rejects a bot proposal with its reason.
	p2 := proposeBotRenameForTest(t, h, hostKey, ops.ID, "Ops Two")
	rejecter := botToken(t, h, acct, workflow.AgentTokenProposalReject)
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+p2+"/reject", `{"reason":"Not now"}`, tokenJSON(rejecter)); rec.Code != http.StatusOK {
		t.Fatalf("token reject bot proposal = %d %s", rec.Code, rec.Body)
	}
	if eff, _, tok := status(p2); eff != "rejected" || tok == "" {
		t.Fatalf("after token reject: status %q token %q", eff, tok)
	}

	// Reopening returns it to pending, clears the decider and records the reopen.
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p2+"/reopen", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("reopen bot proposal = %d %s", rec.Code, rec.Body)
	}
	if eff, by, tok := status(p2); eff != "pending" || by != "" || tok != "" {
		t.Fatalf("after reopen: status %q decided_by %q token %q", eff, by, tok)
	}

	// The owner approves and undoes it; both are recorded.
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p2+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("owner approve bot proposal = %d %s", rec.Code, rec.Body)
	}
	if eff, by, tok := status(p2); eff != "applied" || by == "" || tok != "" || botName() != "Ops Two" {
		t.Fatalf("after owner approve: status %q decided_by %q token %q name %q", eff, by, tok, botName())
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p2+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("owner undo bot proposal = %d %s", rec.Code, rec.Body)
	}
	if botName() != "Ops One" {
		t.Fatalf("bot name after undo = %q, want Ops One", botName())
	}
	want := []string{"rejected:token", "reopened:owner", "approved:owner", "undone:owner"}
	if got := events(p2); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] || got[3] != want[3] {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// TestAgentTokenCannotApproveEmergencyNoticeGrantProposal proves that even an agent approval token
// with proposal-approve-privileged cannot approve a proposal that grants allowEmergencyNotices;
// only the owner in a signed-in browser can approve it.
func TestAgentTokenCannotApproveEmergencyNoticeGrantProposal(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	acct := ts.Account.ID
	sendReport(t, h, wfReport()) // its agents, one of which files
	hostKey := keyOf(t, h, "host-1")

	rec := call(t, h, http.MethodPost, "/api/bots",
		`{"slug":"watch","name":"Watch","provider":"claude","model":"claude-opus-5-5"}`,
		sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	var watch bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &watch)

	body, _ := json.Marshal(map[string]any{
		"operation": "bot_update",
		"botId":     watch.ID,
		"summary":   "Allow Watch to send emergency notices",
		"bot":       map[string]any{"allowEmergencyNotices": true},
	})
	hdr := hostJSON(hostKey)
	hdr[workflow.AgentHeader] = knownFiler
	propRec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(body), hdr)
	if propRec.Code != http.StatusCreated {
		t.Fatalf("propose allowEmergencyNotices = %d %s", propRec.Code, propRec.Body)
	}
	var prop struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, propRec.Body.Bytes(), &prop)

	priv := botToken(t, h, acct, workflow.AgentTokenProposalApprove, workflow.AgentTokenProposalApprovePrivileged)
	knownApprover(t, d)
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+prop.ID+"/approve", `{}`, tokenJSON(priv)); rec.Code != http.StatusForbidden {
		t.Fatalf("agent token approve allowEmergencyNotices proposal = %d %s, want 403", rec.Code, rec.Body)
	} else if !strings.Contains(rec.Body.String(), "only the owner can approve a proposal that grants emergency notice permission") {
		t.Errorf("agent token approve allowEmergencyNotices proposal is refused for another reason: %s", rec.Body)
	}
	var allowed bool
	if err := d.Owner.QueryRow(t.Context(), `SELECT allow_emergency_notices FROM bots WHERE id = $1`, watch.ID).Scan(&allowed); err != nil || allowed {
		t.Fatalf("after refused agent approval: allow_emergency_notices = %v (%v), want false", allowed, err)
	}

	// Owner in a signed-in browser CAN approve it.
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+prop.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("owner approve allowEmergencyNotices proposal = %d %s", rec.Code, rec.Body)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT allow_emergency_notices FROM bots WHERE id = $1`, watch.ID).Scan(&allowed); err != nil || !allowed {
		t.Fatalf("after owner approval: allow_emergency_notices = %v (%v), want true", allowed, err)
	}
}
