package web

import (
	_ "embed"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// MCP Apps (the io.modelcontextprotocol/ui extension, protocol 2026-01-26): the MCP server serves
// one self-contained HTML app, the review card, as a ui:// resource, and propose_mutation and
// workflow_prefill name it in tools/list so an MCP Apps host renders it beside their results.
//
// The app only reads. It gets the tool's input and result from its host, reads live status
// through the read-only query tool, and opens the proposal's review page or the run page in the
// human's browser (ui/open-link). Approving, rejecting, undoing, signing off and answering stay in
// that signed-in browser: an MCP token never authorizes them, and the app's sandboxed iframe has
// an opaque origin, so the browser routes refuse it even if it held a session cookie.

const (
	mcpAppsExtension = "io.modelcontextprotocol/ui"
	mcpAppMimeType   = "text/html;profile=mcp-app"
	mcpReviewAppURI  = "ui://intelligence/review"
	// mcpResourceNotFound is MCP's error code for resources/read of an unknown URI.
	mcpResourceNotFound = -32002
)

// mcpAppShell lives apart from the page templates: unlike them it must inline its script (the
// host renders one self-contained document), and it reads the host's theme variables, always
// with a fallback it defines (checkMCPAppHTML checks both).
//
//go:embed mcpapp/review.html
var mcpAppShell string

//go:embed dist/mcp_app.js
var mcpAppJS string

// mcpReviewAppHTML is the app: the HTML shell with its bundled script inlined, so the document
// needs nothing but itself.
var mcpReviewAppHTML = func() string {
	if strings.Contains(strings.ToLower(mcpAppJS), "</script") {
		panic("dist/mcp_app.js contains </script and cannot be inlined")
	}
	return strings.Replace(mcpAppShell, "/*MCP_APP_SCRIPT*/", mcpAppJS, 1)
}()

// mcpUIToolMeta is the _meta a tool with the review app carries in tools/list.
func mcpUIToolMeta() map[string]any {
	return map[string]any{"ui": map[string]any{"resourceUri": mcpReviewAppURI, "visibility": []string{"model", "app"}}}
}

// mcpUIResourceMeta declares what the app needs from its sandbox: no domains at all (it talks
// only to its host over postMessage) and no device permissions.
func mcpUIResourceMeta() map[string]any {
	none := []string{}
	return map[string]any{"ui": map[string]any{
		"csp":           map[string][]string{"connectDomains": none, "resourceDomains": none, "frameDomains": none, "baseUriDomains": none},
		"permissions":   map[string]any{},
		"prefersBorder": true,
	}}
}

func mcpResources() []map[string]any {
	return []map[string]any{{
		"uri":         mcpReviewAppURI,
		"name":        "review",
		"title":       "Intelligence review card",
		"description": "Inline card for a workflow proposal or a run's waiting ask: details, live status, the prefilled suggestion and an Open in Intelligence button. Read-only; approval and answers stay in the signed-in browser.",
		"mimeType":    mcpAppMimeType,
		"_meta":       mcpUIResourceMeta(),
	}}
}

// mcpResourceCall answers resources/list, resources/templates/list and resources/read.
func mcpResourceCall(w http.ResponseWriter, id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "resources/list":
		mcpResult(w, id, map[string]any{"resources": mcpResources()})
	case "resources/templates/list":
		mcpResult(w, id, map[string]any{"resourceTemplates": []any{}})
	case "resources/read":
		var p struct {
			URI string `json:"uri"`
		}
		if json.Unmarshal(params, &p) != nil || p.URI == "" {
			mcpError(w, id, -32602, "uri required")
			return
		}
		if p.URI != mcpReviewAppURI {
			writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": mcpResourceNotFound, "message": "resource not found", "data": map[string]string{"uri": p.URI}}})
			return
		}
		mcpResult(w, id, map[string]any{"contents": []any{map[string]any{
			"uri": mcpReviewAppURI, "mimeType": mcpAppMimeType, "text": mcpReviewAppHTML, "_meta": mcpUIResourceMeta(),
		}}})
	}
}

// mcpPrefillResult is workflow_prefill's result with the browser page where the human reviews it,
// which the review app opens.
type mcpPrefillResult struct {
	workflow.PrefillResult
	ReviewURL string `json:"reviewURL"`
}

func (a *app) withReviewURL(r *http.Request, res workflow.PrefillResult) mcpPrefillResult {
	out := mcpPrefillResult{PrefillResult: res}
	switch {
	case res.Target == "proposal" && res.ProposalID != "":
		out.ReviewURL = a.proposalURL(r, res.ProposalID)
	case res.RunID != "":
		out.ReviewURL = requestOrigin(a.cfg, r) + "/workflow-runs/" + res.RunID
	}
	return out
}
