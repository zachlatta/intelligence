package web

import (
	"encoding/json"
	"errors"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
	"golang.org/x/net/html"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func mintMCP(t *testing.T, h http.Handler) (string, string) {
	t.Helper()
	r := call(t, h, "POST", "/api/mcp-tokens", `{}`, sameOriginFetch)
	var tok struct{ ID, Token string }
	if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &tok) != nil || tok.Token == "" {
		t.Fatalf("mint: %d %s", r.Code, r.Body)
	}
	return tok.ID, tok.Token
}

func TestMCPProposalTokenIdentityAndApprovalBoundary(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	tokenID, token := mintMCP(t, h)
	created := time.Date(2026, time.November, 1, 12, 30, 0, 0, time.UTC)
	if _, err := d.Owner.Exec(t.Context(), "UPDATE mcp_tokens SET created_at=$2 WHERE id=$1", tokenID, created); err != nil {
		t.Fatal(err)
	}
	_, otherToken := mintMCP(t, h)
	def := workflow.Starting
	def.Host = "host-1"
	arguments, _ := json.Marshal(map[string]any{"operation": "create", "summary": "Token proposal", "workflow": map[string]any{"name": "Token workflow", "definition": def}})
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"propose_mutation","arguments":` + string(arguments) + `}}`
	got := rpc(t, h, token, body)
	var out struct {
		Result struct {
			StructuredContent struct{ ID, ApprovalURL string }
		}
	}
	json.Unmarshal([]byte(got), &out)
	id := out.Result.StructuredContent.ID
	if id == "" || out.Result.StructuredContent.ApprovalURL == "" {
		t.Fatalf("proposal: %s", got)
	}
	var proposer string
	if err := d.Owner.QueryRow(t.Context(), "SELECT proposer FROM workflow_proposals WHERE id=$1", id).Scan(&proposer); err != nil || proposer != "mcp:"+tokenID {
		t.Fatalf("identity: %q %v", proposer, err)
	}
	for _, path := range []string{"/workflow-proposals/" + id, "/workflow-proposals"} {
		page := get(t, h, path, nil).Body.String()
		if !strings.Contains(page, "mcp:"+tokenID) || !strings.Contains(page, `MCP token created <time datetime="2026-11-01T`) {
			t.Errorf("%s lacks readable token attribution: %s", path, page)
		}
	}
	for _, action := range []string{"approve", "reject", "undo"} {
		r := call(t, anon(h), "POST", "/api/workflow-proposals/"+id+"/"+action, `{}`, map[string]string{"Authorization": "Bearer " + token})
		if r.Code != 401 {
			t.Fatalf("token can %s: %d", action, r.Code)
		}
	}
	withdraw := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"withdraw_mutation","arguments":{"id":"` + id + `","reason":"Changed plan"}}}`
	if other := rpc(t, h, otherToken, withdraw); !strings.Contains(other, `"isError":true`) {
		t.Fatal("other token withdrew proposal: " + other)
	}
	if own := rpc(t, h, token, withdraw); strings.Contains(own, `"isError":true`) {
		t.Fatal(own)
	}
	r := call(t, h, "DELETE", "/api/mcp-tokens/"+tokenID, "", sameOriginFetch)
	if r.Code != 204 {
		t.Fatal(r.Body)
	}
	if page := get(t, h, "/workflow-proposals/"+id, nil); page.Code != 200 || !strings.Contains(page.Body.String(), "mcp:"+tokenID) {
		t.Fatal("revocation lost proposal attribution")
	}
	r = call(t, anon(h), "POST", "/mcp", body, map[string]string{"Authorization": "Bearer " + token})
	if r.Code != 401 {
		t.Fatal("revoked token proposed")
	}
}

func TestMCPProtocolErrorsAndOrigin(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	_, token := mintMCP(t, h)
	headers := map[string]string{"Authorization": "Bearer " + token}
	for _, tc := range []struct{ body, code string }{
		{`{`, `-32700`}, {`{"jsonrpc":"1.0","id":1,"method":"ping"}`, `-32600`},
		{`{"jsonrpc":"2.0","id":1,"method":"missing"}`, `-32601`},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":{"query":""}}}`, `-32602`},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"describe_table","arguments":{"Table":"ignored"}}}`, `-32602`},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":{"query":"SELECT 1","limit":10001}}}`, `-32602`},
	} {
		if got := rpc(t, h, token, tc.body); !strings.Contains(got, `"code":`+tc.code) {
			t.Errorf("%s: %s", tc.body, got)
		}
	}
	for _, method := range []string{"GET", "DELETE"} {
		if r := call(t, anon(h), method, "/mcp", "", headers); r.Code != 405 {
			t.Errorf("%s: %d", method, r.Code)
		}
	}
	if r := call(t, anon(h), "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"Authorization": "Bearer " + token, "Content-Type": "text/plain"}); r.Code != 415 || strings.TrimSpace(r.Body.String()) != "send JSON" {
		t.Errorf("non-JSON: %d %s", r.Code, r.Body)
	}
	for _, origin := range []string{"https://evil.example", "null", "https://example.com"} {
		r := call(t, anon(h), "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"Authorization": "Bearer " + token, "Origin": origin, "Sec-Fetch-Site": "none"})
		if r.Code != 403 {
			t.Errorf("origin %s: %d", origin, r.Code)
		}
	}
	if r := call(t, h, "POST", "/api/mcp-tokens", `{}`, map[string]string{"Origin": "https://evil.example"}); r.Code != 403 {
		t.Fatal("cross-origin mint allowed")
	}
	if r := call(t, anon(h), "POST", "/api/mcp-tokens", `{}`, nil); r.Code != 401 {
		t.Fatal("anonymous mint allowed")
	}
}

