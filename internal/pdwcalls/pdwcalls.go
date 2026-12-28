// Package pdwcalls names the PDW calls a run or a bot may make by method and path. The secret broker
// enforces them and the host's relay asks them of a bot's call before it sends it (hostclient.BotPDW);
// they are here since the broker imports hostclient.
package pdwcalls

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
)

var toolRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Tool is the tool a request on PDW's tools API names ("" for GET /api/tools); ok is false for a
// request that is not on it.
func Tool(method, path string) (tool string, ok bool) {
	if path == "/api/tools" && method == http.MethodGet {
		return "", true
	}
	tool, ok = strings.CutPrefix(path, "/api/tools/")
	if !ok || !toolRE.MatchString(tool) || method != http.MethodPost {
		return "", false
	}
	return tool, true
}

// approvalAskRE is a request for a temporary approval token: asked, read, claimed or taken back
// by whoever asked. Deciding one is PDW's reviewers' alone, on other paths.
var approvalAskRE = regexp.MustCompile(`^/api/approval-token-requests(/[A-Za-z0-9_-]{1,64}(/(claim|withdraw))?)?$`)

// BotMay is whether a bot turn may make this call: PDW's tools API with write access, and requests
// for approval tokens, so PDW binds what the bot is granted to the bot's own principal.
func BotMay(method, path string) bool {
	if (method == http.MethodGet || method == http.MethodPost) && approvalAskRE.MatchString(path) {
		return true
	}
	_, ok := Tool(method, path)
	return ok
}

// Proposals are the calls that make a mutation request in PDW, in the caller's name: these tools,
// by no other name. PDW's MCP endpoint makes them too, but does not take a pdw login.
var Proposals = []string{"/api/tools/propose_mutation", "/api/tools/onepassword_request_credential"}

// NeedsName is whether a Paseo bot makes this call in its own name or not at all: a proposal, or
// asking for, claiming or taking back an approval token. PDW could match a proposal with no
// principal to an approval token bound to none, and approve it with no person looking.
func NeedsName(method, path string) bool {
	return method == http.MethodPost && (slices.Contains(Proposals, path) || approvalAskRE.MatchString(path))
}
