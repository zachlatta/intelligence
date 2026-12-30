package web

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
)

const mcpVersion = "2025-06-18"

//go:embed mcp_readme.md
var mcpReadme string

const mcpInstructions = "Intelligence data, scoped to the token's account. Call readme first for the SQL guide and examples. All state reads use query; use schema_overview to find relations and describe_table for exact columns. propose_mutation files a proposal. A separate agent approval token in X-Intelligence-Agent-Token can apply covered changes immediately. Schedule proposals always need the owner. Set autoApprove to false for owner review. withdraw_mutation withdraws pending proposals. Call propose_mutation_help for the schema. comment_proposal posts discussion replies; include questionId to complete a dispatched answer job. workflow_input sends rate-limited mid-run guidance to a run that is not waiting on the human; workflow_prefill suggests proposal edits or drafts an ask reply for the human to review. suggest_model picks a model from a model group (by token such as s_tier_model, name or id) for an agent to launch, outside any workflow run, and returns its launch settings. There is no approval, undo, answer or direct workflow-write MCP tool; signing off and answering asks require the human, in a signed-in browser session or in the show_signoff card (a sign-off takes one tap in Bots or their password in other hosts; a question is answered only in Bots or on the run's page). MCP Apps hosts render the review card ui://intelligence/review (resources/read) beside propose_mutation, workflow_prefill, show_proposal, show_schedule, show_devbox, show_standing_input, show_run_access, show_agent_token and show_signoff results. To show an existing proposal again (such as when the human asks what needs their input), call show_proposal with its id: it writes nothing and returns a fresh embedURL while the proposal is pending; never re-propose it, and never link /embed/workflow-proposals/{id} without its signature. Use the full request id with show_devbox for a rental, show_standing_input for standing text or show_run_access for a run asking for a secret or PDW. Only the owner decides in the card. For a workflow schedule an agent made or changed that waits for approval, call show_schedule with its id: it writes nothing and shows separate decisions for pending_model and pending_host; never link /embed/workflow-schedules/{id} without its signature. For an agent approval token request waiting on the human (agent_approval_token_status.effective_status = 'pending', or right after an agent asks for one), call show_agent_token with its id: it writes nothing and its card frames the request (who asked, why, the exact targets, actions and lifetime) with Approve, narrow and Deny, as with the other mutations' cards: the panel opens with everything the agent asked checked, and the human unchecks or narrows before approving, with no password; whoever holds the MCP token technically can decide it through embedURL, but an agent must never approve a token for itself or another agent: leave the decision to the human, and without MCP Apps send the human to agentTokenURL. For a run waiting on the human's sign-off (workflow_runs.status 'parked_signoff', or 'waiting' on a sign-off step), call show_signoff with its id: it writes nothing and its card shows the run, the step, what it asks and why it needs the human, and frames Approve sign-off and a separate Reply that never approves; each takes the human's signed-in session in Bots, or their account password in other hosts, in Intelligence's own frame and applies only to the exact ask shown, so no tool result can sign off; secrets the ask wants are given in that frame too, never in the chat (without an embedURL, on the run's page, signoffURL). Call show_signoff as well for a run waiting on a question for the human at any other step (kind question): in Bots they answer it from the card, other hosts link to its page, and no tool result can answer it. For pending proposals when PUBLIC_URL is configured, propose_mutation and proposal-targeted workflow_prefill return a presigned embedURL (scoped to that account and proposal, valid for 24 hours) so the card can frame Intelligence's approval panel without cookies or browser login; for schedule_pause, schedule_resume, schedule_run and schedule_delete the owner must also confirm with their password in the external panel. For other proposals whoever holds the MCP token receives that presigned embedURL and therefore technically has the capability to approve or reject that proposal via embedURL, though agents should leave approval and rejection to the human rather than calling embedURL themselves. When PUBLIC_URL is not configured, no embedURL is returned and approving a pending proposal requires opening approvalURL in a signed-in browser."

