package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestStandingInputAppliedToNewRuns verifies:
// (a) an approved, unexpired, in-scope standing input is recorded as the run's first input event
//
//	before its first step, attributed to the standing input's id;
//
// (b) expired, out-of-scope, unapproved, and withdrawn standing inputs are not applied (and nothing
//
//	is deleted);
//
// (c) PreApproves treats an applied standing pre-approval like a run input, refusing asks without
//
//	--blocked-by.
func TestStandingInputAppliedToNewRuns(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	wf1 := fixedWorkflow(t, h)
	d2 := workflow.Starting
	d2.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/other"}
	wf2 := createWorkflow(t, h, d2)

	// Create an approved standing input scoped to wf1 + /w/app with pre-approval language.
	const standingText = "Don't ask me for anything you don't strictly need; proceed with routine updates."
	rec := call(t, h, http.MethodPost, "/api/workflow-standing-inputs",
		`{"text":`+jsonQuote(standingText)+`,"expires":"24h","workflowId":"`+wf1+`","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create standing input = %d %s", rec.Code, rec.Body)
	}
	var created struct {
		ID       string `json:"id"`
		Approved bool   `json:"approved"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == "" || !created.Approved {
		t.Fatalf("unexpected create response: %s (%v)", rec.Body, err)
	}

	// Create an out-of-scope standing input (for wf2).
	recOut := call(t, h, http.MethodPost, "/api/workflow-standing-inputs",
		`{"text":"Only for wf2","expires":"24h","workflowId":"`+wf2+`"}`, sameOriginFetch)
	if recOut.Code != http.StatusCreated {
		t.Fatalf("create out-of-scope standing input = %d %s", recOut.Code, recOut.Body)
	}

	// Create an expired standing input directly in DB so we don't wait for time to pass.
	ts := h.(*testServer)
	var expiredID string
	if err := ts.d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_standing_inputs
		(account_id, text, scope, created_at, expires_at, created_by, approved, approved_at, approved_by)
		VALUES ((SELECT id FROM accounts LIMIT 1), 'Expired guidance', '{}'::jsonb, now() - interval '2 hours', now() - interval '1 hour', 'account:alice', true, now() - interval '2 hours', 'account:alice')
		RETURNING id::text`).Scan(&expiredID); err != nil {
		t.Fatal(err)
	}

	// Create an unapproved standing input via host key.
	recPending := call(t, h, http.MethodPost, "/api/workflow-standing-inputs",
		`{"text":"Unapproved host guidance","expires":"24h"}`,
		map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json"})
	if recPending.Code != http.StatusCreated {
		t.Fatalf("host propose standing input = %d %s", recPending.Code, recPending.Body)
	}
	var pending struct {
		ID       string `json:"id"`
		Approved bool   `json:"approved"`
	}
	if err := json.Unmarshal(recPending.Body.Bytes(), &pending); err != nil || pending.ID == "" || pending.Approved {
		t.Fatalf("host proposal should be unapproved: %s (%v)", recPending.Body, err)
	}

	// (a) Start a run in wf1 (/w/app): it must receive the approved in-scope standing input as its
	// first input event before its first step, and none of the expired/out-of-scope/unapproved ones.
	run1 := startRun(t, h, wf1, "Deploy the warehouse fix")
	succeed(t, host, host.command(), `{"workspaceId":"w-run1","agentId":"orch-1"}`)
	// The queued standing input is delivered as a send_message once the orchestrator starts.
	deliveryCmd := host.command()
	if !strings.Contains(string(deliveryCmd.Args), standingText) {
		t.Fatalf("standing input was not delivered to orchestrator: %+v", deliveryCmd)
	}
	succeed(t, host, deliveryCmd, `{}`)

	code, res := sqlPost(t, h, q(`SELECT kind, step, text, coalesce(standing_input_id::text, '') FROM workflow_run_events WHERE run_id=`+sqlString(run1)+` AND kind='input' ORDER BY id`))
	if code != http.StatusOK || len(res.Rows) != 1 {
		t.Fatalf("run1 input events = %d %+v, want 1", code, res)
	}
	if res.Rows[0][1] != nil {
		t.Errorf("standing input event step = %v, want nil (before first step)", res.Rows[0][1])
	}
	if res.Rows[0][2] != standingText {
		t.Errorf("standing input event text = %q, want %q", res.Rows[0][2], standingText)
	}
	if res.Rows[0][3] != created.ID {
		t.Errorf("standing input event standing_input_id = %q, want %q", res.Rows[0][3], created.ID)
	}

	// (c) PreApproves treats the applied standing pre-approval like a run input: ask without
	// --blocked-by is refused, and ask with --blocked-by money succeeds.
	if moveCode, msg := move(t, h, key, run1, map[string]string{"move": "ask", "note": "Should I run the routine update?"}); moveCode != http.StatusBadRequest {
		t.Fatalf("ask without --blocked-by under standing pre-approval = %d %s, want 400", moveCode, msg)
	}
	if moveCode, msg := move(t, h, key, run1, map[string]string{"move": "ask", "note": "Spend $50 on extra compute?", "blockedBy": "money"}); moveCode != http.StatusOK {
		t.Fatalf("ask with --blocked-by money = %d %s, want 200", moveCode, msg)
	}

	// (b) Withdraw the standing input and start another run in wf1: it must NOT apply, and the
	// withdrawn row must remain in workflow_standing_inputs.
	if recW := call(t, h, http.MethodPost, "/api/workflow-standing-inputs/"+created.ID+"/withdraw", `{"reason":"sprint ended"}`, sameOriginFetch); recW.Code != http.StatusOK {
		t.Fatalf("withdraw = %d %s", recW.Code, recW.Body)
	}
	run2 := startRun(t, h, wf1, "Second task after withdraw")
	succeed(t, host, host.command(), `{"workspaceId":"w-run2","agentId":"orch-2"}`)
	code, res = sqlPost(t, h, q(`SELECT id FROM workflow_run_events WHERE run_id=`+sqlString(run2)+` AND kind='input'`))
	if code != http.StatusOK || len(res.Rows) != 0 {
		t.Fatalf("run2 after withdraw got input events: %d %+v", code, res)
	}
	code, res = sqlPost(t, h, q(`SELECT id::text, approved, withdrawn_at IS NOT NULL FROM workflow_standing_inputs WHERE id=`+sqlString(created.ID)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][2] != true {
		t.Fatalf("withdrawn standing input was deleted or missing withdrawn_at: %d %+v", code, res)
	}
}

// TestStandingInputCLIApproveAndUI verifies host CLI proposal, browser approval,
// and visibility on Needs you and the run page.
func TestStandingInputCLIApproveAndUI(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)

	srv := httptest.NewServer(h)
	defer srv.Close()

	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"HOST_SERVER":    srv.URL,
		"HOST_KEY_FILE":  keyFile,
		"PASEO_AGENT_ID": "helper-agent",
	}
	var out, errBuf bytes.Buffer
	exit := cli.CLI(t.Context(),
		[]string{"input", "--standing", "--expires", time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339), "--workflow", wf, "--repo", "/w/app", "--text", "Zach pre-approves routine staging updates today."},
		func(k string) string { return env[k] },
		strings.NewReader(""), &out, &errBuf, srv.Client())
	if exit != 0 {
		t.Fatalf("CLI standing input exit=%d stdout=%q stderr=%q", exit, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "/workflows") {
		t.Errorf("CLI output lacks approval URL: %q", out.String())
	}

	// Read the proposed standing input id via SQL.
	code, res := sqlPost(t, h, q(`SELECT id::text, approved, created_by FROM workflow_standing_inputs ORDER BY created_at DESC LIMIT 1`))
	if code != http.StatusOK || len(res.Rows) != 1 {
		t.Fatalf("query standing input = %d %+v", code, res)
	}
	siID := res.Rows[0][0].(string)
	if res.Rows[0][1] != false {
		t.Fatalf("CLI standing input should start unapproved: %+v", res.Rows[0])
	}

	// Host key (without browser session cookie) cannot approve its own standing input.
	req := httptest.NewRequest(http.MethodPost, "/api/workflow-standing-inputs/"+siID+"/approve", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	recHostApprove := httptest.NewRecorder()
	h.ServeHTTP(recHostApprove, req)
	if recHostApprove.Code != http.StatusUnauthorized {
		t.Fatalf("host key approve = %d %s, want 401", recHostApprove.Code, recHostApprove.Body)
	}

	// Pending standing input shows in Needs you on /workflows.
	page := get(t, h, "/workflows", nil).Body.String()
	if !strings.Contains(page, "Zach pre-approves routine staging updates today.") || !strings.Contains(page, `data-approve-standing="`+siID+`"`) {
		t.Errorf("pending standing input missing from /workflows Needs you")
	}

	// Approve in browser.
	if rec := call(t, h, http.MethodPost, "/api/workflow-standing-inputs/"+siID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve standing input = %d %s", rec.Code, rec.Body)
	}

	// Start a run and check both Needs you and the run page show the active standing input.
	runID := startRun(t, h, wf, "Ship the patch")
	succeed(t, host, host.command(), `{"workspaceId":"w-ship","agentId":"orch-ship"}`)
	succeed(t, host, host.command(), `{}`)

	listPage := get(t, h, "/workflows", nil).Body.String()
	if !strings.Contains(listPage, "Zach pre-approves routine staging updates today.") || !strings.Contains(listPage, `data-withdraw-standing="`+siID+`"`) {
		t.Errorf("active standing input missing from /workflows Needs you")
	}

	runPage := get(t, h, "/workflow-runs/"+runID, nil).Body.String()
	if !strings.Contains(runPage, "Zach pre-approves routine staging updates today.") || !strings.Contains(runPage, "Standing input") {
		t.Errorf("active standing input missing from run page")
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
