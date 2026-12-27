package hostclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/paseo"
)

func hookRepo(t *testing.T, withHooks bool) (main, worktree string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	main = filepath.Join(root, "main")
	worktree = filepath.Join(root, "wt")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=someone", "-c", "user.email=someone@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	os.MkdirAll(main, 0o755)
	git(main, "init", "-q", "--template="+gittest.Template(t), "-b", "main")
	os.WriteFile(filepath.Join(main, "README.md"), []byte("x\n"), 0o644)
	if withHooks {
		os.MkdirAll(filepath.Join(main, ".githooks"), 0o755)
		os.WriteFile(filepath.Join(main, ".githooks", "pre-commit"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	}
	git(main, "add", ".")
	git(main, "commit", "-q", "-m", "base")
	git(main, "worktree", "add", "-q", "-b", "run", worktree)
	return main, worktree
}

func hooksPath(t *testing.T, dir string) string {
	t.Helper()
	out, _ := exec.Command("git", "-C", dir, "config", "--get", "core.hooksPath").Output()
	return strings.TrimSpace(string(out))
}

// A repository that ships .githooks gets them in a workflow's worktree, so its commit hooks (the
// preflight private check) run there; the main checkout and other worktrees keep their own hooks.
func TestInstallWorktreeHooksSetsThisWorktreesHooksPath(t *testing.T) {
	t.Parallel()
	main, wt := hookRepo(t, true)
	if err := (&Watcher{}).installWorktreeHooks(context.Background(), wt, ""); err != nil {
		t.Fatal(err)
	}
	if got := hooksPath(t, wt); got != ".githooks" {
		t.Errorf("worktree core.hooksPath = %q, want .githooks", got)
	}
	if got := hooksPath(t, main); got != "" {
		t.Errorf("main checkout core.hooksPath = %q, want unset", got)
	}
	// installing again (a retried command) changes nothing
	if err := (&Watcher{}).installWorktreeHooks(context.Background(), wt, ""); err != nil {
		t.Fatal(err)
	}
}

func TestInstallWorktreeHooksLeavesRepositoriesWithoutThem(t *testing.T) {
	t.Parallel()
	_, wt := hookRepo(t, false)
	if err := (&Watcher{}).installWorktreeHooks(context.Background(), wt, ""); err != nil {
		t.Fatal(err)
	}
	if got := hooksPath(t, wt); got != "" {
		t.Errorf("core.hooksPath = %q, want unset", got)
	}
	if err := (&Watcher{}).installWorktreeHooks(context.Background(), filepath.Join(t.TempDir(), "missing"), ""); err != nil {
		t.Errorf("a directory that is not there: %v", err)
	}
}

// A workflow's orchestrator worktree gets the hooks when the host makes it, before its agent runs.
func TestCreateWorkflowWorkspaceInstallsHooks(t *testing.T) {
	main, _ := hookRepo(t, true)
	// the fake daemon reports <cwd>-worktrees/<branch> as the new worktree; make it a real one
	created := main + "-worktrees/wf-run"
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "-q", "-b", "wf-run", created).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	d := daemon(t)
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })
	raw, err := json.Marshal(CreateWorkspaceArgs{Cwd: main, Worktree: true, Branch: "wf-run", Base: "main",
		Agent: &CreateAgentArgs{Provider: "claude", Labels: map[string]string{"intelligence.run": "run", "intelligence.role": "orchestrator"}}})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := execute(t, w, CreateWorkspaceKind, string(raw)); err != nil || res.WorkspaceID == "" {
		t.Fatalf("workspace creation: %+v, %v", res, err)
	}
	if got := hooksPath(t, created); got != ".githooks" {
		t.Errorf("worktree core.hooksPath = %q, want .githooks", got)
	}
}