func supportedMCPVersion(v string) bool { return v == mcpVersion || v == "2025-03-26" }

func (a *app) createMCPToken(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct{}
		if err := decodeMCP(json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)), &body); err != nil {
			sqlError(w, 400, "send {}")
			return
		}
		tok, err := a.store.CreateMCPToken(r.Context(), v.acct)
		if err != nil {
			sqlError(w, 500, "could not create MCP token")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(tok)
	}
}

func (a *app) revokeMCPToken(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ok, err := a.store.RevokeMCPToken(r.Context(), v.acct, r.PathValue("id"))
		if err != nil {
			sqlError(w, 500, "could not revoke MCP token")
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// mcp is stateless Streamable HTTP: each authenticated request is independent. Only
// read tools use the account's SQL pool; proposal tools can queue/withdraw changes only.
func (a *app) mcp(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !mcpOrigin(a.cfg, r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="intelligence-mcp"`)
		http.Error(w, "MCP bearer token required", http.StatusUnauthorized)
		return
	}
	acct, tokenID, err := a.store.MCPIdentity(r.Context(), token)
	if errors.Is(err, accounts.ErrNoSession) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="intelligence-mcp", error="invalid_token"`)
		a.recordRefusal(r, nil, "mcp_token.use", "route", r.Method+" "+r.URL.Path, "invalid_token")
		http.Error(w, "invalid or expired MCP token", http.StatusUnauthorized)
		return
	}
	if err != nil {
		http.Error(w, "authentication unavailable", 500)
		return
	}
	signedInAs(r, acct.ID)
	actAs(r, acct.ID, audit.Actor{Kind: audit.ActorMCP, ID: tokenID, ClientAddr: audit.ClientAddr(r)})
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "only POST is supported (no SSE stream)", http.StatusMethodNotAllowed)
		return
	}
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !supportedMCPVersion(v) {
		http.Error(w, "unsupported MCP protocol version", 400)
		return
	}
	if !requireJSON(w, r) {
		return
	}
	var msg struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMCPBody))
	if err := decodeMCP(dec, &msg); err != nil {
		mcpError(w, nil, -32700, "invalid JSON request")
		return
	}
	id := msg.ID
	if msg.JSONRPC != "2.0" || msg.Method == "" || (id != nil && !validMCPID(id)) {
		mcpError(w, nil, -32600, "invalid JSON-RPC request")
		return
	}
	if id == nil {
		if !strings.HasPrefix(msg.Method, "notifications/") {
			http.Error(w, "request id required", 400)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch msg.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string         `json:"protocolVersion"`
			Capabilities    map[string]any `json:"capabilities"`
			ClientInfo      map[string]any `json:"clientInfo"`
		}
		if json.Unmarshal(msg.Params, &p) != nil || p.ProtocolVersion == "" {
			mcpError(w, id, -32602, "protocolVersion required")
			return
		}
		version := p.ProtocolVersion
		if !supportedMCPVersion(version) {
			version = mcpVersion
		}
		mcpResult(w, id, map[string]any{"protocolVersion": version, "serverInfo": map[string]string{"name": "intelligence", "version": a.cfg.Version}, "capabilities": map[string]any{
			"tools":      map[string]any{},
			"resources":  map[string]any{"listChanged": false, "subscribe": false},
			"extensions": map[string]any{mcpAppsExtension: map[string]any{"mimeTypes": []string{mcpAppMimeType}}},
		}, "instructions": mcpInstructions})
	case "ping":
		mcpResult(w, id, map[string]any{})
	case "tools/list":
		mcpResult(w, id, map[string]any{"tools": mcpTools()})
	case "resources/list", "resources/templates/list", "resources/read":
		a.mcpResourceCall(w, id, msg.Method, msg.Params)
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(msg.Params, &p) != nil || p.Name == "" {
			mcpError(w, id, -32602, "tool name required")
			return
		}
		if p.Name == "propose_mutation" || p.Name == "withdraw_mutation" || p.Name == "propose_mutation_help" || p.Name == "comment_proposal" || p.Name == "show_proposal" {
			a.mcpProposalCall(w, r, id, acct, "mcp:"+tokenID, p.Name, p.Arguments)
			return
		}
		if kind, ok := strings.CutPrefix(p.Name, "show_"); ok && requestTools[kind] != "" {
			a.requestCall(w, r, id, acct.ID, kind, p.Arguments)
			return
		}
		if p.Name == "show_schedule" {
			a.mcpScheduleCall(w, r, id, acct, p.Arguments)
			return
		}
		if p.Name == "show_agent_token" {
			a.mcpAgentTokenCall(w, r, id, acct, p.Arguments)
			return
		}
		if p.Name == "show_signoff" {
			a.mcpSignoffCall(w, r, id, acct, p.Arguments)
			return
		}
		if p.Name == "workflow_input" || p.Name == "workflow_prefill" || p.Name == "suggest_model" {
			a.mcpWorkflowCall(w, r, id, acct, tokenID, p.Name, p.Arguments)
			return
		}
		query, args, limit, err := mcpQuery(p.Name, p.Arguments)
		if err != nil {
			mcpError(w, id, -32602, err.Error())
			return
		}
		if p.Name == "readme" {
			mcpResult(w, id, map[string]any{"isError": false, "content": []any{map[string]string{"type": "text", "text": renderMCPReadme(requestOrigin(a.cfg, r))}}})
			return
		}
		pool, err := a.store.SQLReader(r.Context(), acct)
		if err != nil {
			mcpError(w, id, -32603, "reader unavailable")
			return
		}
		res, err := runReadonly(r.Context(), a.cfg, pool, sqlRequest{Query: query, Limit: limit}, args...)
		if err != nil {
			mcpResult(w, id, map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": sqlErrorText(err)}}})
			return
		}
		body, _ := json.Marshal(res)
		mcpResult(w, id, map[string]any{"isError": false, "structuredContent": res, "content": []any{map[string]string{"type": "text", "text": string(body)}}})
	default:
		mcpError(w, id, -32601, "method not found")
	}
}

