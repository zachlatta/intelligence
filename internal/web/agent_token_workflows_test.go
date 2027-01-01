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

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Tests for agent approval tokens over a selection of workflows, and the launch and create grants
// (README, Agent approval tokens). Every account, host, workflow and repository here is invented.

func approveToken(t *testing.T, h http.Handler, id, grant string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, h, http.MethodPost, "/api/agent-tokens/"+id+"/approve", grant, sameOriginFetch)
}

func claimed(t *testing.T, h http.Handler, key string, req agentTokenRequested) string {
	t.Helper()
	code, token := claimAgentToken(t, h, key, req.ID, req.ClaimSecret)
	if code != http.StatusOK {
		t.Fatalf("claim = %d", code)
	}
	return token
}

func launchJSON(token, idem string) map[string]string {
	hdr := tokenJSON(token)
	if idem != "" {
		hdr["Idempotency-Key"] = idem
	}
	return hdr
}

// askedRun starts a run of wf, lets its orchestrator start and has it ask Zach a question.
func askedRun(t *testing.T, h http.Handler, host *rawHost, key, wf, input, agent string) string {
	t.Helper()
	run := launchedRun(t, h, host, wf, input, agent)
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Go ahead with " + input + "?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	return run
}

// TestAgentTokenWorkflowSelectionCoversWaitingAndLaterRuns: an agent asks for one token over three
// workflows; Zach reviews the exact list (names and ids) and grants two. The token then decides a
// run that was already waiting before it was asked for and a run started later, of either granted
// workflow, and is refused on the third workflow's run. A selection naming an unknown, malformed,
// deleted or another account's workflow is refused when asked for and when approved.
func TestAgentTokenWorkflowSelectionCoversWaitingAndLaterRuns(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	alpha := agentTokenSignoffWorkflow(t, h, "/w/app")
	beta := agentTokenSignoffWorkflow(t, h, "/w/app")
	gamma := agentTokenSignoffWorkflow(t, h, "/w/app")
	for name, id := range map[string]string{"Alpha docs": alpha, "Beta docs": beta, "Gamma docs": gamma} {
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflows SET name = $2 WHERE id = $1`, id, name); err != nil {
			t.Fatal(err)
		}
	}
	// A run of alpha is already waiting on Zach before any token exists.
	waiting := askedRun(t, h, host, key, alpha, "the old docs", "orch-a1")

	// Bad selections are refused at request.
	_, _, otherRun := otherAccount(t, h, d)
	var otherWF string
	if err := d.Owner.QueryRow(t.Context(), `SELECT workflow_id::text FROM workflow_runs WHERE id = $1`, otherRun).Scan(&otherWF); err != nil {
		t.Fatal(err)
	}
	deleted := agentTokenSignoffWorkflow(t, h, "/w/app")
	if rec := call(t, h, http.MethodDelete, "/api/workflows/"+deleted, "", sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("delete workflow = %d %s", rec.Code, rec.Body)
	}
	for name, sel := range map[string]string{
		"unknown":       `["` + alpha + `","00000000-0000-4000-8000-000000000001"]`,
		"malformed":     `["` + alpha + `","not-a-workflow"]`,
		"deleted":       `["` + alpha + `","` + deleted + `"]`,
		"other account": `["` + alpha + `","` + otherWF + `"]`,
		"empty":         `[]`,
	} {
		rec := call(t, h, http.MethodPost, "/api/agent-tokens", `{"scope":"workflows","workflows":`+sel+`,"actions":["approve"]}`, hostJSON(key))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("request with a %s workflow = %d %s, want 400", name, rec.Code, rec.Body)
		}
	}

	req := requestAgentToken(t, h, key, `{"scope":"workflows","workflows":["`+alpha+`","`+beta+`","`+gamma+`"],"actions":["approve","deny","input"],"ttl":"1h","reason":"Handle the docs runs"}`)
	// The review page lists the exact selection, with names and ids, as checkboxes.
	page := get(t, h, "/agent-tokens", nil).Body.String()
	for _, want := range []string{"Alpha docs", "Beta docs", "Gamma docs", alpha, beta, gamma, `name="workflows" value="` + alpha + `"`} {
		if !strings.Contains(page, want) {
			t.Errorf("/agent-tokens lacks %q", want)
		}
	}
	// SQL names the selection.
	code, res := sqlPost(t, h, q(`SELECT workflow_name, requested, granted FROM agent_approval_token_workflows WHERE token_id = `+sqlString(req.ID)+` ORDER BY workflow_name`))
	if code != http.StatusOK || len(res.Rows) != 3 || res.Rows[0][0] != "Alpha docs" || res.Rows[0][1] != true || res.Rows[0][2] != false {
		t.Fatalf("agent_approval_token_workflows = %d %+v", code, res)
	}
	// Gamma is deleted before Zach decides: approving the selection as asked is refused, naming it.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflows SET deleted_at = now() WHERE id = $1`, gamma); err != nil {
		t.Fatal(err)
	}
	if rec := approveToken(t, h, req.ID, `{}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), gamma) {
		t.Fatalf("approve with a deleted workflow = %d %s, want 400 naming it", rec.Code, rec.Body)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflows SET deleted_at = NULL WHERE id = $1`, gamma); err != nil {
		t.Fatal(err)
	}
	// Another account's workflow cannot be granted either.
	if rec := approveToken(t, h, req.ID, `{"workflows":["`+alpha+`","`+otherWF+`"]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("approve with another account's workflow = %d %s, want 400", rec.Code, rec.Body)
	}
	// Zach grants a subset in one decision.
	rec := approveToken(t, h, req.ID, `{"workflows":["`+beta+`","`+alpha+`"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve subset = %d %s", rec.Code, rec.Body)
	}
	token := claimed(t, h, key, req)

	code, res = sqlPost(t, h, q(`SELECT workflow_id::text FROM agent_approval_token_workflows WHERE token_id = `+sqlString(req.ID)+` AND granted ORDER BY workflow_name`))
	if code != http.StatusOK || len(res.Rows) != 2 || res.Rows[0][0] != alpha || res.Rows[1][0] != beta {
		t.Fatalf("granted = %d %+v", code, res)
	}
	whoami := call(t, h, http.MethodGet, "/api/agent-token", "", tokenJSON(token)).Body.String()
	if !strings.Contains(whoami, "Alpha docs") || !strings.Contains(whoami, beta) || strings.Contains(whoami, "Gamma docs") || strings.Contains(whoami, token) {
		t.Fatalf("whoami = %s", whoami)
	}

	// The run that was waiting before the token existed: approved.
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+waiting+"/reply", `{"text":"Yes, go ahead."}`, tokenJSON(token)); rec.Code != http.StatusOK {
		t.Fatalf("reply to the already-waiting run = %d %s", rec.Code, rec.Body)
	}
	succeed(t, host, nextMessage(t, host), `{}`)
	// A later run of beta.
	later := askedRun(t, h, host, key, beta, "the new docs", "orch-b1")
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+later+"/deny", `{"text":"Not now."}`, tokenJSON(token)); rec.Code != http.StatusOK {
		t.Fatalf("deny on a later run of a granted workflow = %d %s", rec.Code, rec.Body)
	}
	succeed(t, host, nextMessage(t, host), `{}`)
	// gamma was asked for but not granted: refused, and audited with the workflow.
	third := askedRun(t, h, host, key, gamma, "gamma docs", "orch-c1")
	rec = call(t, h, http.MethodPost, "/api/agent-token/runs/"+third+"/reply", `{"text":"ok"}`, tokenJSON(token))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "outside") {
		t.Fatalf("reply on the ungranted workflow = %d %s, want 403", rec.Code, rec.Body)
	}
	code, res = sqlPost(t, h, q(`SELECT count(*) FILTER (WHERE result = 'done'), count(*) FILTER (WHERE result = 'refused' AND data->>'workflow_id' = `+sqlString(gamma)+`) FROM audit WHERE action = 'grant.use' AND grant_id = `+sqlString(req.ID)))
	if code != http.StatusOK || res.Rows[0][0] != float64(2) || res.Rows[0][1] != float64(1) {
		t.Fatalf("uses = %d %+v", code, res)
	}
	// Live tokens show the granted names and ids.
	page = get(t, h, "/agent-tokens", nil).Body.String()
	if !strings.Contains(page, "Alpha docs") || !strings.Contains(page, alpha) {
		t.Error("the live token does not name its workflows")
	}
}

