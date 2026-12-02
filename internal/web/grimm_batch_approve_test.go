package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestGrimmBatchApproveBarJS(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm_runs_attach.test.ts", "batch approve")
}

type batchResult struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

func batchApprove(t *testing.T, h http.Handler, ids []string, header map[string]string) (int, []batchResult, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"ids": ids})
	rec := call(t, h, http.MethodPost, "/api/workflow-proposals/approve-batch", string(body), header)
	var out struct {
		Results []batchResult `json:"results"`
	}
	if rec.Code == http.StatusOK {
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
	}
	return rec.Code, out.Results, rec.Body.String()
}

// The batch approve route approves several pending proposals for a signed-in human in one call,
// one transaction each, upstream proposals before their dependents. It refuses host keys, MCP
// tokens and cross-site or non-JSON requests, as the single approve does, and leaves proposals
// with declared secret slots for individual review.
func TestBatchApproveProposals(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	ctx := t.Context()
	_ = sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	def := workflow.Starting
	def.Host = "host-1"
	def.Trigger = workflow.TriggerTask
	def.Project.Mode = workflow.ProjectFixed
	def.Project.Directory = "/w/app"
	def.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do work", Instructions: "Work."}}
	wfID := createWorkflow(t, h, def)

	propA := proposeRun(t, h, key, wfID, "Upstream A")
	propB := proposeRun(t, h, key, wfID, "Dependent B", propA)
	propC := proposeRun(t, h, key, wfID, "Independent C")
	propDone := proposeRun(t, h, key, wfID, "Already approved")
	propExpired := proposeRun(t, h, key, wfID, "Expired one")
	secBody, _ := json.Marshal(map[string]any{
		"operation": "run", "workflowId": wfID, "input": "Needs a key", "summary": "Needs a key",
		"secretSlots": []map[string]any{{"name": "API key", "purpose": "Read invoices"}},
	})
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(secBody), map[string]string{"Authorization": "Bearer " + key})
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose with secret slot: %d %s", rec.Code, rec.Body)
	}
	var sec struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &sec)
	propSecret := sec.ID
	missing := "00000000-0000-4000-8000-000000000000"

	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+propDone+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve one: %d %s", rec.Code, rec.Body)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_proposals SET expires_at = now() - interval '1 hour' WHERE id = $1`, propExpired); err != nil {
		t.Fatal(err)
	}

	// Attach the proposals to a Grimm session, so each change wakes its stream, and the session's
	// items say which proposal declares secret slots.
	var acct int64
	_ = d.Owner.QueryRow(ctx, `SELECT account_id FROM workflow_proposals WHERE id = $1`, propA).Scan(&acct)
	var sess string
	if err := d.Owner.QueryRow(ctx, `INSERT INTO grimm_sessions (account_id, host, repo, title, branch) VALUES ($1, 'host-1', '/w/app', 'Batch', 'g-batch') RETURNING id::text`, acct).Scan(&sess); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{propA, propB, propC, propSecret} {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO grimm_workflow_attachments (session_id, account_id, proposal_id, attached_by) VALUES ($1, $2, $3, 'grimm')`, sess, acct, id); err != nil {
			t.Fatal(err)
		}
	}
	rows := graphRows(t, h, `SELECT item_key, secret_slot_count, secret_slots FROM grimm_session_workflow_items WHERE session_id = '`+sess+`'`)
	slots := map[string]float64{}
	slotMeta := map[string]any{}
	for _, r := range rows {
		n, _ := r["secret_slot_count"].(float64)
		slots[r["item_key"].(string)] = n
		slotMeta[r["item_key"].(string)] = r["secret_slots"]
	}
	if slots[propSecret] != 1 || slots[propA] != 0 || len(slots) != 4 {
		t.Fatalf("secret_slot_count = %v, want 1 for %s and 0 for the rest", slots, propSecret)
	}
	if got, _ := json.Marshal(slotMeta[propSecret]); string(got) != `[{"name":"API key","purpose":"Read invoices"}]` {
		t.Fatalf("secret_slots for %s = %s", propSecret, got)
	}
	if got, _ := json.Marshal(slotMeta[propA]); string(got) != `[]` {
		t.Fatalf("secret_slots for a proposal without slots = %s, want []", got)
	}

	// Only a signed-in browser's same-origin JSON request may approve; none of these approves anything.
	body, _ := json.Marshal(map[string]any{"ids": []string{propA}})
	_, mcpToken := mintMCP(t, h)
	for name, tc := range map[string]struct {
		h      http.Handler
		header map[string]string
		want   int
	}{
		"host key":   {anon(h), map[string]string{"Authorization": "Bearer " + key}, http.StatusUnauthorized},
		"MCP token":  {anon(h), map[string]string{"Authorization": "Bearer " + mcpToken}, http.StatusUnauthorized},
		"cross-site": {h, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		"not JSON":   {h, map[string]string{"Sec-Fetch-Site": "same-origin", "Content-Type": "text/plain"}, http.StatusUnsupportedMediaType},
	} {
		if rec := call(t, tc.h, http.MethodPost, "/api/workflow-proposals/approve-batch", string(body), tc.header); rec.Code != tc.want {
			t.Fatalf("%s: %d %s, want %d", name, rec.Code, rec.Body, tc.want)
		}
	}

	// Bad requests are refused whole.
	eleven := make([]string, 11)
	for i := range eleven {
		eleven[i] = strings.Replace(missing, "0000-4000", "0000-400"+string(rune('a'+i%6)), 1)
	}
	for name, ids := range map[string][]string{
		"empty":     {},
		"too many":  eleven,
		"not a id":  {"nope"},
		"duplicate": {propA, propA},
	} {
		if code, _, b := batchApprove(t, h, ids, sameOriginFetch); code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s, want 400", name, code, b)
		}
	}
	var pending int
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_proposals WHERE id = ANY($1) AND status = 'pending'`, []string{propA, propB, propC}).Scan(&pending)
	if pending != 3 {
		t.Fatalf("refused requests approved something: %d of 3 still pending", pending)
	}

	conn, err := d.Owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN fleet"); err != nil {
		t.Fatal(err)
	}

	code, results, raw := batchApprove(t, h, []string{propB, propDone, propSecret, missing, propExpired, propC, propA}, sameOriginFetch)
	if code != http.StatusOK {
		t.Fatalf("batch: %d %s", code, raw)
	}
	byID := map[string]batchResult{}
	order := map[string]int{}
	for i, r := range results {
		byID[r.ID] = r
		order[r.ID] = i
	}
	if len(results) != 7 {
		t.Fatalf("results = %+v, want 7", results)
	}
	for id, want := range map[string]string{
		propA: "approved", propB: "approved", propC: "approved",
		propDone: "conflict", propExpired: "conflict", propSecret: "needs_individual", missing: "not_found",
	} {
		if byID[id].Status != want {
			t.Fatalf("%s = %+v, want %s; all %s", id, byID[id], want, raw)
		}
	}
	if !strings.Contains(byID[propDone].Message, "applied") || !strings.Contains(byID[propExpired].Message, "expired") {
		t.Fatalf("conflict messages: %+v %+v", byID[propDone], byID[propExpired])
	}
	if order[propA] > order[propB] {
		t.Fatalf("dependent B approved before upstream A: %s", raw)
	}

	statuses := map[string]string{}
	r2, _ := d.Owner.Query(ctx, `SELECT id::text, status FROM workflow_proposals WHERE id = ANY($1)`, []string{propA, propB, propC, propSecret, propExpired})
	for r2.Next() {
		var id, st string
		_ = r2.Scan(&id, &st)
		statuses[id] = st
	}
	r2.Close()
	if statuses[propA] != "applied" || statuses[propB] != "applied" || statuses[propC] != "applied" || statuses[propSecret] != "pending" || statuses[propExpired] != "expired" {
		t.Fatalf("statuses = %v", statuses)
	}
	// B waits on A's run, not on the proposal.
	var linked int
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_dependencies dep
		JOIN workflow_proposals b ON b.started_run_id = dep.run_id
		JOIN workflow_proposals a ON a.started_run_id = dep.depends_on_run_id
		WHERE b.id = $1 AND a.id = $2`, propB, propA).Scan(&linked)
	if linked != 1 {
		t.Fatalf("B's run does not wait on A's run (%d links)", linked)
	}

	// Each approval woke the Grimm session's stream.
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		n, err := conn.Conn().WaitForNotification(wait)
		if err != nil {
			t.Fatalf("no grimm notification for session %s: %v", sess, err)
		}
		if n.Payload == fleet.GrimmTopic(sess) {
			break
		}
	}
}