// Check Origin even when Sec-Fetch-Site is present. A configured public origin is
// authoritative behind TLS termination; otherwise use the actual request origin.
func mcpOrigin(cfg Config, r *http.Request) bool {
	if s := r.Header.Get("Sec-Fetch-Site"); s != "" && s != "same-origin" && s != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if cfg.PublicURL != "" {
		public, err := url.Parse(cfg.PublicURL)
		if err != nil {
			return false
		}
		scheme, host = public.Scheme, public.Host
	}
	return u.Host == host && u.Scheme == scheme
}

func decodeMCP(dec *json.Decoder, v any) error {
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

func validMCPID(id json.RawMessage) bool {
	var v any
	if json.Unmarshal(id, &v) != nil {
		return false
	}
	switch v.(type) {
	case string, float64:
		return true
	}
	return false
}

func mcpResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}
func mcpError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

func mcpTools() []mcpTool {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	limit := map[string]any{"type": "integer", "minimum": 1, "maximum": maxSQLLimit, "default": defaultSQLLimit}
	tool := func(name, desc string, props map[string]any, required ...string) mcpTool {
		if name != "readme" {
			props["limit"] = limit
		}
		schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			schema["required"] = required
		}
		return mcpTool{Name: name, Description: desc, InputSchema: schema, Annotations: map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}}
	}
	// No required list: query takes the SQL as either `query` or its alias `sql` (the name sibling
	// SQL tools use); mcpQuery requires exactly one of them. The review card reads through query, so
	// the app may call it too (it shows no card itself).
	query := tool("query", "Run one read-only SQL query as this account. Pass the SQL as query (or its alias sql, never both). Default 1000, maximum 10000 rows; 5-second default timeout. No writes or multiple statements.", map[string]any{"query": str("SQL; discover schema and columns first"), "sql": str("Alias for query; pass one or the other")})
	query.Meta = mcpAppVisibleToolMeta()
	tools := []mcpTool{
		tool("readme", "Start here: Intelligence SQL guide, relation map, example queries for runs, events, agents and transcripts, what needs owner input (pending proposals and waiting runs, with links), and reviewed workflow proposals. All app state reads use query; see propose_mutation_help for pre-approval and browser review.", map[string]any{}),
		tool("schema_overview", "Find public tables and views with descriptions. Call describe_table for exact columns before writing SQL. Returns columns, rows, rowCount and truncated.", map[string]any{}),
		tool("describe_table", "Describe exact columns of one public table or view (unqualified name).", map[string]any{"table": str("Public relation name")}, "table"),
		query,
	}
	for _, kind := range slices.Sorted(maps.Keys(requestTools)) {
		t := tool("show_"+kind, requestTools[kind], map[string]any{"id": str("Full request UUID")}, "id")
		t.Meta = mcpUIToolMeta()
		tools = append(tools, t)
	}
	for _, group := range [][]mcpTool{proposalMCPTools(), scheduleMCPTools(), agentTokenMCPTools(), signoffMCPTools(), workflowMCPTools()} {
		tools = append(tools, group...)
	}
	return tools
}

