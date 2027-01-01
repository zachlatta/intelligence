package workflowsweb

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestLaunchSecretsProposalFlowAndFallback(t *testing.T) {
	t.Parallel()
	box := testSecretBox(t)
	h, d := dbServerWithSecrets(t, box)
	ctx := context.Background()

	sendReport(t, h, wfReport())
	hostKey := keyOf(t, h, "host-1")

	def := workflow.Starting
	def.Trigger = workflow.TriggerManual
	def.Host = "host-1"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do the work", Instructions: "work"}}
	wfID := createWorkflow(t, h, def)

	// 1. Agent cannot include a "value" field in secretSlots (hard agent boundary).
	badValBody := `{"operation":"run","workflowId":"` + wfID + `","input":"Run billing sync","summary":"Sync billing","secretSlots":[{"name":"Stripe API key","value":"nope-secret"}]}`
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", badValBody, map[string]string{"Authorization": "Bearer " + hostKey})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("propose with secret value = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// 2. Non-run proposals reject secretSlots.
	badOpBody, _ := json.Marshal(map[string]any{
		"operation":   "delete",
		"workflowId":  wfID,
		"baseVersion": 1,
		"summary":     "Delete wf",
		"secretSlots": []map[string]any{{"name": "API key"}},
	})
	rec = call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(badOpBody), map[string]string{"Authorization": "Bearer " + hostKey})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("delete proposal with secretSlots = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// 3. Propose a run with two declared slots (one single-line, one multiline).
	propBody, _ := json.Marshal(map[string]any{
		"operation":  "run",
		"workflowId": wfID,
		"input":      "Run billing sync for demo-input-marker",
		"summary":    "Sync billing for demo-summary-marker",
		"secretSlots": []map[string]any{
			{"name": "Stripe API key", "purpose": "Read billing invoices", "username": "acct_demo"},
			{"name": "Deploy key", "purpose": "Push to mirror", "multiline": true},
		},
	})
	rec = call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(propBody), map[string]string{"Authorization": "Bearer " + hostKey})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflow-proposals = %d %s", rec.Code, rec.Body.String())
	}
	var propRes struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &propRes); err != nil {
		t.Fatal(err)
	}

	// 4. Proposal review page renders both declared slots and "+ Add secret".
	page := call(t, h, http.MethodGet, "/workflow-proposals/"+propRes.ID, "", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("GET proposal page = %d %s", page.Code, page.Body.String())
	}
	for _, want := range []string{"Stripe API key", "Read billing invoices", "acct_demo", "Deploy key", "Push to mirror", "+ Add secret", "secret-box"} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("proposal page missing %q", want)
		}
	}

	// 5. Rejecting a proposal with secrets attached is refused (400).
	rec = call(t, h, http.MethodPost, "/api/workflow-proposals/"+propRes.ID+"/reject",
		`{"reason":"no","secrets":[{"name":"Stripe API key","value":"secret-val-1"}]}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("reject with secrets = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// 6. Leak guard rejects a secret value that appears in input or summary (and leaves proposal pending).
	rec = call(t, h, http.MethodPost, "/api/workflow-proposals/"+propRes.ID+"/approve",
		`{"secrets":[{"name":"Stripe API key","value":"demo-input-marker"}]}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("approve with leaked input value = %d %s, want 400", rec.Code, rec.Body.String())
	}
	rec = call(t, h, http.MethodPost, "/api/workflow-proposals/"+propRes.ID+"/approve",
		`{"secrets":[{"name":"Stripe API key","value":"demo-summary-marker"}]}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("approve with leaked summary value = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// 7. Approve filling one declared slot ("Stripe API key") + one ad-hoc secret ("Extra token"),
	// leaving "Deploy key" blank.
	stripeVal := "synthetic-stripe-token-98765"
	extraVal := "synthetic-extra-token-54321"
	approveBody, _ := json.Marshal(map[string]any{
		"secrets": []map[string]any{
			{"name": "Stripe API key", "value": stripeVal},
			{"name": "Extra token", "value": extraVal},
		},
	})
	rec = call(t, h, http.MethodPost, "/api/workflow-proposals/"+propRes.ID+"/approve", string(approveBody), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve with launch secrets = %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("approve Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}

	var runID string
	if err := d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, propRes.ID).Scan(&runID); err != nil || runID == "" {
		t.Fatalf("started_run_id = %q, err = %v", runID, err)
	}

	// 8. Verify DB rows: 3 launch secrets, ask_event_id IS NULL, zero plaintext anywhere.
	type secRow struct {
		name, source, status string
		askNil, ctNil        bool
	}
	rows, err := d.Owner.Query(ctx, `SELECT name, source, status, ask_event_id IS NULL, ciphertext IS NULL
		FROM workflow_run_secrets WHERE run_id = $1 ORDER BY position`, runID)
	if err != nil {
		t.Fatal(err)
	}
	var gotRows []secRow
	for rows.Next() {
		var r secRow
		if err := rows.Scan(&r.name, &r.source, &r.status, &r.askNil, &r.ctNil); err != nil {
			t.Fatal(err)
		}
		gotRows = append(gotRows, r)
	}
	rows.Close()
	if len(gotRows) != 3 {
		t.Fatalf("launch secret rows = %+v, want 3", gotRows)
	}
	if gotRows[0] != (secRow{"Stripe API key", "launch", "stored", true, false}) ||
		gotRows[1] != (secRow{"Deploy key", "launch", "dismissed", true, true}) ||
		gotRows[2] != (secRow{"Extra token", "launch", "stored", true, false}) {
		t.Fatalf("unexpected launch secret rows: %+v", gotRows)
	}

	// Check zero plaintext in DB tables (events, commands, secrets, proposals).
	for _, secretVal := range []string{stripeVal, extraVal} {
		for tbl, q := range map[string]string{
			"workflow_run_events":  `SELECT count(*) FROM workflow_run_events WHERE text LIKE '%' || $1 || '%'`,
			"commands":             `SELECT count(*) FROM commands WHERE args::text LIKE '%' || $1 || '%'`,
			"workflow_proposals":   `SELECT count(*) FROM workflow_proposals WHERE (summary, input, secret_slots)::text LIKE '%' || $1 || '%'`,
			"workflow_run_secrets": `SELECT count(*) FROM workflow_run_secrets s WHERE (s.name, s.purpose, s.username, s.status, s.stored_by, s.purge_reason)::text LIKE '%' || $1 || '%' OR position(convert_to($1, 'UTF8') IN coalesce(s.ciphertext, '')) > 0`,
		} {
			var n int
			if err := d.Owner.QueryRow(ctx, q, secretVal).Scan(&n); err != nil || n != 0 {
				t.Fatalf("plaintext secret leaked in %s: n=%d err=%v", tbl, n, err)
			}
		}
	}

	// 9. Verify orchestrator prompt in commands has fetch commands for stored secrets and fallback note for Deploy key.
	var cmdArgs string
	if err := d.Owner.QueryRow(ctx, `SELECT args::text FROM commands WHERE kind = 'create_workspace' ORDER BY created_at DESC LIMIT 1`).Scan(&cmdArgs); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Secrets attached at launch",
		"STRIPE_API_KEY='Stripe API key'",
		"EXTRA_TOKEN='Extra token'",
		`Not available at launch (skipped): \"Deploy key\"`,
	} {
		if !strings.Contains(cmdArgs, want) {
			t.Errorf("orchestrator command args missing %q:\n%s", want, cmdArgs)
		}
	}

	// 10. Mark run running and test FetchSecret: stored works, unfilled returns 409, wrong host returns 404.
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-1', workspace_id = 'ws-1' WHERE id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	code, val, msg := fetchSecretAs(t, h, hostKey, runID, "Stripe API key")
	if code != http.StatusOK || val != stripeVal {
		t.Fatalf("fetch Stripe API key = %d %q %q", code, val, msg)
	}
	code, val, msg = fetchSecretAs(t, h, hostKey, runID, "Extra token")
	if code != http.StatusOK || val != extraVal {
		t.Fatalf("fetch Extra token = %d %q %q", code, val, msg)
	}
	code, _, msg = fetchSecretAs(t, h, hostKey, runID, "Deploy key")
	if code != http.StatusConflict || !strings.Contains(msg, "not provided at launch") {
		t.Fatalf("fetch unfilled Deploy key = %d %q, want 409 mentioning not provided at launch", code, msg)
	}
	// Wrong host is refused with 404.
	otherKey := keyOf(t, h, "host-2")
	code, _, _ = fetchSecretAs(t, h, otherKey, runID, "Stripe API key")
	if code != http.StatusNotFound {
		t.Fatalf("fetch from wrong host = %d, want 404", code)
	}

	// 11. In-run ask fallback for unfilled Deploy key succeeds and supersedes dismissed launch row.
	code, msg = moveAny(t, h, hostKey, runID, map[string]any{
		"move": "ask",
		"note": "Need deploy key now",
		"secrets": []map[string]any{
			{"name": "Deploy key", "purpose": "Push to mirror", "multiline": true},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("ask move for Deploy key = %d %s", code, msg)
	}
	var askSecretID string
	if err := d.Owner.QueryRow(ctx, `SELECT id::text FROM workflow_run_secrets WHERE run_id = $1 AND source = 'ask' AND name = 'Deploy key'`, runID).Scan(&askSecretID); err != nil {
		t.Fatal(err)
	}
	deployVal := "-----BEGIN DEMO KEY-----\nabc123\n-----END DEMO KEY-----"
	subBody, _ := json.Marshal(map[string]any{
		"secrets": []map[string]any{{"id": askSecretID, "value": deployVal}},
	})
	rec = call(t, h, http.MethodPost, "/api/workflow-runs/"+runID+"/secrets", string(subBody), nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("submit in-run Deploy key = %d %s", rec.Code, rec.Body.String())
	}
	code, val, msg = fetchSecretAs(t, h, hostKey, runID, "Deploy key")
	if code != http.StatusOK || val != deployVal {
		t.Fatalf("fetch Deploy key after in-run ask = %d %q %q", code, val, msg)
	}

	// 12. Audit: run.secret_fetched has 3 rows, secret_stored and secret_fetched events exist.
	var fetchCount int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM audit WHERE action = 'run.secret_fetched' AND run_id = $1`, runID).Scan(&fetchCount); err != nil || fetchCount != 3 {
		t.Fatalf("fetch audit count = %d, err = %v; want 3", fetchCount, err)
	}

	// 13. Run ends -> trigger wipes all stored launch and ask secrets.
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND ciphertext IS NOT NULL`, runID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("ciphertext remaining after run_ended = %d, err = %v", remaining, err)
	}
}

