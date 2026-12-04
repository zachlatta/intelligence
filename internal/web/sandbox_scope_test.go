package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/sandbox"
)

// A sandbox's agent socket (HOST_SANDBOX_AGENT_SOCK) adds the host key and names its session in
// X-Intelligence-Sandbox-Session. The server then serves only that session: its own agents on the
// grimm route, and workflow runs the session is linked to. Another session's agent or run, and
// every other host-key route, is refused.
func TestSandboxSessionHeaderScopesHostKeyRoutesToItsSession(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	ensureChanges(h)
	session, _ := readySession(t, h)
	key := keyOf(t, h, "host-1")
	other := "99999999-8888-4777-8666-555555555555"

	agent := func(sess, id string) (int, string) {
		t.Helper()
		b, _ := json.Marshal(grimm.Call{Verb: "sql", Text: "SELECT 1 AS one"})
		hdr := map[string]string{"Authorization": "Bearer " + key, grimm.AgentHeader: id}
		if sess != "" {
			hdr[sandbox.SessionHeader] = sess
		}
		rec := call(t, anon(h), http.MethodPost, grimm.AgentPath, string(b), hdr)
		return rec.Code, rec.Body.String()
	}
	if code, out := agent("", "mgr-ready"); code != http.StatusOK {
		t.Fatalf("no header (V1) = %d %s", code, out)
	}
	if code, out := agent(session, "mgr-ready"); code != http.StatusOK || !strings.Contains(out, "one") {
		t.Fatalf("own session = %d %s", code, out)
	}
	if code, out := agent(other, "mgr-ready"); code != http.StatusForbidden || !strings.Contains(out, "sandbox") {
		t.Fatalf("another session's sandbox relaying this agent = %d %s, want refused", code, out)
	}
	if code, out := agent(session, "stranger"); code != http.StatusForbidden {
		t.Fatalf("unknown agent = %d %s", code, out)
	}

	_, run := setupRunningWorkflow(t, h, d)
	fetch := func(sess string) (int, string) {
		t.Helper()
		hdr := map[string]string{"Authorization": "Bearer " + key}
		if sess != "" {
			hdr[sandbox.SessionHeader] = sess
		}
		rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/secrets/fetch", `{"name":"Stripe API key"}`, hdr)
		return rec.Code, rec.Body.String()
	}
	if code, out := fetch(session); code != http.StatusForbidden || !strings.Contains(out, "sandbox") {
		t.Fatalf("a run the session is not linked to = %d %s, want refused", code, out)
	}
	if code, out := fetch(""); code == http.StatusForbidden && strings.Contains(out, "sandbox") {
		t.Fatalf("no header (V1) = %d %s", code, out)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_workflow_runs (session_id, account_id, run_id, mode, link_status)
		SELECT id, account_id, $2, 'watch', 'active' FROM grimm_sessions WHERE id = $1`, session, run); err != nil {
		t.Fatal(err)
	}
	if code, out := fetch(session); code == http.StatusForbidden && strings.Contains(out, "sandbox") {
		t.Fatalf("a linked run = %d %s, want past the sandbox check", code, out)
	}
	if code, out := fetch(other); code != http.StatusForbidden || !strings.Contains(out, "sandbox") {
		t.Fatalf("another session's sandbox = %d %s, want refused", code, out)
	}
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/moves", `{"move":"next"}`,
		map[string]string{"Authorization": "Bearer " + key, sandbox.SessionHeader: other})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "sandbox") {
		t.Fatalf("move from another session's sandbox = %d %s", rec.Code, rec.Body)
	}

	// a released link no longer counts
	if _, err := d.Owner.Exec(t.Context(), `UPDATE grimm_workflow_runs SET link_status = 'released' WHERE session_id = $1 AND run_id = $2`, session, run); err != nil {
		t.Fatal(err)
	}
	if code, out := fetch(session); code != http.StatusForbidden || !strings.Contains(out, "sandbox") {
		t.Fatalf("released link = %d %s, want refused", code, out)
	}

	// any other host-key route is refused with the header
	rec = call(t, anon(h), http.MethodPost, "/api/broker/leases/sync", `{}`,
		map[string]string{"Authorization": "Bearer " + key, sandbox.SessionHeader: session})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "sandbox") {
		t.Fatalf("other host-key route = %d %s", rec.Code, rec.Body)
	}
}
