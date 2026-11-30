package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestGrimmInlineMessageActionsAndNeedsTrayJS(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm_runs_attach.test.ts", "inline message actions")
}

func TestGrimmAttachAPIAndHumanOnlyEnforcement(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	stream := grimmRig(t, h)
	ctx := t.Context()

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "implement", Kind: workflow.KindStep, Title: "Implement", Instructions: "Do the work"},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Zach sign-off", Instructions: "Ask Zach", RequireHumanSignoff: true},
	}
	wfBodyJSON, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "Inline attach test", "definition": def})
	if rec := call(t, h, "POST", "/api/workflows", string(wfBodyJSON), sameOriginFetch); rec.Code != 201 {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}

	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":5}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"propose Factory Task"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post message: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{"agentId":"mgr-att-1"}`)
	deadline := time.Now().Add(5 * time.Second)
	for {
		var aid string
		_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
		if aid == "mgr-att-1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manager not recorded")
		}
		time.Sleep(20 * time.Millisecond)
	}
	hostKey := keyOf(t, h, "host-1")
	agentHeaders := map[string]string{"Authorization": "Bearer " + hostKey, grimm.AgentHeader: "mgr-att-1"}

	// Create a pending proposal and attach it via AgentPath.
	reqBody, _ := json.Marshal(grimm.Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Summary: "Add OAuth validation", Repo: "/w/app", Text: "Validate OAuth state.",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(reqBody), agentHeaders); rec.Code != 200 {
		t.Fatalf("request: %d %s", rec.Code, rec.Body)
	}
	var prop1 string
	_ = d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, created.ID).Scan(&prop1)

	attBody, _ := json.Marshal(grimm.Call{
		Verb: "attach", Args: []string{prop1[:8]}, Note: "Ready for your Approve & start",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(attBody), agentHeaders); rec.Code != 200 {
		t.Fatalf("attach: %d %s", rec.Code, rec.Body)
	}

	// Verify workflow_attach is readable via /api/sql through grimm_thread.
	sqlBody, _ := json.Marshal(map[string]string{
		"query": fmt.Sprintf("SELECT kind, body, data->>'proposalId' FROM grimm_thread WHERE session_id = '%s' AND kind = 'workflow_attach'", created.ID),
	})
	sqlRec := call(t, h, "POST", "/api/sql", string(sqlBody), sameOriginFetch)
	if sqlRec.Code != 200 || !strings.Contains(sqlRec.Body.String(), prop1) {
		t.Fatalf("sql grimm_thread workflow_attach = %d %s", sqlRec.Code, sqlRec.Body)
	}

	// Verify Grimm agent still cannot approve/reject/signoff/reply.
	for _, verb := range []string{"approve", "reject", "deny", "signoff", "reply"} {
		b, _ := json.Marshal(grimm.Call{Verb: "workflow", Args: []string{verb, prop1}, Text: "x"})
		if rec := call(t, anon(h), "POST", grimm.AgentPath, string(b), agentHeaders); rec.Code != http.StatusForbidden {
			t.Fatalf("agent workflow %s = %d %s, want 403", verb, rec.Code, rec.Body)
		}
	}

	// Verify /grimm/<id> HTML includes the pinned Needs-you tray container above composer.
	pageRec := call(t, h, "GET", "/grimm/"+created.ID, "", nil)
	if pageRec.Code != 200 {
		t.Fatalf("GET /grimm/%s = %d", created.ID, pageRec.Code)
	}
	if !strings.Contains(pageRec.Body.String(), `id="g-needs-tray"`) {
		t.Fatalf("grimm page missing #g-needs-tray")
	}
}

