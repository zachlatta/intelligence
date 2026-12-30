package web

import (
	_ "embed"
	"encoding/json"
	"html"
	"net/http"
	"strings"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// MCP Apps (the io.modelcontextprotocol/ui extension, protocol 2026-01-26): the MCP server serves
// one self-contained HTML app, the review card, as a ui:// resource, and propose_mutation,
// workflow_prefill and show_proposal name it in tools/list so an MCP Apps host renders it beside
// their results.
//
// The outer card only reads through the read-only query tool. When PUBLIC_URL is configured, the
// resource declares PUBLIC_URL's origin as its sole CSP frameDomain, and propose_mutation and
// workflow_prefill (and show_proposal, for a pending proposal shown again) return a presigned,
// proposal-scoped embedURL so the card can frame
// Intelligence's /embed/workflow-proposals/{id} panel without cookies or an embedded login.
// Without PUBLIC_URL or a frame that loads, the card falls back to opening the review page in
// the browser (ui/open-link) and keeps polling.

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
// mcpAppVisibleToolMeta marks a tool the review card calls (query, for its details and live
// status) as visible to the app as well as the model, without a card of its own: a host or proxy
// that only lets an app call tools marked for it still serves the card's reads.
func mcpAppVisibleToolMeta() map[string]any {
	return map[string]any{"ui": map[string]any{"visibility": []string{"model", "app"}}}
}

func mcpUIToolMeta() map[string]any {
	return map[string]any{"ui": map[string]any{"resourceUri": mcpReviewAppURI, "visibility": []string{"model", "app"}}}
}

// mcpReviewAppDoc returns the review card HTML, stamping data-embed-origin on <main id="app">
// when PUBLIC_URL is configured so the card knows the exact origin it may frame.
func mcpReviewAppDoc(cfg Config) string {
	origin := embedOrigin(cfg)
	if origin == "" {
		return mcpReviewAppHTML
	}
	return strings.Replace(mcpReviewAppHTML, `<main id="app"></main>`, `<main id="app" data-embed-origin="`+html.EscapeString(origin)+`"></main>`, 1)
}

// mcpUIResourceMeta declares what the app needs from its sandbox: no network or asset domains
// and no device permissions. When PUBLIC_URL is configured, its origin is the sole frameDomain
// so the card can frame Intelligence's own same-origin approval panel.
func mcpUIResourceMeta(cfg Config) map[string]any {
	none := []string{}
	frameDomains := none
	if origin := embedOrigin(cfg); origin != "" {
		frameDomains = []string{origin}
	}
	return map[string]any{"ui": map[string]any{
		"csp":           map[string][]string{"connectDomains": none, "resourceDomains": none, "frameDomains": frameDomains, "baseUriDomains": none},
		"permissions":   map[string]any{},
		"prefersBorder": true,
	}}
}

func mcpResources(cfg Config) []map[string]any {
	return []map[string]any{{
		"uri":         mcpReviewAppURI,
		"name":        "review",
		"title":       "Intelligence review card",
		"description": "Inline card for a workflow proposal, a run's waiting ask, a workflow schedule, an agent token request, a dev box rental, a standing input or run access: details, live status, the prefilled suggestion, presigned inline approval when PUBLIC_URL is configured, and an Open in Intelligence button.",
		"mimeType":    mcpAppMimeType,
		"_meta":       mcpUIResourceMeta(cfg),
	}}
}

// mcpResourceCall answers resources/list, resources/templates/list and resources/read.
func (a *app) mcpResourceCall(w http.ResponseWriter, id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "resources/list":
		mcpResult(w, id, map[string]any{"resources": mcpResources(a.cfg)})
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
			"uri": mcpReviewAppURI, "mimeType": mcpAppMimeType, "text": mcpReviewAppDoc(a.cfg), "_meta": mcpUIResourceMeta(a.cfg),
		}}})
	}
}

// mcpPrefillResult is workflow_prefill's result with the browser page where the human reviews it,
// which the review app opens, and a presigned embedURL for proposal prefills when PUBLIC_URL is set.
type mcpPrefillResult struct {
	workflow.PrefillResult
	ReviewURL string `json:"reviewURL"`
	EmbedURL  string `json:"embedURL,omitempty"`
}

func (a *app) withReviewURL(r *http.Request, accountID int64, res workflow.PrefillResult) mcpPrefillResult {
	out := mcpPrefillResult{PrefillResult: res}
	switch {
	case res.Target == "proposal" && res.ProposalID != "":
		out.ReviewURL = a.proposalURL(r, res.ProposalID)
		out.EmbedURL = a.embedProposalURL(r, accountID, res.ProposalID)
	case res.RunID != "":
		out.ReviewURL = requestOrigin(a.cfg, r) + "/workflow-runs/" + res.RunID
	}
	return out
}
