package bot

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Standard MCP Apps (io.modelcontextprotocol/ui, protocol 2026-01-26) captured from bot turns.
const (
	MCPServerIntelligence = "intelligence"
	MCPServerPDW          = "pdw"
	MCPReviewAppURI       = "ui://intelligence/review"
	MaxMCPAppsPerMessage  = 6
	maxMCPAppResultBytes  = 256 << 10
)

// MCPAppInvocation is one standard MCP App tool invocation captured from a bot turn's transcript
// and attached to its reply message. Presigned embedURLs are never stored in ToolResult.
type MCPAppInvocation struct {
	ID          string          `json:"id"`
	Account     int64           `json:"-"`
	BotID       string          `json:"botId"`
	ThreadID    string          `json:"threadId"`
	MessageID   *int64          `json:"messageId,omitempty"`
	TurnID      string          `json:"turnId,omitempty"`
	Server      string          `json:"server"`
	ResourceURI string          `json:"resourceUri"`
	ToolName    string          `json:"toolName"`
	ToolResult  json.RawMessage `json:"toolResult"`
	CreatedAt   time.Time       `json:"createdAt"`
}

const mcpAppColumns = `id::text, account_id, bot_id::text, thread_id::text, message_id, coalesce(turn_id::text, ''), server, resource_uri, tool_name, tool_result, created_at`

func scanMCPApp(row pgx.Row) (MCPAppInvocation, error) {
	var inv MCPAppInvocation
	err := row.Scan(&inv.ID, &inv.Account, &inv.BotID, &inv.ThreadID, &inv.MessageID, &inv.TurnID, &inv.Server, &inv.ResourceURI, &inv.ToolName, &inv.ToolResult, &inv.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return inv, ErrNotFound
	}
	return inv, err
}

var (
	mcpAppURIRe = regexp.MustCompile(`^ui://[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]+$`)
	// intelligenceMCPAppTools are the Intelligence MCP server tools whose tools/list definitions
	// advertise _meta.ui.resourceUri = "ui://intelligence/review".
	intelligenceMCPAppTools = []string{
		"propose_mutation",
		"workflow_prefill",
		"show_proposal",
		"show_schedule",
		"show_devbox",
		"show_run_access",
		"show_standing_input",
		"show_agent_token",
		"show_signoff",
	}
	nonMCPDetailTypes = map[string]bool{
		"read":           true,
		"write":          true,
		"edit":           true,
		"search":         true,
		"fetch":          true,
		"sub_agent":      true,
		"plain_text":     true,
		"plan":           true,
		"worktree_setup": true,
	}
)

// IsSupportedMCPServer reports whether Bot Chat's MCP Apps Host can serve resources for server.
func IsSupportedMCPServer(server string) bool {
	return server == MCPServerIntelligence || server == MCPServerPDW
}

// StripEmbedURLs removes any embedURL/embedUrl/embed_url fields recursively from JSON so
// presigned tokens are never persisted in Postgres.
func StripEmbedURLs(raw json.RawMessage) json.RawMessage {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return json.RawMessage(`{}`)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return json.RawMessage(`{}`)
	}
	cleaned := stripEmbedValue(v)
	b, err := json.Marshal(cleaned)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

func stripEmbedValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			lk := strings.ToLower(k)
			if lk == "embedurl" || lk == "embed_url" {
				continue
			}
			out[k] = stripEmbedValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = stripEmbedValue(val)
		}
		return out
	default:
		return v
	}
}

// ExtractedMCPApp is a standard MCP App invocation parsed from one transcript tool_call entry.
type ExtractedMCPApp struct {
	Server      string
	ResourceURI string
	ToolName    string
	ToolResult  json.RawMessage
}

