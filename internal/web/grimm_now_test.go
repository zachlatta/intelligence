package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	osexec "os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestGrimmStreamSendsNowRunningAndConnection: the session stream's `now` event carries what the
// chat header's Now running bar and reconnect banner show, read through the account's own role,
// and follows a hire without a manager turn.
func TestGrimmStreamSendsNowRunningAndConnection(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	ws := stream.command()
	if ws.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("first command = %+v", ws)
	}
	succeed(t, stream, ws, `{"workspaceId":"w-app"}`)

	srv := serve(t, h)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/grimm/sessions/"+created.ID+"/stream", nil)
	req.AddCookie(h.(*testServer).cookie)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	events := make(chan [2]string, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 8<<20)
		var ev string
		for sc.Scan() {
			line := sc.Text()
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				ev = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				events <- [2]string{ev, v}
			}
		}
		close(events)
	}()
	wait := func(what string, ok func(now grimmStreamNowEvent) bool) grimmStreamNowEvent {
		t.Helper()
		for {
			select {
			case e, open := <-events:
				if !open {
					t.Fatalf("stream ended waiting for %s", what)
				}
				if e[0] != "now" {
					continue
				}
				var now grimmStreamNowEvent
				if err := json.Unmarshal([]byte(e[1]), &now); err != nil {
					t.Fatalf("now event %s: %v", e[1], err)
				}
				if ok(now) {
					return now
				}
			case <-ctx.Done():
				t.Fatalf("no %s", what)
			}
		}
	}
	first := wait("the first now event", func(now grimmStreamNowEvent) bool { return true })
	if first.Connection.Host != "host-1" || first.Connection.State == "" {
		t.Fatalf("first connection = %+v", first.Connection)
	}

	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/workers", `{"name":"athena","role":"builder","task":"build it"}`, sameOriginFetch); rec.Code != 201 {
		t.Fatalf("hire: %d %s", rec.Code, rec.Body)
	}
	got := wait("athena in the bar", func(now grimmStreamNowEvent) bool {
		for _, it := range now.Items {
			if it.Kind == "worker" && it.Title == "athena" {
				return true
			}
		}
		return false
	})
	for _, it := range got.Items {
		if it.Title == "athena" && (it.Since == nil || it.Role != "builder") {
			t.Errorf("athena = %+v, want a start time and its role", it)
		}
	}
}

// TestGrimmNowBarBunSuite runs the Now running bar's and reconnect banner's browser tests
// (ts/grimm/nowbar.test.ts): what each item and the summary say, the Needs you count, the phone
// fold and the banner's text for each connection state.
func TestGrimmNowBarBunSuite(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm/nowbar.test.ts", "")
}

// TestGrimmPageHasTheNowBarAndBanner: the session page carries the bar and the banner at the top of
// the chat column, above the thread, and grimm.css folds the bar away on the phone's Needs you tab.
func TestGrimmPageHasTheNowBarAndBanner(t *testing.T) {
	t.Parallel()
	page := grimmHTML
	conn, now, thread := strings.Index(page, `id="g-reconnect"`), strings.Index(page, `id="g-now"`), strings.Index(page, `id="g-thread"`)
	if conn < 0 || now < 0 || thread < 0 || conn > now || now > thread {
		t.Fatalf("grimm.html: banner at %d, bar at %d, thread at %d; want the banner, then the bar, above the thread", conn, now, thread)
	}
	for _, want := range []string{`role="status"`, `aria-live="polite"`, `id="g-now-toggle"`, `aria-controls="g-now-list"`, `id="g-now-needs"`} {
		if !strings.Contains(page, want) {
			t.Errorf("grimm.html missing %s", want)
		}
	}
	css := string(grimmCSS)
	if !strings.Contains(css, `.grimm[data-tab="needs"] .g-now { display: none; }`) {
		t.Error("grimm.css does not hide the Now bar on the phone's Needs you tab")
	}
}