// gitIn runs git in dir as someone, and returns its output and error.
func gitIn(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=someone", "-c", "user.email=someone@example.com",
		"-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// stubCheck is a stand-in for `intelligence commit-check`: it refuses a message holding
// "refuse-me" and records each call.
func stubCheck(t *testing.T) (command, calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	script := filepath.Join(dir, "check")
	body := "#!/bin/sh\necho \"$1\" >> '" + calls + "'\n" +
		"if [ \"$1\" = commit-msg ] && grep -q refuse-me \"$2\"; then echo 'write \"a run\" instead' >&2; exit 1; fi\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return "'" + script + "'", calls
}

func visibilityByName(_ context.Context, origin string) string {
	switch {
	case strings.Contains(origin, "public"):
		return "public"
	case strings.Contains(origin, "private"):
		return "private"
	}
	return ""
}

// A public repository's workflow worktree gets the host's commit hooks: they run the host's check
// (the account's run ids, private repositories and hosts), then the repository's own hook, so a
// repository that ships .githooks keeps them. The worktree records its run for the check.
func TestPublicWorktreeGetsTheHostsHooks(t *testing.T) {
	for _, withHooks := range []bool{true, false} {
		main, wt := hookRepo(t, withHooks)
		if _, err := gitIn(main, "remote", "add", "origin", "https://github.com/example-org/example-public.git"); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(t.TempDir(), "repo-hook-ran")
		own := "#!/bin/sh\ntouch '" + marker + "'\n"
		if withHooks {
			os.WriteFile(filepath.Join(wt, ".githooks", "pre-commit"), []byte(own), 0o755)
		} else {
			common, _ := gitIn(main, "rev-parse", "--absolute-git-dir")
			os.MkdirAll(filepath.Join(common, "hooks"), 0o755)
			os.WriteFile(filepath.Join(common, "hooks", "pre-commit"), []byte(own), 0o755)
		}
		command, calls := stubCheck(t)
		hooksDir := filepath.Join(t.TempDir(), "commit-hooks")
		w := &Watcher{Visibility: visibilityByName, HostHooks: &HostHooks{Dir: hooksDir, Command: command}}
		run := "a1b2c3d4-e5f6-4a0b-8c9d-0e1f2a3b4c5d"
		if err := w.installWorktreeHooks(context.Background(), wt, run); err != nil {
			t.Fatal(err)
		}
		if got := hooksPath(t, wt); got != hooksDir {
			t.Errorf(".githooks %v: worktree core.hooksPath = %q, want %q", withHooks, got, hooksDir)
		}
		if got := hooksPath(t, main); got != "" {
			t.Errorf("main checkout core.hooksPath = %q, want unset", got)
		}
		if got, _ := gitIn(wt, "config", "--get", "intelligence.run"); got != run {
			t.Errorf("intelligence.run = %q, want %q", got, run)
		}
		os.WriteFile(filepath.Join(wt, "x.txt"), []byte("x\n"), 0o644)
		gitIn(wt, "add", "x.txt")
		out, err := gitIn(wt, "commit", "-q", "-m", "refuse-me please")
		if err == nil || !strings.Contains(out, `"a run"`) {
			t.Errorf("a refused message committed: %v\n%s", err, out)
		}
		if out, err := gitIn(wt, "commit", "-q", "-m", "fine"); err != nil {
			t.Fatalf("a clean commit refused: %v\n%s", err, out)
		}
		if b, _ := os.ReadFile(calls); !strings.Contains(string(b), "pre-commit\n") || !strings.Contains(string(b), "commit-msg\n") {
			t.Errorf("check calls = %q, want pre-commit and commit-msg", b)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Errorf(".githooks %v: the repository's own pre-commit did not run", withHooks)
		}
	}
}

// A private repository, or one whose visibility is unknown (not on GitHub, or GitHub did not
// answer), keeps its own hooks: the host's check is for public repositories only.
func TestPrivateOrUnknownWorktreeKeepsItsOwnHooks(t *testing.T) {
	for _, origin := range []string{"https://github.com/example-org/example-private.git", "https://git.example.com/example-org/x.git"} {
		main, wt := hookRepo(t, true)
		gitIn(main, "remote", "add", "origin", origin)
		command, _ := stubCheck(t)
		w := &Watcher{Visibility: visibilityByName, HostHooks: &HostHooks{Dir: filepath.Join(t.TempDir(), "h"), Command: command}}
		if err := w.installWorktreeHooks(context.Background(), wt, "run"); err != nil {
			t.Fatal(err)
		}
		if got := hooksPath(t, wt); got != ".githooks" {
			t.Errorf("%s: core.hooksPath = %q, want .githooks", origin, got)
		}
	}
}

// GitHub says whether a repository is public with no credentials: a public one answers, a private
// one is not found. Anything else, and a remote not on GitHub, is unknown.
func TestGitHubVisibility(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("sent credentials")
		}
		switch r.URL.Path {
		case "/example-org/example-public":
			w.WriteHeader(http.StatusOK)
		case "/example-org/example-private":
			http.NotFound(w, r)
		default:
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	t.Cleanup(srv.Close)
	v := GitHubVisibility(srv.Client(), srv.URL)
	for origin, want := range map[string]string{
		"https://github.com/example-org/example-public.git":    "public",
		"git" + "@github.com:example-org/example-private.git":  "private",
		"ssh://git" + "@github.com/example-org/example-public": "public",
		"https://github.com/example-org/limited":               "",
		"https://git.example.com/example-org/example-public":   "",
		"": "",
	} {
		if got := v(context.Background(), origin); got != want {
			t.Errorf("%q: %q, want %q", origin, got, want)
		}
	}
}

// Reported projects carry their visibility once it is known, so the server knows which
// repositories are private; a lookup never holds up a report.
func TestProjectsReportTheirVisibility(t *testing.T) {
	main, _ := hookRepo(t, false)
	gitIn(main, "remote", "add", "origin", "https://github.com/example-org/example-private.git")
	w := &Watcher{Visibility: visibilityByName}
	raw := []paseo.Project{{ID: "p", Name: "x", Kind: "git", Directory: main}}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := w.enrichProjects(context.Background(), raw)
		if len(got) == 1 && got[0].Visibility == "private" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("projects = %+v, want visibility private", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
