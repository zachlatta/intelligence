package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// signoffWorkflow is a fixed-project workflow on repo with a build step, a sign-off step that
// needs a human, and a land step.
func agentTokenSignoffWorkflow(t *testing.T, h http.Handler, repo string) string {
	t.Helper()
	return createWorkflow(t, h, workflow.Definition{
		Host:    "host-1",
		Trigger: workflow.TriggerManual,
		Project: workflow.Project{Mode: workflow.ProjectFixed, Directory: repo},
		Orchestrator: workflow.Orchestrator{
			Provider: "claude", Model: "opus", Instructions: "Orchestrate.",
		},
		Steps: []workflow.Step{
			{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build {{input}}."},
			{ID: "signoff", Kind: workflow.KindSignoff, Title: "Human sign-off", Instructions: "Ask for approval.", RequireHumanSignoff: true},
			{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Land it."},
		},
	})
}

func hostJSON(key string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json", workflow.AgentHeader: "agent-helper"}
}

func tokenJSON(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json", workflow.AgentHeader: "agent-helper"}
}

type agentTokenRequested struct {
	ID          string `json:"id"`
	ApprovalURL string `json:"approvalURL"`
	ClaimSecret string `json:"claimSecret"`
	Message     string `json:"message"`
}

func requestAgentToken(t *testing.T, h http.Handler, key, body string) agentTokenRequested {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/api/agent-tokens", body, hostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("request agent token = %d %s", rec.Code, rec.Body)
	}
	var out agentTokenRequested
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID == "" || out.ClaimSecret == "" {
		t.Fatalf("request response %s (%v)", rec.Body, err)
	}
	return out
}

func claimAgentToken(t *testing.T, h http.Handler, key, id, secret string) (int, string) {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+id+"/claim", `{"claimSecret":`+jsonQuote(secret)+`}`, hostJSON(key))
	var out struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out.Token
}

// nextMessage is the next send_message command the host gets, succeeding the ones before it (an
// ask's park, for one).
func nextMessage(t *testing.T, host *rawHost) hostclient.Command {
	t.Helper()
	for range 5 {
		cmd := host.command()
		if cmd.Kind == hostclient.SendMessageKind {
			return cmd
		}
		succeed(t, host, cmd, `{}`)
	}
	t.Fatal("no send_message command")
	return hostclient.Command{}
}

// launchedRun starts a run of wf and lets its orchestrator start.
func launchedRun(t *testing.T, h http.Handler, host *rawHost, wf, input, agent string) string {
	t.Helper()
	run := startRun(t, h, wf, input)
	succeed(t, host, host.command(), `{"workspaceId":"w-`+agent+`","agentId":"`+agent+`"}`)
	return run
}

