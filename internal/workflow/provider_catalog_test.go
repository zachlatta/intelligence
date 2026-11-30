package workflow

import "testing"

// A start error naming a provider the host's daemon has disabled or lacks is permanent there; a
// transient one (a daemon down, a provider whose CLI is briefly unavailable) is not.
func TestMissingProvider(t *testing.T) {
	t.Parallel()
	for msg, want := range map[string]string{
		"agent.create.request: Provider 'antigravity' is disabled": "antigravity",
		"Provider 'antigravity' is not installed":                  "antigravity",
		`provider "codex" is not enabled on this daemon`:           "codex",
		"unknown provider 'Claude'":                                "claude",
		"daemon unavailable":                                       "",
		"provider unavailable":                                     "",
		"spawn agy ENOENT":                                         "",
		"temporary error":                                          "",
	} {
		if got := missingProvider(msg); got != want {
			t.Errorf("missingProvider(%q) = %q, want %q", msg, got, want)
		}
	}
}
