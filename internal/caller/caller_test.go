package caller

import (
	"context"
	"strings"
	"testing"
	"time"
)

const uuid = "00000000-0000-4000-8000-000000000001"

func TestFromEnv(t *testing.T) {
	for _, c := range []struct {
		what string
		env  map[string]string
		want string
	}{
		{"a Paseo agent", map[string]string{"PASEO_AGENT_ID": uuid}, uuid},
		{"Claude Code outside Paseo", map[string]string{"CLAUDE_CODE_SESSION_ID": uuid}, "claude-session:" + uuid},
		{"Codex outside Paseo", map[string]string{"CODEX_THREAD_ID": uuid}, "codex-session:" + uuid},
		{"Paseo wins", map[string]string{"PASEO_AGENT_ID": "agent-1", "CLAUDE_CODE_SESSION_ID": "c", "CODEX_THREAD_ID": "x"}, "agent-1"},
		{"Claude Code before Codex", map[string]string{"CLAUDE_CODE_SESSION_ID": "c", "CODEX_THREAD_ID": "x"}, "claude-session:c"},
		{"a blank one is none", map[string]string{"PASEO_AGENT_ID": "  ", "CODEX_THREAD_ID": " x "}, "codex-session:x"},
		{"nobody", nil, ""},
	} {
		if got := FromEnv(func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("%s: %q, want %q", c.what, got, c.want)
		}
	}
}

var badNames = map[string]string{
	"a session with no id":               "claude-session:",
	"an unknown kind":                    "other-session:" + uuid,
	"two kinds":                          "claude-session:codex-session:x",
	"spaces":                             "an agent",
	"a bot, which only the server names": "bot:helper",
	"two lines":                          "agent-1\nagent-2",
	"a control character":                "agent\x00",
	"markup":                             "<b>agent</b>",
	"one character too far":              strings.Repeat("a", MaxLen+1),
}

func TestForUse(t *testing.T) {
	ctx, before := context.Background(), OldCLIsUntil.Add(-time.Second)
	old := WithUserAgent(ctx, "Go-http-client/1.1")
	for _, name := range []string{uuid, "agent-7", "claude-session:" + uuid, "codex-session:" + uuid, strings.Repeat("a", MaxLen)} {
		if got, err := ForUse(ctx, " "+name+" ", OldCLIsUntil); err != nil || got != name {
			t.Errorf("%q = %q, %v", name, got, err)
		}
	}
	for what, name := range badNames {
		if got := Clean(name); got != "" {
			t.Errorf("Clean(%s) = %q", what, got)
		}
	}
	for what, name := range badNames {
		for _, c := range []context.Context{ctx, old} { // an old CLI is no excuse for a wrong name
			if got, err := ForUse(c, name, before); err == nil || got != "" {
				t.Errorf("%s was taken: %q", what, got)
			}
		}
	}

	// Naming nobody: only a CLI from before this rule may, and only until the cutoff.
	for _, c := range []struct {
		what, agent string
		at          time.Time
		ok          bool
	}{
		{"old CLI before the cutoff", "Go-http-client/1.1", before, true},
		{"old CLI over HTTP/2", "Go-http-client/2.0", before, true},
		{"old CLI at the cutoff", "Go-http-client/1.1", OldCLIsUntil, false},
		{"this CLI", UserAgent, before, false},
		{"curl", "curl/8.0", before, false},
		{"no user agent", "", before, false},
	} {
		_, err := ForUse(WithUserAgent(ctx, c.agent), " ", c.at)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.what, err)
		}
		if err != nil {
			for _, how := range []string{"PASEO_AGENT_ID", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", Header, "claude-session:<", "codex-session:<"} {
				if !strings.Contains(err.Error(), how) {
					t.Errorf("%s: %q does not say %s", c.what, err, how)
				}
			}
			if len(err.Error()) > 500 {
				t.Errorf("%s: %d bytes do not fit the refusal column", c.what, len(err.Error()))
			}
		}
	}
}

func TestWords(t *testing.T) {
	for name, want := range map[string]string{
		"":                       "Not recorded",
		uuid:                     "Paseo agent 00000000-000",
		"claude-session:" + uuid: "Claude Code session 00000000-000",
		"codex-session:abc":      "Codex session abc",
		"bot:helper":             "Bot helper",
	} {
		if got := Words(name); got != want {
			t.Errorf("Words(%q) = %q, want %q", name, got, want)
		}
	}
}