// TestAgentTokenFlowApprovesSignoffWithinScope: an agent asks for a token, Zach approves it in a
// browser (narrowing it), the agent claims it once, and uses it to approve a human sign-off on a
// run inside its repository scope; outside its scope, beyond its actions, revoked or expired it
// is refused, and every use is audited.
func TestAgentTokenFlowApprovesSignoffWithinScope(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	otherWF := agentTokenSignoffWorkflow(t, h, "/w/other")

	req := requestAgentToken(t, h, key, `{"scope":"repo","scopeValue":"/w/app/","actions":["approve","deny","input"],"ttl":"1h","reason":"Approve the docs sign-offs while Zach is away"}`)
	if !strings.Contains(req.ApprovalURL, "/agent-tokens") || !strings.HasPrefix(req.ClaimSecret, "iaptc_") {
		t.Fatalf("request = %+v", req)
	}

	// Pending: the claim waits.
	if code, _ := claimAgentToken(t, h, key, req.ID, req.ClaimSecret); code != http.StatusAccepted {
		t.Fatalf("claim while pending = %d, want 202", code)
	}
	// A host key cannot approve.
	if rec := call(t, anon(h), http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host key approve = %d, want 401", rec.Code)
	}
	// The page lists it with Approve and Deny.
	page := get(t, h, "/agent-tokens", nil).Body.String()
	if !strings.Contains(page, "Approve the docs sign-offs while Zach is away") || !strings.Contains(page, `data-approve-token="`+req.ID+`"`) || !strings.Contains(page, `data-deny-token="`+req.ID+`"`) {
		t.Fatalf("pending request missing from /agent-tokens")
	}
	// Zach approves, without input, for two hours.
	rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{"actions":["approve","deny"],"ttl":"2h"}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("second approve = %d, want 409", rec.Code)
	}

	if code, _ := claimAgentToken(t, h, key, req.ID, "iaptc_wrong"); code != http.StatusForbidden {
		t.Fatalf("claim with a wrong secret = %d, want 403", code)
	}
	code, token := claimAgentToken(t, h, key, req.ID, req.ClaimSecret)
	if code != http.StatusOK || !strings.HasPrefix(token, workflow.AgentTokenPrefix) {
		t.Fatalf("claim = %d %q", code, token)
	}
	if code, _ := claimAgentToken(t, h, key, req.ID, req.ClaimSecret); code != http.StatusConflict {
		t.Fatalf("second claim = %d, want 409 (shown once)", code)
	}

	// SQL shows it active and never the token.
	code, res := sqlPost(t, h, q(`SELECT effective_status, scope, scope_value, array_to_string(actions, ','), expires_at > now() + interval '100 minutes' FROM agent_approval_token_status WHERE id = `+sqlString(req.ID)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "active" || res.Rows[0][1] != "repo" || res.Rows[0][2] != "/w/app" || res.Rows[0][3] != "approve,deny" || res.Rows[0][4] != true {
		t.Fatalf("status = %d %+v", code, res)
	}
	code, res = sqlPost(t, h, q(`SELECT count(*) FROM agent_approval_tokens WHERE token_hash = `+sqlString(token)+` OR claim_hash = `+sqlString(req.ClaimSecret)))
	if code != http.StatusOK || res.Rows[0][0] != float64(0) {
		t.Fatalf("a raw secret is stored: %+v", res)
	}

	// whoami
	rec = call(t, h, http.MethodGet, "/api/agent-token", "", tokenJSON(token))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"scope":"repo"`) || strings.Contains(rec.Body.String(), token) {
		t.Fatalf("whoami = %d %s", rec.Code, rec.Body)
	}

	run := launchedRun(t, h, host, wf, "Fix the docs", "orch-1")
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Built"}); code != http.StatusOK {
		t.Fatalf("next = %d %s", code, msg)
	}
	// Not waiting yet: approve is refused.
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/approve", `{"text":"ok"}`, tokenJSON(token)); rec.Code != http.StatusConflict {
		t.Fatalf("approve before the ask = %d %s, want 409", rec.Code, rec.Body)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Approve the docs change?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	// input is not granted.
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/reply", `{"text":"looks good"}`, tokenJSON(token)); rec.Code != http.StatusForbidden {
		t.Fatalf("reply without the input action = %d %s, want 403", rec.Code, rec.Body)
	}
	// A host key is not a token.
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/approve", `{}`, hostJSON(key)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("approve with a host key = %d, want 401", rec.Code)
	}
	rec = call(t, h, http.MethodPost, "/api/agent-token/runs/"+run[:8]+"/approve", `{"text":"Docs only: approved."}`, tokenJSON(token))
	if rec.Code != http.StatusOK {
		t.Fatalf("approve with the token = %d %s", rec.Code, rec.Body)
	}
	cmd := nextMessage(t, host)
	if !strings.Contains(string(cmd.Args), "approved this sign-off step on Zach's behalf") || !strings.Contains(string(cmd.Args), "agent-helper") {
		t.Fatalf("orchestrator message = %s", cmd.Args)
	}
	succeed(t, host, cmd, `{}`)
	// The approval counts: the run moves past the sign-off.
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "Approved"}); code != http.StatusOK {
		t.Fatalf("next after token approval = %d %s", code, msg)
	}
	code, res = sqlPost(t, h, q(`SELECT kind, actor_agent_id FROM workflow_run_events WHERE agent_token_id = `+sqlString(req.ID)+` ORDER BY id`))
	if code != http.StatusOK || len(res.Rows) != 2 || res.Rows[0][0] != "reply" || res.Rows[1][0] != "signoff_approved" || res.Rows[1][1] != "agent-helper" {
		t.Fatalf("events = %d %+v", code, res)
	}
	runPage := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	if !strings.Contains(runPage, "agent approval token") {
		t.Error("the run page does not say the agent approval token approved")
	}

	// Outside the scope.
	other := launchedRun(t, h, host, otherWF, "Other repo", "orch-2")
	if code, msg := move(t, h, key, other, map[string]string{"move": "next", "summary": "Built"}); code != http.StatusOK {
		t.Fatalf("next = %d %s", code, msg)
	}
	if code, msg := move(t, h, key, other, map[string]string{"move": "ask", "note": "Approve?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+other+"/approve", `{}`, tokenJSON(token)); rec.Code != http.StatusForbidden {
		t.Fatalf("approve outside the scope = %d %s, want 403", rec.Code, rec.Body)
	}

	// Audit: one allowed approve, refusals with reasons.
	code, res = sqlPost(t, h, q(`SELECT count(*) FILTER (WHERE allowed), count(*) FILTER (WHERE NOT allowed AND refusal <> '') FROM agent_approval_token_uses WHERE token_id = `+sqlString(req.ID)))
	if code != http.StatusOK || res.Rows[0][0] != float64(1) || res.Rows[0][1].(float64) < 3 {
		t.Fatalf("uses = %d %+v", code, res)
	}

	// Revoked in the browser: refused at once.
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/revoke", `{"reason":"done"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/deny", `{}`, tokenJSON(token)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("use after revoke = %d, want 401", rec.Code)
	}

	// Expired: refused.
	req2 := requestAgentToken(t, h, key, `{"scope":"all","actions":["input"],"ttl":"1h"}`)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req2.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	_, token2 := claimAgentToken(t, h, key, req2.ID, req2.ClaimSecret)
	// input alone does not reach a run on a human sign-off.
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+other+"/input", `{"text":"hi"}`, tokenJSON(token2)); rec.Code != http.StatusForbidden {
		t.Fatalf("input on a human sign-off = %d %s, want 403", rec.Code, rec.Body)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE agent_approval_tokens SET expires_at = now() - interval '1 second' WHERE id = $1`, req2.ID); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, h, http.MethodGet, "/api/agent-token", "", tokenJSON(token2)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token = %d, want 401", rec.Code)
	}

	// Denied: the claim is refused.
	req3 := requestAgentToken(t, h, key, `{"scope":"all","actions":["approve"],"ttl":"30d"}`)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req3.ID+"/deny", `{"note":"too broad"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("deny = %d %s", rec.Code, rec.Body)
	}
	if code, _ := claimAgentToken(t, h, key, req3.ID, req3.ClaimSecret); code != http.StatusForbidden {
		t.Fatalf("claim of a denied request = %d, want 403", code)
	}
	// Too long a lifetime is refused at request.
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens", `{"scope":"all","actions":["approve"],"ttl":"31d"}`, hostJSON(key)); rec.Code != http.StatusBadRequest {
		t.Fatalf("31-day request = %d, want 400", rec.Code)
	}
}