func TestLaunchSecretsDirectStartProjectFinderIsolationAndNonInheritance(t *testing.T) {
	t.Parallel()
	box := testSecretBox(t)
	h, d := dbServerWithSecrets(t, box)
	ctx := context.Background()

	sendReport(t, h, wfReport())
	hostKey := keyOf(t, h, "host-1")

	// Match-mode workflow so project finder runs before orchestrator.
	def := workflow.Starting
	def.Trigger = workflow.TriggerTask
	def.Host = "host-1"
	def.Project = workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Model: "claude-sonnet-4-6", Instructions: "Find project"}
	def.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do", Instructions: "work"}}
	wfID := createWorkflow(t, h, def)

	// /workflows and /workflows/{id} render "+ Add secret" controls.
	for _, path := range []string{"/workflows", "/workflows/" + wfID} {
		page := call(t, h, http.MethodGet, path, "", nil)
		if page.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, page.Code, page.Body.String())
		}
		if !strings.Contains(page.Body.String(), "+ Add secret") {
			t.Errorf("%s missing + Add secret control", path)
		}
	}

	// Start directly with a launch secret.
	secretVal := "synthetic-direct-secret-11111"
	startBody, _ := json.Marshal(map[string]any{
		"workflowId": wfID,
		"input":      "Deploy billing worker",
		"secrets":    []map[string]any{{"name": "Deploy token", "value": secretVal}},
	})
	rec := call(t, h, http.MethodPost, "/api/workflow-runs", string(startBody), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflow-runs with secrets = %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("startRun Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	var startRes struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &startRes)
	runA := startRes.ID

	// Project finder command must NOT contain secret value OR secret fetch instructions.
	var finderArgs string
	if err := d.Owner.QueryRow(ctx, `SELECT args::text FROM commands WHERE kind = 'create_agent' ORDER BY created_at DESC LIMIT 1`).Scan(&finderArgs); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(finderArgs, secretVal) || strings.Contains(finderArgs, "Secrets attached at launch") || strings.Contains(finderArgs, "Deploy token") {
		t.Fatalf("project finder prompt leaked secret info:\n%s", finderArgs)
	}

	// Start dependent run B (--after runA) without its own secrets.
	depBody, _ := json.Marshal(map[string]any{
		"workflowId": wfID,
		"input":      "Follow-up verification",
		"dependsOn":  []string{runA},
	})
	rec = call(t, h, http.MethodPost, "/api/workflow-runs", string(depBody), nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST dependent run = %d %s", rec.Code, rec.Body.String())
	}
	var depRes struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &depRes)
	runB := depRes.ID

	// Project finder selects /w/app -> orchestrator starts and gets the launch secret fetch line.
	code, msg := moveAny(t, h, hostKey, runA, map[string]any{"move": "project", "directory": "/w/app"})
	if code != http.StatusOK {
		t.Fatalf("project move = %d %s", code, msg)
	}
	var orchArgs string
	if err := d.Owner.QueryRow(ctx, `SELECT args::text FROM commands WHERE kind = 'create_workspace' ORDER BY created_at DESC LIMIT 1`).Scan(&orchArgs); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(orchArgs, "DEPLOY_TOKEN='Deploy token'") || strings.Contains(orchArgs, secretVal) {
		t.Fatalf("orchestrator args unexpected:\n%s", orchArgs)
	}

	// Dependent run B must have 0 secrets (never inherits from runA).
	var depSecrets int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1`, runB).Scan(&depSecrets); err != nil || depSecrets != 0 {
		t.Fatalf("dependent runB secret count = %d, err = %v; want 0", depSecrets, err)
	}

	// Fail runA -> launch secret purged -> RetryRun -> retried run must have 0 secrets.
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'failed', finished_at = now() WHERE id = $1`, runA); err != nil {
		t.Fatal(err)
	}
	rec = call(t, h, http.MethodPost, "/api/workflow-runs/"+runA+"/retry", `{}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("retry runA = %d %s", rec.Code, rec.Body.String())
	}
	var retryRes struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &retryRes)
	var retrySecrets int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1`, retryRes.ID).Scan(&retrySecrets); err != nil || retrySecrets != 0 {
		t.Fatalf("retried run secret count = %d, err = %v; want 0", retrySecrets, err)
	}
}