func mcpQuery(name string, raw json.RawMessage) (string, []any, int, error) {
	// Validate against each tool's advertised properties, including numeric bounds, so typos
	// and wrong types fail rather than broadening a supposedly filtered read.
	var spec *mcpTool
	for _, t := range mcpTools() {
		if t.Name == name {
			spec = &t
			break
		}
	}
	bad := func(msg string) (string, []any, int, error) { return "", nil, 0, errors.New(msg) }
	if spec == nil {
		return bad("unknown tool")
	}
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return bad("arguments must be an object")
	}
	props := spec.InputSchema["properties"].(map[string]any)
	for k, v := range fields {
		p, ok := props[k]
		if !ok {
			return bad("unknown argument: " + k)
		}
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return bad("null argument: " + k)
		}
		if p.(map[string]any)["type"] == "string" {
			var s string
			if json.Unmarshal(v, &s) != nil {
				return bad("expected string: " + k)
			}
		} else {
			var n int
			if json.Unmarshal(v, &n) != nil || n < 0 || (k == "limit" && (n < 1 || n > maxSQLLimit)) {
				return bad("invalid integer: " + k)
			}
		}
	}
	if req, ok := spec.InputSchema["required"].([]string); ok {
		for _, k := range req {
			var s string
			_ = json.Unmarshal(fields[k], &s)
			if strings.TrimSpace(s) == "" {
				return bad("required argument: " + k)
			}
		}
	}
	var p struct {
		Query, SQL, Table string
		Limit             int
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return bad(err.Error())
	}
	if name == "query" {
		_, hasQuery := fields["query"]
		_, hasSQL := fields["sql"]
		if hasQuery && hasSQL {
			return bad("invalid argument: use either query or sql, not both")
		}
		if hasSQL {
			p.Query = p.SQL
		}
		if strings.TrimSpace(p.Query) == "" {
			return bad("required argument: query (or sql)")
		}
	}
	if p.Limit == 0 {
		p.Limit = defaultSQLLimit
	}
	switch name {
	case "readme":
		return "", nil, 0, nil
	case "schema_overview":
		return `SELECT c.relname AS name, CASE c.relkind WHEN 'v' THEN 'view' ELSE 'table' END AS kind, obj_description(c.oid) AS description FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind IN ('r','v','m','p') ORDER BY c.relname`, nil, p.Limit, nil
	case "describe_table":
		return `SELECT column_name,data_type,udt_name,is_nullable,column_default FROM information_schema.columns WHERE table_schema='public' AND table_name=$1 ORDER BY ordinal_position`, []any{p.Table}, p.Limit, nil
	case "query":
		return p.Query, nil, p.Limit, nil
	}
	return bad("unknown tool")
}
