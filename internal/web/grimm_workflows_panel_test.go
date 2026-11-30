package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestGrimmWorkflowsPanelStatusAndSSE(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	d := h.(*testServer).d
	ctx := t.Context()

	// Create a 7-step workflow on host-1.
	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Build it"},
		{ID: "gate1", Kind: workflow.KindGate, Title: "Review", Instructions: "Check it"},
		{ID: "gate2", Kind: workflow.KindGate, Title: "Verify", Instructions: "Verify it"},
		{ID: "gate3", Kind: workflow.KindGate, Title: "Security", Instructions: "Audit it"},
		{ID: "gate4", Kind: workflow.KindGate, Title: "UX", Instructions: "Check UX"},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign off", Instructions: "Human sign off", RequireHumanSignoff: true},
		{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Merge it"},
	}
	wfBodyJSON, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "7-step pipeline", "definition": def})
	if wfRec := call(t, h, "POST", "/api/workflows", string(wfBodyJSON), sameOriginFetch); wfRec.Code != 201 {
		t.Fatalf("create workflow: %d %s", wfRec.Code, wfRec.Body)
	}

	// Create a Grimm session and start the manager.
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":5}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID, URL string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"track workflows"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post message: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{"agentId":"mgr-panel-1"}`)
	deadline := time.Now().Add(5 * time.Second)
	for {
		var aid string
		_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
		if aid == "mgr-panel-1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for manager mgr-panel-1")
		}
		time.Sleep(25 * time.Millisecond)
	}

	hostKey := keyOf(t, h, "host-1")
	agentPost := func(c grimm.Call) {
		t.Helper()
		b, _ := json.Marshal(c)
		r := call(t, anon(h), "POST", grimm.AgentPath, string(b), map[string]string{
			"Authorization":   "Bearer " + hostKey,
			grimm.AgentHeader: "mgr-panel-1",
			"Content-Type":    "application/json",
		})
		if r.Code != 200 {
			t.Fatalf("agent call %v: %d %s", c.Args, r.Code, r.Body)
		}
	}

	// 1) Request and approve first run -> will be sent back, then advance and finish.
	agentPost(grimm.Call{
		Verb:     "workflow",
		Args:     []string{"request"},
		Workflow: "Factory Task",
		Summary:  "Build sidebar panel",
		Text:     "Implement workflows panel alongside team",
	})
	var prop1 string
	if err := d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, created.ID).Scan(&prop1); err != nil {
		t.Fatalf("find proposal 1: %v", err)
	}
	if app := call(t, h, "POST", "/api/workflow-proposals/"+prop1+"/approve", `{}`, sameOriginFetch); app.Code != http.StatusOK {
		t.Fatalf("approve prop1: %d %s", app.Code, app.Body)
	}
	var reqRunID string
	if err := d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, prop1).Scan(&reqRunID); err != nil {
		t.Fatalf("started_run_id: %v", err)
	}

	// 2) Request and approve second run -> queued with queue_reason.
	agentPost(grimm.Call{
		Verb:     "workflow",
		Args:     []string{"request"},
		Workflow: "Factory Task",
		Summary:  "Queued refactor task",
		Text:     "Refactor queue metrics",
	})
	var prop2 string
	if err := d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1 AND proposal_id <> $2`, created.ID, prop1).Scan(&prop2); err != nil {
		t.Fatalf("find proposal 2: %v", err)
	}
	if app := call(t, h, "POST", "/api/workflow-proposals/"+prop2+"/approve", `{}`, sameOriginFetch); app.Code != http.StatusOK {
		t.Fatalf("approve prop2: %d %s", app.Code, app.Body)
	}
	var queuedRunID string
	if err := d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, prop2).Scan(&queuedRunID); err != nil {
		t.Fatalf("queued started_run_id: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'queued', queue_reason = 'Waiting for RAM headroom on host-1', title = 'Queued refactor run' WHERE id = $1`, queuedRunID); err != nil {
		t.Fatal(err)
	}

	// 3) Request a third workflow and leave it pending -> pending proposal.
	agentPost(grimm.Call{
		Verb:     "workflow",
		Args:     []string{"request"},
		Workflow: "Factory Task",
		Summary:  "Pending follow-up task",
		Text:     "Follow-up task awaiting approval",
	})

	// Simulate a gate send-back on reqRunID (latest lifecycle event is 'back' while status is 'running').
	var acctID int64
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM grimm_sessions WHERE id = $1`, created.ID).Scan(&acctID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', step = 0, title = 'Sidebar panel run' WHERE id = $1`, reqRunID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step, text)
		VALUES ($1, $2, now(), 'back', 1, 0, 'Needs phone layout test')`, reqRunID, acctID); err != nil {
		t.Fatal(err)
	}

	// Query grimm_workflow_run_status via read-only /api/sql.
	sqlRec := call(t, h, "POST", "/api/sql", `{"query":"SELECT proposal_id::text, coalesce(run_id::text, ''), proposal_status, run_status, run_step, step_count, sent_back, last_back_reason, queue_reason, run_title, summary, workflow_name, host FROM grimm_workflow_run_status WHERE session_id = '`+created.ID+`' ORDER BY created_at"}`, sameOriginFetch)
	if sqlRec.Code != 200 {
		t.Fatalf("/api/sql grimm_workflow_run_status: %d %s", sqlRec.Code, sqlRec.Body)
	}
	var sqlOut struct {
		Rows [][]any `json:"rows"`
	}
	if err := json.Unmarshal(sqlRec.Body.Bytes(), &sqlOut); err != nil {
		t.Fatal(err)
	}
	if len(sqlOut.Rows) != 3 {
		t.Fatalf("got %d rows in grimm_workflow_run_status, want 3: %s", len(sqlOut.Rows), sqlRec.Body)
	}

	var sawSentBackRun, sawQueuedRun, sawPendingProp bool
	for _, row := range sqlOut.Rows {
		pid, _ := row[0].(string)
		rid, _ := row[1].(string)
		pStatus, _ := row[2].(string)
		rStatus, _ := row[3].(string)
		stepCount, _ := row[5].(float64)
		sentBack, _ := row[6].(bool)
		backReason, _ := row[7].(string)
		queueReason, _ := row[8].(string)
		switch {
		case rid == reqRunID:
			sawSentBackRun = true
			if !sentBack || backReason != "Needs phone layout test" {
				t.Errorf("requested run sent_back=%v reason=%q, want true / Needs phone layout test", sentBack, backReason)
			}
			if stepCount != 7 {
				t.Errorf("requested run step_count=%v, want 7", stepCount)
			}
		case rid == queuedRunID:
			sawQueuedRun = true
			if rStatus != "queued" || queueReason != "Waiting for RAM headroom on host-1" || sentBack {
				t.Errorf("queued run status=%q queue_reason=%q sent_back=%v", rStatus, queueReason, sentBack)
			}
		case rid == "" && pStatus == "pending" && pid != "":
			sawPendingProp = true
		}
	}
	if !sawSentBackRun || !sawQueuedRun || !sawPendingProp {
		t.Fatalf("missing expected rows: sentBack=%v queued=%v pending=%v; body=%s",
			sawSentBackRun, sawQueuedRun, sawPendingProp, sqlRec.Body)
	}

	// Open the SSE stream and verify live workflow_runs updates for sent_back -> next -> succeeded.
	srv := serve(t, h)
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	sreq, _ := http.NewRequestWithContext(sctx, http.MethodGet, srv.URL+"/api/grimm/sessions/"+created.ID+"/stream", nil)
	sreq.AddCookie(h.(*testServer).cookie)
	sresp, err := srv.Client().Do(sreq)
	if err != nil {
		t.Fatal(err)
	}
	defer sresp.Body.Close()

	wfEvents := make(chan string, 32)
	go func() {
		sc := bufio.NewScanner(sresp.Body)
		sc.Buffer(make([]byte, 64<<10), 2<<20)
		var ev string
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event: ") {
				ev = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") && ev == "workflow_runs" {
				wfEvents <- strings.TrimPrefix(line, "data: ")
			}
		}
	}()

	waitFor := func(checks ...string) {
		t.Helper()
		deadline := time.After(8 * time.Second)
		for {
			select {
			case data := <-wfEvents:
				ok := true
				for _, want := range checks {
					if !strings.Contains(data, want) {
						ok = false
						break
					}
				}
				if ok {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for workflow_runs SSE containing %v", checks)
			}
		}
	}

	// Initial SSE snapshot has sent_back run, queued run with reason, and pending proposal.
	waitFor(reqRunID, queuedRunID, `"sent_back":true`, `"Waiting for RAM headroom on host-1"`, `"Pending follow-up task"`)

	// Advance reqRunID past the send-back ('next' event) -> sent_back becomes false.
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET step = 1 WHERE id = $1`, reqRunID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step, text)
		VALUES ($1, $2, now(), 'next', 0, 1, 'Fixed phone layout')`, reqRunID, acctID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `SELECT pg_notify('fleet', 'wfrun:' || $1)`, reqRunID); err != nil {
		t.Fatal(err)
	}
	waitFor(`"sent_back":false`, `"run_step":1`)

	// Mark reqRunID succeeded -> SSE updates live so panel collapses it into Finished.
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'succeeded', finished_at = now() WHERE id = $1`, reqRunID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `SELECT pg_notify('fleet', 'wfrun:' || $1)`, reqRunID); err != nil {
		t.Fatal(err)
	}
	waitFor(reqRunID, `"run_status":"succeeded"`)

	// Verify the Grimm session page renders the Workflows panel alongside the Team.
	page := get(t, h, created.URL, nil).Body.String()
	for _, want := range []string{`id="g-workflows-panel"`, `id="g-workflows-active"`, `id="g-workflows-finished"`, `id="g-wf-count"`} {
		if !strings.Contains(page, want) {
			t.Errorf("grimm page missing %s", want)
		}
	}

	// Account isolation: a second account reading grimm_workflow_run_status sees 0 rows.
	ts := h.(*testServer)
	otherAcct, err := ts.store.Create(ctx, "panelother", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	otherCookie := sessionFor(t, ts.store, otherAcct)
	otherSQL := call(t, h, "POST", "/api/sql", `{"query":"SELECT count(*) FROM grimm_workflow_run_status"}`, sameOriginFetch, otherCookie)
	if otherSQL.Code != 200 {
		t.Fatalf("other account /api/sql: %d %s", otherSQL.Code, otherSQL.Body)
	}
	var otherOut struct {
		Rows [][]any `json:"rows"`
	}
	_ = json.Unmarshal(otherSQL.Body.Bytes(), &otherOut)
	if len(otherOut.Rows) != 1 || otherOut.Rows[0][0] != float64(0) {
		t.Fatalf("other account saw rows in grimm_workflow_run_status: %s", otherSQL.Body)
	}
}

