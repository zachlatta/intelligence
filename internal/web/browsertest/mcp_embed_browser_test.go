package browsertest

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestMCPEmbedApprovalBrowser runs testdata/mcp_embed_browser.py in headless Chromium:
// an MCP Apps host (like T3 Code v0.1.14+) renders ui://intelligence/review with frame-src
// from _meta.ui.csp.frameDomains, loads the presigned framed Intelligence panel without any
// login or cookies, approves a proposal inline, and watches the card turn Approved.
// Skipped unless MCP_APP_BROWSER_OUT is set.
func TestMCPEmbedApprovalBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("MCP_APP_BROWSER_OUT")
	if out == "" {
		t.Skip("MCP_APP_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	d := dbtest.New(t)
	h := newServer(t, d, func(c *web.Config) {
		c.PublicURL = baseURL
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
		c.SecretBox = webtest.SecretBox(t)
	})
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: webtest.Anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)

	webtest.SendReport(t, h, webtest.WorkflowReport())
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	rec := webtest.Call(t, h, http.MethodPost, "/api/workflows", webtest.WorkflowBody(t, "Reports app task", def), webtest.SameOriginFetch)
	var wf struct{ ID string }
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &wf) != nil {
		t.Fatalf("workflow: %d %s", rec.Code, rec.Body)
	}
	_, token := webtest.MintMCP(t, h)
	propose := func(summary, input string, slots ...map[string]string) (string, string) {
		var p struct {
			ID       string `json:"id"`
			EmbedURL string `json:"embedURL"`
		}
		body := map[string]any{
			"operation": "run", "workflowId": wf.ID, "summary": summary, "input": input,
		}
		if len(slots) > 0 {
			body["secretSlots"] = slots
		}
		if err := json.Unmarshal([]byte(webtest.MCPOK(t, h, token, "propose_mutation", body)), &p); err != nil {
			t.Fatal(err)
		}
		return p.ID, p.EmbedURL
	}
	propSameOrigin, embedSameOrigin := propose(
		"Ship the release notes for 4.2",
		"Write the 4.2 release notes from the merged changes since 4.1.\n\nKeep each entry to one line and group them by area.",
	)
	propNestedApprove, embedNestedApprove := propose(
		"Nested sandbox inline approve",
		"Verify opaque-origin nested sandbox approval works without allow-same-origin or cookies.",
	)
	propDirectReject, embedDirectReject := propose(
		"Direct html_render inline reject",
		"Verify direct presigned /embed/workflow-proposals/{id} panel works in T3 html_render without MCP.",
		map[string]string{"name": "Garden", "purpose": "Read the forecast"},
	)
	webtest.MCPOK(t, h, token, "workflow_prefill", map[string]any{
		"target": propSameOrigin, "recommend": "approve",
		"note": "Small and self-contained; ready to approve inline.",
	})

	var actions []map[string]string
	for _, action := range []string{"pause", "resume", "run", "delete"} {
		decisions := []string{"approve", "reject"}
		if action == "run" {
			decisions = append(decisions, "overlap")
		}
		for _, decision := range decisions {
			spec := map[string]any{"workflowId": wf.ID, "name": "Orchard " + action + " " + decision, "input": "Water the trees.\nCheck the last tree.", "every": "3h", "paused": action == "resume"}
			code, _, id := webtest.CreateSchedule(t, h, webtest.SameOriginFetch, webtest.JSON(t, spec))
			if code != 201 {
				t.Fatal(code)
			}
			if decision == "overlap" {
				if r := webtest.Call(t, h, "POST", "/api/workflow-schedules/"+id+"/run", "{}", webtest.SameOriginFetch); r.Code != 201 {
					t.Fatal(r.Body)
				}
			}
			var p struct{ ID string }
			webtest.Decode(t, []byte(webtest.MCPOK(t, h, token, "propose_mutation", map[string]any{"operation": "schedule_" + action, "summary": "Adjust watering", "scheduleId": id, "proposedBy": "Garden helper", "reason": "New forecast"})), &p)
			actions = append(actions, map[string]string{"action": action, "decision": decision, "id": p.ID})
		}
	}
	cases, _ := json.Marshal(actions)
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python",
		filepath.Join("testdata", "mcp_embed_browser.py"),
		baseURL, token, propSameOrigin, embedSameOrigin, propNestedApprove, embedNestedApprove, propDirectReject, embedDirectReject, out, string(cases), webtest.Password)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("MCP embed browser check failed: %v\n%s", err, b)
	}
	for _, c := range actions {
		if c["decision"] == "overlap" {
			if got := webtest.Value[string](t, d, `SELECT count(*)::text FROM workflow_runs r JOIN workflow_proposals p ON p.object_id=r.schedule_id::text WHERE p.id=$1 AND p.started_run_id IS NULL`, c["id"]); got != "1" {
				t.Errorf("overlap run count %s", got)
			}
		}
		if got := webtest.Value[string](t, d, "SELECT status FROM workflow_proposals WHERE id=$1", c["id"]); got != map[string]string{"approve": "applied", "reject": "rejected", "overlap": "pending"}[c["decision"]] {
			t.Errorf("%s %s: %s", c["action"], c["decision"], got)
		}
	}
	for _, want := range []struct{ id, status string }{
		{propSameOrigin, "applied"},
		{propNestedApprove, "applied"},
		{propDirectReject, "rejected"},
	} {
		if status := webtest.Value[string](t, d, "SELECT status FROM workflow_proposals WHERE id=$1", want.id); status != want.status {
			t.Fatalf("proposal %s status = %q, want %q", want.id, status, want.status)
		}
	}
}

// TestMCPCreationCardsBrowser renders the card of a new routine and of a new model group in headless Chromium, each
// from what propose_mutation and show_proposal answer, against this server's own MCP and database, and approves in it.
func TestMCPCreationCardsBrowser(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	d := dbtest.New(t)
	h := newServer(t, d, func(c *web.Config) {
		c.PublicURL = baseURL
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	})
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: webtest.Anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)
	webtest.BotWithRoutine(t, h, "scout")
	_, token := webtest.MintMCP(t, h)
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", filepath.Join("testdata", "mcp_creation_cards_browser.py"), baseURL, token)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("creation cards: %v\n%s", err, b)
	}
	if got := webtest.Value[string](t, d, `SELECT string_agg(operation || ':' || status, ' ' ORDER BY operation, status) FROM workflow_proposals`); got != "bot_routine_create:applied bot_routine_create:applied model_group_create:applied model_group_create:applied" {
		t.Errorf("the proposals are %s", got)
	}
}
