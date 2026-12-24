package bot

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	exampleProposal  = "0f0f0f0f-1111-4222-8333-444444444444"
	exampleProposal2 = "0f0f0f0f-1111-4222-8333-555555555555"
	outlinerCardJSON = `"card":{"resource_uri":"ui://outliner/proposal","url":"https://elsewhere.example.net/proposals/x/card"}`
)

// outlinerItem is a tool_call transcript item as Paseo records Claude Code's call of the outliner
// server's tool, answering result.
func outlinerItem(tool, result string) map[string]any {
	return map[string]any{
		"type": "tool_call", "name": "mcp__outliner__" + tool, "status": "completed", "error": nil,
		"mcp":    map[string]any{"server": "outliner", "tool": tool},
		"detail": map[string]any{"type": "unknown", "input": map[string]any{}, "output": map[string]any{"output": json.RawMessage(result)}},
	}
}

func proposedResult(id string) string {
	return `{"id":"` + id + `","url":"https://elsewhere.example.net/proposals/x","status":"pending","operations":[{"op":"add","text":"The example gate closes at dusk"}],` + outlinerCardJSON + `}`
}

func extractItem(t *testing.T, item map[string]any) (ExtractedMCPApp, bool) {
	t.Helper()
	b, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	return ExtractMCPAppFromToolCall(b)
}

// A direct call of the outliner server's propose_mutation or review_proposals makes a card that
// keeps the proposal's id, or that it is the list, and nothing else of the result.
func TestExtractOutlinerCard(t *testing.T) {
	t.Parallel()
	with := func(item map[string]any, change func(map[string]any)) map[string]any {
		change(item)
		return item
	}
	antigravity := func(tool, output string) map[string]any {
		return map[string]any{"type": "tool_call", "name": "outliner." + tool, "status": "completed", "mcp": map[string]any{"server": "outliner", "tool": tool},
			"detail": map[string]any{"type": "unknown", "output": output}}
	}
	one := `{"proposalId":"` + exampleProposal + `"}`
	list := `{"list":true}`
	for name, c := range map[string]struct {
		item map[string]any
		want string
	}{
		"proposed":            {outlinerItem("propose_mutation", proposedResult(exampleProposal)), one},
		"proposed, upper id":  {outlinerItem("propose_mutation", proposedResult(strings.ToUpper(exampleProposal))), one},
		"proposed, no mcp":    {with(outlinerItem("propose_mutation", proposedResult(exampleProposal)), func(m map[string]any) { delete(m, "mcp") }), one},
		"proposed, as text":   {antigravity("propose_mutation", proposedResult(exampleProposal)), one},
		"one shown":           {outlinerItem("review_proposals", `{"proposal":{"id":"`+exampleProposal+`","status":"pending","summary":"Example"},`+outlinerCardJSON+`}`), one},
		"the list":            {outlinerItem("review_proposals", `{"pending":[{"id":"`+exampleProposal+`"},{"id":"`+exampleProposal2+`"}],`+outlinerCardJSON+`}`), list},
		"content of a result": {outlinerItem("propose_mutation", `{"content":[{"type":"text","text":`+jsonText(proposedResult(exampleProposal))+`}]}`), one},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ext, ok := extractItem(t, c.item)
			if !ok || ext.Server != MCPServerOutliner || ext.ResourceURI != OutlinerProposalURI || string(ext.ToolResult) != c.want {
				t.Fatalf("extracted = %+v %s, %v; want %s", ext, ext.ToolResult, ok, c.want)
			}
		})
	}
}

