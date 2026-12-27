package hostclient

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/paseo"
)

func setupPushRepo(t *testing.T) (originDir, mainDir, wtDir string) {
	t.Helper()
	root := t.TempDir()
	originDir = filepath.Join(root, "origin.git")
	mainDir = filepath.Join(root, "main")
	wtDir = filepath.Join(root, "wt")

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TEMPLATE_DIR="+gittest.Template(t), "GIT_TERMINAL_PROMPT=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	runGit(root, "init", "--bare", originDir)
	runGit(root, "clone", originDir, mainDir)
	runGit(mainDir, "config", "user.name", "Test")
	runGit(mainDir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(mainDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(mainDir, "add", "README.md")
	runGit(mainDir, "commit", "-m", "initial")
	runGit(mainDir, "branch", "-M", "main")
	runGit(mainDir, "push", "-u", "origin", "main")
	runGit(mainDir, "worktree", "add", "-b", "wf-work-branch", wtDir, "main")
	return originDir, mainDir, wtDir
}

func TestDevboxPushBranch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("missing_workspace_refuses_directory_fallback", func(t *testing.T) {
		t.Parallel()
		originDir, mainDir, _ := setupPushRepo(t)
		// Dirty main checkout to prove we neither commit nor push mainDir when WorkspaceID is missing.
		if err := os.WriteFile(filepath.Join(mainDir, "dirty.txt"), []byte("do not touch\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		args, _ := json.Marshal(DevboxPushBranchArgs{
			RunID:       "run-1",
			WorkspaceID: "ws-missing",
			Directory:   mainDir,
			Branch:      "wf-work-branch",
		})
		w := &Watcher{workspaces: map[string]paseo.Workspace{}}
		_, err := w.Execute(ctx, Command{ID: "c1", Kind: DevboxPushBranchKind, Args: args})
		if err == nil || !strings.Contains(err.Error(), "no workspace ws-missing") {
			t.Fatalf("err = %v, want missing workspace error", err)
		}
		// Verify origin does NOT have wf-work-branch and mainDir is still dirty (untouched).
		if out, err := exec.Command("git", "-C", originDir, "show-ref", "--verify", "refs/heads/wf-work-branch").CombinedOutput(); err == nil {
			t.Fatalf("origin unexpectedly has wf-work-branch: %s", out)
		}
		statusOut, err := exec.Command("git", "-C", mainDir, "status", "--porcelain").CombinedOutput()
		if err != nil || !strings.Contains(string(statusOut), "dirty.txt") {
			t.Fatalf("mainDir status = %q (err=%v), want dirty.txt untouched", statusOut, err)
		}
	})

	t.Run("branch_mismatch_fails_without_commit_or_push", func(t *testing.T) {
		t.Parallel()
		originDir, mainDir, _ := setupPushRepo(t)
		if err := os.WriteFile(filepath.Join(mainDir, "dirty.txt"), []byte("uncommitted\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		args, _ := json.Marshal(DevboxPushBranchArgs{
			RunID:       "run-2",
			WorkspaceID: "ws-main",
			Branch:      "wf-work-branch",
		})
		// Workspace points to mainDir which is on "main", not "wf-work-branch".
		w := &Watcher{workspaces: map[string]paseo.Workspace{
			"ws-main": {ID: "ws-main", Directory: mainDir},
		}}
		_, err := w.Execute(ctx, Command{ID: "c2", Kind: DevboxPushBranchKind, Args: args})
		if err == nil || !strings.Contains(err.Error(), `is on branch "main", want "wf-work-branch"`) {
			t.Fatalf("err = %v, want branch mismatch error", err)
		}
		if out, err := exec.Command("git", "-C", originDir, "show-ref", "--verify", "refs/heads/wf-work-branch").CombinedOutput(); err == nil {
			t.Fatalf("origin unexpectedly has wf-work-branch: %s", out)
		}
		statusOut, err := exec.Command("git", "-C", mainDir, "status", "--porcelain").CombinedOutput()
		if err != nil || !strings.Contains(string(statusOut), "dirty.txt") {
			t.Fatalf("mainDir status = %q (err=%v), want dirty.txt uncommitted", statusOut, err)
		}
	})

	t.Run("failing_commit_hook_blocks_push", func(t *testing.T) {
		t.Parallel()
		// The repository is public: the WIP commit must run the worktree's commit hooks (the
		// private-string check), and a hook refusal must stop the push.
		originDir, mainDir, wtDir := setupPushRepo(t)
		hooks := filepath.Join(filepath.Dir(mainDir), "hooks")
		if err := os.MkdirAll(hooks, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\necho refused by hook >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "-C", mainDir, "config", "core.hooksPath", hooks).CombinedOutput(); err != nil {
			t.Fatalf("set hooksPath: %v\n%s", err, out)
		}
		if err := os.WriteFile(filepath.Join(wtDir, "work.txt"), []byte("private\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		args, _ := json.Marshal(DevboxPushBranchArgs{RunID: "run-4", WorkspaceID: "ws-wt", Branch: "wf-work-branch"})
		w := &Watcher{workspaces: map[string]paseo.Workspace{"ws-wt": {ID: "ws-wt", Directory: wtDir}}}
		_, err := w.Execute(ctx, Command{ID: "c4", Kind: DevboxPushBranchKind, Args: args})
		if err == nil || !strings.Contains(err.Error(), "refused by hook") {
			t.Fatalf("err = %v, want the commit hook's refusal", err)
		}
		if out, err := exec.Command("git", "-C", originDir, "show-ref", "--verify", "refs/heads/wf-work-branch").CombinedOutput(); err == nil {
			t.Fatalf("origin unexpectedly has wf-work-branch: %s", out)
		}
	})

	t.Run("normal_path_commits_wip_and_pushes_branch", func(t *testing.T) {
		t.Parallel()
		originDir, _, wtDir := setupPushRepo(t)
		if err := os.WriteFile(filepath.Join(wtDir, "work.txt"), []byte("builder progress\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		args, _ := json.Marshal(DevboxPushBranchArgs{
			RunID:       "run-3",
			WorkspaceID: "ws-wt",
			Branch:      "wf-work-branch",
		})
		w := &Watcher{workspaces: map[string]paseo.Workspace{
			"ws-wt": {ID: "ws-wt", Directory: wtDir},
		}}
		res, err := w.Execute(ctx, Command{ID: "c3", Kind: DevboxPushBranchKind, Args: args})
		if err != nil {
			t.Fatalf("Execute devbox_push_branch: %v", err)
		}
		if res.WorkspaceID != "ws-wt" {
			t.Fatalf("WorkspaceID = %q, want ws-wt", res.WorkspaceID)
		}
		// Verify origin now has refs/heads/wf-work-branch containing work.txt.
		got, err := exec.Command("git", "-C", originDir, "show", "refs/heads/wf-work-branch:work.txt").CombinedOutput()
		if err != nil {
			t.Fatalf("origin missing pushed work.txt: %v\n%s", err, got)
		}
		if string(got) != "builder progress\n" {
			t.Fatalf("pushed work.txt = %q, want %q", got, "builder progress\n")
		}
	})
}
