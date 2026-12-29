package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// `intelligence workflow propose` shows a token beside the host's key, names the bot turn it runs in when there
// is no token, and sends what may be applied at once again under one key.
func TestProposeCLIShowsWhatMayPreapprove(t *testing.T) {
	t.Parallel()
	const turn = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	type sent struct {
		auth, token, turn, key, agent string
		body                          map[string]any
	}
	var got []sent
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := sent{auth: r.Header.Get("Authorization"), token: r.Header.Get(workflow.AgentTokenHeader), turn: r.Header.Get(workflow.BotTurnHeader), key: r.Header.Get("Idempotency-Key"), agent: r.Header.Get(workflow.AgentHeader)}
		_ = json.NewDecoder(r.Body).Decode(&s.body)
		got = append(got, s)
		if r.URL.Path != "/api/workflow-proposals" {
			t.Errorf("path %s", r.URL.Path)
		}
		if fail {
			http.Error(w, "this agent's grant does not pre-approve this proposal", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"id":"x","status":"applied"}`))
	}))
	defer srv.Close()
	home := t.TempDir()
	for name, text := range map[string]string{"host.key": "test-host-key\n", "agent.token": "iapt_file\n"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(env map[string]string, args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		getenv := func(k string) string {
			if v, ok := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": filepath.Join(home, "host.key"), "HOME": home}[k]; ok {
				return v
			}
			return env[k]
		}
		code := CLI(context.Background(), append([]string{"propose"}, args...), getenv, strings.NewReader(`{"operation":"run"}`), &out, &errOut, srv.Client())
		return code, out.String(), errOut.String()
	}
	file := filepath.Join(home, "agent.token")
	for _, c := range []struct {
		name string
		env  map[string]string
		args []string
		want sent
		auto any
		key  bool
	}{
		{"plain", nil, []string{"-"}, sent{}, nil, false},
		{"token in a file", nil, []string{"-", "--auto-approve", "--token-file", file}, sent{token: "iapt_file"}, true, true},
		{"token in the environment", map[string]string{"INTELLIGENCE_AGENT_TOKEN": "iapt_env"}, []string{"-", "--idempotency-key", "k1"}, sent{token: "iapt_env", key: "k1"}, nil, true},
		{"a token from a session outside Paseo", map[string]string{"INTELLIGENCE_AGENT_TOKEN": "iapt_env", "CLAUDE_CODE_SESSION_ID": "s1"}, []string{"-"}, sent{token: "iapt_env", agent: "claude-session:s1"}, nil, true},
		{"a bot's turn", map[string]string{"INTELLIGENCE_BOT_TURN_ID": turn}, []string{"--auto-approve=false", "-"}, sent{turn: turn}, false, true},
		{"a bot showing a token", map[string]string{"INTELLIGENCE_BOT_TURN_ID": turn}, []string{"-", "--token-file", file}, sent{turn: turn, token: "iapt_file"}, nil, true},
	} {
		got = nil
		if code, out, errOut := run(c.env, c.args...); code != 0 || !strings.Contains(out, "applied") || len(got) != 1 {
			t.Fatalf("%s: %d %q %q, %d requests", c.name, code, out, errOut, len(got))
		}
		g := got[0]
		if g.auth != "Bearer test-host-key" || g.token != c.want.token || g.turn != c.want.turn || g.agent != c.want.agent || g.body["autoApprove"] != c.auto || (g.key != "") != c.key || c.want.key != "" && g.key != c.want.key {
			t.Errorf("%s: sent %+v", c.name, g)
		}
	}
	fail = true
	if code, _, errOut := run(nil, "-", "--auto-approve", "--token-file", file); code != 1 || !strings.Contains(errOut, "does not pre-approve") {
		t.Errorf("refused: %d %q", code, errOut)
	}
	if code, _, _ := run(nil, "-", "--token-file", filepath.Join(home, "none")); code != 1 {
		t.Errorf("a missing token file: %d", code)
	}
}
