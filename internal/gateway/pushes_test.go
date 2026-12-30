package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/gitproxy"
)

type takeAll struct{ pushed []gitproxy.Push }

func (r *takeAll) Target(context.Context, int64, string, string) (string, error) { return "main", nil }
func (r *takeAll) Check(_ context.Context, p gitproxy.Push) error {
	if p.Ref == "refs/heads/main" {
		return gitproxy.Refused("Not pushed. Run: git push origin HEAD:merge/main/" + p.Run)
	}
	return nil
}
func (r *takeAll) Accept(_ context.Context, p gitproxy.Push, _ gitproxy.Commits) error {
	r.pushed = append(r.pushed, p)
	return nil
}

type tokenGrants map[string]gatewayauth.Grant

func (g tokenGrants) Verify(_ context.Context, tok, _ string) (gatewayauth.Grant, error) {
	if grant, ok := g[tok]; ok {
		return grant, nil
	}
	return gatewayauth.Grant{}, errors.New("no such token")
}

// Origin is the gateway: with real Git on both ends a run reads its repository from GitHub through it, and what it
// pushes stays here, whatever it pushes. GitHub hears of no push, and is never asked for a login that can write.
func TestARunsOriginReadsGitHubAndKeepsItsPushes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git := func(at string, args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = at
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	must := func(at string, args ...string) string {
		t.Helper()
		out, err := git(at, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return out
	}
	bare := filepath.Join(dir, "acme", "widgets.git")
	must(dir, "init", "-q", "--bare", "--initial-branch=main", bare)
	must(bare, "config", "http.receivepack", "true") // GitHub would take a push, had anybody sent it one
	must(bare, "config", "uploadpack.allowFilter", "true")
	seed := filepath.Join(dir, "seed")
	must(dir, "clone", "-q", bare, seed)
	must(seed, "commit", "-q", "--allow-empty", "-m", "first")
	must(seed, "push", "-q", "origin", "HEAD:main")

	backend := strings.TrimSpace(must(dir, "--exec-path")) + "/git-http-backend"
	if _, err := os.Stat(backend); err != nil {
		t.Skip("this Git has no http-backend")
	}
	read, write := newAccessToken(t), newAccessToken(t)
	var mu sync.Mutex
	var asked []string
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pass, _ := r.BasicAuth()
		mu.Lock()
		asked = append(asked, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		if pass != read {
			http.Error(w, "login", http.StatusForbidden)
			return
		}
		(&cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + dir, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=x", "GIT_CONFIG_GLOBAL=/dev/null"}}).ServeHTTP(w, r)
	}))
	t.Cleanup(github.Close)
	up, _ := url.Parse(github.URL)

	rules := &takeAll{}
	source := &fakeSecrets{values: map[string]Secret{"git/acme/widgets": {value: read}, "git-push/acme/widgets": {value: write}}}
	run := "igt_" + strings.Repeat("r", 43)
	routes := &SecretRoutes{WhoIs: &fakeWhoIs{host: "host-a"}, Source: source, GitHubUpstream: up, Logf: t.Logf,
		Verifier: tokenGrants{run: {AccountID: 1, RunID: "run-1", CredentialID: "c", Host: "host-a", Routes: []string{"git"}}}, Leases: &DBLandLeases{},
		Pushes: &gitproxy.Server{Dir: t.TempDir(), Rules: rules, Logf: t.Logf}}
	gw := httptest.NewServer(routes)
	t.Cleanup(gw.Close)
	// As in a container: Git talks to the relay on loopback and holds no login, and the relay puts the run's token on.
	at, _ := url.Parse(gw.URL)
	relay := httptest.NewServer(&gatewayrelay.Relay{Gateway: at, Token: func(context.Context) (string, error) { return run, nil }, Logf: t.Logf})
	t.Cleanup(relay.Close)
	origin := relay.URL + "/git/acme/widgets.git"

	work := filepath.Join(dir, "work")
	must(dir, "clone", "-q", "--filter=blob:none", origin, work)
	must(work, "commit", "-q", "--allow-empty", "-m", "mine")
	head := must(work, "rev-parse", "HEAD")
	if out, err := git(work, "push", "origin", "HEAD:main"); err == nil || !strings.Contains(out, "git push origin HEAD:merge/main/run-1") {
		t.Fatalf("a push to main: %v\n%s", err, out)
	}
	must(work, "push", "-q", "origin", "HEAD:merge/main/run-1")
	if len(rules.pushed) != 1 || rules.pushed[0].SHA != head || rules.pushed[0].Repo != "github.com/acme/widgets" || rules.pushed[0].Account != 1 {
		t.Fatalf("kept %+v", rules.pushed)
	}
	if refs := must(bare, "for-each-ref", "--format=%(refname)"); refs != "refs/heads/main" {
		t.Fatalf("GitHub has %s", refs)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, a := range asked {
		if strings.Contains(a, "receive-pack") {
			t.Fatalf("GitHub was asked to take a push: %q", asked)
		}
	}
	for _, q := range source.requests() {
		if q.Push {
			t.Fatal("a login that can write was asked for")
		}
	}

	// Without the private server, as before: a run's push is refused.
	routes.Pushes = nil
	resp, err := http.Get(origin + "/info/refs?service=git-receive-pack")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no private server: %d", resp.StatusCode)
	}
}