// TestAgentTokenCLIRequestClaimAndDeny drives the whole flow from `intelligence agent-token`: the
// agent asks, Zach approves, the agent claims the token into a file and denies an ask with it.
func TestAgentTokenCLIRequestClaimAndDeny(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")

	srv := httptest.NewServer(h)
	defer srv.Close()
	home := t.TempDir()
	keyFile := filepath.Join(home, "host.key")
	if err := os.WriteFile(keyFile, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": home, "HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile, "PASEO_AGENT_ID": "agent-cli"}
	getenv := func(k string) string { return env[k] }
	cli := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := workflow.AgentTokenCLI(t.Context(), args, getenv, strings.NewReader(""), &out, &errb, srv.Client(), func(time.Duration) {})
		return code, out.String(), errb.String()
	}

	code, out, errOut := cli("request", "--scope", "workflow", "--workflow", wf, "--actions", "deny,input", "--ttl", "1h", "--reason", "Handle the docs runs")
	if code != 0 || !strings.Contains(out, "/agent-tokens") {
		t.Fatalf("request: %d %q %q", code, out, errOut)
	}
	code, res := sqlPost(t, h, q(`SELECT id::text, requested_scope, requested_agent_id FROM agent_approval_tokens`))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][1] != "workflow" || res.Rows[0][2] != "agent-cli" {
		t.Fatalf("request row: %+v", res)
	}
	id := res.Rows[0][0].(string)
	if !strings.Contains(out, id) {
		t.Fatalf("request output lacks the id: %q", out)
	}
	// Not decided yet: claim without waiting says so.
	if code, out, errOut := cli("claim", id); code == 0 || !strings.Contains(out+errOut, "not decided") {
		t.Fatalf("claim pending: %d %q %q", code, out, errOut)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	code, out, errOut = cli("claim", id)
	if code != 0 || !strings.Contains(out, "Claimed") {
		t.Fatalf("claim: %d %q %q", code, out, errOut)
	}
	b, err := os.ReadFile(filepath.Join(home, ".config", "intelligence", "agent-tokens", id+".token"))
	if err != nil || !strings.HasPrefix(string(b), workflow.AgentTokenPrefix) {
		t.Fatalf("token file: %q %v", b, err)
	}
	if strings.Contains(out, strings.TrimSpace(string(b))) {
		t.Error("claim printed the token")
	}
	if fi, err := os.Stat(filepath.Join(home, ".config", "intelligence", "agent-tokens", id+".token")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode: %v %v", fi, err)
	}

	run := launchedRun(t, h, host, wf, "Docs", "orch-cli")
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Delete the old docs?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	code, out, errOut = cli("deny", "--run", run, "--text", "Keep the old docs.")
	if code != 0 {
		t.Fatalf("deny: %d %q %q", code, out, errOut)
	}
	cmd := nextMessage(t, host)
	if !strings.Contains(string(cmd.Args), "DENIED") || !strings.Contains(string(cmd.Args), "Keep the old docs.") {
		t.Fatalf("orchestrator message = %s", cmd.Args)
	}
	code, res = sqlPost(t, h, q(`SELECT kind FROM workflow_run_events WHERE run_id = `+sqlString(run)+` AND agent_token_id IS NOT NULL ORDER BY id`))
	if code != http.StatusOK || len(res.Rows) != 2 || res.Rows[1][0] != "denied" {
		t.Fatalf("events: %+v", res)
	}
	code, out, errOut = cli("status")
	if code != 0 || !strings.Contains(out, "deny, input") {
		t.Fatalf("status: %d %q %q", code, out, errOut)
	}
	// approve is not granted.
	if code, out, errOut := cli("approve", "--run", run); code == 0 || !strings.Contains(errOut, "does not allow approve") {
		t.Fatalf("approve: %d %q %q", code, out, errOut)
	}
	if code, out, errOut := cli("revoke"); code != 0 {
		t.Fatalf("revoke: %d %q %q", code, out, errOut)
	}
	code, res = sqlPost(t, h, q(`SELECT effective_status, revoked_by FROM agent_approval_token_status WHERE id = `+sqlString(id)))
	if code != http.StatusOK || res.Rows[0][0] != "revoked" || res.Rows[0][1] != "agent:agent-cli" {
		t.Fatalf("after self-revoke: %+v", res)
	}
}

