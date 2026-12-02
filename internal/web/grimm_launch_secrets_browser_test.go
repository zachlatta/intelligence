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

// TestGrimmLaunchSecretsBrowser serves a throwaway Grimm session whose manager requested three run
// proposals, one declaring a single-line and a multiline secret slot and two declaring none, and
// runs testdata/grimm_launch_secrets_browser.py against it in headless Chromium: the card asking
// for secrets names each slot with its purpose and a masked field, the two plain cards stay compact,
// Approve all leaves the secret one out, and filling the fields then Approve & start starts the
// run with both secrets attached and sealed. It writes numbered frames to
// GRIMM_LAUNCH_SECRETS_BROWSER_OUT (What's New captures them) and is skipped unless that is set, or
// when Playwright or Chromium is missing.
func TestGrimmLaunchSecretsBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("GRIMM_LAUNCH_SECRETS_BROWSER_OUT")
	if out == "" {
		t.Skip("GRIMM_LAUNCH_SECRETS_BROWSER_OUT not set")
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
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","title":"invoices","maxWorkers":5}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"Sync last month's invoices to the mirror"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post message: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{"agentId":"mgr-sec"}`)
	deadline := time.Now().Add(5 * time.Second)
	for {
		var aid string
		_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
		if aid == "mgr-sec" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manager not recorded")
		}
		time.Sleep(5 * time.Millisecond)
	}
	agent := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1"), grimm.AgentHeader: "mgr-sec"}

	var ids []string
	for _, task := range []struct {
		summary, text string
		slots         []workflow.SecretRequest
	}{
		{"Sync invoices to the mirror", "Fetch last month's invoices and push them to the mirror.", []workflow.SecretRequest{
			{Name: "Billing API key", Purpose: "Read last month's invoices", Username: "demo-billing"},
			{Name: "Mirror deploy key", Purpose: "Push the export to the mirror", Multiline: true},
		}},
		{"Tidy the invoice README", "Rewrite the README's setup section.", nil},
		{"Add a CSV export", "Let the invoice tool write CSV.", nil},
	} {
		b, _ := json.Marshal(grimm.Call{Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task", Summary: task.summary, Repo: "/w/app", Text: task.text, SecretSlots: task.slots})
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
	short := []string{ids[0][:8], ids[1][:8], ids[2][:8]}
	att, _ := json.Marshal(grimm.Call{Verb: "attach", Args: short})
	if r := call(t, anon(h), "POST", grimm.AgentPath, string(att), agent); r.Code != 200 {
		t.Fatalf("attach: %d %s", r.Code, r.Body)
	}
	text := fmt.Sprintf("Three proposals: `%s` syncs the invoices and needs the billing key and the mirror's deploy key; `%s` tidies the README and `%s` adds a CSV export.", short[0], short[1], short[2])
	item, _ := json.Marshal(map[string]any{"type": "assistant_message", "text": text})
	if _, err := d.Owner.Exec(ctx, `INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'mgr-sec', 'ep-1', now())
		ON CONFLICT (host, agent_id) DO UPDATE SET synced_at = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item, at)
		VALUES ('host-1', 'mgr-sec', 1, 1, $1::jsonb, now() + interval '5 seconds')`, string(item)); err != nil {
		t.Fatal(err)
	}

	srv := serve(t, h)
	c := h.(*testServer).cookie
	script := filepath.Join("testdata", "grimm_launch_secrets_browser.py")
	cmd := exec.CommandContext(ctx, "uv", "run", "--with", "playwright", "python", script, srv.URL+"/grimm/"+created.ID, c.Name, c.Value, out, ids[0], ids[1])
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("launch secrets browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))

	var status, runID string
	if err := d.Owner.QueryRow(ctx, `SELECT status, coalesce(started_run_id::text, '') FROM workflow_proposals WHERE id = $1`, ids[0]).Scan(&status, &runID); err != nil {
		t.Fatal(err)
	}
	if status != "applied" || runID == "" {
		t.Fatalf("secret proposal: status %q, run %q; want applied with a run", status, runID)
	}
	var sealed int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND source = 'launch' AND ciphertext IS NOT NULL
		AND position(convert_to('demo-secret', 'UTF8') IN ciphertext) = 0`, runID).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if sealed != 2 {
		t.Fatalf("sealed launch secrets on run %s = %d, want 2", runID, sealed)
	}
	for _, id := range ids[1:] {
		var plainStatus string
		_ = d.Owner.QueryRow(ctx, `SELECT status FROM workflow_proposals WHERE id = $1`, id).Scan(&plainStatus)
		if plainStatus != "pending" {
			t.Fatalf("plain proposal %s status = %q, want pending", id, plainStatus)
		}
	}
}