// TestAgentTokenLaunchGrant: a launch-only token starts a selected workflow (a Factory Task-like
// one, with its input and repository) exactly once across retries, within the approved
// repositories; it is refused on another workflow, another repository, without an idempotency
// key, for creation and for run decisions, after expiry and after revocation.
func TestAgentTokenLaunchGrant(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	factory := createWorkflow(t, h, workflow.Starting)
	other := fixedWorkflow(t, h)

	// launch needs explicit workflows: every run, a repository or a run is refused.
	for _, body := range []string{
		`{"scope":"all","actions":["launch"]}`,
		`{"scope":"repo","scopeValue":"/w/app","actions":["launch"]}`,
		`{"scope":"workflows","workflows":["` + factory + `"],"actions":["approve"],"launchRepos":["/w/app"]}`,
	} {
		if rec := call(t, h, http.MethodPost, "/api/agent-tokens", body, hostJSON(key)); rec.Code != http.StatusBadRequest {
			t.Errorf("request %s = %d %s, want 400", body, rec.Code, rec.Body)
		}
	}
	req := requestAgentToken(t, h, key, `{"scope":"workflows","workflows":["`+factory+`"],"actions":["launch"],"launchRepos":["/w/app/"],"ttl":"1h","reason":"Start the docs task"}`)
	page := get(t, h, "/agent-tokens", nil).Body.String()
	if !strings.Contains(page, "<b>start runs</b>") || !strings.Contains(page, "/w/app") {
		t.Error("the review does not say the token may launch, or where")
	}
	if !strings.Contains(page, "restricts <b>launches only</b>") {
		t.Error("the review does not say the launch repositories restrict launches only, not run decisions")
	}
	// The form starts with launch checked, as it was asked for, and approving as asked grants it.
	if !strings.Contains(page, `value="launch" checked`) {
		t.Error("the approve form does not start with the launch asked for checked")
	}
	if rec := approveToken(t, h, req.ID, `{}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"actions":["launch"]`) {
		t.Fatalf("approve as asked of a launch-only request = %d %s, want launch granted", rec.Code, rec.Body)
	}
	token := claimed(t, h, key, req)

	launch := func(wf, idem, body string) *httptest.ResponseRecorder {
		return call(t, h, http.MethodPost, "/api/agent-token/workflows/"+wf+"/runs", body, launchJSON(token, idem))
	}
	body := `{"input":"Fix the typo in the docs","repo":"/w/app"}`
	if rec := launch(factory, "", body); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Idempotency-Key") {
		t.Fatalf("launch without an idempotency key = %d %s, want 400", rec.Code, rec.Body)
	}
	if rec := launch(factory, "docs-1", `{"input":"Fix it","repo":"/w/elsewhere"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("launch into an unapproved repository = %d %s, want 403", rec.Code, rec.Body)
	}
	if rec := launch(factory, "docs-1", `{"input":"Fix it"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("launch without naming a repository under a repository restriction = %d %s, want 403", rec.Code, rec.Body)
	}
	rec := launch(factory, "docs-1", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body)
	}
	var first struct {
		RunID    string `json:"runId"`
		Replayed bool   `json:"replayed"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &first)
	// A retry with the same key and body is the same run, not another.
	rec = launch(factory, "docs-1", body)
	var again struct {
		RunID    string `json:"runId"`
		Replayed bool   `json:"replayed"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &again)
	if rec.Code != http.StatusOK || again.RunID != first.RunID || !again.Replayed {
		t.Fatalf("retry = %d %s, want the first run %s replayed", rec.Code, rec.Body, first.RunID)
	}
	if rec := launch(factory, "docs-1", `{"input":"Something else","repo":"/w/app"}`); rec.Code != http.StatusConflict {
		t.Fatalf("same key, different launch = %d %s, want 409", rec.Code, rec.Body)
	}
	code, res := sqlPost(t, h, q(`SELECT count(*), max(agent_token_id::text), max(requested_repo), max(input) FROM workflow_runs WHERE workflow_id = `+sqlString(factory)))
	if code != http.StatusOK || res.Rows[0][0] != float64(1) || res.Rows[0][1] != req.ID || res.Rows[0][2] != "/w/app" || !strings.Contains(res.Rows[0][3].(string), "Fix the typo") {
		t.Fatalf("runs = %d %+v, want exactly one, attributed to the token", code, res)
	}
	// The run page says who launched it.
	if runPage := get(t, h, "/workflow-runs/"+first.RunID, nil).Body.String(); !strings.Contains(runPage, "agent approval token") {
		t.Error("the run page does not say an agent approval token launched it")
	}
	// Another workflow: refused.
	if rec := launch(other, "other-1", `{"input":"Fix it","repo":"/w/app"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("launch of an unselected workflow = %d %s, want 403", rec.Code, rec.Body)
	}
	// No create, no run decisions.
	if rec := call(t, h, http.MethodPost, "/api/agent-token/workflows", `{"name":"New","definition":{}}`, tokenJSON(token)); rec.Code != http.StatusForbidden {
		t.Fatalf("create with a launch-only token = %d %s, want 403", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+first.RunID+"/input", `{"text":"hi"}`, tokenJSON(token)); rec.Code != http.StatusForbidden {
		t.Fatalf("input with a launch-only token = %d %s, want 403", rec.Code, rec.Body)
	}
	// Audit: the launch, with its run and workflow, and the refusals.
	code, res = sqlPost(t, h, q(`SELECT count(*) FILTER (WHERE result = 'done' AND permission = 'launch' AND run_id = `+sqlString(first.RunID)+` AND data->>'workflow_id' = `+sqlString(factory)+`), count(*) FILTER (WHERE result = 'refused') FROM audit WHERE action = 'grant.use' AND grant_id = `+sqlString(req.ID)))
	if code != http.StatusOK || res.Rows[0][0] != float64(1) || res.Rows[0][1].(float64) < 5 {
		t.Fatalf("uses = %d %+v", code, res)
	}
	// The token never reaches the audit or the run.
	code, res = sqlPost(t, h, q(`SELECT (SELECT count(*) FROM audit u WHERE u.action = 'grant.use' AND u::text LIKE '%`+token+`%') + (SELECT count(*) FROM workflow_runs r WHERE r::text LIKE '%`+token+`%')`))
	if code != http.StatusOK || res.Rows[0][0] != float64(0) {
		t.Fatalf("the token is recorded: %+v", res)
	}

	// Expired: refused.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE agent_approval_tokens SET expires_at = now() - interval '1 second' WHERE id = $1`, req.ID); err != nil {
		t.Fatal(err)
	}
	if rec := launch(factory, "docs-2", body); rec.Code != http.StatusUnauthorized {
		t.Fatalf("launch after expiry = %d, want 401", rec.Code)
	}
	// Revoked: refused.
	req2 := requestAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+factory+`","actions":["launch"]}`)
	if rec := approveToken(t, h, req2.ID, `{"actions":["launch"]}`); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	token2 := claimed(t, h, key, req2)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req2.ID+"/revoke", `{"reason":"done"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-token/workflows/"+factory+"/runs", body, launchJSON(token2, "docs-3")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("launch after revocation = %d, want 401", rec.Code)
	}
	code, res = sqlPost(t, h, q(`SELECT count(*) FROM workflow_runs WHERE workflow_id = `+sqlString(factory)))
	if code != http.StatusOK || res.Rows[0][0] != float64(1) {
		t.Fatalf("runs after refusals = %+v, want still one", res)
	}
}

// TestAgentTokenLaunchOfDeletedWorkflowIsRefused: a granted workflow deleted later cannot be launched.
func TestAgentTokenLaunchOfDeletedWorkflowIsRefused(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	_, token := issueAgentTokenGranting(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch"]}`, `{"actions":["launch"]}`)
	if rec := call(t, h, http.MethodDelete, "/api/workflows/"+wf, "", sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	rec := call(t, h, http.MethodPost, "/api/agent-token/workflows/"+wf+"/runs", `{"input":"Fix it"}`, launchJSON(token, "k1"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("launch of a deleted workflow = %d %s, want 404", rec.Code, rec.Body)
	}
	code, res := sqlPost(t, h, q(`SELECT count(*) FROM workflow_runs`))
	if code != http.StatusOK || res.Rows[0][0] != float64(0) {
		t.Fatalf("runs = %+v", res)
	}
}

// TestAgentTokenCreateGrant: a create-only token makes a new workflow definition through the
// normal validation, and nothing else: no run starts, no automatic trigger is accepted, it is
// never the default, it joins no launch grant, and the token can neither launch nor decide runs.
func TestAgentTokenCreateGrant(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	existing := fixedWorkflow(t, h)

	reqID, token := issueAgentTokenGranting(t, h, key, `{"scope":"workflows","workflows":["`+existing+`"],"actions":["create"],"ttl":"1h"}`, `{"actions":["create"]}`)
	def := workflow.Starting
	def.Host = "host-1"
	def.Trigger = workflow.TriggerManual
	create := func(d workflow.Definition, name, idem string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]any{"name": name, "description": "Made by an agent", "definition": d})
		return call(t, h, http.MethodPost, "/api/agent-token/workflows", string(b), launchJSON(token, idem))
	}
	rec := create(def, "Agent-made docs task", "make-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	var made struct {
		WorkflowID string `json:"workflowId"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &made)
	// Retrying the same creation makes no second workflow.
	if rec := create(def, "Agent-made docs task", "make-1"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), made.WorkflowID) {
		t.Fatalf("create retry = %d %s", rec.Code, rec.Body)
	}
	code, res := sqlPost(t, h, q(`SELECT count(*), bool_or(is_default), max(created_by_agent_token_id::text) FROM workflows WHERE name = 'Agent-made docs task'`))
	if code != http.StatusOK || res.Rows[0][0] != float64(1) || res.Rows[0][1] != false || res.Rows[0][2] != reqID {
		t.Fatalf("created = %d %+v", code, res)
	}
	code, res = sqlPost(t, h, q(`SELECT count(*) FROM workflow_runs`))
	if code != http.StatusOK || res.Rows[0][0] != float64(0) {
		t.Fatalf("creation started a run: %+v", res)
	}
	code, res = sqlPost(t, h, q(`SELECT count(*) FROM agent_approval_token_workflows WHERE workflow_id = `+sqlString(made.WorkflowID)))
	if code != http.StatusOK || res.Rows[0][0] != float64(0) {
		t.Fatalf("the new workflow joined a grant: %+v", res)
	}
	// Normal validation applies.
	bad := def
	bad.Steps = nil
	if rec := create(bad, "No steps", "make-2"); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid definition = %d %s, want 400", rec.Code, rec.Body)
	}
	// Automatic triggers are refused.
	api := def
	api.APITrigger = true
	if rec := create(api, "API triggered", "make-3"); rec.Code != http.StatusForbidden {
		t.Fatalf("apiTrigger = %d %s, want 403", rec.Code, rec.Body)
	}
	email := def
	email.Trigger = workflow.TriggerEmail
	email.Email = &workflow.EmailFilter{From: []string{"someone@example.com"}}
	if rec := create(email, "Email triggered", "make-4"); rec.Code != http.StatusForbidden {
		t.Fatalf("email trigger = %d %s, want 403", rec.Code, rec.Body)
	}
	// It cannot launch, not even what it made, nor decide runs.
	if rec := call(t, h, http.MethodPost, "/api/agent-token/workflows/"+made.WorkflowID+"/runs", `{"input":"go"}`, launchJSON(token, "l1")); rec.Code != http.StatusForbidden {
		t.Fatalf("launch with a create-only token = %d %s, want 403", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-token/workflows/"+existing+"/runs", `{"input":"go"}`, launchJSON(token, "l2")); rec.Code != http.StatusForbidden {
		t.Fatalf("launch of a selected workflow with a create-only token = %d %s, want 403", rec.Code, rec.Body)
	}
	code, res = sqlPost(t, h, q(`SELECT count(*) FILTER (WHERE result = 'done' AND permission = 'create' AND data->>'workflow_id' = `+sqlString(made.WorkflowID)+`) FROM audit WHERE action = 'grant.use' AND grant_id = `+sqlString(reqID)))
	if code != http.StatusOK || res.Rows[0][0] != float64(1) {
		t.Fatalf("create audit = %+v", res)
	}
}

// TestAgentTokenNoExpansion: a token granted only run decisions (as every token before launch and
// create existed) can neither launch nor create: approving a request as asked grants only what it asked for.
func TestAgentTokenNoExpansion(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	id, token := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve","deny","input"]}`)
	code, res := sqlPost(t, h, q(`SELECT array_to_string(actions, ','), cardinality(launch_repos) FROM agent_approval_token_status WHERE id = `+sqlString(id)))
	if code != http.StatusOK || res.Rows[0][0] != "approve,deny,input" || res.Rows[0][1] != float64(0) {
		t.Fatalf("granted = %+v", res)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-token/workflows/"+wf+"/runs", `{"input":"go"}`, launchJSON(token, "k")); rec.Code != http.StatusForbidden {
		t.Fatalf("launch = %d, want 403", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-token/workflows", `{"name":"x","definition":{}}`, launchJSON(token, "k")); rec.Code != http.StatusForbidden {
		t.Fatalf("create = %d, want 403", rec.Code)
	}
	// A legacy row (as the first migration stored it) keeps exactly its actions.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE agent_approval_tokens SET requested_actions = '{approve}', actions = '{approve}' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, h, http.MethodGet, "/api/agent-token", "", tokenJSON(token)); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"launch"`) {
		t.Fatalf("whoami = %d %s", rec.Code, rec.Body)
	}
}

