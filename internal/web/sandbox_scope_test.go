package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/sandbox"
)

// A sandbox's agent socket (HOST_SANDBOX_AGENT_SOCK) adds the host key and names its session in
// X-Intelligence-Sandbox-Session. No session is served, so every host-key route refuses a request
// that names one; without the header the host key works as before.
func TestSandboxSessionHeaderIsRefusedOnHostKeyRoutes(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	_, run := setupRunningWorkflow(t, h, d)
	key := keyOf(t, h, "host-1")
	session := "99999999-8888-4777-8666-555555555555"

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
		t.Fatalf("a run route from a sandbox = %d %s, want refused", code, out)
	}
	if code, out := fetch(""); code == http.StatusForbidden && strings.Contains(out, "sandbox") {
		t.Fatalf("no header = %d %s", code, out)
	}
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/moves", `{"move":"next"}`,
		map[string]string{"Authorization": "Bearer " + key, sandbox.SessionHeader: session})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "sandbox") {
		t.Fatalf("move from a sandbox = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/broker/leases/sync", `{}`,
		map[string]string{"Authorization": "Bearer " + key, sandbox.SessionHeader: session})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "sandbox") {
		t.Fatalf("other host-key route = %d %s", rec.Code, rec.Body)
	}
}
