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
		scope, value  string
		repo, repoURL string // the run's selected checkout and V2 repository URL
		want          bool
	}{
		{AgentTokenScopeAll, "", "", "", true},
		{AgentTokenScopeRun, run, "", "", true},
		{AgentTokenScopeRun, "11111111-2222-3333-4444-000000000000", "", "", false},
		{AgentTokenScopeWorkflow, wf, "", "", true},
		{AgentTokenScopeWorkflow, run, "", "", false},
		// a checkout path binds exactly
		{AgentTokenScopeRepo, "/w/app", "/w/app/", "", true},
		{AgentTokenScopeRepo, "/w/app", "/w/application", "", false},
		{AgentTokenScopeRepo, "/w/alpha/widget", "/w/beta/widget", "", false},
		// a V2 run binds to its repository URL, across URL forms, host, owner and name strict
		{AgentTokenScopeRepo, "github.com/alpha/widget", "", "https://github.com/alpha/widget.git", true},
		{AgentTokenScopeRepo, "github.com/alpha/widget", "", "github.com/Alpha/Widget", true},
		{AgentTokenScopeRepo, "github.com/alpha/widget", "", "github.com:alpha/widget.git", true},
		{AgentTokenScopeRepo, "github.com/alpha/widget", "", "https://github.com/beta/widget", false},
		{AgentTokenScopeRepo, "github.com/alpha/widget", "", "https://example.com/alpha/widget", false},
		// with a repository URL, the checkout path does not stand in for it
		{AgentTokenScopeRepo, "/w/widget", "/w/widget", "https://github.com/alpha/widget", false},
		// a URL scope never matches a run that has only a checkout path
		{AgentTokenScopeRepo, "github.com/alpha/widget", "/w/widget", "", false},
		// a V2 run on another forge has no repo_url: its clone URL in repo binds, strictly
		{AgentTokenScopeRepo, "example.com/alpha/widget", "https://example.com/alpha/widget", "", true},
		{AgentTokenScopeRepo, "example.com/beta/widget", "https://example.com/alpha/widget", "", false},
		{AgentTokenScopeRepo, "/srv/mirror/widget", "file:///srv/mirror/widget", "", true},
		// a run that has not selected its repository is covered by no repository scope
		{AgentTokenScopeRepo, "/w/app", "", "", false},
		{"nonsense", "", "/w/app", "", false},
	}
	for _, c := range cases {
		tok := AgentToken{Scope: c.scope, ScopeValue: c.value}
		if got := agentTokenScopeMatches(tok, run, wf, c.repo, c.repoURL); got != c.want {
			t.Errorf("scope %s %q over repo %q url %q = %v, want %v", c.scope, c.value, c.repo, c.repoURL, got, c.want)
		}
	}
}

func TestCanonicalAgentTokenRepo(t *testing.T) {
	t.Parallel()
	ok := map[string]string{
		"/w/app/":                              "/w/app",
		"/w/app/../app":                        "/w/app",
		"file:///w/app":                        "/w/app",
		"github.com/alpha/widget":              "github.com/alpha/widget",
		"GitHub.com/Alpha/Widget.git":          "github.com/alpha/widget",
		"https://github.com/alpha/widget":      "github.com/alpha/widget",
		"https://github.com/alpha/widget.git/": "github.com/alpha/widget",
		"ssh://github.com:22/alpha/widget":     "github.com/alpha/widget",
		"github.com:alpha/widget.git":          "github.com/alpha/widget",
		"example.com/beta/widget":              "example.com/beta/widget",
	}
	for raw, want := range ok {
		if got, err := canonicalAgentTokenRepo(raw); err != nil || got != want {
			t.Errorf("canonicalAgentTokenRepo(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	// Bare names, owner/name without a host and relative paths could name more than one repository.
	for _, raw := range []string{"", "widget", "alpha/widget", "w/app/x", "./app", "https://github.com/alpha", "https://github.com/alpha/widget/tree/main"} {
		if got, err := canonicalAgentTokenRepo(raw); err == nil {
			t.Errorf("canonicalAgentTokenRepo(%q) = %q, want a refusal", raw, got)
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
