package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A run page asked for with ?embed=1 is the same live page, without the top bar, for the workflow
// map's side panel to frame: only Intelligence itself may frame it, and its links open in the
// window around it.
func TestRunPageEmbedded(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := createWorkflow(t, h, workflow.Starting)
	run := startRun(t, h, wf, "Ship the thing")

	full := get(t, h, "/workflow-runs/"+run, nil)
	if full.Code != http.StatusOK {
		t.Fatalf("run page: %d", full.Code)
	}
	if !strings.Contains(full.Body.String(), `class="topbar"`) || strings.Contains(full.Body.String(), `class="embedded"`) {
		t.Fatal("the full run page lost its top bar")
	}

	emb := get(t, h, "/workflow-runs/"+run+"?embed=1", nil)
	if emb.Code != http.StatusOK {
		t.Fatalf("embedded run page: %d", emb.Code)
	}
	if got := emb.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'self'" {
		t.Errorf("CSP = %q, want frame-ancestors 'self'", got)
	}
	if got := emb.Header().Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Errorf("X-Frame-Options = %q", got)
	}
	body := emb.Body.String()
	for _, want := range []string{
		`<body class="embedded">`,
		`<base target="_top">`,
		`<script src="/embedded.js" defer></script>`,
		`<script src="/workflows_run.js" defer></script>`,
		`<link rel="stylesheet" href="/run_page.css">`,
		`data-run-id="` + run + `"`,
		`id="chat"`,
		`id="additional-input"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("embedded run page misses %s", want)
		}
	}
	for _, unwanted := range []string{`class="topbar"`, `/nav.js`, `/whatsnew.js`, `/pwa.js`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("embedded run page has %s", unwanted)
		}
	}
	if js := get(t, h, "/embedded.js", nil); js.Code != http.StatusOK || !strings.HasPrefix(js.Header().Get("Content-Type"), "text/javascript") {
		t.Fatalf("GET /embedded.js: %d", js.Code)
	}
}

// A proposal's review page frames the same way.
func TestProposalPageEmbedded(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	sendReport(t, h, wfReport())
	headers := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	r := call(t, anon(h), "POST", "/api/workflow-proposals", `{"operation":"create","summary":"A safer workflow","workflow":`+wfBody(t, "New", workflow.Starting)+`}`, headers)
	if r.Code != 201 {
		t.Fatal(r.Body)
	}
	var p struct{ ID string }
	if err := json.Unmarshal(r.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if full := get(t, h, "/workflow-proposals/"+p.ID, nil).Body.String(); !strings.Contains(full, `class="topbar"`) {
		t.Fatal("the full proposal page lost its top bar")
	}
	emb := get(t, h, "/workflow-proposals/"+p.ID+"?embed=1", nil)
	if emb.Code != http.StatusOK || emb.Header().Get("Content-Security-Policy") != "frame-ancestors 'self'" {
		t.Fatalf("embedded proposal: %d %q", emb.Code, emb.Header().Get("Content-Security-Policy"))
	}
	body := emb.Body.String()
	for _, want := range []string{`<body class="embedded">`, `<base target="_top">`, `/embedded.js`, `/proposals.js`, `data-proposal-id="` + p.ID + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("embedded proposal page misses %s", want)
		}
	}
	if strings.Contains(body, `class="topbar"`) {
		t.Error("embedded proposal page has the top bar")
	}
}

// GET /api/workflow-map/stream wakes the workflow map whenever a run, a proposal or a dependency
// between them changes. It carries no state: the map reads that with read-only SQL.
func TestWorkflowMapStreamWakesOnChanges(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	ensureChanges(h)
	h.srv.changes.Ready(t.Context())
	sendReport(t, h, wfReport())
	wf := createWorkflow(t, h, workflow.Starting)
	srv := serve(t, h)

	if w := get(t, anon(h), "/api/workflow-map/stream", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d, want 401", w.Code)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/workflow-map/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(h.cookie)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	br := bufio.NewReader(resp.Body)
	if ev := readSSEEvent(t, br, 10*time.Second); ev.Event != "ready" {
		t.Fatalf("first event %q, want ready", ev.Event)
	}
	changed := func(what string) {
		t.Helper()
		ev := readSSEEvent(t, br, 10*time.Second)
		if ev.Event != "changed" {
			t.Fatalf("after %s: event %q, want changed", what, ev.Event)
		}
		if strings.TrimSpace(ev.Data) != "{}" {
			t.Fatalf("after %s: data %q, want {} (no state)", what, ev.Data)
		}
	}

	run := startRun(t, h, wf, "Ship the thing")
	changed("a new run")

	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET current_activity = 'Reading the code' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	changed("a run's activity")

	headers := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")}
	r := call(t, anon(h), "POST", "/api/workflow-proposals", `{"operation":"create","summary":"A safer workflow","workflow":`+wfBody(t, "New", workflow.Starting)+`}`, headers)
	if r.Code != 201 {
		t.Fatal(r.Body)
	}
	changed("a new proposal")
}

// /workflows mounts the map live: woken by the map stream, with each card opening the live run
// page beside it.
func TestWorkflowMapIsLiveOnWorkflows(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	page := get(t, h, "/workflows", nil).Body.String()
	for _, want := range []string{`data-dag-stream="/api/workflow-map/stream"`, `data-dag-live-panel`} {
		if !strings.Contains(page, want) {
			t.Errorf("/workflows misses %s", want)
		}
	}
}