// TestAgentTokenQueuedInputKeepsItsAttribution: input a token sends a run whose orchestrator has
// not started yet reaches the orchestrator, at its first delivery, as the agent's with the token,
// never under the human's heading.
func TestAgentTokenQueuedInputKeepsItsAttribution(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	_, token := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["input"]}`)
	run := startRun(t, h, wf, "Fix the docs")
	create := host.command() // the orchestrator is not started yet
	if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/input", `{"text":"Also fix the README."}`, tokenJSON(token)); rec.Code != http.StatusOK {
		t.Fatalf("queued input = %d %s", rec.Code, rec.Body)
	}
	succeed(t, host, create, `{"workspaceId":"w-q","agentId":"orch-q"}`)
	cmd := nextMessage(t, host)
	args := string(cmd.Args)
	if !strings.Contains(args, "Also fix the README.") || !strings.Contains(args, "agent approval token") || !strings.Contains(args, "agent-helper") {
		t.Fatalf("first delivery of the queued input = %s", args)
	}
}

// TestAgentTokenCLILaunchAndCreate drives launch and create from `intelligence agent-token`: a
// retried launch starts one run, and create reads the workflow from a file.
func TestAgentTokenCLILaunchAndCreate(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	alpha := fixedWorkflow(t, h)
	beta := fixedWorkflow(t, h)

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
		code := cli.AgentTokenCLI(t.Context(), args, getenv, strings.NewReader(""), &out, &errb, srv.Client(), func(time.Duration) {})
		return code, out.String(), errb.String()
	}
	code, out, errOut := cli("request", "--workflow", alpha+","+beta, "--actions", "launch,create", "--launch-repo", "/w/app", "--reason", "Start the docs tasks")
	if code != 0 {
		t.Fatalf("request: %d %q %q", code, out, errOut)
	}
	code, res := sqlPost(t, h, q(`SELECT id::text, requested_scope, cardinality(requested_workflow_ids), array_to_string(requested_launch_repos, ',') FROM agent_approval_tokens`))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][1] != "workflows" || res.Rows[0][2] != float64(2) || res.Rows[0][3] != "/w/app" {
		t.Fatalf("request row: %+v", res)
	}
	id := res.Rows[0][0].(string)
	if rec := approveToken(t, h, id, `{}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"actions":["launch","create"]`) {
		t.Fatalf("approve as asked of a launch and create request = %d %s, want both granted", rec.Code, rec.Body)
	}
	if code, out, errOut := cli("claim", id); code != 0 {
		t.Fatalf("claim: %d %q %q", code, out, errOut)
	}
	code, out, errOut = cli("status")
	if code != 0 || !strings.Contains(out, alpha) || !strings.Contains(out, "launch") {
		t.Fatalf("status: %d %q %q", code, out, errOut)
	}
	code, out, errOut = cli("launch", "--workflow", alpha, "--input", "Fix the docs", "--repo", "/w/app", "--idempotency-key", "cli-1")
	if code != 0 || !strings.Contains(out, "Launched") {
		t.Fatalf("launch: %d %q %q", code, out, errOut)
	}
	code, out, errOut = cli("launch", "--workflow", alpha, "--input", "Fix the docs", "--repo", "/w/app", "--idempotency-key", "cli-1")
	if code != 0 || !strings.Contains(out, "already") {
		t.Fatalf("launch retry: %d %q %q", code, out, errOut)
	}
	code, res = sqlPost(t, h, q(`SELECT count(*) FROM workflow_runs`))
	if code != http.StatusOK || res.Rows[0][0] != float64(1) {
		t.Fatalf("runs = %+v, want 1", res)
	}
	def := workflow.Starting
	def.Host = "host-1"
	def.Trigger = workflow.TriggerManual
	b, _ := json.Marshal(map[string]any{"name": "CLI-made task", "definition": def})
	file := filepath.Join(home, "wf.json")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = cli("create", "@"+file)
	if code != 0 || !strings.Contains(out, "Created workflow") {
		t.Fatalf("create: %d %q %q", code, out, errOut)
	}
	code, res = sqlPost(t, h, q(`SELECT count(*) FROM workflow_runs`))
	if code != http.StatusOK || res.Rows[0][0] != float64(1) {
		t.Fatalf("creation started a run: %+v", res)
	}
}

// TestAgentTokenRedeliveryKeepsTheDelegate: a reply or input an agent sent with a token whose
// message failed to reach the orchestrator goes again with the next message (a continuation, or
// the refusal of a repeated ask) still as that agent's with the token, never as Zach's own answer.
func TestAgentTokenRedeliveryKeepsTheDelegate(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	const reply = "Yes: ship the synthetic widget change"
	for _, next := range []string{"continuation", "ask", "queued"} {
		t.Run(next, func(t *testing.T) {
			b := f.reset(t)
			d, clock, h := f.d, f.clock, f.h
			key := keyOf(t, h, "host-1")
			wf := fixedWorkflow(t, h)
			_, token := issueAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["input"]}`)
			run := startRun(t, h, wf, "update the synthetic widget")
			create := b.command()
			var sent hostclient.Command
			if next == "queued" {
				if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/input", `{"text":"`+reply+`"}`, tokenJSON(token)); rec.Code != http.StatusOK {
					t.Fatalf("queued input = %d %s", rec.Code, rec.Body)
				}
				succeed(t, b, create, `{"workspaceId":"w-run","agentId":"orch-1"}`)
				sent = b.command()
			} else {
				succeed(t, b, create, `{"workspaceId":"w-run","agentId":"orch-1"}`)
				if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Ship the widget change?"}); code != 200 {
					t.Fatalf("ask: %d %s", code, msg)
				}
				if rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/reply", `{"text":"`+reply+`"}`, tokenJSON(token)); rec.Code != http.StatusOK {
					t.Fatalf("token reply = %d %s", rec.Code, rec.Body)
				}
				sent = nextMessage(t, b)
			}
			if !strings.Contains(commandText(t, sent), reply) || !strings.Contains(commandText(t, sent), "agent approval token") {
				t.Fatalf("first delivery: %s", commandText(t, sent))
			}
			failCommand(t, b, sent, "not connected to the Paseo daemon")

			delegated := func(where, text string) {
				t.Helper()
				if !strings.Contains(text, reply) || !strings.Contains(text, "agent approval token") || !strings.Contains(text, "agent-helper") {
					t.Errorf("%s does not name the delegate:\n%s", where, text)
				}
				for _, human := range []string{"Zach's reply to your note", "Zach's input below", "Zach already answered", "his reply may not"} {
					if strings.Contains(text, human) {
						t.Errorf("%s calls the delegate's message Zach's own (%q):\n%s", where, human, text)
					}
				}
			}
			switch next {
			case "continuation", "queued":
				engine := workflow.NewEngine(d.Owner, clock.Now)
				rep := wfReport()
				rep.Paseo.Agents = []hostclient.Agent{{ID: "orch-1", WorkspaceID: "w-run", Status: "idle", RequiresAttention: true, AttentionReason: "finished"}}
				reconcile := func() {
					t.Helper()
					if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
						t.Fatal(ack.Error)
					}
					if err := engine.ReconcileStalls(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				reconcile()
				clock.Add(2 * time.Minute)
				reconcile()
				delegated("the continuation", commandText(t, b.command()))
			case "ask":
				code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Re-sent: ship it?"})
				if code != 200 || !strings.Contains(msg, "already answered") {
					t.Fatalf("re-ask: %d %s", code, msg)
				}
				delegated("the refused re-ask", msg)
			}
		})
	}
}

