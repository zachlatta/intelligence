package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
)

// botStreamCard is one standard MCP App (io.modelcontextprotocol/ui) invocation attached to a bot
// chat message, hydrated on read for the signed-in owner. Presigned embedURLs live only in
// StructuredContent on the wire and are never persisted in Postgres.
type botStreamCard struct {
	ID                string          `json:"id"`
	Server            string          `json:"server"`
	ResourceURI       string          `json:"resourceUri"`
	ToolName          string          `json:"toolName,omitempty"`
	AppURL            string          `json:"appUrl"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty" tstype:"Record<string, unknown> | undefined"`
}

// botStreamMessageCards is "cards": updated MCP App invocations for an already-streamed message
// (for example when trailing turn transcript entries settle after the reply was posted).
type botStreamMessageCards struct {
	MessageID int64           `json:"messageId"`
	Cards     []botStreamCard `json:"cards"`
}

const (
	pdwMCPTimeout      = 10 * time.Second
	maxPDWMCPBodyBytes = 2 << 20
)

// pdwConfiguredFor reports whether acct may reach the operator's PDW MCP server: PDW_URL,
// PDW_KEY and PDW_ACCOUNT are all set and acct is PDW_ACCOUNT (as for voice memos). It fails
// closed, so an unset PDW_ACCOUNT never shares the operator's PDW key with every account.
func (a *app) pdwConfiguredFor(acct accounts.Account) bool {
	if strings.TrimSpace(a.cfg.PDWURL) == "" || strings.TrimSpace(a.cfg.PDWKey) == "" || a.cfg.PDWAccount == "" {
		return false
	}
	return acct.Username == a.cfg.PDWAccount
}

// botMCPResourceCSP builds the strict Content-Security-Policy for GET /api/bots/mcp/resource.
// First-party ui://intelligence/review frames only Intelligence's own embedOrigin (PUBLIC_URL).
// External / PDW MCP Apps always run in an opaque-origin sandbox (no allow-same-origin), with
// frame-src restricted to validated origins declared in the resource's _meta.ui.csp.frameDomains.
func (a *app) botMCPResourceCSP(firstParty bool, frameDomains []string) string {
	var validFrames []string
	for _, raw := range frameDomains {
		if o := validFrameOrigin(raw); o != "" && !slices.Contains(validFrames, o) {
			validFrames = append(validFrames, o)
		}
	}
	frameSrc := "'none'"
	if len(validFrames) > 0 {
		frameSrc = strings.Join(validFrames, " ")
	}
	sandbox := ""
	if !firstParty {
		sandbox = "sandbox allow-scripts allow-forms; "
	}
	return sandbox + "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; " +
		"img-src data:; connect-src 'none'; base-uri 'none'; form-action 'none'; " +
		"frame-src " + frameSrc + "; frame-ancestors 'self'"
}

func validFrameOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	if u.Scheme == "https" {
		return u.Scheme + "://" + u.Host
	}
	if u.Scheme == "http" {
		h := u.Hostname()
		if h == "127.0.0.1" || h == "localhost" || h == "::1" {
			return u.Scheme + "://" + u.Host
		}
	}
	return ""
}

// botMCPResource is GET /api/bots/mcp/resource?server=...&uri=...: standard MCP resources/read
// endpoint for the Bot Chat MCP Apps Host, serving ui:// HTML strictly to the signed-in owner.
func (a *app) botMCPResource(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		server := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("server")))
		uri := strings.TrimSpace(r.URL.Query().Get("uri"))
		if server == "" || !strings.HasPrefix(uri, "ui://") {
			http.Error(w, "server and ui:// uri are required", http.StatusBadRequest)
			return
		}

		switch server {
		case bot.MCPServerIntelligence:
			if uri != mcpReviewAppURI {
				http.NotFound(w, r)
				return
			}
			var frames []string
			if origin := embedOrigin(a.cfg); origin != "" {
				frames = []string{origin}
			}
			w.Header().Set("Content-Security-Policy", a.botMCPResourceCSP(true, frames))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(mcpReviewAppDoc(a.cfg)))
			return

		case bot.MCPServerPDW:
			if !a.pdwConfiguredFor(v.acct) {
				http.NotFound(w, r)
				return
			}
			htmlDoc, frameDomains, err := a.readPDWMCPResource(r.Context(), uri)
			if errors.Is(err, errMCPResourceNotFound) {
				http.NotFound(w, r)
				return
			}
			if err != nil {
				http.Error(w, "could not read MCP app resource", http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Security-Policy", a.botMCPResourceCSP(false, frameDomains))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(htmlDoc))
			return

		default:
			http.NotFound(w, r)
		}
	}
}