func TestMCPPagingAndTimeout(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	// Long enough for this test's other queries on a busy host, far short of pg_sleep(5).
	h := newServer(t, d, d.Owner, "test", func(c *Config) { c.SQLTimeout = time.Second })
	sendReport(t, h, sampleReport)
	sendBatch(t, h, batch(true, "epoch-1", tentry(0, `{"type":"user_message","text":"first"}`), tentry(1, `{"type":"assistant_message","text":"second"}`)))
	_, token := mintMCP(t, h)
	tool := func(name, args string) string {
		return rpc(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	}
	got := tool("query", qlimit("SELECT t.epoch,t.synced_at,e.* FROM transcripts t JOIN transcript_entries e USING(host,agent_id) WHERE host='host-1' AND agent_id='"+agentA1+"' ORDER BY seq_start", 1))
	if !strings.Contains(got, `"truncated":true`) || !strings.Contains(got, "first") || strings.Contains(got, "second") || !strings.Contains(got, "epoch-1") {
		t.Fatal(got)
	}
	got = tool("query", q("SELECT * FROM transcript_entries WHERE host='host-1' AND agent_id='"+agentA1+"' AND seq_start>0 ORDER BY seq_start"))
	if strings.Contains(got, "first") || !strings.Contains(got, "second") || !strings.Contains(got, `"truncated":false`) {
		t.Fatal(got)
	}
	got = tool("describe_table", `{"table":"' OR true --"}`)
	if !strings.Contains(got, `"rowCount":0`) {
		t.Fatal(got)
	}
	hShort := newServer(t, d, d.Owner, "test", func(c *Config) { c.SQLTimeout = 30 * time.Millisecond })
	got = rpc(t, hShort, token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":{"query":"SELECT pg_sleep(1)"}}}`)
	if !strings.Contains(got, `"isError":true`) || !strings.Contains(got, "timeout") {
		t.Fatal(got)
	}
	got = tool("query", `{"query":"SELECT generate_series(1,10)","limit":2}`)
	if !strings.Contains(got, `"rowCount":2`) || !strings.Contains(got, `"truncated":true`) {
		t.Fatal(got)
	}
	if got = tool("query", q("SELECT nope FROM bots")); !strings.Contains(got, `"isError":true`) || !strings.Contains(got, "bots: id, ") {
		t.Fatal(got)
	}
	// Password changes revoke integration credentials as well as browser sessions.
	if err := h.store.ChangePassword(t.Context(), h.acct.ID, testPassword, "a new password"); err != nil {
		t.Fatal(err)
	}
	if r := call(t, anon(h), "POST", "/mcp", `{}`, map[string]string{"Authorization": "Bearer " + token}); r.Code != 401 {
		t.Fatal("password change kept MCP token")
	}
}

func rpc(t *testing.T, h http.Handler, token, body string) string {
	t.Helper()
	r := call(t, anon(h), "POST", "/mcp", body, map[string]string{"Authorization": "Bearer " + token, "Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-06-18"})
	if r.Code != 200 {
		t.Fatalf("rpc: %d %s", r.Code, r.Body)
	}
	return r.Body.String()
}

func TestMCPTransportAndTools(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, sampleReport)
	_, token := mintMCP(t, h)
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`,
	} {
		if got := rpc(t, h, token, body); strings.Contains(got, `"error"`) {
			t.Fatal(got)
		}
	}
	for name, args := range map[string]string{
		"query": `{"query":"SELECT name FROM hosts"}`, "schema_overview": `{}`, "describe_table": `{"table":"agents"}`,
	} {
		got := rpc(t, h, token, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
		if strings.Contains(got, `"isError":true`) || !strings.Contains(got, `"structuredContent"`) {
			t.Errorf("%s: %s", name, got)
		}
	}
	for _, query := range []string{"DELETE FROM hosts", "CREATE TABLE sneaky (id int)", "SELECT 1; DELETE FROM hosts", "SET ROLE postgres"} {
		args, _ := json.Marshal(map[string]string{"query": query})
		got := rpc(t, h, token, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"query","arguments":`+string(args)+`}}`)
		if !strings.Contains(got, `"isError":true`) {
			t.Errorf("write allowed: %s", got)
		}
	}
	r := call(t, anon(h), "POST", "/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, map[string]string{"Authorization": "Bearer " + token})
	if r.Code != 202 || r.Body.Len() != 0 {
		t.Fatalf("notification: %d %s", r.Code, r.Body)
	}
}