// issueAgentToken asks for a token with body, approves it as asked and claims it.
func issueAgentToken(t *testing.T, h http.Handler, key, body string) (string, string) {
	t.Helper()
	req := requestAgentToken(t, h, key, body)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	code, token := claimAgentToken(t, h, key, req.ID, req.ClaimSecret)
	if code != http.StatusOK {
		t.Fatalf("claim = %d", code)
	}
	return req.ID, token
}

// TestAgentTokenRepoScopeBindsToTheRunsOneRepository: a repository scope covers exactly the
// repository a run works in (a V2 run's repository URL, else its selected checkout), never the one
// it merely asked for, never a same-named repository of another owner, and an ambiguous name is
// refused when asked for and when approved.
func TestAgentTokenRepoScopeBindsToTheRunsOneRepository(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	ctx := t.Context()

	// Ambiguous names are refused at request and at approval.
	for _, value := range []string{"widget", "alpha/widget", "w/app", "./app"} {
		rec := call(t, h, http.MethodPost, "/api/agent-tokens", `{"scope":"repo","scopeValue":`+jsonQuote(value)+`,"actions":["input"]}`, hostJSON(key))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ambiguous") {
			t.Errorf("request for repo %q = %d %s, want 400 ambiguous", value, rec.Code, rec.Body)
		}
	}
	pending := requestAgentToken(t, h, key, `{"scope":"repo","scopeValue":"/w/app","actions":["input"]}`)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+pending.ID+"/approve", `{"scopeValue":"widget"}`, sameOriginFetch); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ambiguous") {
		t.Fatalf("approve with repo widget = %d %s, want 400 ambiguous", rec.Code, rec.Body)
	}
	// URL forms are kept as host/owner/name.
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+pending.ID+"/approve", `{"scopeValue":"https://GitHub.com/Alpha/Widget.git"}`, sameOriginFetch); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"scopeValue":"github.com/alpha/widget"`) {
		t.Fatalf("approve with a URL = %d %s", rec.Code, rec.Body)
	}

	input := func(token, run string) int {
		t.Helper()
		return call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/input", `{"text":"carry on"}`, tokenJSON(token)).Code
	}

	// A V1 run in /w/app that asked for /w/other: its selected checkout binds, not its request.
	v1 := launchedRun(t, h, host, wf, "V1 task", "orch-v1")
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET requested_repo = '/w/other' WHERE id = $1`, v1); err != nil {
		t.Fatal(err)
	}
	_, requestedTok := issueAgentToken(t, h, key, `{"scope":"repo","scopeValue":"/w/other","actions":["input"]}`)
	_, checkoutTok := issueAgentToken(t, h, key, `{"scope":"repo","scopeValue":"/w/app/","actions":["input"]}`)
	if code := input(requestedTok, v1); code != http.StatusForbidden {
		t.Errorf("token for the requested repository on a run working in another = %d, want 403", code)
	}
	if code := input(checkoutTok, v1); code != http.StatusOK {
		t.Errorf("token for the selected checkout = %d, want 200", code)
	}

	// A V2 run of github.com/alpha/widget whose checkout is /w/app: only its URL binds.
	v2 := launchedRun(t, h, host, wf, "V2 task", "orch-v2")
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET repo_url = 'github.com/alpha/widget', requested_repo = 'github.com/beta/widget' WHERE id = $1`, v2); err != nil {
		t.Fatal(err)
	}
	_, alphaTok := issueAgentToken(t, h, key, `{"scope":"repo","scopeValue":"github.com:alpha/widget.git","actions":["input"]}`)
	_, betaTok := issueAgentToken(t, h, key, `{"scope":"repo","scopeValue":"github.com/beta/widget","actions":["input"]}`)
	_, otherHostTok := issueAgentToken(t, h, key, `{"scope":"repo","scopeValue":"https://example.com/alpha/widget","actions":["input"]}`)
	if code := input(betaTok, v2); code != http.StatusForbidden {
		t.Errorf("token for beta/widget on alpha/widget = %d, want 403", code)
	}
	if code := input(otherHostTok, v2); code != http.StatusForbidden {
		t.Errorf("token for example.com/alpha/widget on github.com/alpha/widget = %d, want 403", code)
	}
	if code := input(checkoutTok, v2); code != http.StatusForbidden {
		t.Errorf("checkout-path token on a run with a repository URL = %d, want 403", code)
	}
	if code := input(alphaTok, v2); code != http.StatusOK {
		t.Errorf("token for alpha/widget (scp form) on alpha/widget = %d, want 200", code)
	}
	// ... and an alpha/widget token does not reach the V1 run in /w/app.
	if code := input(alphaTok, v1); code != http.StatusForbidden {
		t.Errorf("URL token on a run with only a checkout = %d, want 403", code)
	}
	code, res := sqlPost(t, h, q(`SELECT count(*) FILTER (WHERE allowed), count(*) FILTER (WHERE NOT allowed AND refusal LIKE '%outside%') FROM agent_approval_token_uses`))
	if code != http.StatusOK || res.Rows[0][0] != float64(2) || res.Rows[0][1] != float64(5) {
		t.Fatalf("uses = %d %+v, want 2 allowed and 5 refused as outside the scope", code, res)
	}
}