// ExtractMCPAppFromToolCall inspects one transcript_entries.item JSON (kind = 'tool_call') and
// returns a standard MCP App invocation when the tool call (either a direct Paseo MCP tool call
// with mcp.{server,tool} / mcp__<server>__<tool> and detail.output.output wrapping, or a
// `pdw call <tool>` shell invocation) advertises _meta.ui.resourceUri or invokes one of
// Intelligence's review MCP App tools. Unsupported servers are skipped.
func ExtractMCPAppFromToolCall(item []byte) (ExtractedMCPApp, bool) {
	var it struct {
		Name   string          `json:"name"`
		Status string          `json:"status"`
		Error  json.RawMessage `json:"error"`
		MCP    *struct {
			Server string `json:"server"`
			Tool   string `json:"tool"`
		} `json:"mcp"`
		Detail struct {
			Type     string          `json:"type"`
			Command  string          `json:"command"`
			ToolName string          `json:"toolName"`
			Output   json.RawMessage `json:"output"`
		} `json:"detail"`
	}
	if json.Unmarshal(item, &it) != nil {
		return ExtractedMCPApp{}, false
	}
	if strings.EqualFold(it.Status, "failed") || strings.EqualFold(it.Status, "error") || strings.EqualFold(it.Status, "running") {
		return ExtractedMCPApp{}, false
	}
	if len(it.Error) > 0 && string(it.Error) != "null" && string(it.Error) != `""` {
		return ExtractedMCPApp{}, false
	}

	var mcpServer, mcpTool string
	if it.MCP != nil {
		mcpServer, mcpTool = it.MCP.Server, it.MCP.Tool
	}
	if tool := outlinerTool(it.Name, it.Status, it.Detail.Type, mcpServer, mcpTool); tool != "" {
		return outlinerCard(tool, it.Detail.Output)
	}

	var explicitServer, baseTool, toolName string
	var viaPDW bool
	if it.Detail.Type == "shell" {
		rawTool, ok := parsePDWCallTool(it.Detail.Command)
		if !ok {
			return ExtractedMCPApp{}, false
		}
		viaPDW = true
		toolName = rawTool
		if srv, tl, ok := strings.Cut(rawTool, "__"); ok && srv != "" && tl != "" {
			if strings.EqualFold(srv, MCPServerIntelligence) {
				explicitServer = MCPServerIntelligence
			} else {
				// All other `pdw call <conn>__<tool>` calls are served by PDW's MCP gateway.
				explicitServer = MCPServerPDW
			}
			baseTool = tl
		} else {
			explicitServer = MCPServerPDW
			baseTool = rawTool
		}
	} else {
		if nonMCPDetailTypes[it.Detail.Type] {
			return ExtractedMCPApp{}, false
		}
		rawName := strings.TrimSpace(cmp.Or(it.Detail.ToolName, it.Name))
		if it.MCP != nil && (strings.TrimSpace(it.MCP.Server) != "" || strings.TrimSpace(it.MCP.Tool) != "") {
			explicitServer = strings.ToLower(strings.TrimSpace(it.MCP.Server))
			baseTool = strings.TrimSpace(it.MCP.Tool)
			toolName = cmp.Or(baseTool, rawName)
		} else {
			explicitServer, baseTool = parseMCPToolIdentity(rawName)
			toolName = rawName
		}
		if toolName == "" {
			return ExtractedMCPApp{}, false
		}
	}

	output := it.Detail.Output
	var text string
	if viaPDW && json.Unmarshal(output, &text) == nil {
		stdout, ok := shellStdout(text)
		if !ok {
			return ExtractedMCPApp{}, false
		}
		b, err := json.Marshal(stdout)
		if err != nil {
			return ExtractedMCPApp{}, false
		}
		output = b
	}
	obj, ok := parseToolOutputObject(output)
	if !ok {
		return ExtractedMCPApp{}, false
	}
	if isErr, _ := obj["isError"].(bool); isErr {
		return ExtractedMCPApp{}, false
	}

	resourceURI, metaServer, structured := extractMCPAppPayload(obj)
	if resourceURI == "" && isIntelligenceMCPCall(explicitServer, baseTool, viaPDW) {
		resourceURI = MCPReviewAppURI
	}
	if resourceURI == "" || len(resourceURI) > 500 || !mcpAppURIRe.MatchString(resourceURI) {
		return ExtractedMCPApp{}, false
	}

	server := inferMCPServer(resourceURI, explicitServer, metaServer, viaPDW)
	if !IsSupportedMCPServer(server) {
		return ExtractedMCPApp{}, false
	}
	if len(toolName) > 200 {
		toolName = toolName[:200]
	}
	if len(server) > 100 {
		server = server[:100]
	}
	if meta, ok := structured["_meta"].(map[string]any); ok {
		delete(meta, "intelligence/review")
	}
	rawResult, err := json.Marshal(structured)
	if err != nil {
		return ExtractedMCPApp{}, false
	}
	sanitized := StripEmbedURLs(rawResult)
	if len(sanitized) > maxMCPAppResultBytes {
		return ExtractedMCPApp{}, false
	}
	return ExtractedMCPApp{
		Server:      server,
		ResourceURI: resourceURI,
		ToolName:    toolName,
		ToolResult:  sanitized,
	}, true
}

