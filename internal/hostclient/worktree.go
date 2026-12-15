package hostclient

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxReadGitFileBytes caps read_git_file blob responses so they stay well within WebSocket frame limits.
const MaxReadGitFileBytes = 512 * 1024

// ReadGitFile refreshes origin's default branch tracking ref in a.Directory without changing the
// checkout, index, HEAD, or local branches. It verifies a.Commit is an ancestor of that remote
// default branch and that a.Path at a.Commit has the exact same Git blob as the current tip of
// origin's default branch (refusing stale/replayed outlines), then returns the UTF-8 blob contents.
func ReadGitFile(ctx context.Context, a ReadGitFileArgs) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	base := refreshWorkflowBase(ctx, a.Directory)
	if base == "" {
		return "", fmt.Errorf("could not resolve or fetch origin default branch in %s", a.Directory)
	}
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = a.Directory
		cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")
		cmd.WaitDelay = time.Second
		return cmd.Output()
	}

	trackingRef := "refs/remotes/" + base
	if _, err := git("merge-base", "--is-ancestor", "--", a.Commit, trackingRef); err != nil {
		return "", fmt.Errorf("commit %s is not on %s", a.Commit, base)
	}
	spec := a.Commit + ":" + a.Path
	commitObj, err := git("rev-parse", "--verify", "--quiet", spec)
	if err != nil {
		return "", fmt.Errorf("file %s not found at commit %s", a.Path, a.Commit)
	}
	tipSpec := trackingRef + ":" + a.Path
	tipObj, err := git("rev-parse", "--verify", "--quiet", tipSpec)
	if err != nil || strings.TrimSpace(string(commitObj)) != strings.TrimSpace(string(tipObj)) {
		return "", fmt.Errorf("outline changed since %s; reload and retry", a.Commit)
	}
	sizeOut, err := git("cat-file", "-s", spec)
	if err != nil {
		return "", fmt.Errorf("file %s not found at commit %s", a.Path, a.Commit)
	}
	size, err := strconv.Atoi(strings.TrimSpace(string(sizeOut)))
	if err != nil || size < 0 || size > MaxReadGitFileBytes {
		return "", fmt.Errorf("file %s at commit %s exceeds maximum size (%d bytes)", a.Path, a.Commit, MaxReadGitFileBytes)
	}
	blob, err := git("cat-file", "blob", spec)
	if err != nil {
		return "", fmt.Errorf("could not read %s at commit %s", a.Path, a.Commit)
	}
	if !utf8.Valid(blob) {
		return "", fmt.Errorf("file %s at commit %s is not valid UTF-8", a.Path, a.Commit)
	}
	return string(blob), nil
}

// refreshWorkflowBase resolves the remote's current default, since a clone's
// origin/HEAD can still point to an old default (or be missing altogether).
// Fetch exactly that branch even in a single-branch clone. Leave the checkout,
// local branches and fetch configuration alone.
func refreshWorkflowBase(ctx context.Context, cwd string) string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = cwd
		cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		return string(out), err
	}

	head, err := git("ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return ""
	}
	var branch, tip string
	for line := range strings.SplitSeq(head, "\n") {
		value, isHead := strings.CutSuffix(line, "\tHEAD")
		if !isHead {
			continue
		}
		if name, ok := strings.CutPrefix(value, "ref: refs/heads/"); ok {
			branch = name
		} else {
			tip = value
		}
	}
	if branch == "" || branch == "HEAD" || tip == "" {
		return ""
	}
	ref := "refs/heads/" + branch
	if _, err := git("check-ref-format", ref); err != nil {
		return ""
	}
	base := "origin/" + branch
	trackingRef := "refs/remotes/" + base
	for range 2 {
		if _, err := git("fetch", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", "--refmap=", "origin", "+"+ref+":"+trackingRef); err == nil {
			return base
		}
		// Worktrees share the tracking ref. Another fetch may have already
		// advanced it, causing this fetch's ref update to fail.
		if _, err := git("merge-base", "--is-ancestor", "--", tip, trackingRef); err == nil {
			return base
		}
	}
	return ""
}

// refreshWorkflowBranch fetches branch from origin into refs/remotes/origin/<branch> so an
// evacuated run resuming on its home host starts its worktree from the work branch pushed off the
// expiring devbox. Returns "origin/<branch>" on success, or "" if the branch is not on origin.
func refreshWorkflowBranch(ctx context.Context, cwd, branch string) string {
	branch = strings.TrimSpace(branch)
	if branch == "" || branch == "HEAD" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	git := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = cwd
		cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")
		cmd.WaitDelay = time.Second
		_, err := cmd.Output()
		return err
	}
	ref := "refs/heads/" + branch
	if err := git("check-ref-format", ref); err != nil {
		return ""
	}
	base := "origin/" + branch
	trackingRef := "refs/remotes/" + base
	if err := git("fetch", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", "--refmap=", "origin", "+"+ref+":"+trackingRef); err == nil {
		return base
	}
	return ""
}

// pushWorktreeBranch saves any uncommitted changes in dir and pushes HEAD to refs/heads/<branch>
// on origin before an expiring devbox is wiped. The WIP commit runs the worktree's commit hooks
// (the repository is public, and its private-string check is one): a refusal stops the push, and
// the run is canceled instead.
func pushWorktreeBranch(ctx context.Context, dir, branch string) error {
	branch = strings.TrimSpace(branch)
	if branch == "" || branch == "HEAD" {
		return errors.New("pushWorktreeBranch: empty branch")
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")
		cmd.WaitDelay = time.Second
		return cmd.CombinedOutput()
	}
	ref := "refs/heads/" + branch
	if out, err := git("check-ref-format", ref); err != nil {
		return fmt.Errorf("invalid branch %q: %v (%s)", branch, err, strings.TrimSpace(string(out)))
	}
	headOut, err := git("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return fmt.Errorf("git rev-parse HEAD: %v (%s)", err, strings.TrimSpace(string(headOut)))
	}
	if cur := strings.TrimSpace(string(headOut)); cur != branch {
		return fmt.Errorf("worktree %s is on branch %q, want %q", dir, cur, branch)
	}
	statusOut, err := git("status", "--porcelain")
	if err != nil {
		return fmt.Errorf("git status: %v (%s)", err, strings.TrimSpace(string(statusOut)))
	}
	if len(strings.TrimSpace(string(statusOut))) > 0 {
		if out, err := git("add", "-A"); err != nil {
			return fmt.Errorf("git add: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		if out, err := git("-c", "user.name=Intelligence", "-c", "user.email=intelligence@local", "commit", "-m", "wip: save work before devbox teardown"); err != nil {
			return fmt.Errorf("git commit: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	}
	if out, err := git("push", "-u", "origin", "HEAD:"+ref); err != nil {
		return fmt.Errorf("git push origin %s: %v (%s)", branch, err, strings.TrimSpace(string(out)))
	}
	return nil
}
