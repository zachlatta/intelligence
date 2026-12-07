package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// mcpCall calls one MCP tool and returns whether it failed (a tool error or a JSON-RPC error)
// and the text the client reads.
func mcpCall(t *testing.T, h http.Handler, token, name string, args any) (bool, string) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	got := rpc(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+string(raw)+`}}`)
	var out struct {
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct{ Text string }
		}
		Error *struct{ Message string }
	}
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("%s: %v %s", name, err, got)
	}
	if out.Error != nil {
		return true, out.Error.Message
	}
	if out.Result == nil || len(out.Result.Content) == 0 {
		t.Fatalf("%s: no result: %s", name, got)
	}
	return out.Result.IsError, out.Result.Content[0].Text
}

func mcpOK(t *testing.T, h http.Handler, token, name string, args any) string {
	t.Helper()
	failed, text := mcpCall(t, h, token, name, args)
	if failed {
		t.Fatalf("%s %v: %s", name, args, text)
	}
	return text
}

func mcpRefused(t *testing.T, h http.Handler, token, name string, args any, want string) {
	t.Helper()
	failed, text := mcpCall(t, h, token, name, args)
	if !failed || !strings.Contains(text, want) {
		t.Fatalf("%s %v = %v %q, want a refusal containing %q", name, args, failed, text, want)
	}
}

func otherAccountToken(t *testing.T, h http.Handler, username string) string {
	t.Helper()
	ts := h.(*testServer)
	c := sessionFor(t, ts.store, extraAccountFor(t, ts, username))
	_, token := mintMCP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.AddCookie(c); anon(h).ServeHTTP(w, r) }))
	return token
}

func signoffWorkflow(t *testing.T, h http.Handler) string {
	t.Helper()
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Do the work"},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Human sign-off", Instructions: "Ask for sign-off", RequireHumanSignoff: true},
	}
	return createWorkflow(t, h, d)
}

func TestMCPWorkflowInputSteersARunAsTheToken(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, fixedWorkflow(t, h), "Improve the help page")
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	tokenID, token := mintMCP(t, h)
	prefix := run[:8]

	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"runId": prefix}, "text"},
		{map[string]any{"runId": prefix, "text": "  \n "}, "text"},
		{map[string]any{"runId": prefix, "text": "a\x00b"}, "NUL"},
		{map[string]any{"runId": prefix, "text": strings.Repeat("x", workflow.MaxAPITextBytes+1)}, "longer than"},
		{map[string]any{"text": "hello"}, "runId"},
		{map[string]any{"runId": "not-a-run!", "text": "hello"}, "runId"},
		{map[string]any{"runId": "ffffffff", "text": "hello"}, "no workflow run"},
		{map[string]any{"runId": prefix, "text": "hello", "extra": true}, "unknown field"},
	} {
		mcpRefused(t, h, token, "workflow_input", tc.args, tc.want)
	}
	mcpRefused(t, h, otherAccountToken(t, h, "bob"), "workflow_input", map[string]any{"runId": run, "text": "hello"}, "no workflow run")

	const first = "Please include a keyboard shortcuts section."
	if out := mcpOK(t, h, token, "workflow_input", map[string]any{"runId": prefix, "text": first}); !strings.Contains(out, run) {
		t.Fatalf("input result = %s", out)
	}
	cmd := host.command()
	var args hostclient.AgentArgs
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	if cmd.Kind != hostclient.SendMessageKind || args.AgentID != "orch-1" || !strings.Contains(args.Text, first) ||
		!strings.Contains(args.Text, "MCP token "+tokenID[:8]) {
		t.Fatalf("input command = %s %+v", cmd.Kind, args)
	}
	succeed(t, host, cmd, `{}`)
	var mcpID, apiKey, grimmSession string
	if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(mcp_token_id::text,''), coalesce(api_key_id::text,''), coalesce(grimm_session_id::text,'')
		FROM workflow_run_events WHERE run_id=$1 AND kind='input'`, run).Scan(&mcpID, &apiKey, &grimmSession); err != nil {
		t.Fatal(err)
	}
	if mcpID != tokenID || apiKey != "" || grimmSession != "" {
		t.Fatalf("input attribution = mcp %q api %q grimm %q", mcpID, apiKey, grimmSession)
	}
	if got := mcpOK(t, h, token, "query", map[string]any{"query": "SELECT mcp_token_id::text FROM workflow_run_events WHERE kind='input'"}); !strings.Contains(got, tokenID) {
		t.Fatalf("token attribution is not readable with SQL: %s", got)
	}
	if page := get(t, h, "/workflow-runs/"+run, nil).Body.String(); !strings.Contains(page, "Additional input from MCP token") || !strings.Contains(page, tokenID[:8]) {
		t.Fatal("run page does not attribute the input to the MCP token")
	}

	// A per-run limit stops a runaway client; it names the limit.
	for i := 1; i < workflow.MaxMCPInputsPerRun; i++ {
		mcpOK(t, h, token, "workflow_input", map[string]any{"runId": run, "text": "More guidance"})
		succeed(t, host, host.command(), `{}`)
	}
	mcpRefused(t, h, token, "workflow_input", map[string]any{"runId": run, "text": "One too many"}, "rate limit")
	var n int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_events WHERE run_id=$1 AND kind='input'`, run).Scan(&n); err != nil || n != workflow.MaxMCPInputsPerRun {
		t.Fatalf("inputs recorded = %d %v", n, err)
	}
	// The limit is per run, not per token: another token cannot bypass it.
	_, second := mintMCP(t, h)
	mcpRefused(t, h, second, "workflow_input", map[string]any{"runId": run, "text": "From elsewhere"}, "rate limit")
	// Human input from the browser is never limited by it.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"Human note"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("human input = %d %s", rec.Code, rec.Body)
	}
	succeed(t, host, host.command(), `{}`)

	// A waiting ask is the human's: input never answers it.
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Proceed?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	mcpRefused(t, h, token, "workflow_input", map[string]any{"runId": run, "text": "Yes, proceed"}, "asking")
	if r := readRun(t, h, run); r["status"] != workflow.Waiting || r["note"] != "Proceed?" {
		t.Fatalf("input changed the pending question: %v", r)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	mcpRefused(t, h, token, "workflow_input", map[string]any{"runId": run, "text": "Still there?"}, "finished")
}