// parseMCPToolIdentity parses Paseo's `mcp__<server>__<tool>` or `<server>__<tool>` naming into
// (server, baseTool). Bare tool names return ("", name).
func parseMCPToolIdentity(name string) (server, tool string) {
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		if srv, tl, ok := strings.Cut(rest, "__"); ok && srv != "" && tl != "" {
			return strings.ToLower(srv), tl
		}
	}
	if srv, tl, ok := strings.Cut(name, "__"); ok && srv != "" && tl != "" {
		return strings.ToLower(srv), tl
	}
	return "", name
}

// isIntelligenceMCPCall reports whether the call targets Intelligence's review MCP App tools.
// Calls targeting another server (such as mcp__pdw__propose_mutation) return false.
func isIntelligenceMCPCall(explicitServer, baseTool string, viaPDW bool) bool {
	if explicitServer != "" && explicitServer != MCPServerIntelligence {
		return false
	}
	if explicitServer == "" && viaPDW {
		return false
	}
	return slices.Contains(intelligenceMCPAppTools, baseTool)
}

// parsePDWCallTool extracts <tool> from a shell command that invokes `pdw call <tool> ...`.
func parsePDWCallTool(command string) (string, bool) {
	segments := strings.FieldsFunc(command, func(r rune) bool {
		return r == ';' || r == '\n' || r == '&' || r == '|'
	})
	for _, seg := range segments {
		fields := strings.Fields(seg)
		for len(fields) > 0 && strings.Contains(fields[0], "=") {
			fields = fields[1:]
		}
		if len(fields) < 3 {
			continue
		}
		prog := fields[0]
		if i := strings.LastIndex(prog, "/"); i >= 0 {
			prog = prog[i+1:]
		}
		if prog != "pdw" || fields[1] != "call" {
			continue
		}
		for _, tok := range fields[2:] {
			if strings.HasPrefix(tok, "-") {
				continue
			}
			clean := strings.Trim(tok, `"'`)
			if clean != "" {
				return clean, true
			}
		}
	}
	return "", false
}

// shellStdout returns the stdout in a shell tool call's output, without the header a provider
// puts before it:
//
//   - Antigravity's run_command: an optional "Created At: …" and "Completed At: …" line, then
//     "Command exited with code <n>.", a blank line and "Command output:";
//   - Codex's: "Exit code: <n>", an optional "Wall time: …" line, then "Output:".
//
// The "Shell cwd was reset to <dir>" line Claude Code's Bash tool appends after stdout when a
// command changes directory is dropped too. Other output is returned as it is. ok is false
// (fail closed) when the header reports a non-zero or unreadable exit code, is malformed, or the
// output is Antigravity's truncated preview (the middle of stdout cut out).
func shellStdout(s string) (stdout string, ok bool) {
	if strings.HasPrefix(s, "The tool's output was truncated") {
		return "", false
	}
	s = trimCwdResetTrailer(s)
	line, rest := cutLine(s)
	if strings.HasPrefix(line, "Created At: ") {
		if line, rest = cutLine(rest); !strings.HasPrefix(line, "Completed At: ") {
			return "", false
		}
		if line, rest = cutLine(rest); !strings.HasPrefix(line, "Command exited with code ") {
			return "", false
		}
	}
	if code, isAgy := strings.CutPrefix(line, "Command exited with code "); isAgy {
		code, dot := strings.CutSuffix(code, ".")
		if !dot || !zeroExit(code) {
			return "", false
		}
		if line, rest = cutLine(rest); line != "" {
			return "", false
		}
		if line, rest = cutLine(rest); line != "Command output:" {
			return "", false
		}
		return rest, true
	}
	if code, isCodex := strings.CutPrefix(line, "Exit code: "); isCodex {
		if !zeroExit(code) {
			return "", false
		}
		line, rest = cutLine(rest)
		if strings.HasPrefix(line, "Wall time: ") {
			line, rest = cutLine(rest)
		}
		if line != "Output:" {
			return "", false
		}
		return rest, true
	}
	return s, true
}

