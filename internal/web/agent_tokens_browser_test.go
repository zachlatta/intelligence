package web

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// agentTokensDemo runs testdata/agent_tokens_demo.sql on a new server.
func agentTokensDemo(t *testing.T) (*testServer, dbtest.DB) {
	t.Helper()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	sql, err := os.ReadFile(filepath.Join("testdata", "agent_tokens_demo.sql"))
	if err != nil {
		t.Fatal(err)
	}
	needsExec(t, d, string(sql))
	return h.(*testServer), d
}

// TestAgentTokensPageBrowser drives /agent-tokens in headless Chromium with throwaway data
// (testdata/agent_tokens_browser.py), at a phone's and a computer's width: links to a token in every
// state, approving untouched and changed, turning down, revoking, touch targets and no sideways
// scroll. Then it checks what the server recorded. AGENT_TOKENS_BROWSER_OUT also saves screenshots
// there. Skipped where uv, Playwright or Chromium is not already installed.
func TestAgentTokensPageBrowser(t *testing.T) {
	t.Parallel()
	runner := uvPlaywrightRunner{require: botChatMCPAppBrowserRequired(os.Getenv(botChatMCPAppBrowserEnv))}
	if skipped, reason, err := runner.check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	h, d := agentTokensDemo(t)
	srv := serve(t, h)
	run := func(mode string) {
		t.Helper()
		skipped, out, err := runner.runDriver(t.Context(), filepath.Join("testdata", "agent_tokens_browser.py"), srv.URL, h.cookie.Name, h.cookie.Value, mode, os.Getenv("AGENT_TOKENS_BROWSER_OUT"))
		if err != nil {
			t.Fatal(err)
		}
		if skipped {
			t.Skip(out)
		}
		t.Log(out)
	}
	if os.Getenv("AGENT_TOKENS_BROWSER_OUT") != "" {
		run("shots")
	}
	// The ended ones and a live one are now older than 200 newer tokens.
	needsExec(t, d, `UPDATE agent_approval_tokens SET created_at = now() - interval '40 days' WHERE status <> 'pending' OR request_expires_at < now()`)
	needsExec(t, d, `INSERT INTO agent_approval_tokens (account_id, status, requested_host, reason, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, created_at, request_expires_at, decided_at, decided_by)
		SELECT (SELECT min(id) FROM accounts), 'denied', 'host-1', 'Newer', 'all', '{input}', 3600, 'newer-' || g, now() - g * interval '1 minute', now(), now(), 'account:1' FROM generate_series(1, 210) g`)
	run("check")

	for n, w := range map[string]string{
		"1": "workflow input 28800 0", "2": "workflows approve,input 3600 1", "4": "workflows approve,launch 3600 1",
	} {
		if got := needsValue[string](t, d, `SELECT concat_ws(' ', scope, array_to_string(actions, ','), ttl_seconds, cardinality(workflow_ids)) FROM agent_approval_tokens WHERE id = ('a0000000-0000-4000-8000-00000000000' || $1)::uuid`, n); got != w {
			t.Errorf("request %s was granted %q, want %q", n, got, w)
		}
	}
	if got := needsValue[string](t, d, `SELECT string_agg(effective_status, ' ' ORDER BY id) FROM agent_approval_token_status WHERE id IN ('a0000000-0000-4000-8000-000000000003', 'a0000000-0000-4000-8000-000000000012')`); got != "denied revoked" {
		t.Errorf("the one turned down and the one revoked are %q", got)
	}
}