func TestMCPRunReadsAndAccountIsolation(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := createWorkflow(t, h, workflow.Starting)
	run := startRun(t, h, wf, "MCP run fixture")
	_, token := mintMCP(t, h)
	ts := h.(*testServer)
	other := extraAccountFor(t, ts, "outsider")
	c := sessionFor(t, ts.store, other)
	otherH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.AddCookie(c); anon(h).ServeHTTP(w, r) })
	_, otherToken := mintMCP(t, otherH)
	sendBatch(t, h, batch(true, "epoch", tentry(1, `{"type":"user_message","text":"private message"}`)))
	for _, query := range []string{
		"SELECT * FROM recorded_agents",
		"SELECT * FROM workflow_runs",
		"SELECT * FROM workflow_run_events WHERE run_id='" + run + "'",
		"SELECT * FROM transcript_entries WHERE host='host-1' AND agent_id='" + agentA1 + "'",
	} {
		name := query
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":` + q(query) + `}}`
		got := rpc(t, h, token, body)
		if strings.Contains(got, `"rowCount":0`) || strings.Contains(got, `"isError":true`) {
			t.Errorf("own %s: %s", name, got)
		}
		got = rpc(t, h, otherToken, body)
		if !strings.Contains(got, `"rowCount":0`) || strings.Contains(got, "private message") || strings.Contains(got, run) {
			t.Errorf("other %s: %s", name, got)
		}
	}
}