func jsonText(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// What another server, another tool or a bot's own command prints in the same shape makes no
// Outliner card, nor does a result with a bad id, an empty list or no card.
func TestExtractOutlinerCardRefusesForgeries(t *testing.T) {
	t.Parallel()
	good := proposedResult(exampleProposal)
	named := func(name string, mcp map[string]any, kind string) map[string]any {
		return map[string]any{"type": "tool_call", "name": name, "status": "completed", "mcp": mcp,
			"detail": map[string]any{"type": kind, "command": "pdw call outliner__propose_mutation", "output": map[string]any{"output": json.RawMessage(good)}}}
	}
	shell := func(command string) map[string]any {
		return map[string]any{"type": "tool_call", "name": "Bash", "status": "completed", "detail": map[string]any{"type": "shell", "command": command, "output": good}}
	}
	set := func(key string, v any) map[string]any {
		item := outlinerItem("propose_mutation", good)
		item[key] = v
		return item
	}
	for name, item := range map[string]map[string]any{
		"another server":           named("mcp__example__propose_mutation", map[string]any{"server": "example", "tool": "propose_mutation"}, "unknown"),
		"through pdw":              named("mcp__pdw__outliner__propose_mutation", map[string]any{"server": "pdw", "tool": "outliner__propose_mutation"}, "unknown"),
		"a server named alike":     named("mcp__outliner2__propose_mutation", map[string]any{"server": "outliner2", "tool": "propose_mutation"}, "unknown"),
		"the name of another":      named("mcp__example__propose_mutation", map[string]any{"server": "outliner", "tool": "propose_mutation"}, "unknown"),
		"the server of another":    named("mcp__outliner__propose_mutation", map[string]any{"server": "example", "tool": "propose_mutation"}, "unknown"),
		"a bare tool name":         named("propose_mutation", nil, "unknown"),
		"pdw's joined name":        named("outliner__propose_mutation", nil, "unknown"),
		"a shell by that name":     named("mcp__outliner__propose_mutation", nil, "shell"),
		"a file read":              named("mcp__outliner__propose_mutation", nil, "read"),
		"another outliner tool":    outlinerItem("get_proposal", good),
		"an app-only tool":         outlinerItem("start_proposal_review", `{"proposal":{"id":"`+exampleProposal+`"},`+outlinerCardJSON+`}`),
		"a command that prints it": shell("cat example.json"),
		"pdw call":                 shell("pdw call outliner__propose_mutation --data '{}'"),
		"a failed call":            set("status", "failed"),
		"a call still running":     set("status", "running"),
		"a call never finished":    set("status", ""),
		"a call with an error":     set("error", "refused"),
		"an error result":          outlinerItem("propose_mutation", `{"isError":true,"content":[{"type":"text","text":`+jsonText(good)+`}]}`),
		"no card":                  outlinerItem("propose_mutation", `{"id":"`+exampleProposal+`","status":"pending"}`),
		"another app's card":       outlinerItem("propose_mutation", `{"id":"`+exampleProposal+`","card":{"resource_uri":"ui://example/proposal"}}`),
		"no id":                    outlinerItem("propose_mutation", `{`+outlinerCardJSON+`}`),
		"an id that is a path":     outlinerItem("propose_mutation", proposedResult("../../evil")),
		"an id with more":          outlinerItem("propose_mutation", proposedResult(exampleProposal+"/../x")),
		"an id on two lines":       outlinerItem("propose_mutation", proposedResult(exampleProposal+`\n`)),
		"an id that is a number":   outlinerItem("propose_mutation", `{"id":7,`+outlinerCardJSON+`}`),
		"an empty list":            outlinerItem("review_proposals", `{"pending":[],`+outlinerCardJSON+`}`),
		"a list from propose":      outlinerItem("propose_mutation", `{"pending":[{"id":"`+exampleProposal+`"}],`+outlinerCardJSON+`}`),
		"one with a bad id":        outlinerItem("review_proposals", `{"proposal":{"id":"x"},"pending":[{"id":"`+exampleProposal+`"}],`+outlinerCardJSON+`}`),
		"pending is not a list":    outlinerItem("review_proposals", `{"pending":"all",`+outlinerCardJSON+`}`),
		"text, not a result":       outlinerItem("propose_mutation", jsonText("Proposed "+exampleProposal)),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if ext, ok := extractItem(t, item); ok && (ext.Server == MCPServerOutliner || ext.ResourceURI == OutlinerProposalURI) {
				t.Fatalf("extracted = %+v %s, want no Outliner card", ext, ext.ToolResult)
			}
		})
	}
}

// A turn that proposes, shows the same proposal again and lists what waits has two cards, which hold
// nothing of the proposals; they take none of the places other MCP Apps have.
func TestCaptureOutlinerCards(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	annProp, _, _, _ := f.seedPendingTargets(f.ann)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Propose the example contract", "ag-1")
	seq := 0
	add := func(item map[string]any) {
		seq++
		f.addToolCallEntry("host-1", "ag-1", seq, item)
	}
	add(outlinerItem("propose_mutation", proposedResult(exampleProposal)))
	add(outlinerItem("review_proposals", `{"proposal":{"id":"`+exampleProposal+`","summary":"PRIVATE WORDS"},`+outlinerCardJSON+`}`))
	add(outlinerItem("review_proposals", `{"pending":[{"id":"`+exampleProposal+`","summary":"PRIVATE WORDS"}],`+outlinerCardJSON+`}`))
	for i := range MaxMCPAppsPerMessage { // as many as a message may have, and more
		add(outlinerItem("propose_mutation", proposedResult(fmt.Sprintf("0f0f0f0f-1111-4222-8333-%012d", i))))
	}
	add(map[string]any{"type": "tool_call", "name": "mcp__intelligence__show_proposal", "status": "completed", "mcp": map[string]any{"server": "intelligence", "tool": "show_proposal"},
		"detail": map[string]any{"type": "unknown", "output": map[string]any{"id": annProp, "approvalURL": "https://intel.example.com/workflow-proposals/" + annProp}}})
	reply, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Here it is.")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`{"list": true}`, `{"proposalId": "` + exampleProposal + `"}`}
	for i := range MaxMCPAppsPerMessage - 2 {
		want = append(want, fmt.Sprintf(`{"proposalId": "0f0f0f0f-1111-4222-8333-%012d"}`, i))
	}
	slices.Sort(want)
	check := func(when string) {
		t.Helper()
		var kept []string
		others := 0
		for _, inv := range f.messageInvocations(reply.ID) {
			if inv.Server == MCPServerOutliner {
				kept = append(kept, string(inv.ToolResult))
			} else {
				others++
			}
		}
		slices.Sort(kept)
		if !slices.Equal(kept, want) || others != 1 {
			t.Fatalf("%s: kept %v and %d others, want %v and 1", when, kept, others, want)
		}
	}
	check("on the reply")
	// the turn's end reads its transcript again
	f.agent("ag-1", "idle", seq+1, "Here it is.")
	f.pass()
	f.clock.Add(15 * time.Second)
	f.pass()
	if turn, _ := f.turn(m.TurnID); turn.Status != TurnSucceeded {
		t.Fatalf("turn = %+v, want succeeded", turn)
	}
	check("at the turn's end")
}
