package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A host runner may set neither HOST_RUNNER_GIT_NAME nor HOST_RUNNER_GIT_EMAIL. The container's
// agents still commit and rebase: the runner falls back to a non-personal service identity for
// whichever is missing, and keeps what the host set.
func TestConfigFromEnvDefaultsAServiceGitIdentity(t *testing.T) {
	t.Parallel()
	env := map[string]string{EnvRunID: testRun, EnvRepo: "https://github.com/example-org/example-repo", EnvBranch: "wf-1"}
	get := func(k string) string { return env[k] }
	c, err := ConfigFromEnv(get)
	if err != nil {
		t.Fatal(err)
	}
	if c.GitName != DefaultGitName || c.GitEmail != DefaultGitEmail {
		t.Fatalf("identity %q <%q>, want the service identity", c.GitName, c.GitEmail)
	}
	if !strings.HasSuffix(DefaultGitEmail, "@example.com") {
		t.Fatalf("the service email %q must be at the reserved example.com", DefaultGitEmail)
	}
	env[EnvGitName] = "Run Bot"
	if c, _ = ConfigFromEnv(get); c.GitName != "Run Bot" || c.GitEmail != DefaultGitEmail {
		t.Fatalf("a configured name only: %q <%q>", c.GitName, c.GitEmail)
	}
	env[EnvGitEmail] = "run@example.com"
	if c, _ = ConfigFromEnv(get); c.GitName != "Run Bot" || c.GitEmail != "run@example.com" {
		t.Fatalf("a configured identity: %q <%q>", c.GitName, c.GitEmail)
	}
}

// With no identity from the host, and none in the environment or any global or system config,
// a prepared checkout commits and rebases as the service identity.
func TestPreparedCheckoutCommitsAndRebasesWithoutAHostIdentity(t *testing.T) {
	t.Parallel()
	repo := origin(t)
	env := map[string]string{EnvRunID: testRun, EnvRepo: repo, EnvBranch: "wf-task-1"}
	c, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	c.IO, c.Work, c.SecretDir = filepath.Join(root, "io"), filepath.Join(root, "work"), filepath.Join(root, "secrets")
	var base []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "GIT_") || k == "EMAIL" || k == "HOME" || k == "XDG_CONFIG_HOME" {
			continue
		}
		base = append(base, kv)
	}
	c.Environ = append(base, "GIT_CONFIG_NOSYSTEM=1")
	if err := os.MkdirAll(c.IO, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := Prepare(t.Context(), &c)
	if err != nil {
		t.Fatal(err)
	}
	gitEnv := c.gitEnv()
	run := func(args ...string) string {
		t.Helper()
		out, err := git(t.Context(), gitEnv, st.Repo, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if id := run("var", "GIT_COMMITTER_IDENT"); !strings.HasPrefix(id, DefaultGitName+" <"+DefaultGitEmail+">") {
		t.Fatalf("committer %q", id)
	}
	if err := os.WriteFile(filepath.Join(st.Repo, "feature.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "feature.txt")
	run("commit", "-q", "-m", "feature")
	// main moves on: the run's branch rebases onto it.
	run("checkout", "-q", "-b", "other", "origin/main")
	if err := os.WriteFile(filepath.Join(st.Repo, "other.txt"), []byte("y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "other.txt")
	run("commit", "-q", "-m", "other")
	run("checkout", "-q", "wf-task-1")
	run("rebase", "-q", "other")
	if got := run("log", "-1", "--format=%an <%ae>|%cn <%ce>"); got != DefaultGitName+" <"+DefaultGitEmail+">|"+DefaultGitName+" <"+DefaultGitEmail+">" {
		t.Fatalf("rebased commit by %q", got)
	}
}