// trimCwdResetTrailer drops a final "Shell cwd was reset to <dir>" line (and the whitespace
// around it) from s. Anything after that line keeps it, so the output still fails to parse.
func trimCwdResetTrailer(s string) string {
	body := strings.TrimRight(s, " \t\r\n")
	i := strings.LastIndexByte(body, '\n')
	if !strings.HasPrefix(body[i+1:], "Shell cwd was reset to ") {
		return s
	}
	if i < 0 {
		return ""
	}
	return strings.TrimRight(body[:i], "\r")
}

// cutLine splits s after its first line, dropping the line's \n or \r\n.
func cutLine(s string) (line, rest string) {
	line, rest, _ = strings.Cut(s, "\n")
	return strings.TrimSuffix(line, "\r"), rest
}

func zeroExit(code string) bool {
	n, err := strconv.Atoi(strings.TrimSpace(code))
	return err == nil && n == 0
}

// parseToolOutputObject parses detail.output into a JSON object, unwrapping:
// - JSON-encoded strings (such as shell stdout from `pdw call`),
// - Paseo's Claude provider wrapper `{"output": <object|string|content-array>}`, and
// - bare MCP content arrays `[{"type":"text","text":"{...}"}]`.
func parseToolOutputObject(raw json.RawMessage) (map[string]any, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, false
	}
	var val any
	if json.Unmarshal(raw, &val) != nil {
		return nil, false
	}
	return unwrapToolValue(val, 0)
}

func unwrapToolValue(val any, depth int) (map[string]any, bool) {
	if depth > 3 || val == nil {
		return nil, false
	}
	switch x := val.(type) {
	case string:
		s := strings.TrimSpace(x)
		if !strings.HasPrefix(s, "{") && !strings.HasPrefix(s, "[") {
			return nil, false
		}
		var inner any
		if json.Unmarshal([]byte(s), &inner) != nil {
			return nil, false
		}
		return unwrapToolValue(inner, depth+1)
	case []any:
		return map[string]any{"content": x}, true
	case map[string]any:
		// Paseo's Claude provider wraps MCP tool output as {"output": <parsed text content>}.
		if inner, hasOut := x["output"]; hasOut && isPaseoOutputWrapper(x) {
			if unwrapped, ok := unwrapToolValue(inner, depth+1); ok {
				return unwrapped, true
			}
		}
		return x, true
	default:
		return nil, false
	}
}

func isPaseoOutputWrapper(obj map[string]any) bool {
	for k := range obj {
		if k != "output" && k != "isError" && k != "_meta" {
			return false
		}
	}
	return true
}

// extractMCPAppPayload extracts (_meta.ui.resourceUri, _meta.ui.server, structuredContent) from a
// standard MCP CallToolResult or direct JSON tool result.
func extractMCPAppPayload(obj map[string]any) (resourceURI, metaServer string, structured map[string]any) {
	resourceURI, metaServer = readMetaUI(obj)
	if sc, ok := obj["structuredContent"].(map[string]any); ok && sc != nil {
		structured = sc
		if resourceURI == "" {
			resourceURI, metaServer = readMetaUI(sc)
		}
		return resourceURI, metaServer, structured
	}
	if content, ok := obj["content"].([]any); ok {
		for _, item := range content {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if typ, _ := m["type"].(string); typ != "text" {
				continue
			}
			text, _ := m["text"].(string)
			text = strings.TrimSpace(text)
			if !strings.HasPrefix(text, "{") {
				continue
			}
			var inner map[string]any
			if json.Unmarshal([]byte(text), &inner) == nil && inner != nil {
				if resourceURI == "" {
					resourceURI, metaServer = readMetaUI(inner)
				}
				if sc, ok := inner["structuredContent"].(map[string]any); ok && sc != nil {
					return resourceURI, metaServer, sc
				}
				return resourceURI, metaServer, inner
			}
		}
	}
	return resourceURI, metaServer, obj
}

func readMetaUI(obj map[string]any) (resourceURI, server string) {
	meta, _ := obj["_meta"].(map[string]any)
	if meta == nil {
		return "", ""
	}
	ui, _ := meta["ui"].(map[string]any)
	if ui == nil {
		return "", ""
	}
	if uri, ok := ui["resourceUri"].(string); ok {
		resourceURI = strings.TrimSpace(uri)
	}
	if srv, ok := ui["server"].(string); ok {
		server = strings.TrimSpace(srv)
	}
	return resourceURI, server
}

