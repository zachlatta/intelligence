package bot

import (
	"encoding/json"
	"strings"
)

// The Outliner is a separate app that keeps contracts, and serves a card where its owner decides on a
// proposal to change them. A bot's chat frames that card (README, The Outliner's proposal card).
const (
	MCPServerOutliner   = "outliner"
	OutlinerProposalURI = "ui://outliner/proposal"
)

// outlinerTool is which of the outliner server's own tools that answer a card, propose_mutation or
// review_proposals, a finished tool call was, as the agent's harness recorded it: by its name and,
// when it has one, its mcp field, which must agree. "" for any other call, so nothing a bot or
// another tool writes in the same shape makes a card.
func outlinerTool(name, status, kind, mcpServer, mcpTool string) string {
	if status != "completed" || kind == "shell" || nonMCPDetailTypes[kind] {
		return ""
	}
	for _, tool := range []string{"propose_mutation", "review_proposals"} {
		if name != "mcp__outliner__"+tool && name != "outliner."+tool { // Claude Code's and Antigravity's
			continue
		}
		if (mcpServer != "" || mcpTool != "") && (mcpServer != MCPServerOutliner || mcpTool != tool) {
			return ""
		}
		return tool
	}
	return ""
}

// outlinerTarget is all that is kept of such a call's result: the proposal's id, or that it is the
// list of those that wait. The address in the result is never read: the page's is made from the
// server's own setting (web.Config.OutlinerURL).
type outlinerTarget struct {
	ProposalID string `json:"proposalId,omitempty"`
	List       bool   `json:"list,omitempty"`
}

func outlinerCard(tool string, output json.RawMessage) (ExtractedMCPApp, bool) {
	obj, ok := parseToolOutputObject(output)
	if !ok {
		return ExtractedMCPApp{}, false
	}
	if isErr, _ := obj["isError"].(bool); isErr {
		return ExtractedMCPApp{}, false
	}
	_, _, res := extractMCPAppPayload(obj)
	card, _ := res["card"].(map[string]any)
	if uri, _ := card["resource_uri"].(string); uri != OutlinerProposalURI {
		return ExtractedMCPApp{}, false
	}
	var target outlinerTarget
	of := res
	if tool == "review_proposals" {
		var one bool
		if of, one = res["proposal"].(map[string]any); !one {
			pending, _ := res["pending"].([]any)
			target.List = len(pending) > 0 // a bot looks before it proposes: with none waiting there is nothing to show
		}
	}
	if !target.List {
		id, _ := of["id"].(string)
		target.ProposalID = strings.ToLower(id)
		if !uuidRe.MatchString(target.ProposalID) {
			return ExtractedMCPApp{}, false
		}
	}
	kept, err := json.Marshal(target)
	if err != nil {
		return ExtractedMCPApp{}, false
	}
	return ExtractedMCPApp{Server: MCPServerOutliner, ResourceURI: OutlinerProposalURI, ToolName: tool, ToolResult: kept}, true
}

// OutlinerCardPath is where the Outliner serves the card of a stored result; "" when the result
// names neither a proposal nor the list.
func OutlinerCardPath(result json.RawMessage) string {
	var target outlinerTarget
	switch {
	case json.Unmarshal(result, &target) != nil:
	case target.List && target.ProposalID == "":
		return "/proposals/card"
	case !target.List && uuidRe.MatchString(target.ProposalID):
		return "/proposals/" + target.ProposalID + "/card"
	}
	return ""
}
