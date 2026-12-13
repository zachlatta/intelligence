package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// On 2026-12-13 an agent drafted the same ask reply on 13 waiting runs with workflow_prefill, and
// Zach had to open and send each one by hand. The bulk send posts the replies he picks, each
// through the run page's reply path, and leaves the others waiting with their drafts.
func TestBulkReplySendsTheSelectedPrefilledReplies(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	_, token := mintMCP(t, h)
	runs := make([]string, 3)
	for i, agent := range []string{"orch-1", "orch-2", "orch-3"} {
		runs[i] = askingRun(t, h, b, wf, agent)
		mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": runs[i], "input": "OK to deploy by hand."})
	}

	page := get(t, h, "/workflows", nil).Body.String()
	for _, want := range []string{"data-bulk-reply", "Review 3 prefilled replies", `data-bulk-run="` + runs[0] + `"`, "OK to deploy by hand."} {
		if !strings.Contains(page, want) {
			t.Errorf("Needs you lacks %q", want)
		}
	}

	body, _ := json.Marshal(bulkReplyRequest{Replies: []bulkReplyItem{
		{RunID: runs[0], Text: "OK to deploy by hand."},
		{RunID: runs[1], Text: "OK to deploy by hand, then check the health page."},
	}})
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/replies", string(body), sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("bulk reply = %d %s", rec.Code, rec.Body)
	}
	var res bulkReplyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || len(res.Results) != 2 {
		t.Fatalf("bulk reply results: %v %s", err, rec.Body)
	}
	for i, r := range res.Results {
		if r.RunID != runs[i] || r.Status != "sent" {
			t.Errorf("result %d = %+v", i, r)
		}
	}

	var replies int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_events WHERE kind = 'reply' AND run_id = ANY($1::uuid[])`, runs).Scan(&replies); err != nil || replies != 2 {
		t.Fatalf("reply events = %d %v, want 2", replies, err)
	}
	var second string
	if err := d.Owner.QueryRow(t.Context(), `SELECT text FROM workflow_run_events WHERE kind = 'reply' AND run_id = $1`, runs[1]).Scan(&second); err != nil || second != "OK to deploy by hand, then check the health page." {
		t.Fatalf("second reply = %q %v", second, err)
	}
	if r := readRun(t, h, runs[2]); r["status"] != workflow.Waiting {
		t.Fatalf("unselected run moved: %v", r)
	}
	var active []string
	rows, err := d.Owner.Query(t.Context(), `SELECT run_id::text FROM workflow_prefills WHERE active AND target_kind = 'ask'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		active = append(active, id)
	}
	if len(active) != 1 || active[0] != runs[2] {
		t.Fatalf("active ask prefills = %v, want only %s", active, runs[2])
	}

	// One failure does not stop the rest: a run already answered reports a conflict, and the
	// waiting one is still sent.
	body, _ = json.Marshal(bulkReplyRequest{Replies: []bulkReplyItem{
		{RunID: runs[0], Text: "again"},
		{RunID: runs[2], Text: "OK to deploy by hand."},
	}})
	rec = call(t, h, http.MethodPost, "/api/workflow-runs/replies", string(body), sameOriginFetch)
	if err := json.Unmarshal(rec.Body.Bytes(), &res); rec.Code != http.StatusOK || err != nil || len(res.Results) != 2 {
		t.Fatalf("second bulk reply = %d %s", rec.Code, rec.Body)
	}
	if res.Results[0].Status != "conflict" || res.Results[0].Message == "" || res.Results[1].Status != "sent" {
		t.Fatalf("second bulk reply results = %+v", res.Results)
	}
}

func TestBulkReplyRefusesBadRequests(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	id := "0193a5f0-0000-7000-8000-000000000001"
	for _, tc := range []struct{ name, body, want string }{
		{"empty", `{"replies":[]}`, "at least one"},
		{"bad id", `{"replies":[{"runId":"nope","text":"x"}]}`, "not a run id"},
		{"twice", `{"replies":[{"runId":"` + id + `","text":"x"},{"runId":"` + id + `","text":"y"}]}`, "twice"},
		{"unknown field", `{"replies":[{"runId":"` + id + `","text":"x","approve":true}]}`, "unknown field"},
	} {
		rec := call(t, h, http.MethodPost, "/api/workflow-runs/replies", tc.body, sameOriginFetch)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%s: %d %s, want 400 with %q", tc.name, rec.Code, rec.Body, tc.want)
		}
	}
	// A cross-site request and an MCP or host bearer token are refused: it is a browser action.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/replies", `{"replies":[{"runId":"`+id+`","text":"x"}]}`, map[string]string{"Sec-Fetch-Site": "cross-site", "Content-Type": "application/json"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site bulk reply = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/replies", `{"replies":[{"runId":"`+id+`","text":"x"}]}`, sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Errorf("signed-out bulk reply = %d %s", rec.Code, rec.Body)
	}
}

