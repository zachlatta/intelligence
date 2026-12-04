package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestGrimmWorkerTreeBrowser serves a throwaway Grimm session with a worker tree (a lead with a
// hire budget, two live sub-workers, one of which has its own, an archived one, and a reviewer)
// and runs
// testdata/grimm_worker_tree_browser.py against it in headless Chromium: on a desktop the Team
// panel nests the sub-workers under the lead, whose card shows its budget used and left and its
// subtree's counts, and whose toggle rolls up their statuses; on a phone the Fleet tab lists each
// sub-worker right under its parent, indented by depth, with the same line on the lead's row. It writes screenshots to
// GRIMM_WORKER_TREE_BROWSER_OUT (What's New captures them) and is skipped unless that is set, or
// when Playwright or Chromium is missing.
func TestGrimmWorkerTreeBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("GRIMM_WORKER_TREE_BROWSER_OUT")
	if out == "" {
		t.Skip("GRIMM_WORKER_TREE_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, _ := dbServer(t)
	mgrHost := grimmRig(t, h)
	d := h.(*testServer).d

	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","title":"Add CSV export","maxWorkers":8}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, mgrHost, mgrHost.command(), `{"workspaceId":"w-app"}`)
	var acct int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM grimm_sessions WHERE id = $1`, created.ID).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO grimm_managers (session_id, account_id, epoch, host, agent_id, provider, model, status)
		 VALUES ($1, $2, 1, 'host-1', 'mgr-a', 'claude', 'claude-opus-5-5', 'live')
		 ON CONFLICT (session_id, epoch) DO UPDATE SET agent_id = EXCLUDED.agent_id, status = EXCLUDED.status`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, login, host, agent_id, status, task, hire_budget, hire_budget_granted, created_at, turn_at)
		 VALUES ($1, $2, 'atlas', 'lead', 'claude', 'claude-opus-5-5', 'one', 'host-1', 'ag-atlas', 'running', 'Lead the CSV export: split the parser, the writer and the docs across a small team', 1, 4, now() - interval '20 minutes', now() - interval '12 minutes')`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, login, host, agent_id, status, task, parent, depth, created_at, turn_at)
		 VALUES ($1, $2, 'parser', 'builder', 'antigravity', 'gemini-4-neon-medium', 'one', 'host-1', 'ag-parser', 'running', 'Parse quoted fields and embedded newlines in the CSV reader', 'atlas', 1, now() - interval '18 minutes', now() - interval '6 minutes')`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, login, host, agent_id, status, task, parent, depth, created_at, turn_at)
		 VALUES ($1, $2, 'fuzz', 'checker', 'claude', 'claude-opus-5-5', 'one', 'host-1', 'ag-fuzz', 'running', 'Fuzz the reader with malformed rows', 'parser', 2, now() - interval '17 minutes 30 seconds', now() - interval '5 minutes')`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, login, host, agent_id, status, task, parent, depth, created_at, turn_at, finished_at)
		 VALUES ($1, $2, 'writer', 'builder', 'claude', 'claude-opus-5-5', 'one', 'host-1', 'ag-writer', 'idle', 'Write rows out with a header and RFC 4180 quoting', 'atlas', 1, now() - interval '17 minutes', now() - interval '15 minutes', now() - interval '3 minutes')`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, login, host, agent_id, status, task, parent, depth, created_at, archived_at)
		 VALUES ($1, $2, 'docs', 'researcher', 'claude', 'claude-opus-5-5', 'one', 'host-1', 'ag-docs', 'archived', 'Draft the export section of the user guide', 'atlas', 1, now() - interval '16 minutes', now() - interval '2 minutes')`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, login, host, agent_id, status, task, created_at, turn_at, finished_at)
		 VALUES ($1, $2, 'vega', 'reviewer', 'claude', 'claude-opus-5-5', 'one', 'host-1', 'ag-vega', 'idle', 'Review the team''s changes when atlas posts its result', now() - interval '19 minutes', now() - interval '19 minutes', now() - interval '10 minutes')`,
	} {
		if _, err := d.Owner.Exec(t.Context(), stmt, created.ID, acct); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	srv := serve(t, h)
	c := h.(*testServer).cookie
	script := filepath.Join("testdata", "grimm_worker_tree_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL+"/grimm/"+created.ID, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("worker tree browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
}
