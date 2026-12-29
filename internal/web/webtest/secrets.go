package webtest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func SecretBox(t *testing.T) *secretbox.Box {
	t.Helper()
	b, err := secretbox.New(base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func SetupRunningWorkflowWith(t *testing.T, h http.Handler, d dbtest.DB, step workflow.Step) (hostKey, runID string) {
	t.Helper()
	SendReport(t, h, WorkflowReport())
	hostKey = KeyOf(t, h, "host-1")
	def := workflow.Starting
	def.Trigger = workflow.TriggerManual
	def.Host = "host-1"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{step}
	wfID := CreateWorkflow(t, h, def)
	runID = StartRun(t, h, wfID, "Configure billing integration")
	if _, err := d.Owner.Exec(context.Background(), `UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-1', workspace_id = 'ws-1' WHERE id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	return hostKey, runID
}

func MoveAny(t *testing.T, h http.Handler, key, run string, m any) (int, string) {
	t.Helper()
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	rec := Call(t, Anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/moves", string(body), map[string]string{"Authorization": "Bearer " + key})
	var out struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Message == "" {
		out.Message = rec.Body.String()
	}
	return rec.Code, out.Message
}

// FetchSecretAs is `intelligence secret get` on the host whose key is key.
func FetchSecretAs(t *testing.T, h http.Handler, key, run, name string) (int, string, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"name": name})
	rec := Call(t, Anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/secrets/fetch", string(body), map[string]string{"Authorization": "Bearer " + key})
	var out struct {
		Value   string `json:"value"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code == http.StatusOK && rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("fetch Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	return rec.Code, out.Value, out.Message
}

func SecretIDs(t *testing.T, d dbtest.DB, runID string) []string {
	t.Helper()
	rows, err := d.Owner.Query(context.Background(), `SELECT id::text FROM workflow_run_secrets WHERE run_id = $1 ORDER BY ask_event_id, position`, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

// AssertNoLeak fails if any needle is anywhere a run's state or its agents' messages are kept, in
// the clear: events, commands, the run, the secrets tables (only ciphertext), fetches and extra.
func AssertNoLeak(t *testing.T, d dbtest.DB, runID string, extra map[string]string, needles ...string) {
	t.Helper()
	ctx := context.Background()
	checks := map[string]string{
		"workflow_run_events":         `SELECT count(*) FROM workflow_run_events e WHERE e::text LIKE '%' || $1 || '%'`,
		"commands":                    `SELECT count(*) FROM commands c WHERE c::text LIKE '%' || $1 || '%'`,
		"workflow_runs":               `SELECT count(*) FROM workflow_runs r WHERE r::text LIKE '%' || $1 || '%'`,
		"workflow_run_secrets":        `SELECT count(*) FROM workflow_run_secrets s WHERE (s.id, s.name, s.purpose, s.username, s.status, s.stored_by, s.purge_reason)::text LIKE '%' || $1 || '%' OR position(convert_to($1, 'UTF8') IN coalesce(s.ciphertext, '')) > 0`,
		"workflow_run_secret_fetches": `SELECT count(*) FROM workflow_run_secret_fetches f WHERE f::text LIKE '%' || $1 || '%'`,
	}
	for _, needle := range needles { // never printed: a failure's log is kept longer than the test
		for table, q := range checks {
			var n int
			if err := d.Owner.QueryRow(ctx, q, needle).Scan(&n); err != nil {
				t.Fatalf("%s: %v", table, err)
			}
			if n > 0 {
				t.Errorf("a secret leaked into %s", table)
			}
		}
		for where, text := range extra {
			if strings.Contains(text, needle) {
				t.Errorf("a secret leaked into %s", where)
			}
		}
	}
}

func SignoffEvents(t *testing.T, h http.Handler, run string) string {
	t.Helper()
	var out string
	if err := serverOf(t, h).DB.Owner.QueryRow(t.Context(), `SELECT coalesce(string_agg(kind, ',' ORDER BY id), '') FROM workflow_run_events
		WHERE run_id = $1 AND kind IN ('ask', 'reply', 'signoff_approved')`, run).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}