// A bulk reply never stands in for a sign-off approval or drops requested secrets: those runs are
// left out of the panel, and the API leaves them waiting for their own pages.
func TestBulkReplyLeavesSignoffAndSecretAsksToTheirPages(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	key, plain := setupRunningWorkflow(t, h, d)
	_, secret := setupRunningWorkflow(t, h, d)
	_, signoff := setupRunningWorkflowWith(t, h, d, workflow.Step{ID: "signoff", Kind: workflow.KindSignoff, Title: "Human sign-off", Instructions: "Ask for sign-off", RequireHumanSignoff: true})
	for _, run := range []string{plain, signoff} {
		if code, msg := moveAny(t, h, key, run, map[string]any{"move": "ask", "note": "Deploy by hand?"}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
	}
	if code, msg := moveAny(t, h, key, secret, map[string]any{"move": "ask", "note": "Token?", "secrets": []map[string]string{{"name": "Deploy token"}}}); code != http.StatusOK {
		t.Fatalf("secret ask = %d %s", code, msg)
	}

	page := get(t, h, "/workflows", nil).Body.String()
	if strings.Contains(page, `data-bulk-run="`+secret+`"`) || strings.Contains(page, `data-bulk-run="`+signoff+`"`) {
		t.Error("bulk panel lists a sign-off or secret ask")
	}
	if strings.Contains(page, "data-bulk-reply") {
		t.Error("bulk panel offered for one replyable run")
	}

	body, _ := json.Marshal(bulkReplyRequest{Replies: []bulkReplyItem{
		{RunID: plain, Text: "Yes"}, {RunID: secret, Text: "Yes"}, {RunID: signoff, Text: "Yes"},
	}})
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/replies", string(body), sameOriginFetch)
	var res bulkReplyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &res); rec.Code != http.StatusOK || err != nil || len(res.Results) != 3 {
		t.Fatalf("bulk reply = %d %s", rec.Code, rec.Body)
	}
	if res.Results[0].Status != "sent" || res.Results[1].Status != "needs_individual" || !strings.Contains(res.Results[1].Message, "secrets") ||
		res.Results[2].Status != "needs_individual" || !strings.Contains(res.Results[2].Message, "sign-off") {
		t.Fatalf("results = %+v", res.Results)
	}
	for _, run := range []string{secret, signoff} {
		if r := readRun(t, h, run); r["status"] != workflow.Waiting {
			t.Errorf("run %s moved: %v", run, r["status"])
		}
	}
	var pending int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending'`, secret).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending secrets = %d %v", pending, err)
	}
}

func TestBulkReplyScript(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/bulkreply.test.ts", "")
}

// TestBulkReplyBrowser drives Needs you on a 390 px wide phone in Chromium: three runs with drafted
// replies and one without; the human reviews, edits and sends two. Set BULK_REPLY_BROWSER_OUT to a
// directory for its screenshots; it skips without Playwright.
func TestBulkReplyBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("BULK_REPLY_BROWSER_OUT")
	if out == "" {
		t.Skip("BULK_REPLY_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, _ := dbServer(t)
	b := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := fixedWorkflow(t, h)
	_, token := mintMCP(t, h)
	asks := []struct{ task, note, draft string }{
		{"Add CSV export to the reports page", "Auto-deploy is broken for this repository. Is it OK to deploy by hand?", "OK to deploy by hand."},
		{"Fix the login redirect loop", "Auto-deploy is broken for this repository. Is it OK to deploy by hand?", "OK to deploy by hand."},
		{"Show build times on the hosts page", "Auto-deploy is broken for this repository. Is it OK to deploy by hand?", "OK to deploy by hand."},
		{"Rename the settings tab", "Should the old /settings link redirect, or show a 404?", ""},
	}
	for i, a := range asks {
		run := startRun(t, h, wf, a.task)
		agent := "orch-" + string(rune('1'+i))
		succeed(t, b, b.command(), `{"workspaceId":"w-`+agent+`","agentId":"`+agent+`"}`)
		if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": a.note}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		succeed(t, b, b.command(), `{"workspaceId":"w-`+agent+`","agentId":"`+agent+`","archivedAgents":1,"parkedAgents":["`+agent+`"]}`)
		if a.draft != "" {
			mcpOK(t, h, token, "workflow_prefill", map[string]any{"target": run, "input": a.draft})
		}
	}

	srv := serve(t, h)
	c := h.(*testServer).cookie
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", filepath.Join("testdata", "bulk_reply_browser.py"),
		srv.URL+"/workflows", c.Name, c.Value, out)
	cmd.Env = os.Environ()
	o, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(o)))
		}
		t.Fatalf("bulk reply browser check failed: %v\n%s", err, o)
	}
}