func inferMCPServer(resourceURI, explicitServer, metaServer string, viaPDW bool) string {
	if resourceURI == MCPReviewAppURI {
		return MCPServerIntelligence
	}
	if strings.HasPrefix(resourceURI, "ui://pdw/") {
		return MCPServerPDW
	}
	if metaServer != "" {
		return strings.ToLower(metaServer)
	}
	if viaPDW {
		if explicitServer == MCPServerIntelligence {
			return MCPServerIntelligence
		}
		return MCPServerPDW
	}
	if explicitServer != "" {
		return explicitServer
	}
	if u, err := url.Parse(resourceURI); err == nil && u.Host != "" {
		return strings.ToLower(u.Host)
	}
	return ""
}

// ReviewTargetFromResult identifies the request referenced by a shared review card.
func ReviewTargetFromResult(raw json.RawMessage) (kind, id string) {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return "", ""
	}
	str := func(k string) string {
		s, _ := m[k].(string)
		return strings.TrimSpace(s)
	}
	idVal := strings.ToLower(str("id"))
	switch {
	case (str("requestKind") == "devbox" || str("requestKind") == "standing_input" || str("requestKind") == "run_access") && uuidRe.MatchString(idVal):
		return str("requestKind"), idVal
	case str("signoffURL") != "" && uuidRe.MatchString(idVal):
		return "signoff", idVal
	case str("agentTokenURL") != "" && uuidRe.MatchString(idVal):
		return "agent_token", idVal
	case str("scheduleURL") != "" && uuidRe.MatchString(idVal):
		return "schedule", idVal
	case str("approvalURL") != "" && uuidRe.MatchString(idVal):
		return "proposal", idVal
	case str("target") == "proposal" && uuidRe.MatchString(strings.ToLower(str("proposalId"))):
		return "proposal", strings.ToLower(str("proposalId"))
	case str("target") == "ask" && uuidRe.MatchString(strings.ToLower(str("runId"))):
		return "ask", strings.ToLower(str("runId"))
	}
	return "", ""
}

func invocationDedupKey(server, resourceURI, toolName string, toolResult json.RawMessage) string {
	if server == MCPServerIntelligence && resourceURI == MCPReviewAppURI {
		if kind, id := ReviewTargetFromResult(toolResult); kind != "" && id != "" {
			return "intelligence:" + kind + ":" + id
		}
	}
	if server == MCPServerOutliner { // one for each proposal, whichever tool showed it
		return "outliner:" + OutlinerCardPath(toolResult)
	}
	h := sha256.Sum256(toolResult)
	return server + ":" + resourceURI + ":" + toolName + ":" + hex.EncodeToString(h[:8])
}