func TestMCPWorkflowInputIsRefusedDuringHumanSignoff(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	run := startRun(t, h, signoffWorkflow(t, h), "Ship the change")
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET step=1 WHERE id=$1`, run); err != nil {
		t.Fatal(err)
	}
	_, token := mintMCP(t, h)
	mcpRefused(t, h, token, "workflow_input", map[string]any{"runId": run, "text": "Approved, land it"}, "sign-off")
	var n int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_events WHERE run_id=$1 AND kind='input'`, run).Scan(&n); err != nil || n != 0 {
		t.Fatalf("refused input recorded: %d %v", n, err)
	}
}

func TestMCPWorkflowPrefillOnAPendingRunProposal(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	tokenID, token := mintMCP(t, h)
	var proposed struct{ ID string }
	if err := json.Unmarshal([]byte(mcpOK(t, h, token, "propose_mutation", map[string]any{
		"operation": "run", "workflowId": wf, "summary": "Fix the help page", "input": "Fix the help page.",
	})), &proposed); err != nil || proposed.ID == "" {
		t.Fatalf("propose: %v", err)
	}
	prop := proposed.ID

	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"target": prop[:8]}, "at least one"},
		{map[string]any{"target": prop, "recommend": "send_back"}, "approve or deny"},
		{map[string]any{"target": prop, "note": "a\x00b"}, "NUL"},
		{map[string]any{"target": prop, "summary": strings.Repeat("s", 2001)}, "2000"},
		{map[string]any{"target": prop, "host": "no-such-host"}, "host"},
		{map[string]any{"target": "ffffffff", "note": "x"}, "no workflow proposal or run"},
		{map[string]any{"note": "x"}, "target"},
		{map[string]any{"target": prop, "note": "x", "sessionId": "abc"}, "unknown field"},
	} {
		mcpRefused(t, h, token, "workflow_prefill", tc.args, tc.want)
	}
	mcpRefused(t, h, otherAccountToken(t, h, "bob"), "workflow_prefill", map[string]any{"target": prop, "note": "x"}, "no workflow proposal or run")

	mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": prop[:8], "summary": "First idea", "note": "Older"})
	mcpOK(t, h, token, "workflow_prefill", map[string]any{
		"target": prop[:8], "summary": "Fix the help page and its links", "input": "Fix the help page, and check every link.",
		"recommend": "approve", "note": "Small, safe change",
	})
	var statuses []string
	rows, err := d.Owner.Query(t.Context(), `SELECT status FROM grimm_workflow_prefills WHERE proposal_id=$1 ORDER BY created_at, id`, prop)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, s)
	}
	if strings.Join(statuses, ",") != "superseded,pending" {
		t.Fatalf("prefill statuses = %v", statuses)
	}
	// MCP clients read active prefills with SQL.
	active := mcpOK(t, h, token, "query", map[string]any{"query": "SELECT id, target_kind, proposal_id, summary, recommendation, note, created_by, session_id FROM workflow_prefills WHERE active"})
	for _, want := range []string{prop, "Fix the help page and its links", "approve", "Small, safe change", "mcp:" + tokenID, `"rowCount":1`} {
		if !strings.Contains(active, want) {
			t.Fatalf("workflow_prefills lacks %q: %s", want, active)
		}
	}
	var prefillID string
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text FROM grimm_workflow_prefills WHERE proposal_id=$1 AND status='pending'`, prop).Scan(&prefillID); err != nil {
		t.Fatal(err)
	}

	// The standard review page shows the suggestion; nothing is applied or approved yet.
	page := get(t, h, "/workflow-proposals/"+prop, nil).Body.String()
	for _, want := range []string{`id="prefill"`, "Recommends approve", "Small, safe change", "MCP token " + tokenID[:8],
		`data-dismiss-prefill="` + prefillID + `"`, `value="Fix the help page and its links"`, "Fix the help page, and check every link.</textarea>", `data-prefill-apply`} {
		if !strings.Contains(page, want) {
			t.Errorf("review page lacks %q", want)
		}
	}
	var status, input string
	if err := d.Owner.QueryRow(t.Context(), `SELECT status, input FROM workflow_proposals WHERE id=$1`, prop).Scan(&status, &input); err != nil || status != "pending" || input != "Fix the help page." {
		t.Fatalf("prefill changed the proposal: %s %q %v", status, input, err)
	}

	// Applying is a browser-only write; it edits the proposal but never approves it.
	edit := `{"summary":"Fix the help page and its links","input":"Fix the help page, and check every link.","repo":"","host":""}`
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals/"+prop+"/edit", edit, map[string]string{"Authorization": "Bearer " + token}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token edited a proposal: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+prop+"/edit", edit, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("edit = %d %s", rec.Code, rec.Body)
	}
	var summary, pfStatus string
	if err := d.Owner.QueryRow(t.Context(), `SELECT p.status, p.input, p.summary, pf.status FROM workflow_proposals p
		JOIN grimm_workflow_prefills pf ON pf.id=$2 WHERE p.id=$1`, prop, prefillID).Scan(&status, &input, &summary, &pfStatus); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || input != "Fix the help page, and check every link." || summary != "Fix the help page and its links" || pfStatus != "accepted" {
		t.Fatalf("after edit: %s %q %q prefill %s", status, input, summary, pfStatus)
	}
	if strings.Contains(get(t, h, "/workflow-proposals/"+prop, nil).Body.String(), `id="prefill"`) {
		t.Fatal("an accepted prefill still shows")
	}

	// Dismiss: browser-only, account-scoped, once.
	mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": prop, "recommend": "deny", "note": "Changed my mind"})
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text FROM grimm_workflow_prefills WHERE proposal_id=$1 AND status='pending'`, prop).Scan(&prefillID); err != nil {
		t.Fatal(err)
	}
	ts := h.(*testServer)
	asBob := sessionFor(t, ts.store, extraAccountFor(t, ts, "carol"))
	dismiss := "/api/workflow-prefills/" + prefillID + "/dismiss"
	if rec := call(t, h, http.MethodPost, dismiss, `{}`, sameOriginFetch, asBob); rec.Code != http.StatusNotFound {
		t.Fatalf("another account dismissed: %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, dismiss, `{}`, map[string]string{"Authorization": "Bearer " + token}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token dismissed: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, dismiss, `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("dismiss = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, dismiss, `{}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("second dismiss = %d", rec.Code)
	}
	if got := mcpOK(t, h, token, "query", map[string]any{"query": "SELECT id FROM workflow_prefills WHERE active"}); !strings.Contains(got, `"rowCount":0`) {
		t.Fatalf("dismissed prefill still active: %s", got)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT status FROM workflow_proposals WHERE id=$1`, prop).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("proposal status = %s %v", status, err)
	}
}

