package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestBotGuardCLI(t *testing.T) {
	t.Parallel()
	run := func(stdin string, args ...string) (int, string) {
		var out strings.Builder
		code := BotGuardCLI(context.Background(), args, func(string) string { return "" }, strings.NewReader(stdin), &out, &out, http.DefaultClient)
		return code, out.String()
	}
	const rows = `{"at":"2024-01-02T03:04:05Z","provider":"claude","cmd":"docker restart example-app"}
{"at":"2024-01-02T03:05:05Z","provider":"codex","cmd":"docker ps"}
{"at":"2024-01-02T03:06:05Z","provider":"antigravity","cmd":"grep 'docker restart' notes.md"}
`
	for _, c := range []struct {
		stdin string
		args  []string
		code  int
		says  []string
		not   string
	}{
		{"", []string{"check", "systemctl stop example"}, 0, []string{"refused (service)", "Factory Task"}, ""},
		{"gh run view 900\n", []string{"check", "-"}, 0, []string{"it runs"}, "refused"},
		{`{"tool_input":{"command":"gh run rerun 900"}}`, []string{"hook", "claude"}, 0, []string{`"permissionDecision":"deny"`, "ci_retry"}, ""},
		{"nothing to read", []string{"hook", "codex"}, 0, nil, "deny"},
		{rows, []string{"review", "--rows", "-"}, 0, []string{"container      2024-01-02T03:04 claude      docker restart example-app", "3 commands, 1 refused"}, "notes.md"},
		{rows, []string{"review", "--missed", "--rows", "-"}, 0, []string{"grep 'docker restart' notes.md", "1 refused, 1 listed"}, "example-app"},
		{"", []string{"review", "--days", "99"}, 2, []string{"--days"}, ""},
		{"", []string{"hook"}, 2, []string{"antigravity"}, ""},
		{"", nil, 2, []string{"usage"}, ""},
	} {
		code, out := run(c.stdin, c.args...)
		if code != c.code || c.not != "" && strings.Contains(out, c.not) {
			t.Errorf("%q: exit %d: %s", c.args, code, out)
		}
		for _, want := range c.says {
			if !strings.Contains(out, want) {
				t.Errorf("%q lacks %q: %s", c.args, want, out)
			}
		}
	}
}

// The review reads with SELECT alone, asks for fewer agents at a time when a query is cut off, and says so when it cannot read some.
func TestBotGuardReviewReadsEveryAgent(t *testing.T) {
	t.Parallel()
	var asked, failed atomic.Int32 // the server counts in goroutines of its own
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct{ Query string }
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &q)
		asked.Add(1)
		cols := `"columns":[{"name":"a","type":"text"},{"name":"b","type":"text"},{"name":"c","type":"text"}],"truncated":false`
		switch {
		case r.URL.Path != "/api/sql" || !strings.HasPrefix(q.Query, "SELECT "):
			t.Errorf("asked %s for %s", r.URL.Path, q.Query)
		case strings.HasPrefix(q.Query, "SELECT DISTINCT"):
			_, _ = io.WriteString(w, `{`+cols+`,"rows":[["('h','a1')"],["('h','a2')"],["('h','a3')"]]}`)
		case strings.Contains(q.Query, "),("):
			failed.Add(1)
			http.Error(w, `{"error":"statement timeout"}`, http.StatusBadRequest)
		default:
			_, _ = io.WriteString(w, `{`+cols+`,"rows":[["2024-01-02T03:04","claude","docker stop example-app"]]}`)
		}
	}))
	defer srv.Close()
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("example-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": key}
	var out, errOut strings.Builder
	if code := BotGuardCLI(t.Context(), []string{"review", "--days", "1"}, func(k string) string { return env[k] }, nil, &out, &errOut, srv.Client()); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "3 agents of bots' turns in 1 days") || !strings.Contains(out.String(), "3 commands, 3 refused") || failed.Load() == 0 {
		t.Errorf("after %d queries, %d failed: %s", asked.Load(), failed.Load(), out.String())
	}
}