const grimmWorkflowsPanelHarness = `
const fs = require("fs");
const [file, itemsJSON] = process.argv.slice(1);

function makeEl(id) {
  const classes = new Set();
  return {
    id,
    hidden: false,
    innerHTML: "",
    textContent: "",
    className: "",
    dataset: {},
    classList: {
      add(c) { classes.add(c); },
      remove(c) { classes.delete(c); },
      toggle(c, on) { if (on) classes.add(c); else classes.delete(c); },
      contains(c) { return classes.has(c); },
    },
    querySelector() { return null; },
    _classes: classes,
  };
}

const els = {
  "grimm": makeEl("grimm"),
  "g-right": makeEl("g-right"),
  "g-workflows-panel": makeEl("g-workflows-panel"),
  "g-workflows-active": makeEl("g-workflows-active"),
  "g-workflows-finished": makeEl("g-workflows-finished"),
  "g-workflows-finished-count": makeEl("g-workflows-finished-count"),
  "g-workflows-finished-list": makeEl("g-workflows-finished-list"),
  "g-workflows-summary": makeEl("g-workflows-summary"),
  "g-wf-count": makeEl("g-wf-count"),
};
els["g-workflows-panel"].hidden = true;
els["g-workflows-finished"].hidden = true;
els["g-wf-count"].hidden = true;

global.CSS = { escape: (s) => String(s) };
global.window = {};
global.document = {
  getElementById(id) { return els[id] || null; },
  querySelector() { return null; },
  createElement() { return makeEl(""); },
  activeElement: null,
};

eval(fs.readFileSync(file, "utf8"));

// 1) Empty list keeps panel hidden.
window.grimmRuns.update([]);
const emptyState = {
  panelHidden: els["g-workflows-panel"].hidden,
  hasClass: els["g-right"].classList.contains("has-workflows"),
  tabHidden: els["g-wf-count"].hidden,
};

// 2) Populated list renders active + collapsed finished items.
const items = JSON.parse(itemsJSON);
window.grimmRuns.update(items);

// 3) In-thread card preserves full "Stale (workflow changed)" status text.
const staleCard = window.grimmRuns.renderCard({ data: { proposalId: "p-stale" }, body: "Outdated task" });

console.log(JSON.stringify({
  emptyState,
  panelHidden: els["g-workflows-panel"].hidden,
  hasClass: els["g-right"].classList.contains("has-workflows"),
  summary: els["g-workflows-summary"].textContent,
  tabText: els["g-wf-count"].textContent,
  tabHidden: els["g-wf-count"].hidden,
  tabWaiting: els["g-wf-count"].classList.contains("is-waiting"),
  activeHTML: els["g-workflows-active"].innerHTML,
  finishedHidden: els["g-workflows-finished"].hidden,
  finishedCount: els["g-workflows-finished-count"].textContent,
  finishedHTML: els["g-workflows-finished-list"].innerHTML,
  staleCardHTML: staleCard.innerHTML,
}));
`