// issueAgentTokenGranting asks for a token with body, approves it with grant and claims it.
func issueAgentTokenGranting(t *testing.T, h http.Handler, key, body, grant string) (string, string) {
	t.Helper()
	req := requestAgentToken(t, h, key, body)
	if rec := approveToken(t, h, req.ID, grant); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	return req.ID, claimed(t, h, key, req)
}

// TestAgentTokenApprovesWhatWasAskedLaunchAndCreateIncluded: the approve form starts with every
// action the agent asked for checked, launch and create included, and approving as asked grants
// them all; the owner can still uncheck them to narrow the grant.
func TestAgentTokenApprovesWhatWasAskedLaunchAndCreateIncluded(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	req := requestAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve","launch","create"]}`)
	page := get(t, h, "/agent-tokens", nil).Body.String()
	for _, a := range []string{"approve", "launch", "create"} {
		if !strings.Contains(page, `value="`+a+`" checked`) {
			t.Errorf("the approve form should start with %s, which was asked for, checked", a)
		}
	}
	for _, a := range []string{"deny", "input"} {
		if strings.Contains(page, `value="`+a+`" checked`) {
			t.Errorf("the approve form starts with %s checked, which was not asked for", a)
		}
	}
	if strings.Contains(page, "stay unchecked") {
		t.Error("the page still says launch and create stay unchecked")
	}
	rec := approveToken(t, h, req.ID, `{}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"actions":["approve","launch","create"]`) {
		t.Fatalf("approve as asked = %d %s, want approve, launch and create", rec.Code, rec.Body)
	}
	other := requestAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve","launch","create"]}`)
	rec = approveToken(t, h, other.ID, `{"actions":["approve"]}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"actions":["approve"]`) {
		t.Fatalf("approve narrowed to approve = %d %s", rec.Code, rec.Body)
	}
}

