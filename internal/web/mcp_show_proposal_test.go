package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// proposalFingerprint is everything about an account's proposals and suggested edits that
// show_proposal must leave alone: the proposal rows themselves and every prefill entry.
func proposalFingerprint(t *testing.T, h http.Handler) string {
	t.Helper()
	d := h.(*testServer).d
	var out string
	if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(json_agg(x ORDER BY x->>'kind', x->>'id'), '[]')::text FROM (
		SELECT jsonb_build_object('kind', 'proposal', 'id', p.id, 'row', to_jsonb(p)) AS x FROM workflow_proposals p
		UNION ALL
		SELECT jsonb_build_object('kind', 'prefill', 'id', f.id, 'row', to_jsonb(f)) FROM workflow_prefill_entries f
	) s`).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestMCPShowProposalReopensAPendingProposalWithAFreshSignedPanel covers asking again for a
// proposal that is still waiting: show_proposal finds it by id or prefix in this account and
// returns what propose_mutation did (id, approvalURL and a freshly presigned embedURL), so the
// MCP App card frames working Approve and Reject buttons, without creating a proposal or touching
// any suggested edits.
func TestMCPShowProposalReopensAPendingProposalWithAFreshSignedPanel(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	_, token := mintMCP(t, h)

	var proposed struct {
		ID       string `json:"id"`
		EmbedURL string `json:"embedURL"`
	}
	got := mcpOK(t, h, token, "propose_mutation", map[string]any{"operation": "run", "workflowId": wf, "input": "Ship the reopened task", "summary": "Reopened task"})
	if err := json.Unmarshal([]byte(got), &proposed); err != nil || proposed.ID == "" {
		t.Fatalf("propose: %s %v", got, err)
	}
	mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": proposed.ID, "summary": "Suggested summary", "recommend": "approve", "note": "Keep this"})
	before := proposalFingerprint(t, h)

	for _, ref := range []string{proposed.ID, proposed.ID[:8], strings.ToUpper(proposed.ID[:8])} {
		got := mcpOK(t, h, token, "show_proposal", map[string]any{"id": ref})
		var res struct {
			ID          string `json:"id"`
			Status      string `json:"status"`
			ApprovalURL string `json:"approvalURL"`
			EmbedURL    string `json:"embedURL"`
		}
		if err := json.Unmarshal([]byte(got), &res); err != nil {
			t.Fatalf("show_proposal %s: %s %v", ref, got, err)
		}
		if res.ID != proposed.ID || res.Status != "pending" || res.ApprovalURL != "https://intel.example.test/workflow-proposals/"+proposed.ID {
			t.Errorf("show_proposal %s = %s", ref, got)
		}
		if !strings.HasPrefix(res.EmbedURL, "https://intel.example.test/embed/workflow-proposals/"+proposed.ID+"?token=") {
			t.Fatalf("show_proposal %s embedURL = %q", ref, res.EmbedURL)
		}
		page := call(t, anon(h), "GET", "/embed/workflow-proposals/"+proposed.ID+"?token="+url.QueryEscape(extractEmbedToken(t, res.EmbedURL)), "", nil)
		body := page.Body.String()
		for _, want := range []string{`data-state="ready"`, "Reopened task", `id="approve-form"`, `id="reject-form"`} {
			if !strings.Contains(body, want) {
				t.Errorf("panel from show_proposal %s missing %q", ref, want)
			}
		}
	}
	if after := proposalFingerprint(t, h); after != before {
		t.Errorf("show_proposal changed proposals or suggested edits:\nbefore %s\nafter  %s", before, after)
	}

	// The unsigned link stays refused: the fix is a fresh signature, not a weaker check.
	if body := call(t, anon(h), "GET", "/embed/workflow-proposals/"+proposed.ID, "", nil).Body.String(); !strings.Contains(body, `data-state="invalid"`) {
		t.Errorf("unsigned embed link not invalid: %s", body)
	}

	// Another account's token cannot see it, let alone sign for it.
	other := otherAccountToken(t, h, "someone-else")
	mcpRefused(t, h, other, "show_proposal", map[string]any{"id": proposed.ID}, "no workflow proposal")
	mcpRefused(t, h, token, "show_proposal", map[string]any{"id": ""}, "id is required")
	mcpRefused(t, h, token, "show_proposal", map[string]any{"id": "not a uuid"}, "proposal id")

	// A proposal no longer pending shows its status, with no signed panel to act in.
	mcpOK(t, h, token, "withdraw_mutation", map[string]any{"id": proposed.ID, "reason": "Replaced"})
	got = mcpOK(t, h, token, "show_proposal", map[string]any{"id": proposed.ID})
	if strings.Contains(got, "embedURL") || !strings.Contains(got, `"status":"withdrawn"`) || !strings.Contains(got, `"approvalURL"`) {
		t.Errorf("show_proposal on a withdrawn proposal = %s", got)
	}
}

// Without PUBLIC_URL there is nothing to sign for: show_proposal returns the browser link only.
func TestMCPShowProposalWithoutPublicURLHasNoEmbedURL(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	_, token := mintMCP(t, h)
	var proposed struct{ ID string }
	if err := json.Unmarshal([]byte(mcpOK(t, h, token, "propose_mutation", map[string]any{"operation": "run", "workflowId": wf, "input": "x", "summary": "x"})), &proposed); err != nil {
		t.Fatal(err)
	}
	got := mcpOK(t, h, token, "show_proposal", map[string]any{"id": proposed.ID})
	if strings.Contains(got, "embedURL") || !strings.Contains(got, `"approvalURL"`) || !strings.Contains(got, `"status":"pending"`) {
		t.Errorf("show_proposal without PUBLIC_URL = %s", got)
	}
}

// An agent asked what needs the owner's input reads the owner-input guide (readme and
// propose_mutation_help) and the server instructions; both must send it to show_proposal for a
// pending proposal, not to a new proposal or the bare /embed link.
func TestMCPGuidesReopeningProposalsThroughShowProposal(t *testing.T) {
	t.Parallel()
	guide := ownerInputGuide("https://intel.example.test")
	for _, want := range []string{"show_proposal", "Approve and Reject", "/embed/workflow-proposals/"} {
		if !strings.Contains(guide, want) {
			t.Errorf("owner-input guide missing %q", want)
		}
	}
	if !strings.Contains(mcpInstructions, "show_proposal") {
		t.Errorf("MCP instructions do not mention show_proposal")
	}
	if !strings.Contains(mcpReadme, "`show_proposal`") {
		t.Errorf("MCP readme's inline review cards section does not name show_proposal")
	}
}
