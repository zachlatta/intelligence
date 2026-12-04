package main

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/preflight"
)

// runCommitCheck is `intelligence commit-check pre-commit|commit-msg [message file]`, what the
// commit hooks a host installs in a public repository's workflow worktree run (hostclient.HostHooks),
// in the repository's top level. It refuses a commit whose staged lines or message name one of the
// account's recent runs, proposals or sessions (the host client's recent-ids file, and the
// worktree's own run, intelligence.run), a private repository its hosts report (private-repos), one
// of its hosts or a hyphenated host's first label (fleet-hosts and this host's name), a name in its
// secret catalog (secret-names), a person's own private strings, or a dated production timestamp,
// and says what to write instead. It exits 1 for problems and 2 when it
// cannot run. The repository's own rules are its own hooks' (which run after this), and the
// workflow's Public repo check gate still reviews every outgoing commit.
func runCommitCheck(ctx context.Context, args []string, getenv func(string) string, hostname func() (string, error), stderr io.Writer) int {
	if len(args) == 0 || args[0] != preflight.HookPreCommit && args[0] != preflight.HookCommitMsg {
		fmt.Fprintln(stderr, "usage: intelligence commit-check pre-commit | commit-msg <message file>")
		return 2
	}
	kind, msgFile := args[0], ""
	if kind == preflight.HookCommitMsg {
		if len(args) < 2 {
			fmt.Fprintln(stderr, "usage: intelligence commit-check commit-msg <message file>")
			return 2
		}
		msgFile = args[1]
	}
	git := func(args ...string) string {
		out, err := exec.CommandContext(ctx, "git", args...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	root := git("rev-parse", "--show-toplevel")
	if root == "" {
		fmt.Fprintln(stderr, "intelligence commit-check: not in a git repository")
		return 2
	}
	o := preflight.Options{Root: root, NoHygiene: true}
	o.LoadPrivate(getenv, hostname)
	if run := git("config", "--get", "intelligence.run"); run != "" {
		o.IDs = append(o.IDs, "run "+run)
	}
	// this repository is public: its own name is no secret, even if a private copy shares it
	if self := strings.ToLower(hostclient.RepoSlug(git("remote", "get-url", "origin"))); self != "" {
		var repos []string
		for _, r := range o.Repos {
			if !strings.EqualFold(r, self) {
				repos = append(repos, r)
			}
		}
		o.Repos = repos
	}
	results, err := preflight.Hook(ctx, o, kind, msgFile)
	if err != nil {
		fmt.Fprintln(stderr, "intelligence commit-check:", err)
		return 2
	}
	var problems []preflight.Problem
	for _, r := range results {
		if r.Status == preflight.Fail {
			problems = append(problems, r.Problems...)
		}
	}
	if len(problems) == 0 {
		return 0 // a commit hook says nothing when all is well
	}
	fmt.Fprintf(stderr, "intelligence commit-check (%s hook): this repository is public, and this commit names something private.\n", kind)
	for _, p := range problems {
		fmt.Fprintf(stderr, "  %s: %s\n    fix: %s\n", p.Where, p.Reason, p.Fix)
	}
	fmt.Fprintln(stderr, "The names come from this host's account (~/.config/intelligence). "+
		"The workflow's Public repo check still reviews every outgoing commit before it lands.")
	return 1
}
