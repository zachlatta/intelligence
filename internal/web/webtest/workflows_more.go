package webtest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func VersionBody(version string) string {
	return `{"version":"` + version + `"}`
}

func VariantBody(t *testing.T, name string, d workflow.Definition, source *string) string {
	t.Helper()
	if d.Host == "" {
		d.Host = "host-1"
	}
	body := map[string]any{"name": name, "description": "for a test", "definition": d}
	if source != nil {
		body["variantOf"] = *source
	}
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func IssueAgentToken(t *testing.T, h http.Handler, key, body string) (string, string) {
	t.Helper()
	req := RequestAgentToken(t, h, key, body)
	if rec := Call(t, h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{}`, SameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	code, token := ClaimAgentToken(t, h, key, req.ID, req.ClaimSecret)
	if code != http.StatusOK {
		t.Fatalf("claim = %d", code)
	}
	return req.ID, token
}

func LaunchJSON(token, idem string) map[string]string {
	hdr := TokenJSON(token)
	if idem != "" {
		hdr["Idempotency-Key"] = idem
	}
	return hdr
}

func WriteIn(t *testing.T, dir, p, body string) {
	t.Helper()
	f := filepath.Join(dir, p)
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func FailCommand(t *testing.T, b *Host, cmd hostclient.Command, why string) {
	t.Helper()
	if ack := b.Call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{
		ID: cmd.ID, Status: hostclient.CommandFailed, Error: why,
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

func CommandText(t *testing.T, c hostclient.Command) string {
	t.Helper()
	var a hostclient.AgentArgs
	if err := json.Unmarshal(c.Args, &a); err != nil {
		t.Fatal(err)
	}
	return a.Text
}

func MustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func OtherAccount(t *testing.T, h http.Handler, d dbtest.DB) (headers map[string]string, hostKey, runID string) {
	t.Helper()
	signUpRec := Call(t, Anon(h), http.MethodPost, "/api/accounts", `{"username":"other","password":"correct-horse-battery"}`, SameOriginFetch)
	if signUpRec.Code != http.StatusCreated {
		t.Fatalf("signup other = %d %s", signUpRec.Code, signUpRec.Body.String())
	}
	c := signUpRec.Result().Cookies()[0]
	headers = map[string]string{"Origin": "http://example.com", "Cookie": c.Name + "=" + c.Value}
	enrRec := Call(t, Anon(h), http.MethodPost, "/api/host-enrollments", `{"host":"other-host"}`, nil)
	if enrRec.Code != http.StatusCreated {
		t.Fatalf("enroll other-host = %d %s", enrRec.Code, enrRec.Body.String())
	}
	var enr struct{ ID, Code, Secret string }
	_ = json.Unmarshal(enrRec.Body.Bytes(), &enr)
	if rec := Call(t, Anon(h), http.MethodPost, "/api/host-enrollments/claim", fmt.Sprintf(`{"code":%q}`, enr.Code), headers); rec.Code != http.StatusOK {
		t.Fatalf("claim other-host = %d %s", rec.Code, rec.Body.String())
	}
	keyRec := Call(t, Anon(h), http.MethodPost, "/api/host-enrollments/"+enr.ID+"/key", `{}`, map[string]string{"Authorization": "Bearer " + enr.Secret})
	if keyRec.Code != http.StatusOK {
		t.Fatalf("collect key other-host = %d %s", keyRec.Code, keyRec.Body.String())
	}
	var keyOut struct{ Key string }
	_ = json.Unmarshal(keyRec.Body.Bytes(), &keyOut)
	if _, err := d.Owner.Exec(context.Background(), `INSERT INTO hosts (name, connected, last_seen) VALUES ('other-host', true, now())`); err != nil {
		t.Fatal(err)
	}
	def := workflow.Starting
	def.Trigger = workflow.TriggerManual
	def.Host = "other-host"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do work", Instructions: "work"}}
	wfRec := Call(t, Anon(h), http.MethodPost, "/api/workflows", WorkflowBody(t, "Other WF", def), headers)
	if wfRec.Code != http.StatusCreated {
		t.Fatalf("create wf for other = %d %s", wfRec.Code, wfRec.Body.String())
	}
	var wfOut struct{ ID string }
	_ = json.Unmarshal(wfRec.Body.Bytes(), &wfOut)
	runRec := Call(t, Anon(h), http.MethodPost, "/api/workflow-runs", fmt.Sprintf(`{"workflowId":%q,"input":"Test run"}`, wfOut.ID), headers)
	if runRec.Code != http.StatusCreated {
		t.Fatalf("start run for other = %d %s", runRec.Code, runRec.Body.String())
	}
	var runOut struct{ ID string }
	_ = json.Unmarshal(runRec.Body.Bytes(), &runOut)
	if _, err := d.Owner.Exec(context.Background(), `UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-other', workspace_id = 'ws-other' WHERE id = $1`, runOut.ID); err != nil {
		t.Fatal(err)
	}
	return headers, keyOut.Key, runOut.ID
}
