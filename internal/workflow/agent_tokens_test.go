package workflow

import (
	"slices"
	"testing"
	"time"
)

func TestAgentTokenScopeMatches(t *testing.T) {
	t.Parallel()
	run, wf := "11111111-2222-3333-4444-555555555555", "99999999-8888-7777-6666-555555555555"
	cases := []struct {
		scope, value string
		repos        []string
		want         bool
	}{
		{AgentTokenScopeAll, "", nil, true},
		{AgentTokenScopeRun, run, nil, true},
		{AgentTokenScopeRun, "11111111-2222-3333-4444-000000000000", nil, false},
		{AgentTokenScopeWorkflow, wf, nil, true},
		{AgentTokenScopeWorkflow, run, nil, false},
		{AgentTokenScopeRepo, "/w/app", []string{"/w/app/"}, true},
		{AgentTokenScopeRepo, "app", []string{"/w/app"}, true},
		{AgentTokenScopeRepo, "/w/app", []string{"/w/application"}, false},
		{AgentTokenScopeRepo, "github.com/example/app", []string{"/w/other", "", "github.com/example/app.git"}, true},
		{AgentTokenScopeRepo, "/w/app", []string{"", ""}, false},
		{"nonsense", "", nil, false},
	}
	for _, c := range cases {
		tok := AgentToken{Scope: c.scope, ScopeValue: c.value}
		if got := agentTokenScopeMatches(tok, run, wf, c.repos...); got != c.want {
			t.Errorf("scope %s %q over %q = %v, want %v", c.scope, c.value, c.repos, got, c.want)
		}
	}
}

func TestNormalizeAgentTokenActionsAndTTL(t *testing.T) {
	t.Parallel()
	got, err := normalizeAgentTokenActions([]string{" input", "APPROVE", "input", ""})
	if err != nil || !slices.Equal(got, []string{"approve", "input"}) {
		t.Errorf("actions = %v, %v", got, err)
	}
	for _, bad := range [][]string{nil, {""}, {"merge"}} {
		if _, err := normalizeAgentTokenActions(bad); err == nil {
			t.Errorf("actions %q accepted", bad)
		}
	}
	now := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)
	for raw, want := range map[string]int{"": 3600, "1h": 3600, "90m": 5400, "7d": 7 * 86400, "30d": 30 * 86400} {
		if got, err := normalizeAgentTokenTTL(raw, now); err != nil || got != want {
			t.Errorf("ttl %q = %d, %v; want %d", raw, got, err, want)
		}
	}
	for _, bad := range []string{"31d", "-1h", "soon"} {
		if _, err := normalizeAgentTokenTTL(bad, now); err == nil {
			t.Errorf("ttl %q accepted", bad)
		}
	}
}