var errMCPResourceNotFound = errors.New("mcp resource not found")

// callPDWMCP sends one JSON-RPC 2.0 request to PDW's standard Streamable HTTP MCP endpoint
// (<PDWURL>/mcp), accepting either application/json or text/event-stream responses.
func (a *app) callPDWMCP(ctx context.Context, method string, params any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, pdwMCPTimeout)
	defer cancel()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(strings.TrimSpace(a.cfg.PDWURL), "/") + "/mcp"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.PDWKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", mcpVersion)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPDWMCPBodyBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, errMCPResourceNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("pdw mcp %s: status %d", method, resp.StatusCode)
	}
	rawJSON := body
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		sc := bufio.NewScanner(bytes.NewReader(body))
		sc.Buffer(make([]byte, 64<<10), maxPDWMCPBodyBytes)
		var last []byte
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				trimmed := strings.TrimSpace(data)
				if strings.HasPrefix(trimmed, "{") {
					last = []byte(trimmed)
				}
			}
		}
		if len(last) > 0 {
			rawJSON = last
		}
	}
	var rpc struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rawJSON, &rpc); err != nil {
		return nil, err
	}
	if rpc.Error != nil {
		if rpc.Error.Code == mcpResourceNotFound {
			return nil, errMCPResourceNotFound
		}
		return nil, fmt.Errorf("pdw mcp %s: %d %s", method, rpc.Error.Code, rpc.Error.Message)
	}
	return rpc.Result, nil
}

