package hostclient

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// worktreeHooksDir is where a repository keeps the commit hooks its workflow worktrees run
// (Intelligence's own: preflight's private check, so a private string never enters history).
const worktreeHooksDir = ".githooks"

// HostHooks are the commit hooks a host installs in a public repository's workflow worktrees: they
// refuse a commit whose staged lines or message name one of the account's recent runs, proposals or
// sessions, a private repository its hosts report, or one of its hosts (the files the stream keeps
// in ~/.config/intelligence), then run the repository's own hook. They are the first layer; the
// workflow's Public repo check gate still reviews every outgoing commit.
type HostHooks struct {
	// Dir is where the hook scripts go, outside any repository (~/.config/intelligence/commit-hooks).
	Dir string
	// Command is the shell words that run the check, given the hook's name and arguments:
	// '<this binary>' commit-check.
	Command string
}

// checkedHooks run the host's check before the repository's own; the rest only pass through to it.
var checkedHooks = map[string]bool{"pre-commit": true, "commit-msg": true}

// passHooks are git's other client hooks: with core.hooksPath on Dir, each still runs the
// repository's own.
var passHooks = []string{"applypatch-msg", "pre-applypatch", "post-applypatch", "pre-merge-commit", "prepare-commit-msg",
	"post-commit", "pre-rebase", "post-checkout", "post-merge", "pre-push", "post-rewrite", "pre-auto-gc"}

// script is the hook called name: the host's check for checked hooks, then the repository's own
// hook, from its .githooks if it ships them, else from the main checkout's hooks directory.
func (h *HostHooks) script(name string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# Written by the Intelligence host client for a public repository's workflow worktrees (HostHooks).\n")
	if checkedHooks[name] {
		fmt.Fprintf(&b, "%s %s \"$@\" || exit $?\n", h.Command, name)
	}
	fmt.Fprintf(&b, "hooks=\"$(git rev-parse --show-toplevel)/%s\"\n", worktreeHooksDir)
	b.WriteString("[ -d \"$hooks\" ] || hooks=\"$(git rev-parse --git-common-dir)/hooks\"\n")
	fmt.Fprintf(&b, "if [ -x \"$hooks/%[1]s\" ]; then exec \"$hooks/%[1]s\" \"$@\"; fi\n", name)
	b.WriteString("exit 0\n")
	return b.String()
}

// write puts every hook script in Dir, rewriting only those that changed.
func (h *HostHooks) write() error {
	if err := os.MkdirAll(h.Dir, 0o755); err != nil {
		return err
	}
	names := append([]string{"pre-commit", "commit-msg"}, passHooks...)
	for _, name := range names {
		body := []byte(h.script(name))
		file := filepath.Join(h.Dir, name)
		if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, body) {
			continue
		}
		tmp, err := os.CreateTemp(h.Dir, "."+name+"-*")
		if err != nil {
			return err
		}
		_, werr := tmp.Write(body)
		cerr := tmp.Close()
		if err := firstErr(werr, cerr, os.Chmod(tmp.Name(), 0o755)); err != nil {
			os.Remove(tmp.Name())
			return err
		}
		if err := os.Rename(tmp.Name(), file); err != nil {
			os.Remove(tmp.Name())
			return err
		}
	}
	return nil
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// installWorktreeHooks sets up the commit hooks of the workflow worktree at dir, for run. A
// public repository (Visibility) gets the host's hooks (HostHooks), which also run its own, and
// the worktree records its run (intelligence.run) for their check, since the run may be newer
// than the ids the server last sent. Any other repository that ships .githooks gets them. The
// settings are the worktree's own (extensions.worktreeConfig, config --worktree), so the main
// checkout and other worktrees keep their hooks. A dir with neither is left alone.
func (w *Watcher) installWorktreeHooks(ctx context.Context, dir, run string) error {
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var settings [][]string
	if w.HostHooks != nil && w.HostHooks.Dir != "" && w.repoVisibility(ctx, dir) == "public" {
		if err := w.HostHooks.write(); err != nil {
			return fmt.Errorf("writing the host's commit hooks: %w", err)
		}
		settings = append(settings, []string{"core.hooksPath", w.HostHooks.Dir})
		if run != "" {
			settings = append(settings, []string{"intelligence.run", run})
		}
	} else if info, err := os.Stat(filepath.Join(dir, worktreeHooksDir)); err == nil && info.IsDir() {
		settings = append(settings, []string{"core.hooksPath", worktreeHooksDir})
	}
	if len(settings) == 0 {
		return nil
	}
	cmds := [][]string{{"config", "extensions.worktreeConfig", "true"}}
	for _, s := range settings {
		cmds = append(cmds, append([]string{"config", "--worktree"}, s...))
	}
	for _, args := range cmds {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.WaitDelay = time.Second
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// repoVisibility is the visibility of the repository checked out at dir, by its origin remote:
// public, private, or "" when unknown.
func (w *Watcher) repoVisibility(ctx context.Context, dir string) string {
	if w.Visibility == nil {
		return ""
	}
	home, _ := os.UserHomeDir()
	origin := SanitizeRemoteURL(gitRemoteOrigin(ctx, home, dir))
	if origin == "" {
		return ""
	}
	v := w.visibilities().get(ctx, origin, w.Visibility)
	if v == "" {
		log.Printf("worktree %s: visibility of %s unknown: no host commit hooks", dir, origin)
	}
	return v
}
