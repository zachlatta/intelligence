package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestGrimmBatchApproveBrowser serves a throwaway Grimm session whose manager attached three plain
// pending proposals and one with a Grimm suggestion in one `ctl attach`, and runs
// testdata/grimm_batch_approve_browser.py against it in headless Chromium: the message shows
// "Approve all (3) · 1 needs individual review", the first click asks to confirm inline, the second
// approves the three and reports "3 approved", leaving the fourth pending. It writes numbered frames
// to GRIMM_BATCH_APPROVE_BROWSER_OUT (What's New captures them) and is skipped unless that is set,
// or when Playwright or Chromium is missing.
func TestGrimmBatchApproveBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("GRIMM_BATCH_APPROVE_BROWSER_OUT")
	if out == "" {
		t.Skip("GRIMM_BATCH_APPROVE_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	stream := grimmRig(t, h)
	ctx := t.Context()

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{{ID: "implement", Kind: workflow.KindStep, Title: "Implement", Instructions: "Do the work"}}
	wfBody, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "Build it", "definition": def})
	if rec := call(t, h, "POST", "/api/workflows", string(wfBody), sameOriginFetch); rec.Code != 201 {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","title":"app","maxWorkers":5}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"Split the CSV tool into tasks and queue them"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post message: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{"agentId":"mgr-batch"}`)
	deadline := time.Now().Add(5 * time.Second)
	for {
		var aid string
		_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
		if aid == "mgr-batch" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manager not recorded")
		}
		time.Sleep(5 * time.Millisecond)
	}
	agent := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1"), grimm.AgentHeader: "mgr-batch"}

	var ids []string
	for _, task := range []struct{ summary, text string }{
		{"Parse CSV headers", "Read the header row and map columns."},
		{"Render Markdown tables", "Turn parsed rows into aligned Markdown tables."},
		{"Add a --stdin flag", "Accept CSV on standard input."},
		{"Publish a release build", "Tag and build the CLI."},
	} {
		b, _ := json.Marshal(grimm.Call{Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task", Summary: task.summary, Repo: "/w/app", Text: task.text})
		if r := call(t, anon(h), "POST", grimm.AgentPath, string(b), agent); r.Code != 200 {
			t.Fatalf("request %q: %d %s", task.summary, r.Code, r.Body)
		}
		var id string
		if err := d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs g JOIN workflow_proposals p ON p.id = g.proposal_id
			WHERE g.session_id = $1 AND p.summary = $2`, created.ID, task.summary).Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	// Grimm suggests a change to the last one: it waits for its own review.
	pf, _ := json.Marshal(grimm.Call{Verb: "workflow", Args: []string{"prefill", ids[3]}, Recommend: "approve", Note: "Wait for the other three to land", Summary: "Publish v0.1 after the tasks land"})
	if r := call(t, anon(h), "POST", grimm.AgentPath, string(pf), agent); r.Code != 200 {
		t.Fatalf("prefill: %d %s", r.Code, r.Body)
	}
	short := make([]string, len(ids))
	for i, id := range ids {
		short[i] = id[:8]
	}
	att, _ := json.Marshal(grimm.Call{Verb: "attach", Args: short})
	if r := call(t, anon(h), "POST", grimm.AgentPath, string(att), agent); r.Code != 200 {
		t.Fatalf("attach: %d %s", r.Code, r.Body)
	}
	text := fmt.Sprintf("I split the CSV tool into four tasks. Proposals `%s`, `%s` and `%s` are ready to start; `%s` should wait until they land.", short[0], short[1], short[2], short[3])
	item, _ := json.Marshal(map[string]any{"type": "assistant_message", "text": text})
	if _, err := d.Owner.Exec(ctx, `INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'mgr-batch', 'ep-1', now())
		ON CONFLICT (host, agent_id) DO UPDATE SET synced_at = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item, at)
		VALUES ('host-1', 'mgr-batch', 1, 1, $1::jsonb, now() + interval '5 seconds')`, string(item)); err != nil {
		t.Fatal(err)
	}

	srv := serve(t, h)
	c := h.(*testServer).cookie
	script := filepath.Join("testdata", "grimm_batch_approve_browser.py")
	cmd := exec.CommandContext(ctx, "uv", "run", "--with", "playwright", "python", script, srv.URL+"/grimm/"+created.ID, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("batch approve browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
	statuses := map[string]string{}
	for _, id := range ids {
		var st string
		_ = d.Owner.QueryRow(ctx, `SELECT status FROM workflow_proposals WHERE id = $1`, id).Scan(&st)
		statuses[id] = st
	}
	for i, id := range ids {
		want := "applied"
		if i == 3 {
			want = "pending"
		}
		if statuses[id] != want {
			t.Errorf("proposal %d status = %q, want %q", i, statuses[id], want)
		}
	}
}
