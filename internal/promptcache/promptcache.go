// Package promptcache names how long Claude Code keeps its prompt cache in the sessions Intelligence
// starts or routes through the gateway (README, Prompt cache lifetimes).
//
// Claude Code picks the lifetime by how it is signed in: an hour on a subscription, 5 minutes with
// an API key, and a bearer token (ANTHROPIC_AUTH_TOKEN), which the gateway's clients send, counts as
// a key. An hour's cache write costs 1.6 times a 5-minute one, so it pays only for a session that
// goes quiet for longer than 5 minutes and then goes on; one that works in a single burst keeps 5.
package promptcache

import (
	"maps"
	"slices"
	"strings"
)

// Claude Code's variables: MainEnv for the main conversation, SubagentEnv for its own subagents and
// background requests. Each takes Long or Short.
const (
	MainEnv     = "CLAUDE_CODE_PROMPT_CACHE_TTL"
	SubagentEnv = "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"

	Long  = "1h" // a session that pauses: a bot's warm one, an orchestrator, a builder, a person's
	Short = "5m" // a session of one burst: an isolated routine, a checker, a schedule's
)

// Env is the environment of a Claude Code session whose main conversation caches for ttl. Its
// subagents work in one burst, so they always get Short.
func Env(ttl string) map[string]string {
	return map[string]string{MainEnv: ttl, SubagentEnv: Short}
}

// Default is env with Env(ttl)'s variables added where env does not set them: a lifetime the launch
// names wins.
func Default(env []string, ttl string) []string {
	add := Env(ttl)
	out := make([]string, 0, len(env)+len(add))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if _, ours := add[k]; ours {
			if v == "" {
				continue // names none
			}
			delete(add, k)
		}
		out = append(out, kv)
	}
	for _, k := range slices.Sorted(maps.Keys(add)) {
		out = append(out, k+"="+add[k])
	}
	return out
}