// TestVerifyGrimmInlineActionsBrowser exercises inline actions in manager messages and the
// pinned "Needs you (N)" tray at desktop and phone widths in a real headless browser.
// Skipped unless GRIMM_INLINE_ACTIONS_BROWSER_SCRIPT is set.
func TestVerifyGrimmInlineActionsBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_INLINE_ACTIONS_BROWSER_SCRIPT")
	if script == "" {
		t.Skip("GRIMM_INLINE_ACTIONS_BROWSER_SCRIPT not set")
	}
	for _, vp := range []struct {
		name          string
		width, height int
	}{{"desktop", 1280, 1280}, {"phone", 390, 844}} {
		t.Run(vp.name, func(t *testing.T) {
			h, d := dbServerWithSecrets(t, testSecretBox(t))
			stream := grimmRig(t, h)
			ctx := t.Context()

			def := workflow.Starting
			def.Host = "host-1"
			def.Orchestrator.Provider = "antigravity"
			def.Orchestrator.Model = "gemini-4-neon-medium"
			def.Orchestrator.Thinking = ""
			def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
			def.Steps = []workflow.Step{
				{ID: "implement", Kind: workflow.KindStep, Title: "Implement", Instructions: "Do the work"},
				{ID: "signoff", Kind: workflow.KindSignoff, Title: "Zach sign-off", Instructions: "Ask Zach", RequireHumanSignoff: true},
			}
			wfBodyJSON, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "Build and sign off", "definition": def})
			if rec := call(t, h, "POST", "/api/workflows", string(wfBodyJSON), sameOriginFetch); rec.Code != 201 {
				t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
			}

			rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":5}`, sameOriginFetch)
			if rec.Code != 201 {
				t.Fatalf("create session: %d %s", rec.Code, rec.Body)
			}
			var created struct{ ID string }
			_ = json.Unmarshal(rec.Body.Bytes(), &created)
			succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
			if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"What needs my feedback right now?"}`, sameOriginFetch); rec.Code != 202 {
				t.Fatalf("post message: %d %s", rec.Code, rec.Body)
			}
			succeed(t, stream, stream.command(), `{"agentId":"mgr-ui"}`)
			deadline := time.Now().Add(5 * time.Second)
			for {
				var aid string
				_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
				if aid == "mgr-ui" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("manager not recorded")
				}
				time.Sleep(20 * time.Millisecond)
			}
			hostKey := keyOf(t, h, "host-1")
			agentHeaders := map[string]string{"Authorization": "Bearer " + hostKey, grimm.AgentHeader: "mgr-ui"}
			moveHeaders := map[string]string{"Authorization": "Bearer " + hostKey}

			// 1. Pending proposal
			req1, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
				Summary: "Add OAuth state validation", Repo: "/w/app", Text: "Validate OAuth state parameter on callback and add tests.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(req1), agentHeaders); r.Code != 200 {
				t.Fatalf("req1: %d %s", r.Code, r.Body)
			}
			var prop1 string
			_ = d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, created.ID).Scan(&prop1)

			// 2. Waiting clarification ask with Grimm prefill
			req2, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
				Summary: "Deploy staging worker", Repo: "/w/app", Text: "Roll out staging worker config.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(req2), agentHeaders); r.Code != 200 {
				t.Fatalf("req2: %d %s", r.Code, r.Body)
			}
			var prop2 string
			_ = d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1 AND proposal_id <> $2`, created.ID, prop1).Scan(&prop2)
			if r := call(t, h, "POST", "/api/workflow-proposals/"+prop2+"/approve", `{}`, sameOriginFetch); r.Code != 200 {
				t.Fatalf("approve prop2: %d %s", r.Code, r.Body)
			}
			var run2 string
			_ = d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop2).Scan(&run2)
			_, _ = d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-2' WHERE id = $1`, run2)
			if r := call(t, anon(h), "POST", "/api/workflow-runs/"+run2+"/moves",
				`{"move":"ask","note":"Should we target us-east-1 or us-west-2 for the staging worker?"}`, moveHeaders); r.Code != 200 {
				t.Fatalf("clarification ask: %d %s", r.Code, r.Body)
			}
			pf2, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"prefill", run2},
				Recommend: "answer", Note: "Matches existing staging DB region", Text: "Target us-east-1 to stay co-located with staging Postgres.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(pf2), agentHeaders); r.Code != 200 {
				t.Fatalf("pf2: %d %s", r.Code, r.Body)
			}

			// 3. Waiting sign-off with Grimm prefill
			req3, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
				Summary: "Ship billing retry fix", Repo: "/w/app", Text: "Fix retry backoff in billing.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(req3), agentHeaders); r.Code != 200 {
				t.Fatalf("req3: %d %s", r.Code, r.Body)
			}
			var prop3 string
			_ = d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1 AND proposal_id NOT IN ($2,$3)`, created.ID, prop1, prop2).Scan(&prop3)
			if r := call(t, h, "POST", "/api/workflow-proposals/"+prop3+"/approve", `{}`, sameOriginFetch); r.Code != 200 {
				t.Fatalf("approve prop3: %d %s", r.Code, r.Body)
			}
			var run3 string
			_ = d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop3).Scan(&run3)
			_, _ = d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', step = 1, orchestrator_id = 'orch-3' WHERE id = $1`, run3)
			if r := call(t, anon(h), "POST", "/api/workflow-runs/"+run3+"/moves",
				`{"move":"ask","note":"All 42 billing tests pass. Ready for your sign-off to land."}`, moveHeaders); r.Code != 200 {
				t.Fatalf("signoff ask: %d %s", r.Code, r.Body)
			}
			pf3, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"prefill", run3},
				Recommend: "approve", Note: "Tests and diff look clean", Text: "Looks good to land.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(pf3), agentHeaders); r.Code != 200 {
				t.Fatalf("pf3: %d %s", r.Code, r.Body)
			}

			// 4. Manager calls `ctl attach` for prop1 and run3 (sign-off) before writing its reply.
			// These workflow_attach rows must merge into the manager message below without duplicating controls.
			attCall, _ := json.Marshal(grimm.Call{
				Verb: "attach", Args: []string{prop1[:8], run3[:8]},
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(attCall), agentHeaders); r.Code != 200 {
				t.Fatalf("ctl attach: %d %s", r.Code, r.Body)
			}

			// Insert a manager assistant_message into transcript_entries explicitly referencing all 3 items.
			msgText := fmt.Sprintf("Three items need your input right now:\n- Proposal `%s` is ready for your Approve & start.\n- Run `%s` has a quick region question (prefilled below).\n- Run `%s` is at your sign-off.", prop1[:8], run2[:8], run3[:8])
			itemJSON, _ := json.Marshal(map[string]any{"type": "assistant_message", "text": msgText})
			_, err := d.Owner.Exec(ctx, `INSERT INTO transcripts (host, agent_id, epoch, synced_at)
				VALUES ('host-1', 'mgr-ui', 'ep-1', now())
				ON CONFLICT (host, agent_id) DO UPDATE SET synced_at = now()`)
			if err != nil {
				t.Fatalf("insert transcript: %v", err)
			}
			_, err = d.Owner.Exec(ctx, `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item, at)
				VALUES ('host-1', 'mgr-ui', 1, 1, $1::jsonb, now() + interval '5 seconds')`, string(itemJSON))
			if err != nil {
				t.Fatalf("insert transcript_entry: %v", err)
			}

			srv := serve(t, h)
			c := h.(*testServer).cookie
			out := os.Getenv("GRIMM_BROWSER_OUT")
			if out == "" {
				out = t.TempDir()
			}
			shotPath := os.Getenv("GRIMM_WHATSNEW_SHOT")
			cmd := exec.CommandContext(ctx, "python3", script, srv.URL+"/grimm/"+created.ID, c.Name, c.Value, out, vp.name, strconv.Itoa(vp.width), strconv.Itoa(vp.height), shotPath)
			cmd.Env = os.Environ()
			b, err := cmd.CombinedOutput()
			fmt.Println(string(b))
			if err != nil {
				t.Fatalf("browser check failed: %v", err)
			}
		})
	}
}