func TestLaunchSecretsUnconfiguredServer(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithSecrets(t, nil)
	sendReport(t, h, wfReport())
	hostKey := keyOf(t, h, "host-1")

	def := workflow.Starting
	def.Trigger = workflow.TriggerManual
	def.Host = "host-1"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do", Instructions: "work"}}
	wfID := createWorkflow(t, h, def)

	// Direct start with secrets returns 503.
	rec := call(t, h, http.MethodPost, "/api/workflow-runs",
		`{"workflowId":"`+wfID+`","input":"Run task","secrets":[{"name":"API key","value":"secret-123456"}]}`, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("startRun with secrets when unconfigured = %d %s, want 503", rec.Code, rec.Body.String())
	}

	// Propose with a slot, then verify approve with secrets returns 503 while approve without secrets succeeds.
	propBody, _ := json.Marshal(map[string]any{
		"operation":   "run",
		"workflowId":  wfID,
		"input":       "Run task",
		"summary":     "Run task",
		"secretSlots": []map[string]any{{"name": "API key"}},
	})
	rec = call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(propBody), map[string]string{"Authorization": "Bearer " + hostKey})
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body.String())
	}
	var propRes struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &propRes)

	rec = call(t, h, http.MethodPost, "/api/workflow-proposals/"+propRes.ID+"/approve",
		`{"secrets":[{"name":"API key","value":"secret-123456"}]}`, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("approve with secrets when unconfigured = %d %s, want 503", rec.Code, rec.Body.String())
	}
	rec = call(t, h, http.MethodPost, "/api/workflow-proposals/"+propRes.ID+"/approve", `{}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve without secrets when unconfigured = %d %s, want 200", rec.Code, rec.Body.String())
	}
}
