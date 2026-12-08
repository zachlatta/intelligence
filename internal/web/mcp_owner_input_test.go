package web

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// readme and propose_mutation_help both say how to find what needs the owner's input: the
// pending-proposals and waiting-runs queries, and links on the deployment the request came to.
func TestMCPOwnerInputGuidance(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	_, token := mintMCP(t, h)
	headers := map[string]string{"Authorization": "Bearer " + token, "Accept": "application/json, text/event-stream",
		"MCP-Protocol-Version": "2025-06-18", "X-Forwarded-Proto": "https", "X-Forwarded-Host": "intel.example.test"}
	for _, tool := range []string{"readme", "propose_mutation_help"} {
		r := call(t, anon(h), "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":{}}}`, headers)
		if r.Code != 200 {
			t.Fatalf("%s: %d %s", tool, r.Code, r.Body)
		}
		var msg struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &msg); err != nil || msg.Result.IsError || len(msg.Result.Content) == 0 {
			t.Fatalf("%s: %v %s", tool, err, r.Body)
		}
		got := msg.Result.Content[0].Text
		for _, term := range []string{"effective_status = 'pending'", "workflow_proposal_dependency_status", "status = 'waiting'",
			"https://intel.example.test/workflow-proposals/", "https://intel.example.test/workflow-runs/"} {
			if !strings.Contains(got, term) {
				t.Errorf("%s missing %q", tool, term)
			}
		}
		if strings.Contains(got, ownerInputPlaceholder) {
			t.Errorf("%s left a template placeholder: %s", tool, got)
		}
	}
}

// The documented owner-input queries run as written and return only what waits on the owner:
// pending proposals (not expired or stale ones) and waiting runs (not running ones).
func TestMCPOwnerInputQueries(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.HostAlerts = &noticeRecorder{} })
	_ = sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	def := workflow.Starting
	def.Host = "host-1"
	def.Trigger = workflow.TriggerTask
	def.Project.Mode = workflow.ProjectFixed
	def.Project.Directory = "/w/app"
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build it", Instructions: "Build."},
		{ID: "ship", Kind: workflow.KindStep, Title: "Ship it", Instructions: "Ship."},
	}
	wfID := createWorkflow(t, h, def)

	pending := proposeRun(t, h, key, wfID, "Pending first line\nmore detail")
	dependent := proposeRun(t, h, key, wfID, "Dependent", pending)
	expired := proposeRun(t, h, key, wfID, "Expired")
	stale := proposeRun(t, h, key, wfID, "Stale")
	waiting := startRun(t, h, wfID, "Waiting run")
	running := startRun(t, h, wfID, "Running run")
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE workflow_proposals SET created_at = now() - interval '2 hours' WHERE id = $1`, []any{pending}},
		{`UPDATE workflow_proposals SET created_at = now() - interval '1 hour' WHERE id = $1`, []any{dependent}},
		{`UPDATE workflow_proposals SET expires_at = now() - interval '1 minute' WHERE id = $1`, []any{expired}},
		{`UPDATE workflow_proposals SET before_state = '{}'::jsonb WHERE id = $1`, []any{stale}},
		{`UPDATE workflow_runs SET status = 'waiting', step = 1, note = 'Approve the deploy?' WHERE id = $1`, []any{waiting}},
		{`UPDATE workflow_runs SET status = 'running' WHERE id = $1`, []any{running}},
	} {
		if _, err := d.Owner.Exec(t.Context(), s.sql, s.args...); err != nil {
			t.Fatal(err)
		}
	}

	props := graphRows(t, h, ownerInputProposalsSQL)
	if len(props) != 2 || props[0]["id"] != dependent || props[1]["id"] != pending {
		t.Fatalf("pending proposals = %+v, want %s then %s", props, dependent, pending)
	}
	if props[1]["summary"] != "Pending first line" || props[1]["operation"] != "run" || props[1]["host"] != "" {
		t.Fatalf("pending proposal row = %+v", props[1])
	}
	if props[0]["dependencies"] != float64(1) || props[0]["dependencies_waiting"] != float64(1) || props[0]["dependencies_blocked"] != float64(0) {
		t.Fatalf("dependent proposal dependency state = %+v", props[0])
	}
	if props[1]["dependencies"] != float64(0) {
		t.Fatalf("standalone proposal dependency state = %+v", props[1])
	}

	runs := graphRows(t, h, ownerInputRunsSQL)
	if len(runs) != 1 || runs[0]["id"] != waiting {
		t.Fatalf("waiting runs = %+v, want only %s", runs, waiting)
	}
	if runs[0]["step_title"] != "Ship it" || runs[0]["note"] != "Approve the deploy?" || runs[0]["title"] == "" {
		t.Fatalf("waiting run row = %+v", runs[0])
	}
}
