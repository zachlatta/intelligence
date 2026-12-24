package secretbroker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// The access check says whether the App reaches a repository, and where to add it when not. It
// mints no token and keeps nothing: no lease, event or derived credential.
func TestGitHubAccess(t *testing.T) {
	t.Parallel()
	const acmeSettings = "https://github.com/organizations/acme/settings/installations/42"
	for _, tc := range []struct {
		name, repo, status, reason, settings string
		mut                                  func(*fixture, *fakeGitHub)
	}{
		{name: "allowed", repo: "github.com/Acme/App.git", status: GitHubAllowed, settings: acmeSettings},
		{name: "not selected", repo: "github.com/acme/other", status: GitHubDenied, reason: "does not include", settings: acmeSettings,
			mut: func(_ *fixture, g *fakeGitHub) { g.excluded = map[string]bool{"acme/other": true} }},
		{name: "not installed", repo: "github.com/example/demo", status: GitHubDenied, reason: "not installed on example",
			settings: "https://github.com/apps/example-app/installations/new"},
		{name: "suspended", repo: "github.com/acme/app", status: GitHubDenied, reason: "suspended", settings: acmeSettings,
			mut: func(_ *fixture, g *fakeGitHub) { g.suspended = true }},
		{name: "no contents", repo: "github.com/acme/app", status: GitHubDenied, reason: "contents", settings: acmeSettings,
			mut: func(_ *fixture, g *fakeGitHub) { g.perms = map[string]string{"metadata": "read"} }},
		{name: "no app", repo: "github.com/acme/app", status: GitHubUnconfigured, reason: "BROKER_GITHUB_APP_ID", settings: GitHubInstallationsPage,
			mut: func(f *fixture, _ *fakeGitHub) { f.b.GitHub = nil }},
		{name: "wrong key", repo: "github.com/acme/app", status: GitHubUnconfigured, reason: "does not accept", settings: GitHubInstallationsPage,
			mut: func(f *fixture, g *fakeGitHub) { g.appID = "654321" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, gh := githubSetup(t)
			if tc.mut != nil {
				tc.mut(&f, gh)
			}
			before := f.events(t, "mint") + f.events(t, "fetch") + f.events(t, "deny")
			got, err := f.b.GitHubAccess(ctx, 1, tc.repo)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != tc.status || !strings.Contains(got.Reason, tc.reason) || got.SettingsURL != tc.settings ||
				got.Repo != strings.TrimSuffix(strings.ToLower(tc.repo), ".git") {
				t.Fatalf("got %+v", got)
			}
			if (got.Reason == "") != (tc.status == GitHubAllowed) {
				t.Fatalf("reason %q for %s", got.Reason, got.Status)
			}
			b, _ := json.Marshal(got)
			if strings.Contains(string(b), "eyJ") || strings.Contains(string(b), "ghs_") {
				t.Fatalf("the answer holds a token: %s", b)
			}
			if mints, deletes, _ := gh.state(); len(mints) != 0 || deletes != 0 {
				t.Fatalf("minted %d, deleted %d", len(mints), deletes)
			}
			if after := f.events(t, "mint") + f.events(t, "fetch") + f.events(t, "deny"); after != before {
				t.Fatalf("%d events, had %d", after, before)
			}
		})
	}
}

// An account with no sealed App key has no App; a repository that is not GitHub's is a bad request;
// and GitHub being down is an error, never "denied", and carries no token.
func TestGitHubAccessCannotSay(t *testing.T) {
	t.Parallel()
	f, gh := githubSetup(t)
	got, err := f.b.GitHubAccess(ctx, 2, "github.com/acme/app")
	if err != nil || got.Status != GitHubUnconfigured || !strings.Contains(got.Reason, GitHubAppKeyRoot) {
		t.Fatalf("no key: %+v %v", got, err)
	}
	for _, repo := range []string{"", "acme/app", "gitlab.com/acme/app", "github.com/acme", "github.com/acme/app/x", "github.com/../app"} {
		if _, err := f.b.GitHubAccess(ctx, 1, repo); !errors.Is(err, ErrBadRequest) {
			t.Errorf("%q: %v", repo, err)
		}
	}
	gh.mu.Lock()
	gh.down = true
	gh.mu.Unlock()
	if _, err := f.b.GitHubAccess(ctx, 1, "github.com/acme/app"); !errors.Is(err, ErrGitHub) || strings.Contains(err.Error(), "eyJ") {
		t.Fatalf("down: %v", err)
	}
	gh.srv.Close()
	if _, err := f.b.GitHubAccess(ctx, 1, "github.com/acme/app"); !errors.Is(err, ErrGitHub) || strings.Contains(err.Error(), "eyJ") {
		t.Fatalf("unreachable: %v", err)
	}
}

// A settings link is GitHub's own page or the list of installations, whatever the API answered.
func TestGitHubPage(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://github.com/settings/installations/7": "https://github.com/settings/installations/7",
		"http://github.com/settings/installations/7":  GitHubInstallationsPage,
		"https://github.com.example.com/x":            GitHubInstallationsPage,
		"https://" + "user@" + "github.com/x":         GitHubInstallationsPage,
		"javascript:alert(1)":                         GitHubInstallationsPage,
		"":                                            GitHubInstallationsPage,
	} {
		if got := githubPage(in); got != want {
			t.Errorf("githubPage(%q) = %q", in, got)
		}
	}
}

func TestGitHubAccessOverTheSocket(t *testing.T) {
	t.Parallel()
	f, gh := githubSetup(t)
	path := filepath.Join(t.TempDir(), "b.sock")
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Serve(srvCtx, f.b, ln, "test") }()
	t.Cleanup(func() { stop(); <-done })
	c := NewClient(path)
	got, err := c.GitHubAccess(ctx, 1, "github.com/acme/app")
	if err != nil || got.Status != GitHubAllowed || got.Repo != "github.com/acme/app" {
		t.Fatalf("%+v %v", got, err)
	}
	if got, err = c.GitHubAccess(ctx, 1, "github.com/example/demo"); err != nil || got.Status != GitHubDenied || got.SettingsURL == "" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := c.GitHubAccess(ctx, 1, "not a repository"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("bad: %v", err)
	}
	gh.mu.Lock()
	gh.down = true
	gh.mu.Unlock()
	if got, err := c.GitHubAccess(ctx, 1, "github.com/acme/app"); err == nil {
		t.Fatalf("down: %+v", got)
	}
	// The wire answer itself holds no token.
	rec := httptest.NewRecorder()
	Handler(f.b, "test").ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/github/access", strings.NewReader(`{"account_id":1,"repo":"github.com/acme/app"}`)))
	if strings.Contains(rec.Body.String(), "eyJ") || strings.Contains(rec.Body.String(), "ghs_") {
		t.Fatalf("the answer holds a token: %s", rec.Body)
	}
}