// TestGrimmNowBarBrowser serves a throwaway Grimm session with two working workers, three tracked
// runs (one on a step with an ETA, one queued, one waiting on the first), a proposal that needs the
// human, and a host whose Paseo daemon has dropped with a message queued, then runs GRIMM_NOW_SCRIPT
// (a browser driver) against it, for the What's New demo:
// GRIMM_NOW_SCRIPT=driver.py GRIMM_NOW_OUT=dir go test -run TestGrimmNowBarBrowser ./internal/web.
// The script gets the URL, the session id, the cookie's name and value, and the output directory.
func TestGrimmNowBarBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_NOW_SCRIPT")
	if script == "" {
		t.Skip("GRIMM_NOW_SCRIPT not set")
	}
	h, d := dbServer(t)
	ctx := t.Context()
	session, stream := readySession(t, h)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`UPDATE grimm_sessions SET title = 'export feature' WHERE id = $1`, session)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+session+"/workers", `{"name":"hermes","role":"reviewer","task":"review the export"}`, sameOriginFetch); rec.Code != 201 {
		t.Fatalf("hire: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{"agentId":"w-2"}`)
	exec(`UPDATE grimm_workers SET status = 'running', turn_at = now() - interval '4 minutes' WHERE name = 'athena'`)
	exec(`UPDATE grimm_workers SET status = 'running', turn_at = now() - interval '90 seconds' WHERE name = 'hermes'`)

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "plan", Kind: workflow.KindStep, Title: "Plan", Instructions: "Plan"},
		{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build"},
		{ID: "review", Kind: workflow.KindGate, Title: "Review", Instructions: "Review"},
		{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Land"},
	}
	wfBody, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "Demo", "definition": def})
	if rec := call(t, h, "POST", "/api/workflows", string(wfBody), sameOriginFetch); rec.Code != 201 {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	var wfID string
	if err := d.Owner.QueryRow(ctx, `SELECT id::text FROM workflows WHERE name = 'Factory Task'`).Scan(&wfID); err != nil {
		t.Fatal(err)
	}
	agentHeaders := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1"), grimm.AgentHeader: "mgr-ready"}
	agent := func(c grimm.Call) {
		t.Helper()
		b, _ := json.Marshal(c)
		if rec := call(t, anon(h), "POST", grimm.AgentPath, string(b), agentHeaders); rec.Code != 200 {
			t.Fatalf("%+v: %d %s", c, rec.Code, rec.Body)
		}
	}
	var runs []string
	for _, task := range []string{"Add CSV export", "Write the export docs", "Ship the export"} {
		if rec := call(t, h, "POST", "/api/workflow-runs", `{"workflowId":"`+wfID+`","input":"`+task+`"}`, sameOriginFetch); rec.Code != 201 && rec.Code != 202 {
			t.Fatalf("start run: %d %s", rec.Code, rec.Body)
		}
		var id string
		if err := d.Owner.QueryRow(ctx, `SELECT id::text FROM workflow_runs ORDER BY created_at DESC LIMIT 1`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE workflow_runs SET task_summary = $2 WHERE id = $1`, id, task)
		agent(grimm.Call{Verb: "workflow", Args: []string{"track", id}})
		runs = append(runs, id)
	}
	exec(`UPDATE workflow_runs SET status = 'running', step = 1, launched_at = now() - interval '23 minutes',
		activity_eta = now() + interval '18 minutes', activity_eta_estimated = true, activity_waiting_on = '' WHERE id = $1`, runs[0])
	exec(`INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step)
		SELECT id, account_id, now() - interval '9 minutes', 'next', 0, 1 FROM workflow_runs WHERE id = $1`, runs[0])
	exec(`UPDATE workflow_runs SET status = 'queued', launched_at = now() - interval '12 minutes',
		queue_reason = '2 runs queued on host-1 ahead of it' WHERE id = $1`, runs[1])
	exec(`UPDATE workflow_runs SET status = 'waiting_dependency', launched_at = now() - interval '6 minutes' WHERE id = $1`, runs[2])
	exec(`INSERT INTO workflow_run_dependencies (account_id, run_id, depends_on_run_id)
		SELECT account_id, id, $2 FROM workflow_runs WHERE id = $1`, runs[2], runs[0])
	agent(grimm.Call{Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task", Text: "Add a JSON export next to the CSV one"})

	// The host loses its Paseo daemon; the human's next message waits for it.
	exec(`UPDATE hosts SET connected = false WHERE name = 'host-1'`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+session+"/messages", `{"text":"How is the export going?"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("message: %d %s", rec.Code, rec.Body)
	}

	var state string
	var queued int
	if err := d.Owner.QueryRow(ctx, `SELECT state, queued_messages FROM grimm_session_connection WHERE session_id = $1`, session).Scan(&state, &queued); err != nil {
		t.Fatal(err)
	}
	t.Logf("connection: %s, %d queued", state, queued)

	srv := serve(t, h)
	out := os.Getenv("GRIMM_NOW_OUT")
	if out == "" {
		out = t.TempDir()
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cookie := h.(*testServer).cookie
	cmd := osexec.CommandContext(cctx, "python3", script, srv.URL, session, cookie.Name, cookie.Value, out)
	got, err := cmd.CombinedOutput()
	fmt.Println(string(got))
	if err != nil {
		t.Fatalf("browser capture failed: %v", err)
	}
}
