package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// proposeFromCLI is what `intelligence bot propose update` with args prints on host-1.
func proposeFromCLI(t *testing.T, h http.Handler, args ...string) string {
	t.Helper()
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	key := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(key, []byte(keyOf(t, h, "host-1")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": key, "HOME": t.TempDir()}
	var out, errs bytes.Buffer
	if code := workflow.BotCLI(t.Context(), append([]string{"propose", "update"}, args...),
		func(k string) string { return env[k] }, strings.NewReader(""), &out, &errs, srv.Client()); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errs.String())
	}
	return out.String()
}

// How an agent asks for a bot to run more turns at once, and the owner grants it: with the
// propose_mutation tool, and with the command line. A new bot runs one. Nothing changes before the
// owner approves, only the named bot changes, and Undo goes back.
func TestABotsTurnsAtOnceAreRaisedByProposal(t *testing.T) {
	t.Parallel()
	for name, propose := range map[string]func(t *testing.T, h http.Handler) string{
		"with the tool": func(t *testing.T, h http.Handler) string {
			_, token := mintMCP(t, h)
			return mcpOK(t, h, token, "propose_mutation", map[string]any{
				"operation": "bot_update", "botSlug": "helper", "summary": "Let Helper chat while it works", "bot": map[string]any{"maxTurns": 3}})
		},
		"with the command line": func(t *testing.T, h http.Handler) string {
			return proposeFromCLI(t, h, "helper", "--max-turns", "3", "--summary", "Let Helper chat while it works")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, d := dbServerWithPublicURL(t, "https://intel.example.com")
			for _, slug := range []string{"helper", "other"} {
				if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"`+slug+`","provider":"claude","model":"claude-opus-5-5"}`, sameOriginFetch); rec.Code != http.StatusCreated {
					t.Fatalf("create %s = %d %s", slug, rec.Code, rec.Body)
				}
			}
			check := func(when, helper string) {
				t.Helper()
				var got, other string
				if err := d.Owner.QueryRow(t.Context(), `SELECT (SELECT coalesce(max_turns::text, 'default') FROM bot_status WHERE slug = 'helper'),
					(SELECT coalesce(max_turns::text, 'default') FROM bot_status WHERE slug = 'other')`).Scan(&got, &other); err != nil {
					t.Fatal(err)
				}
				if got != helper || other != "2" {
					t.Fatalf("%s: helper runs %s turns at once and the other bot %s, want %s and 2", when, got, other, helper)
				}
			}
			var p struct {
				ID          string `json:"id"`
				ApprovalURL string `json:"approvalURL"`
			}
			if res := propose(t, h); json.Unmarshal([]byte(res), &p) != nil || p.ID == "" || !strings.HasSuffix(p.ApprovalURL, "/workflow-proposals/"+p.ID) {
				t.Fatalf("proposal = %s", res)
			}
			check("before approval", "2")
			if rec := call(t, h, http.MethodGet, "/workflow-proposals/"+p.ID, "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Turns at once") {
				t.Fatalf("review page = %d, want it to show the change", rec.Code)
			}
			if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
				t.Fatalf("approve = %d %s", rec.Code, rec.Body)
			}
			check("once approved", "3")
			if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p.ID+"/undo", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
				t.Fatalf("undo = %d %s", rec.Code, rec.Body)
			}
			check("once undone", "2")
		})
	}
	if bot.DefaultMaxTurns != 1 || bot.NewBotDefaultMaxTurns != 2 {
		t.Errorf("DefaultMaxTurns = %d, NewBotDefaultMaxTurns = %d, want 1 and 2", bot.DefaultMaxTurns, bot.NewBotDefaultMaxTurns)
	}
}