func TestMCPSQLRunSummaryAndExplicitInput(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := createWorkflow(t, h, workflow.Starting)
	input := "Summary title.\n\n" + strings.Repeat("long-task-payload ", 100)
	run := startRun(t, h, wf, input)
	_, token := mintMCP(t, h)
	got := rpc(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":`+q("SELECT id,workflow_id,title,status,step,orchestrator_id,note,created_at,finished_at FROM workflow_runs ORDER BY created_at DESC,id DESC LIMIT 50")+`}}`)
	var msg struct {
		Result struct {
			StructuredContent sqlResponse `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(got), &msg); err != nil {
		t.Fatal(err)
	}
	res := msg.Result.StructuredContent
	if res.RowCount != 1 || !strings.Contains(got, run) {
		t.Fatalf("missing run summary: %s", got)
	}
	columns := map[string]bool{}
	for _, col := range res.Columns {
		columns[col.Name] = true
	}
	for _, name := range []string{"id", "workflow_id", "title", "status", "step", "orchestrator_id", "note", "created_at", "finished_at"} {
		if !columns[name] {
			t.Errorf("missing summary column %s", name)
		}
	}
	if columns["input"] || strings.Contains(got, "long-task-payload") {
		t.Fatal("run listing includes task input")
	}
	args, _ := json.Marshal(map[string]string{"query": "SELECT input FROM workflow_runs WHERE id='" + run + "'"})
	got = rpc(t, h, token, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"query","arguments":`+string(args)+`}}`)
	if !strings.Contains(got, "long-task-payload") {
		t.Fatalf("explicit input query failed: %s", got)
	}
}

func TestMCPConfiguredOrigin(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequest("POST", "http://backend.example/mcp", nil)
	r.Header.Set("Origin", "https://public.example")
	if !mcpOrigin(Config{PublicURL: "https://public.example"}, r) {
		t.Fatal("configured public origin refused")
	}
	r.Header.Set("Origin", "http://public.example")
	if mcpOrigin(Config{PublicURL: "https://public.example"}, r) {
		t.Fatal("wrong scheme allowed")
	}
}

func TestMCPVersionsAndTrailingSlash(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	_, token := mintMCP(t, h)
	for _, path := range []string{"/mcp", "/mcp/"} {
		for _, version := range []string{"2025-03-26", "2025-06-18", "2099-01-01"} {
			r := call(t, anon(h), "POST", path, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+version+`","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`, map[string]string{"Authorization": "Bearer " + token})
			want := version
			if version == "2099-01-01" {
				want = "2025-06-18"
			}
			if r.Code != 200 || !strings.Contains(r.Body.String(), `"protocolVersion":"`+want+`"`) {
				t.Errorf("%s %s: %d %s", path, version, r.Code, r.Body)
			}
		}
		for _, version := range []string{"", "2025-03-26", "2025-06-18", "invalid"} {
			headers := map[string]string{"Authorization": "Bearer " + token, "MCP-Protocol-Version": version}
			r := call(t, anon(h), "POST", path, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"query","arguments":{"query":"SELECT 1"}}}`, headers)
			want := 200
			if version == "invalid" {
				want = 400
			}
			if r.Code != want {
				t.Errorf("%s header %s: %d %s", path, version, r.Code, r.Body)
			}
		}
		if r := call(t, anon(h), "POST", path, `{}`, nil); r.Code != 401 {
			t.Errorf("%s anonymous: %d", path, r.Code)
		}
	}
}

func TestAccountMCPTokenControls(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	id, secret := mintMCP(t, h)
	ts := h.(*testServer)
	other := extraAccountFor(t, ts, "tokenowner")
	c := sessionFor(t, ts.store, other)
	otherH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.AddCookie(c); anon(h).ServeHTTP(w, r) })
	otherID, _ := mintMCP(t, otherH)
	page := get(t, h, "/account", nil)
	if page.Code != 200 {
		t.Fatalf("account: %d %s", page.Code, page.Body)
	}
	for _, want := range []string{"Create MCP token", `data-token-id="` + id + `"`, "Revoke", "Shown once", `src="/account.js"`, `id="mcp-token-value"`, `id="mcp-url"`} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("account missing %s", want)
		}
	}
	if !strings.Contains(string(accountJS), "/api/mcp-tokens") {
		t.Error("account.js missing /api/mcp-tokens")
	}
	if strings.Contains(page.Body.String(), secret) || strings.Contains(page.Body.String(), otherID) {
		t.Fatal("account exposed a token secret or another account's ID")
	}
	otherPage := call(t, otherH, "GET", "/account", "", nil)
	if strings.Contains(otherPage.Body.String(), id) || !strings.Contains(otherPage.Body.String(), otherID) {
		t.Fatal("token list is not account scoped")
	}
	if r := call(t, h, "DELETE", "/api/mcp-tokens/"+id, "", nil); r.Code != 204 {
		t.Fatal(r.Code)
	}
	if strings.Contains(get(t, h, "/account", nil).Body.String(), id) {
		t.Fatal("revoked token still listed")
	}
}

func TestMCPTokenIsolationAndRevocation(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, sampleReport)
	id, token := mintMCP(t, h)
	ts := h.(*testServer)
	other := extraAccountFor(t, ts, "other")
	c := sessionFor(t, ts.store, other)
	otherH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.AddCookie(c); anon(h).ServeHTTP(w, r) })
	_, otherToken := mintMCP(t, otherH)
	got := rpc(t, h, otherToken, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"query","arguments":{"query":"SELECT name FROM hosts"}}}`)
	if strings.Contains(got, "host-1") || !strings.Contains(got, `"rowCount":0`) {
		t.Fatal(got)
	}
	for _, tok := range []string{"", "bad", ts.cookie.Value, keyOf(t, h, "host-1")} {
		if r := call(t, anon(h), "POST", "/mcp", `{}`, map[string]string{"Authorization": "Bearer " + tok}); r.Code != 401 {
			t.Errorf("invalid token: %d", r.Code)
		}
	}
	if r := call(t, h, "POST", "/mcp", `{}`, nil); r.Code != 401 {
		t.Errorf("cookie authorized MCP: %d", r.Code)
	}
	if r := call(t, anon(h), "POST", "/api/workflows", `{}`, map[string]string{"Authorization": "Bearer " + token}); r.Code != 401 {
		t.Errorf("token can write: %d", r.Code)
	}
	if r := call(t, otherH, "DELETE", "/api/mcp-tokens/"+id, "", nil); r.Code != 404 {
		t.Fatalf("other revoked token: %d", r.Code)
	}
	if r := call(t, h, "DELETE", "/api/mcp-tokens/"+id, "", nil); r.Code != 204 {
		t.Fatalf("revoke: %d %s", r.Code, r.Body)
	}
	if r := call(t, anon(h), "POST", "/mcp", `{}`, map[string]string{"Authorization": "Bearer " + token}); r.Code != 401 {
		t.Fatal("revoked token works")
	}
	id, token = mintMCP(t, h)
	if _, err := d.Owner.Exec(t.Context(), "UPDATE mcp_tokens SET expires_at = now() - interval '1 second' WHERE id::text=$1", id); err != nil {
		t.Fatal(err)
	}
	if r := call(t, anon(h), "POST", "/mcp", `{}`, map[string]string{"Authorization": "Bearer " + token}); r.Code != 401 {
		t.Fatal("expired token works")
	}
}

func TestMCPWorkflowProposals(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	_, key := mintMCP(t, h)
	headers := map[string]string{"Authorization": "Bearer " + key}
	rpc := func(method string, params any) map[string]any {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		r := call(t, anon(h), "POST", "/mcp", string(b), headers)
		if r.Code != 200 {
			t.Fatalf("%s: %d %s", method, r.Code, r.Body)
		}
		var result map[string]any
		if err := json.Unmarshal(r.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	r := rpc("initialize", map[string]any{"protocolVersion": "2025-03-26"})
	if r["result"] == nil {
		t.Fatal(r)
	}
	r = rpc("tools/list", nil)
	b, _ := json.Marshal(r)
	if !strings.Contains(string(b), "propose_mutation") || strings.Contains(string(b), `"name":"approve`) {
		t.Fatal(string(b))
	}
	d := workflow.Starting
	d.Host = "host-1"
	r = rpc("tools/call", map[string]any{"name": "propose_mutation", "arguments": map[string]any{"operation": "create", "summary": "Add workflow", "workflow": map[string]any{"name": "Proposed", "definition": d}}})
	b, _ = json.Marshal(r)
	if !strings.Contains(string(b), "approvalURL") {
		t.Fatal(string(b))
	}
	r = rpc("tools/call", map[string]any{"name": "query", "arguments": map[string]any{"query": "SELECT status FROM workflow_proposals"}})
	b, _ = json.Marshal(r)
	if !strings.Contains(string(b), "pending") {
		t.Fatal(string(b))
	}
	r = rpc("tools/call", map[string]any{"name": "approve_mutation", "arguments": map[string]any{}})
	if r["error"] == nil {
		t.Fatal("approval tool accepted")
	}
	bad := call(t, anon(h), "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"Authorization": "Bearer " + key, "MCP-Protocol-Version": "unsupported"})
	if bad.Code != 400 {
		t.Fatalf("invalid protocol accepted: %d", bad.Code)
	}
}

// mcpJSON posts one JSON-RPC request with token and decodes the whole response into out.
func mcpJSON(t *testing.T, h http.Handler, token, body string, out any) {
	t.Helper()
	got := rpc(t, h, token, body)
	if err := json.Unmarshal([]byte(got), out); err != nil {
		t.Fatalf("decode %s: %v", got, err)
	}
}

func TestMCPAppsInitializeAdvertisesResourcesAndUI(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	_, token := mintMCP(t, h)
	var out struct {
		Result struct {
			Capabilities struct {
				Tools     map[string]any `json:"tools"`
				Resources *struct {
					ListChanged bool `json:"listChanged"`
					Subscribe   bool `json:"subscribe"`
				} `json:"resources"`
				Extensions map[string]struct {
					MimeTypes []string `json:"mimeTypes"`
				} `json:"extensions"`
			} `json:"capabilities"`
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	mcpJSON(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"extensions":{"io.modelcontextprotocol/ui":{"mimeTypes":["text/html;profile=mcp-app"]}}},"clientInfo":{"name":"t3code","version":"1"}}}`, &out)
	c := out.Result.Capabilities
	if c.Tools == nil || c.Resources == nil {
		t.Fatalf("capabilities lack tools or resources: %+v", c)
	}
	ui, ok := c.Extensions["io.modelcontextprotocol/ui"]
	if !ok || len(ui.MimeTypes) != 1 || ui.MimeTypes[0] != "text/html;profile=mcp-app" {
		t.Fatalf("MCP Apps extension not advertised: %+v", c.Extensions)
	}
	if !strings.Contains(out.Result.Instructions, "ui://intelligence/review") {
		t.Errorf("instructions do not mention the review app: %s", out.Result.Instructions)
	}
}

func TestMCPAppsToolsListAttachesTheReviewApp(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	_, token := mintMCP(t, h)
	var out struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Annotations struct {
					ReadOnly    bool `json:"readOnlyHint"`
					Destructive bool `json:"destructiveHint"`
				} `json:"annotations"`
				Meta *struct {
					UI struct {
						ResourceURI string   `json:"resourceUri"`
						Visibility  []string `json:"visibility"`
					} `json:"ui"`
				} `json:"_meta"`
			} `json:"tools"`
		} `json:"result"`
	}
	mcpJSON(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, &out)
	withUI := map[string]string{}
	for _, tool := range out.Result.Tools {
		// A show_ tool only shows (show_signoff shows a sign-off for the human to decide), and says so.
		shows := strings.HasPrefix(tool.Name, "show_") && tool.Annotations.ReadOnly && !tool.Annotations.Destructive
		if strings.HasPrefix(tool.Name, "show_") && !shows {
			t.Errorf("tool %q is not marked read-only", tool.Name)
		}
		for _, banned := range []string{"approve", "reject", "answer", "reply", "signoff", "undo"} {
			if strings.Contains(tool.Name, banned) && !shows {
				t.Errorf("tool %q looks like a human-only action", tool.Name)
			}
		}
		if tool.Meta != nil {
			withUI[tool.Name] = tool.Meta.UI.ResourceURI
			if v := tool.Meta.UI.Visibility; len(v) != 2 || v[0] != "model" || v[1] != "app" {
				t.Errorf("%s visibility = %v", tool.Name, v)
			}
		}
	}
	// query has no card of its own (no resourceUri) but is visible to the app as well as the model:
	// the card reads its details and live status through it, and a host or proxy that only lets an
	// app call tools marked for it would otherwise refuse those reads.
	want := map[string]string{"propose_mutation": mcpReviewAppURI, "workflow_prefill": mcpReviewAppURI, "show_proposal": mcpReviewAppURI, "show_devbox": mcpReviewAppURI, "show_standing_input": mcpReviewAppURI, "show_run_access": mcpReviewAppURI, "show_schedule": mcpReviewAppURI, "show_agent_token": mcpReviewAppURI, "show_signoff": mcpReviewAppURI, "query": ""}
	if len(withUI) != len(want) {
		t.Fatalf("tools with a UI = %v, want %v", withUI, want)
	}
	for name, uri := range want {
		if withUI[name] != uri {
			t.Errorf("%s resourceUri = %q, want %q", name, withUI[name], uri)
		}
	}
	if mcpReviewAppURI != "ui://intelligence/review" {
		t.Fatalf("review app URI = %q", mcpReviewAppURI)
	}
}

func TestMCPAppsResourcesListAndRead(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	_, token := mintMCP(t, h)
	var list struct {
		Result struct {
			Resources []struct {
				URI, Name, Title, Description, MimeType string
			} `json:"resources"`
		} `json:"result"`
	}
	mcpJSON(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, &list)
	if len(list.Result.Resources) != 1 {
		t.Fatalf("resources = %+v", list.Result.Resources)
	}
	res := list.Result.Resources[0]
	if res.URI != mcpReviewAppURI || res.MimeType != "text/html;profile=mcp-app" || res.Name == "" || res.Description == "" {
		t.Fatalf("resource = %+v", res)
	}
	var tmpl struct {
		Result struct {
			ResourceTemplates []any `json:"resourceTemplates"`
		} `json:"result"`
		Error any `json:"error"`
	}
	mcpJSON(t, h, token, `{"jsonrpc":"2.0","id":1,"method":"resources/templates/list"}`, &tmpl)
	if tmpl.Error != nil || tmpl.Result.ResourceTemplates == nil || len(tmpl.Result.ResourceTemplates) != 0 {
		t.Fatalf("templates = %+v", tmpl)
	}

	var read struct {
		Result struct {
			Contents []struct {
				URI      string `json:"uri"`
				MimeType string `json:"mimeType"`
				Text     string `json:"text"`
				Meta     struct {
					UI struct {
						CSP           map[string][]string `json:"csp"`
						Permissions   map[string]any      `json:"permissions"`
						PrefersBorder bool                `json:"prefersBorder"`
					} `json:"ui"`
				} `json:"_meta"`
			} `json:"contents"`
		} `json:"result"`
	}
	mcpJSON(t, h, token, `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"ui://intelligence/review"}}`, &read)
	if len(read.Result.Contents) != 1 {
		t.Fatalf("contents = %+v", read.Result.Contents)
	}
	c := read.Result.Contents[0]
	if c.URI != mcpReviewAppURI || c.MimeType != "text/html;profile=mcp-app" {
		t.Fatalf("content uri/mimeType = %q %q", c.URI, c.MimeType)
	}
	if len(c.Text) == 0 || len(c.Text) > 5<<20 {
		t.Fatalf("HTML is %d bytes, want 1 byte to 5 MiB", len(c.Text))
	}
	for _, key := range []string{"connectDomains", "resourceDomains", "frameDomains", "baseUriDomains"} {
		v, ok := c.Meta.UI.CSP[key]
		if !ok || v == nil || len(v) != 0 {
			t.Errorf("csp.%s = %v, want an empty list (the app reaches nothing but its host)", key, v)
		}
	}
	if c.Meta.UI.Permissions == nil || len(c.Meta.UI.Permissions) != 0 || !c.Meta.UI.PrefersBorder {
		t.Errorf("ui meta = %+v", c.Meta.UI)
	}
	checkMCPAppHTML(t, c.Text)

	for _, tc := range []struct{ params, code string }{
		{`{"uri":"ui://intelligence/missing"}`, "-32002"},
		{`{"uri":"https://example.com/"}`, "-32002"},
		{`{"uri":""}`, "-32602"},
		{`{}`, "-32602"},
		{`[]`, "-32602"},
	} {
		got := rpc(t, h, token, `{"jsonrpc":"2.0","id":3,"method":"resources/read","params":`+tc.params+`}`)
		if !strings.Contains(got, `"code":`+tc.code) {
			t.Errorf("read %s: %s", tc.params, got)
		}
	}

	// The resources are behind the same bearer token and Origin check as the tools.
	body := `{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"ui://intelligence/review"}}`
	for name, headers := range map[string]map[string]string{
		"no token":    {},
		"bad token":   {"Authorization": "Bearer not-a-token"},
		"basic auth":  {"Authorization": "Basic " + token},
		"null origin": {"Authorization": "Bearer " + token, "Origin": "null"},
		"cross site":  {"Authorization": "Bearer " + token, "Sec-Fetch-Site": "cross-site"},
	} {
		r := call(t, anon(h), "POST", "/mcp", body, headers)
		if r.Code != 401 && r.Code != 403 {
			t.Errorf("%s: %d %s", name, r.Code, r.Body)
		}
		if strings.Contains(r.Body.String(), "<html") {
			t.Errorf("%s: served the app", name)
		}
	}
}

// checkMCPAppHTML checks the app is one self-contained, well-formed HTML document that speaks the
// MCP Apps bridge and nothing else: no network access of its own, no remote assets, no way to
// write HTML from data.
func checkMCPAppHTML(t *testing.T, doc string) {
	t.Helper()
	if !strings.HasPrefix(doc, "<!doctype html>") {
		t.Errorf("app does not start with a doctype: %.40q", doc)
	}
	root, err := html.Parse(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			counts[n.Data]++
			for _, attr := range n.Attr {
				if (attr.Key == "src" || attr.Key == "href" || attr.Key == "action") && attr.Val != "" {
					t.Errorf("<%s %s=%q> loads or links outside the document", n.Data, attr.Key, attr.Val)
				}
				if strings.HasPrefix(attr.Key, "on") {
					t.Errorf("<%s %s> uses an inline handler", n.Data, attr.Key)
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	for _, tag := range []string{"html", "head", "body", "style", "script"} {
		if counts[tag] != 1 {
			t.Errorf("app has %d <%s> elements, want 1", counts[tag], tag)
		}
	}
	for _, tag := range []string{"link", "iframe", "img", "form", "object", "embed", "base"} {
		if counts[tag] != 0 {
			t.Errorf("app has a <%s>", tag)
		}
	}
	for _, want := range []string{
		`"ui/initialize"`, `"ui/notifications/initialized"`, `"ui/notifications/tool-input"`,
		`"ui/notifications/tool-result"`, `"ui/notifications/size-changed"`,
		`"ui/notifications/host-context-changed"`, `"tools/call"`, `"ui/open-link"`, `"ui/message"`,
		`"2026-01-26"`, "--background", "--foreground", "--card", "--border", "--primary", "--destructive", "--radius",
		"Open in Intelligence",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("app lacks %s", want)
		}
	}
	// The host's theme variables are optional: every var() the app reads either has a fallback or
	// is one the app defines itself, so a host that sends none still gets a styled card.
	defined := map[string]bool{}
	for _, m := range regexp.MustCompile(`(--[a-zA-Z0-9-]+)\s*:`).FindAllStringSubmatch(doc, -1) {
		defined[m[1]] = true
	}
	for _, m := range regexp.MustCompile(`var\(\s*(--[a-zA-Z0-9-]+)\s*\)`).FindAllStringSubmatch(doc, -1) {
		if !defined[m[1]] {
			t.Errorf("app reads var(%s) with no fallback and no definition", m[1])
		}
	}
	for _, banned := range []string{"fetch(", "XMLHttpRequest", "WebSocket", "EventSource", "sendBeacon", "/api/", "innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "localStorage", "document.cookie"} {
		if strings.Contains(doc, banned) {
			t.Errorf("app contains %q", banned)
		}
	}
	for _, private := range []string{".ts.net", "zachlatta.com", "hackclub", "/home/"} {
		if strings.Contains(strings.ToLower(doc), private) {
			t.Errorf("app contains private-looking %q", private)
		}
	}
}

// TestMCPAppsKeepApprovalInTheBrowser checks the inline review app adds no way around the
// browser: an MCP token still cannot approve, reject or undo a proposal or answer an ask, and a
// signed-in session cookie sent from the app's opaque-origin iframe (Origin: null, a cross-site
// fetch) is refused too. The tool results carry the browser review link the app opens instead.
func TestMCPAppsKeepApprovalInTheBrowser(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	_, token := mintMCP(t, h)

	got := mcpOK(t, h, token, "propose_mutation", map[string]any{"operation": "run", "workflowId": wf, "input": "Ship the release notes", "summary": "Release notes run"})
	var proposal struct{ ID, ApprovalURL string }
	if err := json.Unmarshal([]byte(got), &proposal); err != nil || proposal.ID == "" || !strings.HasSuffix(proposal.ApprovalURL, "/workflow-proposals/"+proposal.ID) {
		t.Fatalf("proposal result %s: %v", got, err)
	}
	got = mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": proposal.ID, "recommend": "approve", "note": "Small and safe"})
	var pre struct{ Target, ProposalID, ReviewURL string }
	if err := json.Unmarshal([]byte(got), &pre); err != nil || pre.Target != "proposal" || pre.ReviewURL != proposal.ApprovalURL {
		t.Fatalf("proposal prefill result %s: %v", got, err)
	}

	// No tool, however named, approves or answers anything.
	for _, name := range []string{"approve_mutation", "reject_mutation", "approve_proposal", "undo_mutation", "answer_ask", "workflow_reply", "workflow_answer", "workflow_signoff"} {
		mcpRefused(t, h, token, name, map[string]any{"id": proposal.ID}, "unknown tool")
	}
	// The bridge's resources are not a write path either.
	if got := rpc(t, h, token, `{"jsonrpc":"2.0","id":9,"method":"resources/read","params":{"uri":"ui://intelligence/review?approve=`+proposal.ID+`"}}`); !strings.Contains(got, `"code":-32002`) {
		t.Fatalf("parameterized resource read: %s", got)
	}

	sessionCookie := signInAs(t, h)
	iframe := map[string]string{"Origin": "null", "Sec-Fetch-Site": "cross-site"}
	for _, action := range []string{"approve", "reject", "undo"} {
		if r := call(t, anon(h), "POST", "/api/workflow-proposals/"+proposal.ID+"/"+action, `{}`, map[string]string{"Authorization": "Bearer " + token}); r.Code != 401 {
			t.Errorf("MCP token can %s: %d", action, r.Code)
		}
		withCookie := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.AddCookie(sessionCookie); anon(h).ServeHTTP(w, r) })
		if r := call(t, withCookie, "POST", "/api/workflow-proposals/"+proposal.ID+"/"+action, `{}`, iframe); r.Code != 403 {
			t.Errorf("opaque-origin iframe with a session cookie can %s: %d", action, r.Code)
		}
	}
	var status string
	if err := d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_proposals WHERE id=$1", proposal.ID).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("proposal status = %q %v", status, err)
	}

	// A waiting ask: the prefill links to the run page, and only the browser can answer.
	run := startRun(t, h, wf, "Deploy the app")
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Which region?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	got = mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": run, "input": "us-east-1", "recommend": "answer"})
	if err := json.Unmarshal([]byte(got), &pre); err != nil || pre.Target != "ask" || !strings.HasSuffix(pre.ReviewURL, "/workflow-runs/"+run) || !strings.HasPrefix(pre.ReviewURL, "http") {
		t.Fatalf("ask prefill result %s: %v", got, err)
	}
	mcpRefused(t, h, token, "workflow_input", map[string]any{"runId": run, "text": "us-east-1"}, "asking you")
	if r := call(t, anon(h), "POST", "/api/workflow-runs/"+run+"/reply", `{"text":"us-east-1"}`, map[string]string{"Authorization": "Bearer " + token}); r.Code != 401 {
		t.Errorf("MCP token answered the ask: %d", r.Code)
	}
	withCookie := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.AddCookie(sessionCookie); anon(h).ServeHTTP(w, r) })
	if r := call(t, withCookie, "POST", "/api/workflow-runs/"+run+"/reply", `{"text":"us-east-1"}`, iframe); r.Code != 403 {
		t.Errorf("opaque-origin iframe answered the ask: %d", r.Code)
	}
	if r := readRun(t, h, run); r["status"] != workflow.Waiting {
		t.Fatalf("ask answered: %v", r)
	}

	// The app reads live status through the read-only query tool, the same SQL it runs.
	for _, query := range []string{
		"SELECT effective_status, started_run_id FROM workflow_proposal_status WHERE id='" + proposal.ID + "'",
		"SELECT status, note FROM workflow_runs WHERE id='" + run + "'",
		"SELECT recommendation, active FROM workflow_prefills WHERE run_id='" + run + "'",
	} {
		if got := mcpOK(t, h, token, "query", map[string]any{"query": query}); !strings.Contains(got, `"rowCount":1`) {
			t.Errorf("%s: %s", query, got)
		}
	}
}

// TestMCPReviewAppBehaviour runs ts/mcp_app.test.ts: the review app against a fake MCP Apps host.
func TestMCPReviewAppBehaviour(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/mcp_app.test.ts", "")
}

var mcpAppSQLRe = regexp.MustCompile("`(SELECT /\\* mcp-app:([a-z_-]+) \\*/[^`]*)`")

// TestMCPReviewAppQueriesMatchTheSchema runs every read the served review app makes, through the
// MCP query tool as the app does, against real proposals, a waiting ask and their prefills, so a
// renamed column fails here rather than in a host's chat.
func TestMCPReviewAppQueriesMatchTheSchema(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	_, token := mintMCP(t, h)

	var proposal struct{ ID string }
	_ = json.Unmarshal([]byte(mcpOK(t, h, token, "propose_mutation", map[string]any{"operation": "run", "workflowId": wf, "input": "Ship it", "summary": "Ship"})), &proposal)
	var proposalPrefill, askPrefill struct{ ID string }
	_ = json.Unmarshal([]byte(mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": proposal.ID, "recommend": "approve"})), &proposalPrefill)
	run := startRun(t, h, wf, "Deploy the app")
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Which region?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	_ = json.Unmarshal([]byte(mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": run, "input": "us-east-1"})), &askPrefill)
	_, _, schedule := createSchedule(t, anon(h), map[string]string{"Authorization": "Bearer " + key},
		`{"workflowId":"`+wf+`","name":"Watch","input":"Watch it.","cron":"0 2 * * *","timezone":"America/New_York"}`)

	asked := requestAgentToken(t, h, key, `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve"],"ttl":"1h","reason":"Docs"}`)
	granted := requestAgentToken(t, h, key, `{"scope":"all","actions":["input"],"ttl":"1h"}`)
	if r := call(t, h, http.MethodPost, "/api/agent-tokens/"+granted.ID+"/approve", `{"scope":"run","scopeValue":"`+run+`"}`, sameOriginFetch); r.Code != http.StatusOK {
		t.Fatalf("approve agent token = %d %s", r.Code, r.Body)
	}

	ts := h.(*testServer)
	access := webtest.SeedRunAccess(t, h, ts.d)
	ids := map[string][]string{
		"devbox":           {rental(t, ts)},
		"standing_input":   {pendingInput(t, ts)},
		"run_access":       {access.ProxyApproval, access.PDWApproval},
		"proposal-details": {proposal.ID}, "proposal-status": {proposal.ID}, "proposal-prefill": {proposal.ID},
		"run": {run}, "prefill": {proposalPrefill.ID, askPrefill.ID}, "schedule": {schedule},
		"agent-token": {asked.ID, granted.ID}, "signoff": {run},
	}
	var askID string
	if err := ts.d.Owner.QueryRow(t.Context(), `SELECT max(id)::text FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, run).Scan(&askID); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, m := range mcpAppSQLRe.FindAllStringSubmatch(mcpReviewAppHTML, -1) {
		name := m[2]
		found[name] = true
		// In Bots the server runs these statements and no others.
		if id := "11111111-2222-4333-8444-555555555555"; !isReviewRead(strings.NewReplacer(`\\`, `\`, "$ID", id, "$ASK", "7").Replace(strings.TrimSpace(m[1]))) {
			t.Errorf("the server refuses the app's own %s query", name)
		}
		if len(ids[name]) == 0 {
			t.Errorf("no fixture for the app's %s query", name)
		}
		for _, id := range ids[name] {
			got := mcpOK(t, h, token, "query", map[string]any{"query": strings.Replace(strings.Replace(m[1], "$ID", id, 1), "$ASK", askID, 1), "limit": 5})
			if !strings.Contains(got, `"rowCount":1`) {
				t.Errorf("%s for %s: %s", name, id, got)
			}
		}
	}
	for name := range ids {
		if !found[name] {
			t.Errorf("the served app has no %s query", name)
		}
	}
}

// TestMCPAppBrowser runs testdata/mcp_app_browser.py, a minimal MCP Apps host in headless
// Chromium, against a throwaway server: the review card renders in an opaque-origin sandboxed
// iframe, reads live status through the bridge, opens the approval page, cannot approve itself,
// and turns to Approved when the human approves in a signed-in page. It writes screenshots to
// MCP_APP_BROWSER_OUT (What's New captures them) and is skipped unless that is set, or when
// Playwright or Chromium is missing.
func TestMCPAppBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("MCP_APP_BROWSER_OUT")
	if out == "" {
		t.Skip("MCP_APP_BROWSER_OUT not set")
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
		"operation": "run", "workflowId": wf.ID, "summary": "Ship the release notes for 4.2",
		"input": "Write the 4.2 release notes from the merged changes since 4.1.\n\nKeep each entry to one line, group them by area, and link each to its change.",
	})), &proposed); err != nil {
		t.Fatal(err)
	}
	mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": proposed.ID, "recommend": "approve", "note": "Small and self-contained; the notes are reviewed before release."})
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
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", filepath.Join("testdata", "mcp_app_browser.py"),
		srv.URL, token, proposed.ID, run, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("MCP app browser check failed: %v\n%s", err, b)
	}
	if r := readRun(t, h, run); r["status"] != workflow.Waiting {
		t.Fatalf("the card answered the ask: %v", r)
	}
}
