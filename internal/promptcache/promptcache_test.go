package promptcache

import (
	"maps"
	"slices"
	"testing"
)

func TestEnvKeepsSubagentsOnTheShortTTL(t *testing.T) {
	t.Parallel()
	for _, ttl := range []string{Long, Short} {
		want := map[string]string{"CLAUDE_CODE_PROMPT_CACHE_TTL": ttl, "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL": "5m"}
		if got := Env(ttl); !maps.Equal(got, want) {
			t.Errorf("Env(%s) = %v, want %v", ttl, got, want)
		}
	}
}

// A TTL the launch already names wins, each variable on its own; an empty one names none.
func TestDefaultKeepsWhatTheLaunchNames(t *testing.T) {
	t.Parallel()
	env := []string{"A=b", "CLAUDE_CODE_PROMPT_CACHE_TTL=5m"}
	want := []string{"A=b", "CLAUDE_CODE_PROMPT_CACHE_TTL=5m", "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL=5m"}
	if got := Default(env, Long); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	want = []string{"CLAUDE_CODE_PROMPT_CACHE_TTL=1h", "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL=5m"}
	if got := Default([]string{"CLAUDE_CODE_PROMPT_CACHE_TTL="}, Long); !slices.Equal(got, want) {
		t.Errorf("empty: got %v, want %v", got, want)
	}
}