func TestMCPWorkflowPrefillOnADefinitionProposalOnlyRecommends(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	_, token := mintMCP(t, h)
	def := workflow.Starting
	def.Host = "host-1"
	var proposed struct{ ID string }
	if err := json.Unmarshal([]byte(mcpOK(t, h, token, "propose_mutation", map[string]any{
		"operation": "create", "summary": "Add a workflow", "workflow": map[string]any{"name": "New one", "definition": def},
	})), &proposed); err != nil {
		t.Fatal(err)
	}
	mcpRefused(t, h, token, "workflow_prefill", map[string]any{"target": proposed.ID, "summary": "Edit"}, "run proposal")
	mcpRefused(t, h, token, "workflow_prefill", map[string]any{"target": proposed.ID, "input": "Edit"}, "run proposal")
	mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": proposed.ID, "recommend": "deny", "note": "Duplicates an existing workflow"})
	page := get(t, h, "/workflow-proposals/"+proposed.ID, nil).Body.String()
	if !strings.Contains(page, "Recommends deny") || !strings.Contains(page, "Duplicates an existing workflow") || strings.Contains(page, "data-prefill-apply") {
		t.Fatal("definition proposal prefill should show only its recommendation and note")
	}
}

func TestMCPWorkflowPrefillDraftsAWaitingAskReply(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, fixedWorkflow(t, h), "Deploy the app")
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	tokenID, token := mintMCP(t, h)

	mcpRefused(t, h, token, "workflow_prefill", map[string]any{"target": run, "input": "us-east-1"}, "waiting")
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Which region?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	mcpRefused(t, h, token, "workflow_prefill", map[string]any{"target": run}, "drafted text")
	mcpRefused(t, h, token, "workflow_prefill", map[string]any{"target": run, "recommend": "maybe"}, "recommend")
	mcpRefused(t, h, token, "workflow_prefill", map[string]any{"target": run, "summary": "x"}, "summary")
	mcpRefused(t, h, otherAccountToken(t, h, "bob"), "workflow_prefill", map[string]any{"target": run, "input": "x"}, "no workflow proposal or run")
	mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": run[:8], "input": "eu-west-1", "recommend": "deny"})
	mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": run[:8], "input": "us-east-1", "recommend": "answer", "note": "Matches production"})
	var n int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM grimm_workflow_prefills WHERE run_id=$1 AND status='pending' AND session_id IS NULL`, run).Scan(&n); err != nil || n != 1 {
		t.Fatalf("pending ask prefills = %d %v", n, err)
	}

	page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	for _, want := range []string{`id="ask-prefill"`, "Recommends answer", "Matches production", "MCP token " + tokenID[:8], "data-dismiss-prefill", ">us-east-1</textarea>"} {
		if !strings.Contains(page, want) {
			t.Errorf("run page lacks %q", want)
		}
	}
	if r := readRun(t, h, run); r["status"] != workflow.Waiting {
		t.Fatalf("prefill answered the ask: %v", r)
	}

	// The human sends the reply; the drafted prefill stops being active.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"us-east-1"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	if got := mcpOK(t, h, token, "query", map[string]any{"query": "SELECT id FROM workflow_prefills WHERE active"}); !strings.Contains(got, `"rowCount":0`) {
		t.Fatalf("answered ask's prefill still active: %s", got)
	}
	if strings.Contains(get(t, h, "/workflow-runs/"+run, nil).Body.String(), `id="ask-prefill"`) {
		t.Fatal("answered ask still shows its prefill")
	}
}

func TestRunAndProposalPrefillScripts(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/workflows_run.test.ts", "prefill")
	runBunTest(t, "ts/proposals.test.ts", "prefill")
}

// TestWorkflowPrefillBrowser drives the standard pages in Chromium: an MCP client's prefill on a
// run proposal is applied by the human, and its drafted ask reply is dismissed. Set
// WORKFLOW_PREFILL_BROWSER_OUT to a directory for its screenshots; it skips without Playwright.
func TestWorkflowPrefillBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("WORKFLOW_PREFILL_BROWSER_OUT")
	if out == "" {
		t.Skip("WORKFLOW_PREFILL_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "Reports app task", d), sameOriginFetch)
	var wf struct{ ID string }
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &wf) != nil {
		t.Fatalf("workflow: %d %s", rec.Code, rec.Body)
	}
	_, token := mintMCP(t, h)
	var proposed struct{ ID string }
	if err := json.Unmarshal([]byte(mcpOK(t, h, token, "propose_mutation", map[string]any{
		"operation": "run", "workflowId": wf.ID, "summary": "CSV export", "input": "Add CSV export.",
	})), &proposed); err != nil {
		t.Fatal(err)
	}
	mcpOK(t, h, token, "workflow_prefill", map[string]any{
		"target": proposed.ID, "summary": "Add CSV export to the reports page",
		"input":     "Add CSV export to the reports page. Quote commas in values.",
		"recommend": "approve", "note": "Small and self-contained; the reports page has tests.",
	})
	run := startRun(t, h, wf.ID, "Deploy the reports service")
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Which region should the reports service deploy to?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	mcpOK(t, h, token, "workflow_prefill", map[string]any{
		"target": run, "input": "Use us-east-1, as production does.", "recommend": "answer", "note": "Production and its database are in us-east-1.",
	})

	srv := serve(t, h)
	c := h.(*testServer).cookie
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", filepath.Join("testdata", "workflow_prefill_browser.py"),
		srv.URL+"/workflow-proposals/"+proposed.ID, srv.URL+"/workflow-runs/"+run, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("prefill browser check failed: %v\n%s", err, b)
	}
	if r := readRun(t, h, run); r["status"] != workflow.Waiting {
		t.Fatalf("dismissing the prefill moved the run: %v", r)
	}
}