// TestAgentTokenShowsEachWorkflowsProjectReach: the review form, the live token and the token's
// claim and status say which repositories a launch of each workflow could work in (a fixed
// directory, mapped routes, or for a matched project any repository the agent names), and warn
// when nothing limits a matched one.
func TestAgentTokenShowsEachWorkflowsProjectReach(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	fixed := fixedWorkflow(t, h)
	mappedDef := workflow.Starting
	mappedDef.Project = workflow.Project{Mode: workflow.ProjectMap, Routes: []workflow.ProjectRoute{
		{Keys: []string{"alpha"}, Directory: "/w/app", Slug: "example/app"},
	}}
	mapped := createWorkflow(t, h, mappedDef)
	match := createWorkflow(t, h, workflow.Starting)

	req := requestAgentToken(t, h, key, `{"scope":"workflows","workflows":["`+fixed+`","`+mapped+`","`+match+`"],"actions":["launch"]}`)
	page := get(t, h, "/agent-tokens", nil).Body.String()
	for _, want := range []string{"works only in /w/app<", "works only in /w/app (example/app)", "works in any repository host-1 reports", "data-open-launch"} {
		if !strings.Contains(page, want) {
			t.Errorf("review form lacks %q", want)
		}
	}
	if rec := approveToken(t, h, req.ID, `{"actions":["launch"]}`); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	code, out, _ := func() (int, string, string) {
		rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/claim", `{"claimSecret":`+jsonQuote(req.ClaimSecret)+`}`, hostJSON(key))
		return rec.Code, rec.Body.String(), ""
	}()
	var claim struct {
		Token   string `json:"token"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal([]byte(out), &claim)
	if code != http.StatusOK || !strings.Contains(claim.Message, "fixed: /w/app") || !strings.Contains(claim.Message, "ANY repository the host reports") {
		t.Fatalf("claim = %d %s", code, out)
	}
	status := call(t, h, http.MethodGet, "/api/agent-token", "", tokenJSON(claim.Token)).Body.String()
	for _, want := range []string{"fixed: /w/app", "routes: /w/app (example/app)", "match: any repository", "ANY repository the host reports", `"anyRepository":true`} {
		if !strings.Contains(status, want) {
			t.Errorf("status lacks %q: %s", want, status)
		}
	}
	page = get(t, h, "/agent-tokens", nil).Body.String()
	live := page[strings.Index(page, `id="live"`):]
	for _, want := range []string{"works only in /w/app<", "works only in /w/app (example/app)", "works in any repository host-1 reports", "data-open-launch"} {
		if !strings.Contains(live, want) {
			t.Errorf("live tokens lack %q", want)
		}
	}
}
