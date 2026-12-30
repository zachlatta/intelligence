package runner

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// In a run's container origin is the gateway to git, and the repository's own address to whoever asks what it is.
func TestOriginIsTheGateway(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	c := &Config{Repo: "https://github.com/acme/widgets", Work: work, IO: t.TempDir(), Environ: append(os.Environ(), "INTELLIGENCE_GATEWAY_PROXY=")}
	if err := os.MkdirAll(c.home(), 0o700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(work, "widgets")
	gitT(t, work, "init", "-q", repo)
	gitT(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets")
	for _, relay := range []string{"127.0.0.1:1111", "127.0.0.1:1111", "127.0.0.1:2222"} { // a container that started again has another port
		c.relay = relay
		if err := errors.Join(c.configureGit(t.Context()), c.originThroughGateway(t.Context())); err != nil {
			t.Fatal(err)
		}
	}
	url := func(args ...string) string {
		t.Helper()
		out, err := git(t.Context(), c.gitEnv(), repo, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const proxy = "http://127.0.0.1:2222/git/acme/widgets.git"
	if fetch, push := url("remote", "get-url", "origin"), url("remote", "get-url", "--push", "origin"); fetch != proxy || push != proxy {
		t.Fatalf("origin fetches from %s and pushes to %s", fetch, push)
	}
	if got := url("config", "remote.origin.url"); got != "https://github.com/acme/widgets.git" {
		t.Fatalf("the repository's address is %s", got)
	}
	for _, other := range []string{"https://github.com/acme/widgets2", "https://github.com/acme/widgets2.git", "https://github.com/acme/other.git"} {
		if got := url("ls-remote", "--get-url", other); got != other {
			t.Fatalf("%s goes to %s", other, got)
		}
	}
}
