package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/grimm"
)

// Grimm's manager proposes a burst devbox through the agent API with the host's key: the same
// detector path as POST /api/devbox/proposals, its card lands in the session's thread and the
// devbox topic wakes at once. Workers cannot propose, and no agent can approve or deny.
func TestGrimmManagerProposesADevboxTheHumanApproves(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec, ProviderName: fake.Name()}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})
	t.Cleanup(det.Wait)
	ensureChanges(h)
	session, _ := readySession(t, h)
	ctx := t.Context()
	var acct int64
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM grimm_sessions WHERE id = $1`, session).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	changes := h.srv.changes
	ready, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	changes.Ready(ready)
	wake, stop := changes.Subscribe(fleet.DevboxTopic(acct))
	defer stop()

	key := keyOf(t, h, "host-1")
	agent := func(id string, c grimm.Call) (int, string) {
		b, _ := json.Marshal(c)
		rec := call(t, anon(h), http.MethodPost, grimm.AgentPath, string(b), map[string]string{"Authorization": "Bearer " + key, grimm.AgentHeader: id})
		return rec.Code, rec.Body.String()
	}

	// A worker cannot propose.
	if code, body := agent("w-1", grimm.Call{Verb: "devbox", Args: []string{"propose"}}); code != http.StatusForbidden || !strings.Contains(body, "only the Grimm manager") {
		t.Fatalf("worker propose = %d %s, want 403", code, body)
	}

	code, body := agent("mgr-ready", grimm.Call{Verb: "devbox", Args: []string{"propose"}})
	if code != http.StatusOK {
		t.Fatalf("manager propose = %d %s, want 200", code, body)
	}
	var pid, sid, reason string
	if err := d.Owner.QueryRow(ctx, `SELECT id::text, coalesce(session_id::text, ''), trigger_reason FROM devbox_proposals WHERE status = 'pending'`).Scan(&pid, &sid, &reason); err != nil {
		t.Fatal(err)
	}
	if sid != session || !strings.Contains(reason, "Proposed by grimm") || !strings.Contains(body, pid) || !strings.Contains(body, "/h") {
		t.Fatalf("proposal %s in session %q (%q), output %s", pid, sid, reason, body)
	}
	select {
	case <-wake:
	case <-time.After(10 * time.Second):
		t.Fatal("the devbox topic never woke for the new proposal")
	}
	var card []byte
	if err := d.Owner.QueryRow(ctx, `SELECT data FROM grimm_messages WHERE session_id = $1 AND kind = 'devbox_proposal'`, session).Scan(&card); err != nil {
		t.Fatalf("no devbox card in the thread: %v", err)
	}
	if !strings.Contains(string(card), pid) {
		t.Fatalf("card data %s, want proposal %s", card, pid)
	}

	// One pending at a time, said as a conflict.
	if code, body := agent("mgr-ready", grimm.Call{Verb: "devbox", Args: []string{"propose"}}); code != http.StatusConflict || !strings.Contains(body, "already pending") {
		t.Fatalf("second propose = %d %s, want 409", code, body)
	}

	// Approve and deny stay the human's: refused from the agent API, and the host key cannot reach
	// the browser routes.
	for _, id := range []string{"mgr-ready", "w-1"} {
		for _, verb := range []string{"approve", "deny"} {
			if code, body := agent(id, grimm.Call{Verb: "devbox", Args: []string{verb, pid}}); code != http.StatusForbidden || !strings.Contains(body, "only the human") {
				t.Fatalf("%s %s = %d %s, want 403", id, verb, code, body)
			}
		}
	}
	if w := call(t, anon(h), http.MethodPost, "/api/devbox/proposals/"+pid+"/approve", `{}`, map[string]string{"Authorization": "Bearer " + key, grimm.AgentHeader: "mgr-ready"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("host-key approve = %d %s, want 401", w.Code, w.Body.String())
	}
	var status string
	if err := d.Owner.QueryRow(ctx, `SELECT status FROM devbox_proposals WHERE id = $1`, pid).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("proposal status = %q, %v, want pending", status, err)
	}
	if n := len(fake.CreateReqs()); n != 0 {
		t.Fatalf("Create calls = %d, want 0", n)
	}

	// The human approves in the browser.
	if w := call(t, h, http.MethodPost, "/api/devbox/proposals/"+pid+"/approve", `{}`, sameOriginFetch); w.Code != http.StatusOK {
		t.Fatalf("human approve = %d %s, want 200", w.Code, w.Body.String())
	}
}

// Without devboxes configured, the manager hears so.
func TestGrimmDevboxProposeUnconfigured(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	readySession(t, h)
	b, _ := json.Marshal(grimm.Call{Verb: "devbox", Args: []string{"propose"}})
	w := call(t, anon(h), http.MethodPost, grimm.AgentPath, string(b), map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1"), grimm.AgentHeader: "mgr-ready"})
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "not configured") {
		t.Fatalf("propose = %d %s, want 503", w.Code, w.Body.String())
	}
}

// TestGrimmDevboxProposeBrowser serves a throwaway Grimm session where the person asks for a burst
// devbox and the manager proposes one with `ctl devbox propose` (the fake provider: nothing is
// ordered), then runs GRIMM_DEVBOX_SCRIPT (a browser driver) against it, for the What's New demo:
// GRIMM_DEVBOX_SCRIPT=driver.py GRIMM_DEVBOX_OUT=dir go test -run TestGrimmDevboxProposeBrowser
// ./internal/web. The script gets the URL, the session id, the cookie's name and value, and the
// output directory.
func TestGrimmDevboxProposeBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_DEVBOX_SCRIPT")
	if script == "" {
		t.Skip("GRIMM_DEVBOX_SCRIPT not set")
	}
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec, ProviderName: fake.Name(), HostNamePrefix: "zrl-devbox"}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})
	ensureChanges(h)
	session, _ := readySession(t, h)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE grimm_sessions SET title = 'test backlog' WHERE id = $1`, session); err != nil {
		t.Fatal(err)
	}
	if w := call(t, h, http.MethodPost, "/api/grimm/sessions/"+session+"/messages", `{"text":"The test backlog is long. Can you get me a burst devbox?"}`, sameOriginFetch); w.Code/100 != 2 {
		t.Fatalf("message = %d %s", w.Code, w.Body.String())
	}
	b, _ := json.Marshal(grimm.Call{Verb: "devbox", Args: []string{"propose"}})
	if w := call(t, anon(h), http.MethodPost, grimm.AgentPath, string(b), map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1"), grimm.AgentHeader: "mgr-ready"}); w.Code != http.StatusOK {
		t.Fatalf("propose = %d %s", w.Code, w.Body.String())
	}

	srv := serve(t, h)
	out := os.Getenv("GRIMM_DEVBOX_OUT")
	if out == "" {
		out = t.TempDir()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", script, srv.URL, session, h.cookie.Name, h.cookie.Value, out)
	got, err := cmd.CombinedOutput()
	fmt.Println(string(got))
	if err != nil {
		t.Fatalf("browser capture failed: %v", err)
	}
}