func (a *app) readPDWMCPResource(ctx context.Context, uri string) (htmlDoc string, frameDomains []string, err error) {
	raw, err := a.callPDWMCP(ctx, "resources/read", map[string]string{"uri": uri})
	if err != nil {
		return "", nil, err
	}
	var res struct {
		Contents []struct {
			URI      string `json:"uri"`
			MimeType string `json:"mimeType"`
			Text     string `json:"text"`
			Meta     struct {
				UI struct {
					CSP struct {
						FrameDomains []string `json:"frameDomains"`
					} `json:"csp"`
				} `json:"ui"`
			} `json:"_meta"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", nil, err
	}
	if len(res.Contents) == 0 || strings.TrimSpace(res.Contents[0].Text) == "" {
		return "", nil, errMCPResourceNotFound
	}
	c := res.Contents[0]
	if c.MimeType != "" && !strings.HasPrefix(strings.ToLower(c.MimeType), "text/html") {
		return "", nil, errMCPResourceNotFound
	}
	return c.Text, c.Meta.UI.CSP.FrameDomains, nil
}

// botMCPToolsCallRequest is POST /api/bots/mcp/tools/call: standard MCP Apps Host tools/call
// proxy for app-visible read-only tools.
type botMCPToolsCallRequest struct {
	Server    string          `json:"server"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

func (a *app) botMCPToolsCall(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !requireJSON(w, r) {
			return
		}
		var req botMCPToolsCallRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		server := strings.ToLower(strings.TrimSpace(req.Server))
		name := strings.TrimSpace(req.Name)
		if server == "" || name == "" {
			http.Error(w, "server and name are required", http.StatusBadRequest)
			return
		}

		switch server {
		case bot.MCPServerIntelligence:
			// Only the app-visible read-only `query` tool is permitted.
			if name != "query" && name != "intelligence__query" {
				http.Error(w, "only app-visible read-only query tool is allowed", http.StatusForbidden)
				return
			}
			var args struct {
				Query string `json:"query"`
				SQL   string `json:"sql"`
				Limit int    `json:"limit"`
			}
			if len(req.Arguments) > 0 && json.Unmarshal(req.Arguments, &args) != nil {
				http.Error(w, "invalid arguments", http.StatusBadRequest)
				return
			}
			q := strings.TrimSpace(args.Query)
			if q == "" {
				q = strings.TrimSpace(args.SQL)
			}
			if q == "" {
				http.Error(w, "query is required", http.StatusBadRequest)
				return
			}
			limit := args.Limit
			if limit <= 0 {
				limit = defaultSQLLimit
			}
			limit = min(limit, maxSQLLimit)
			pool, err := a.store.SQLReader(r.Context(), v.acct)
			if err != nil {
				http.Error(w, "reader unavailable", http.StatusInternalServerError)
				return
			}
			res, err := runReadonly(r.Context(), a.cfg, pool, sqlRequest{Query: q, Limit: limit})
			if err != nil {
				writeJSON(w, map[string]any{
					"isError": true,
					"content": []any{map[string]any{"type": "text", "text": err.Error()}},
				})
				return
			}
			b, _ := json.Marshal(res)
			writeJSON(w, map[string]any{
				"isError":           false,
				"structuredContent": res,
				"content":           []any{map[string]any{"type": "text", "text": string(b)}},
			})
			return

		case bot.MCPServerPDW:
			if !a.pdwConfiguredFor(v.acct) {
				http.Error(w, "pdw mcp server is not configured", http.StatusNotFound)
				return
			}
			allowed, err := a.isPDWAppVisibleReadTool(r.Context(), name)
			if err != nil {
				http.Error(w, "could not verify pdw tool", http.StatusBadGateway)
				return
			}
			if !allowed {
				http.Error(w, "tool is not an app-visible read-only tool", http.StatusForbidden)
				return
			}
			var argsObj any = map[string]any{}
			if len(req.Arguments) > 0 {
				if err := json.Unmarshal(req.Arguments, &argsObj); err != nil {
					http.Error(w, "invalid arguments", http.StatusBadRequest)
					return
				}
			}
			res, err := a.callPDWMCP(r.Context(), "tools/call", map[string]any{
				"name":      name,
				"arguments": argsObj,
			})
			if err != nil {
				writeJSON(w, map[string]any{
					"isError": true,
					"content": []any{map[string]any{"type": "text", "text": err.Error()}},
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(res)
			return

		default:
			http.Error(w, "unknown mcp server", http.StatusNotFound)
		}
	}
}

func (a *app) isPDWAppVisibleReadTool(ctx context.Context, name string) (bool, error) {
	raw, err := a.callPDWMCP(ctx, "tools/list", map[string]any{})
	if err != nil {
		return false, err
	}
	var list struct {
		Tools []struct {
			Name        string `json:"name"`
			Annotations struct {
				ReadOnlyHint bool `json:"readOnlyHint"`
			} `json:"annotations"`
			Meta struct {
				UI struct {
					Visibility []string `json:"visibility"`
				} `json:"ui"`
			} `json:"_meta"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return false, err
	}
	for _, t := range list.Tools {
		if t.Name == name {
			return t.Annotations.ReadOnlyHint && slices.Contains(t.Meta.UI.Visibility, "app"), nil
		}
	}
	return false, nil
}

// hydrateBotMessageCards reads bot_mcp_app_invocations for msgIDs through the signed-in owner's
// read-only role and mints fresh short-lived presigned embedURLs on read for Intelligence MCP
// resources (never stored in DB).
func (a *app) hydrateBotMessageCards(ctx context.Context, r *http.Request, v viewer, msgIDs []int64) (map[int64][]botStreamCard, error) {
	out := map[int64][]botStreamCard{}
	if len(msgIDs) == 0 {
		return out, nil
	}
	rows, err := v.pool.Query(ctx, `SELECT id::text, message_id, server, resource_uri, tool_name, tool_result
		FROM bot_mcp_app_invocations
		WHERE message_id = ANY($1::bigint[])
		ORDER BY created_at, id`, msgIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type rawRow struct {
		id, server, uri, tool string
		msgID                 int64
		toolResult            []byte
	}
	var list []rawRow
	for rows.Next() {
		var row rawRow
		if err := rows.Scan(&row.id, &row.msgID, &row.server, &row.uri, &row.tool, &row.toolResult); err != nil {
			return nil, err
		}
		list = append(list, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, row := range list {
		card, ok := a.hydrateOneMCPApp(r, v.acct, row.id, row.server, row.uri, row.tool, row.toolResult)
		if ok {
			out[row.msgID] = append(out[row.msgID], card)
		}
	}
	return out, nil
}

func (a *app) hydrateOneMCPApp(r *http.Request, acct accounts.Account, id, server, uri, tool string, toolResult []byte) (botStreamCard, bool) {
	c := botStreamCard{
		ID:          id,
		Server:      server,
		ResourceURI: uri,
		ToolName:    tool,
		AppURL:      "/api/bots/mcp/resource?server=" + url.QueryEscape(server) + "&uri=" + url.QueryEscape(uri),
	}
	switch server {
	case bot.MCPServerIntelligence:
		if uri != mcpReviewAppURI {
			return botStreamCard{}, false
		}
		kind, targetID := bot.ReviewTargetFromResult(toolResult)
		if kind == "" || targetID == "" {
			return botStreamCard{}, false
		}
		sc, ok := a.hydrateReviewTarget(r, acct.ID, kind, targetID, toolResult)
		if !ok {
			return botStreamCard{}, false
		}
		c.StructuredContent = sc
		return c, true

	case bot.MCPServerPDW:
		if !a.pdwConfiguredFor(acct) {
			return botStreamCard{}, false
		}
		if len(toolResult) > 0 && json.Valid(toolResult) {
			c.StructuredContent = json.RawMessage(toolResult)
		} else {
			c.StructuredContent = json.RawMessage(`{}`)
		}
		return c, true

	case bot.MCPServerOutliner:
		path := bot.OutlinerCardPath(toolResult)
		if a.cfg.OutlinerURL == "" || uri != bot.OutlinerProposalURI || path == "" {
			return botStreamCard{}, false
		}
		c.AppURL = a.cfg.OutlinerURL + path // the Outliner's own page, framed as it is
		return c, true

	default:
		// Never emit a dead 404 iframe for an MCP server this host cannot serve.
		return botStreamCard{}, false
	}
}

// hydrateReviewTarget resolves a ui://intelligence/review target for accountID and mints a fresh
// presigned embedURL (when PUBLIC_URL is configured and the target still awaits a decision).
// Cross-account targets return ok=false so nothing is ever leaked.
func (a *app) hydrateReviewTarget(r *http.Request, accountID int64, targetKind, targetID string, stored []byte) (json.RawMessage, bool) {
	switch targetKind {
	case "proposal":
		res, err := a.mcpShowProposal(r, accountID, targetID)
		if err != nil {
			return nil, false
		}
		b, _ := json.Marshal(res)
		return b, true
	case "signoff":
		res, err := a.mcpShowSignoff(r, accountID, targetID)
		if err != nil {
			// If the run moved past its sign-off step, check ownership and return a non-actionable
			// review link without an embedURL so the card still renders cleanly.
			var status string
			qerr := a.cfg.DB.QueryRow(r.Context(), `SELECT status FROM workflow_runs WHERE account_id = $1 AND id = $2::uuid`, accountID, targetID).Scan(&status)
			if qerr != nil {
				return nil, false
			}
			// The ask the card was shown for, so it says how that one ended (0: the card reads the
			// run's newest ask).
			var shown struct {
				AskEventID int64 `json:"askEventId"`
			}
			_ = json.Unmarshal(stored, &shown)
			b, _ := json.Marshal(map[string]any{
				"id":            targetID,
				"status":        status,
				"needsDecision": false,
				"askEventId":    shown.AskEventID,
				"signoffURL":    requestOrigin(a.cfg, r) + "/workflow-runs/" + targetID,
			})
			return b, true
		}
		b, _ := json.Marshal(res)
		return b, true
	case "schedule":
		res, err := a.mcpShowSchedule(r, accountID, targetID)
		if err != nil {
			return nil, false
		}
		b, _ := json.Marshal(res)
		return b, true
	case "agent_token":
		res, err := a.mcpShowAgentToken(r, accountID, targetID)
		if err != nil {
			return nil, false
		}
		b, _ := json.Marshal(res)
		return b, true
	case "ask":
		// Verify run ownership and pass through the sanitized prefill result with a reviewURL.
		var one int
		if err := a.cfg.DB.QueryRow(r.Context(), `SELECT 1 FROM workflow_runs WHERE account_id = $1 AND id = $2::uuid`, accountID, targetID).Scan(&one); err != nil {
			return nil, false
		}
		var m map[string]any
		if json.Unmarshal(stored, &m) != nil || m == nil {
			m = map[string]any{}
		}
		m["target"] = "ask"
		m["runId"] = targetID
		m["reviewURL"] = requestOrigin(a.cfg, r) + "/workflow-runs/" + targetID
		b, _ := json.Marshal(m)
		return b, true
	}
	return nil, false
}
