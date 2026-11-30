package hostclient

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	git(main, "init", "-q", "-b", "main")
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
	if err := installWorktreeHooks(context.Background(), wt); err != nil {
		t.Fatal(err)
	}
	if got := hooksPath(t, wt); got != ".githooks" {
		t.Errorf("worktree core.hooksPath = %q, want .githooks", got)
	}
	if got := hooksPath(t, main); got != "" {
		t.Errorf("main checkout core.hooksPath = %q, want unset", got)
	}
	// installing again (a retried command) changes nothing
	if err := installWorktreeHooks(context.Background(), wt); err != nil {
		t.Fatal(err)
	}
}

func TestInstallWorktreeHooksLeavesRepositoriesWithoutThem(t *testing.T) {
	t.Parallel()
	_, wt := hookRepo(t, false)
	if err := installWorktreeHooks(context.Background(), wt); err != nil {
		t.Fatal(err)
	}
	if got := hooksPath(t, wt); got != "" {
		t.Errorf("core.hooksPath = %q, want unset", got)
	}
	if err := installWorktreeHooks(context.Background(), filepath.Join(t.TempDir(), "missing")); err != nil {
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
