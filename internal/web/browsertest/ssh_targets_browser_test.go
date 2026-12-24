package browsertest

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestSSHTargetsBrowser runs testdata/ssh_targets_browser.py against /ssh-targets in headless
// Chromium, at desktop and phone sizes, each on its own throwaway database with synthetic data:
// a target db-1 with a live grant for a running V2 run and an open session (and, at desktop size,
// a sealed SSH user CA). It saves screenshots in SSH_TARGETS_BROWSER_OUT. No host is looked up or
// contacted. Skipped unless SSH_TARGETS_BROWSER_OUT is set.
func TestSSHTargetsBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("SSH_TARGETS_BROWSER_OUT")
	if out == "" {
		t.Skip("SSH_TARGETS_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	for _, viewport := range []string{"desktop", "phone"} {
		t.Run(viewport, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			acct := h.Account
			if viewport == "desktop" {
				if _, err := d.Owner.Exec(t.Context(), `INSERT INTO secret_broker_roots (account_id, name, sealed) VALUES ($1, 'ssh_user_ca', '\x00'::bytea)`, acct.ID); err != nil {
					t.Fatal(err)
				}
			}
			dbKey, dbFP := webtest.SynthHostKey(t)
			var target, grant struct{ ID string }
			rec := webtest.Call(t, h, http.MethodPost, "/api/ssh-targets", webtest.SSHTargetBody(t, "db-1", dbKey, dbFP), webtest.SameOriginFetch)
			if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &target) != nil {
				t.Fatalf("db-1: %d %s", rec.Code, rec.Body)
			}
			run := webtest.SSHTestRun(t, d, acct.ID)
			exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			rec = webtest.Call(t, h, http.MethodPost, "/api/ssh-grants", `{"run_id":"`+run+`","target":"db-1","reason":"synthetic","expires_at":"`+exp+`"}`, webtest.SameOriginFetch)
			if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &grant) != nil {
				t.Fatalf("grant: %d %s", rec.Code, rec.Body)
			}
			if _, err := d.Owner.Exec(t.Context(), `INSERT INTO ssh_sessions (account_id, grant_id, run_id, target_id, command_match, command_bytes, expires_at)
				VALUES ($1, $2, $3, $4, 'unpinned', 6, now() + interval '10 minutes')`, acct.ID, grant.ID, run, target.ID); err != nil {
				t.Fatal(err)
			}

			hostKey, fp := webtest.SynthHostKey(t)
			srv := webtest.Serve(t, h)
			c := h.Cookie
			cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", filepath.Join("testdata", "ssh_targets_browser.py"),
				srv.URL, c.Name, c.Value, out, viewport)
			cmd.Env = append(os.Environ(), "SSH_BROWSER_HOST_KEY="+hostKey, "SSH_BROWSER_FINGERPRINT="+fp, "SSH_BROWSER_PRIVATE_KEY="+webtest.SynthPrivateKey(t))
			b, err := cmd.CombinedOutput()
			if err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
					t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
				}
				t.Fatalf("SSH targets browser check failed: %v\n%s", err, b)
			}
			t.Log(string(b))

			var state, reason string
			if err := d.Owner.QueryRow(t.Context(), `SELECT state, revoke_reason FROM ssh_grant_status WHERE id = $1`, grant.ID).Scan(&state, &reason); err != nil ||
				state != "revoked" || reason != "target_disabled" {
				t.Fatalf("db-1's grant after removal: %q %q %v", state, reason, err)
			}
			if n := webtest.Value[int](t, d, `SELECT count(*) FROM ssh_targets WHERE name = 'web-1'`); n != 2 {
				t.Fatalf("web-1 rows = %d, want the removed one and the one registered again", n)
			}
			if n := webtest.Value[int](t, d, `SELECT count(*) FROM ssh_targets WHERE name = 'web-1' AND disabled_at IS NULL`); n != 1 {
				t.Fatalf("live web-1 rows = %d", n)
			}
		})
	}
}