func latestTurnBotMessageID(ctx context.Context, tx pgx.Tx, turnID string) (*int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `SELECT id FROM bot_messages WHERE turn_id = $1 AND role = 'bot' AND NOT ack ORDER BY id DESC LIMIT 1`, turnID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// verifyAccountReviewTarget checks that an Intelligence review target belongs to account.
// Cross-account IDs return false so a turn can never attach another account's target.
func verifyAccountReviewTarget(ctx context.Context, tx pgx.Tx, account int64, kind, id string) (bool, error) {
	var query string
	switch kind {
	case "proposal":
		query = `SELECT 1 FROM workflow_proposals WHERE account_id = $1 AND id = $2::uuid`
	case "signoff", "ask":
		query = `SELECT 1 FROM workflow_runs WHERE account_id = $1 AND id = $2::uuid`
	case "standing_input":
		query = `SELECT 1 FROM workflow_standing_inputs WHERE account_id=$1 AND id=$2::uuid`
	case "run_access":
		query = `SELECT 1 FROM secret_approvals WHERE account_id=$1 AND id=$2::uuid AND run_id IS NOT NULL`
	case "devbox":
		query = `SELECT 1 FROM devbox_proposals WHERE account_id=$1 AND id=$2::uuid`
	case "schedule":
		query = `SELECT 1 FROM workflow_schedules WHERE account_id = $1 AND id = $2::uuid`
	case "agent_token":
		query = `SELECT 1 FROM agent_approval_tokens WHERE account_id = $1 AND id = $2::uuid`
	default:
		return false, nil
	}
	var one int
	err := tx.QueryRow(ctx, query, account, id).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// captureTurnMCPAppsTx scans turn t's transcript_entries (tool_call items of its own,
// ownEntry) for standard MCP App tool invocations and records them on msgID in
// bot_mcp_app_invocations (deduplicated, capped at MaxMCPAppsPerMessage, with presigned
// embedURLs stripped). Returns true if any new invocation was inserted. msgID 0 records them on the
// turn alone: a topic's turn has no bot_messages row.
func captureTurnMCPAppsTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, msgID int64, now time.Time) (bool, error) {
	moved := false
	if msgID > 0 {
		tag, err := tx.Exec(ctx, `UPDATE bot_mcp_app_invocations SET message_id = $2
			WHERE turn_id = $1 AND message_id IS NOT NULL AND message_id <> $2`, t.ID, msgID)
		if err != nil {
			return false, err
		}
		moved = tag.RowsAffected() > 0
	}
	if t.Host == "" || t.AgentID == "" {
		return moved, nil
	}
	rows, err := tx.Query(ctx, `SELECT e.item FROM bot_turns t JOIN transcript_entries e ON `+ownEntry+`
		WHERE t.id = $1 AND e.kind = 'tool_call' ORDER BY e.seq_start`, t.ID)
	if err != nil {
		return moved, err
	}
	var items [][]byte
	for rows.Next() {
		var item []byte
		if err := rows.Scan(&item); err != nil {
			rows.Close()
			return moved, err
		}
		items = append(items, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return moved, err
	}
	if len(items) == 0 {
		return moved, nil
	}

	existingRows, err := tx.Query(ctx, `SELECT `+mcpAppColumns+` FROM bot_mcp_app_invocations
		WHERE message_id = $1 OR $1 = 0 AND turn_id = $2 AND message_id IS NULL ORDER BY created_at, id`, msgID, t.ID)
	if err != nil {
		return moved, err
	}
	existing, err := pgx.CollectRows(existingRows, func(r pgx.CollectableRow) (MCPAppInvocation, error) { return scanMCPApp(r) })
	if err != nil {
		return moved, err
	}
	seen := make(map[string]string, len(existing))
	outliner := 0 // the Outliner's cards take no place of the others
	for _, inv := range existing {
		if inv.Server == MCPServerOutliner {
			outliner++
		}
		seen[invocationDedupKey(inv.Server, inv.ResourceURI, inv.ToolName, inv.ToolResult)] = inv.ID
	}
	count := len(existing) - outliner
	added, full := moved, false

	for _, item := range items {
		ext, ok := ExtractMCPAppFromToolCall(item)
		if !ok || full && ext.Server != MCPServerOutliner {
			continue
		}
		if ext.Server == MCPServerIntelligence && ext.ResourceURI == MCPReviewAppURI {
			kind, id := ReviewTargetFromResult(ext.ToolResult)
			if kind == "" || id == "" {
				continue
			}
			owned, err := verifyAccountReviewTarget(ctx, tx, account, kind, id)
			if err != nil {
				return added, err
			}
			if !owned {
				continue
			}
		}
		key := invocationDedupKey(ext.Server, ext.ResourceURI, ext.ToolName, ext.ToolResult)
		if existingID, dup := seen[key]; dup {
			if _, err := tx.Exec(ctx, `UPDATE bot_mcp_app_invocations SET tool_name = $2, tool_result = $3 WHERE id = $1::uuid`,
				existingID, ext.ToolName, ext.ToolResult); err != nil {
				return added, err
			}
			continue
		}
		places := &count
		if ext.Server == MCPServerOutliner {
			places = &outliner
		}
		if *places >= MaxMCPAppsPerMessage {
			full = full || ext.Server != MCPServerOutliner
			continue
		}
		var newID string
		if err := tx.QueryRow(ctx, `INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, turn_id, server, resource_uri, tool_name, tool_result, created_at)
			VALUES ($1, $2, $3, nullif($4::bigint, 0), $5, $6, $7, $8, $9, $10) RETURNING id::text`,
			account, t.BotID, t.ThreadID, msgID, t.ID, ext.Server, ext.ResourceURI, ext.ToolName, ext.ToolResult, now).Scan(&newID); err != nil {
			return added, err
		}
		seen[key] = newID
		*places++
		added = true
	}
	return added, nil
}
