package grimm

import (
	"encoding/json"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestGrimmWorkflowRequestSecretSlots(t *testing.T) {
	t.Parallel()
	r, _, _, sid := hostRig(t)
	ctx := t.Context()

	propID, _, _, err := requestCard(t, r, sid, Call{
		Text: "Sync billing invoices",
		SecretSlots: []workflow.SecretRequest{
			{Name: "Stripe API key", Purpose: "Read invoices", Username: "acct_demo"},
			{Name: "Deploy key", Purpose: "Push to mirror", Multiline: true},
		},
	})
	if err != nil {
		t.Fatalf("requestCard with SecretSlots: %v", err)
	}

	var rawSlots []byte
	if err := r.d.Owner.QueryRow(ctx, `SELECT secret_slots FROM grimm_workflow_run_status WHERE proposal_id = $1`, propID).Scan(&rawSlots); err != nil {
		t.Fatalf("query grimm_workflow_run_status.secret_slots: %v", err)
	}
	var got []workflow.SecretRequest
	if err := json.Unmarshal(rawSlots, &got); err != nil {
		t.Fatalf("unmarshal secret_slots: %v", err)
	}
	if len(got) != 2 || got[0].Name != "Stripe API key" || got[0].Username != "acct_demo" || got[1].Name != "Deploy key" || !got[1].Multiline {
		t.Fatalf("unexpected secret_slots = %+v", got)
	}

	// The session's items carry the same slot metadata (never values), so the Grimm card can show
	// a field for each slot.
	var itemSlots []byte
	if err := r.d.Owner.QueryRow(ctx, `SELECT secret_slots FROM grimm_session_workflow_items WHERE proposal_id = $1`, propID).Scan(&itemSlots); err != nil {
		t.Fatalf("query grimm_session_workflow_items.secret_slots: %v", err)
	}
	var items []workflow.SecretRequest
	if err := json.Unmarshal(itemSlots, &items); err != nil {
		t.Fatalf("unmarshal item secret_slots: %v", err)
	}
	if len(items) != 2 || items[0].Purpose != "Read invoices" || items[0].Username != "acct_demo" || !items[1].Multiline || items[1].Name != "Deploy key" {
		t.Fatalf("grimm_session_workflow_items.secret_slots = %+v", items)
	}
}
