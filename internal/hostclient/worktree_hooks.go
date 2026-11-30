package hostclient

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// worktreeHooksDir is where a repository keeps the commit hooks its workflow worktrees run
// (Intelligence's own: preflight's private check, so a private string never enters history).
const worktreeHooksDir = ".githooks"

// installWorktreeHooks points the git worktree at dir at its repository's .githooks, if it ships
// one. The setting is the worktree's own (extensions.worktreeConfig, config --worktree), so the
// main checkout and other worktrees keep their hooks. A dir with no .githooks is left alone.
func installWorktreeHooks(ctx context.Context, dir string) error {
	if info, err := os.Stat(filepath.Join(dir, worktreeHooksDir)); err != nil || !info.IsDir() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, args := range [][]string{
		{"config", "extensions.worktreeConfig", "true"},
		{"config", "--worktree", "core.hooksPath", worktreeHooksDir},
	} {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.WaitDelay = time.Second
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}