func TestGrimmWorkflowsPanelRendering(t *testing.T) {
	t.Parallel()
	node := requireNode(t)
	items := []map[string]any{
		{
			"proposal_id":     "p-wait",
			"run_id":          "r-wait",
			"workflow_name":   "Factory Task",
			"host":            "build-1",
			"run_title":       "Ship mobile navbar",
			"proposal_status": "applied",
			"run_status":      "waiting",
			"ask_kind":        "signoff",
			"run_step":        5,
			"step_count":      7,
			"step_title":      "Sign off",
			"waiting_on":      "Ready for Zach sign-off",
			"run_updated_at":  "2026-11-28T20:00:00Z",
		},
		{
			"proposal_id":      "p-back",
			"run_id":           "r-back",
			"workflow_name":    "Factory Task",
			"host":             "build-1",
			"run_title":        "Fix race in queue",
			"proposal_status":  "applied",
			"run_status":       "running",
			"sent_back":        true,
			"last_back_reason": "Add regression test",
			"run_step":         0,
			"step_count":       7,
			"step_title":       "Do the work",
			"run_updated_at":   "2026-11-28T20:01:00Z",
		},
		{
			"proposal_id":     "p-run",
			"run_id":          "r-run",
			"workflow_name":   "Factory Task",
			"host":            "spare-2",
			"run_title":       "Migrate billing webhooks",
			"proposal_status": "applied",
			"run_status":      "running",
			"sent_back":       false,
			"run_step":        2,
			"step_count":      7,
			"step_title":      "Verify",
			"run_updated_at":  "2026-11-28T20:02:00Z",
		},
		{
			"proposal_id":     "p-queued",
			"run_id":          "r-queued",
			"workflow_name":   "Factory Task",
			"host":            "build-1",
			"run_title":       "Refactor parser",
			"proposal_status": "applied",
			"run_status":      "queued",
			"queue_reason":    "Waiting for RAM headroom on build-1",
			"run_step":        0,
			"step_count":      7,
			"step_title":      "Do the work",
			"run_updated_at":  "2026-11-28T20:03:00Z",
		},
		{
			"proposal_id":     "p-pending",
			"run_id":          nil,
			"workflow_name":   "Factory Task",
			"host":            "build-1",
			"summary":         "Add CSV export",
			"proposal_status": "pending",
			"created_at":      "2026-11-28T20:04:00Z",
		},
		{
			"proposal_id":     "p-done",
			"run_id":          "r-done",
			"workflow_name":   "Factory Task",
			"host":            "build-1",
			"run_title":       "Completed cleanup",
			"proposal_status": "applied",
			"run_status":      "succeeded",
			"run_step":        6,
			"step_count":      7,
			"step_title":      "Land",
			"run_finished_at": "2026-11-28T19:30:00Z",
		},
		{
			"proposal_id":     "p-fail",
			"run_id":          "r-fail",
			"workflow_name":   "Factory Task",
			"host":            "build-1",
			"run_title":       "Broken deploy script",
			"proposal_status": "applied",
			"run_status":      "failed",
			"run_error":       "exit status 1",
			"run_step":        1,
			"step_count":      7,
			"step_title":      "Review",
			"run_finished_at": "2026-11-28T19:20:00Z",
		},
		{
			"proposal_id":     "p-stale",
			"run_id":          nil,
			"workflow_name":   "Factory Task",
			"host":            "build-1",
			"summary":         "Outdated task",
			"proposal_status": "stale",
			"created_at":      "2026-11-28T19:10:00Z",
		},
	}
	raw, _ := json.Marshal(items)
	out, err := exec.Command(node, "-e", grimmWorkflowsPanelHarness, "dist/grimm_runs.js", string(raw)).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var res struct {
		EmptyState struct {
			PanelHidden bool `json:"panelHidden"`
			HasClass    bool `json:"hasClass"`
			TabHidden   bool `json:"tabHidden"`
		} `json:"emptyState"`
		PanelHidden    bool   `json:"panelHidden"`
		HasClass       bool   `json:"hasClass"`
		Summary        string `json:"summary"`
		TabText        string `json:"tabText"`
		TabHidden      bool   `json:"tabHidden"`
		TabWaiting     bool   `json:"tabWaiting"`
		ActiveHTML     string `json:"activeHTML"`
		FinishedHidden bool   `json:"finishedHidden"`
		FinishedCount  string `json:"finishedCount"`
		FinishedHTML   string `json:"finishedHTML"`
		StaleCardHTML  string `json:"staleCardHTML"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("unmarshal %s: %v", out, err)
	}
	if !res.EmptyState.PanelHidden || res.EmptyState.HasClass || !res.EmptyState.TabHidden {
		t.Errorf("empty state = %+v, want panelHidden=true hasClass=false tabHidden=true", res.EmptyState)
	}
	if res.PanelHidden || !res.HasClass {
		t.Errorf("populated panelHidden=%v hasClass=%v, want false / true", res.PanelHidden, res.HasClass)
	}
	if res.TabText != "⚡5" || res.TabHidden || !res.TabWaiting {
		t.Errorf("tab badge = %q hidden=%v waiting=%v, want ⚡5 / false / true", res.TabText, res.TabHidden, res.TabWaiting)
	}
	if !strings.Contains(res.Summary, "1 waiting") || !strings.Contains(res.Summary, "2 running") || !strings.Contains(res.Summary, "1 queued") || !strings.Contains(res.Summary, "1 pending") {
		t.Errorf("summary = %q", res.Summary)
	}
	for _, want := range []string{
		"Ship mobile navbar", "Waiting on Zach · sign-off", "6/7 · Sign off", "/workflow-runs/r-wait",
		"Fix race in queue", "Sent back", "Add regression test", "1/7 · Do the work", "/workflow-runs/r-back",
		"Migrate billing webhooks", "spare-2", "3/7 · Verify", "/workflow-runs/r-run",
		"Refactor parser", "Queued", "Waiting for RAM headroom on build-1", "/workflow-runs/r-queued",
		"Add CSV export", "Pending approval", "/workflow-proposals/p-pending",
	} {
		if !strings.Contains(res.ActiveHTML, want) {
			t.Errorf("activeHTML missing %q", want)
		}
	}
	if strings.Contains(res.ActiveHTML, "interacted") {
		t.Errorf("activeHTML should not contain dead interacted tag")
	}
	if res.FinishedHidden || res.FinishedCount != "(3)" {
		t.Errorf("finishedHidden=%v count=%q, want false / (3)", res.FinishedHidden, res.FinishedCount)
	}
	for _, want := range []string{"Completed cleanup", "Succeeded", "/workflow-runs/r-done", "Broken deploy script", "Failed", "exit status 1", "Outdated task", "Stale"} {
		if !strings.Contains(res.FinishedHTML, want) {
			t.Errorf("finishedHTML missing %q", want)
		}
	}
	if !strings.Contains(res.StaleCardHTML, "Stale (workflow changed)") {
		t.Errorf("in-thread stale card lost detail: %s", res.StaleCardHTML)
	}
}
