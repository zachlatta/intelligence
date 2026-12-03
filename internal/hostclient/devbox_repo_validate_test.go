package hostclient

import (
	"strings"
	"testing"
)

func TestValidateDevboxRepoAcceptsGitHubOnlyWithoutCredentials(t *testing.T) {
	t.Parallel()
	ok := map[string]string{
		"org-b/my-repo":                           "org-b/my-repo",
		"org-b/my-repo.git":                       "org-b/my-repo",
		"https://github.com/org-b/my-repo":        "org-b/my-repo",
		"https://github.com/org-b/my-repo.git":    "org-b/my-repo",
		"git@" + "github.com:org-b/my-repo.git":   "org-b/my-repo",
		"ssh://git@" + "github.com/org-b/my-repo": "org-b/my-repo",
	}
	for in, want := range ok {
		slug, cloneURL, err := ValidateDevboxRepo(in, false)
		if err != nil || slug != want || cloneURL != "https://github.com/"+want+".git" {
			t.Errorf("ValidateDevboxRepo(%q) = %q, %q, %v; want %q", in, slug, cloneURL, err, want)
		}
	}
	bad := []string{
		"",
		"--upload-pack=x",
		"org/../etc",
		"https://user:" + "pw@" + "github.com/org/repo",
		"ssh://git:" + "pw@" + "github.com/org/repo",
		"https://example.com/org/repo",
		"git@example.com:org/repo.git",
		"https://github.com/org/repo?x=1",
		"/srv/local/org/repo",
		"file:///srv/local/org/repo",
		"org/repo name",
	}
	for _, in := range bad {
		if slug, _, err := ValidateDevboxRepo(in, false); err == nil {
			t.Errorf("ValidateDevboxRepo(%q) = %q, want an error", in, slug)
		}
	}
}

func TestResolveDevboxRepoDirStaysInsideHomeAndOutOfSecrets(t *testing.T) {
	t.Parallel()
	home := "/home/someone"
	ok := map[[2]string]string{
		{"org/repo", ""}:                       "/home/someone/dev/org/repo",
		{"org/repo", "~/dev/other/repo"}:       "/home/someone/dev/other/repo",
		{"org/repo", "/home/someone/src/repo"}: "/home/someone/src/repo",
		{"org/repo", "/home/someone/dev/./x/"}: "/home/someone/dev/x",
	}
	for in, want := range ok {
		got, err := ResolveDevboxRepoDir(home, in[0], in[1])
		if err != nil || got != want {
			t.Errorf("ResolveDevboxRepoDir(%q, %q) = %q, %v; want %q", in[0], in[1], got, err, want)
		}
	}
	bad := []string{
		"/home/someone",
		"~/",
		"/home/someone/../other/repo",
		"~/../other/repo",
		"/etc/repo",
		"relative/repo",
		"~/.ssh/repo",
		"~/.config/intelligence",
		"~/.claude/x",
		"~/.codex/x",
		"~/.gemini/x",
	}
	for _, dir := range bad {
		if got, err := ResolveDevboxRepoDir(home, "org/repo", dir); err == nil {
			t.Errorf("ResolveDevboxRepoDir(%q) = %q, want an error", dir, got)
		}
	}
	if _, err := ResolveDevboxRepoDir("", "org/repo", ""); err == nil || !strings.Contains(err.Error(), "home") {
		t.Errorf("empty home: err = %v, want a home error", err)
	}
}
