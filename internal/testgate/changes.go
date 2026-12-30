package testgate

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

func (g gate) git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = g.root
	cmd.Env = g.gitEnv
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// A land supplies both endpoints. A gate can run before a land, in a detached
// worktree with only the reviewed SHA and the remote tracking branch.
func (g gate) committed() (string, error) {
	head := g.getenv("INTELLIGENCE_GATE_SHA")
	land := g.getenv("INTELLIGENCE_LAND_RANGE")
	base := g.getenv("INTELLIGENCE_LAND_BASE")
	if base == "" {
		base = g.getenv("INTELLIGENCE_GATE_BASE")
	}
	if land != "" {
		base, head, _ = strings.Cut(land, "..")
		if base == "" || head == "" || strings.HasPrefix(head, ".") {
			return "", fmt.Errorf("invalid landing range %q", land)
		}
	}
	if head == "" {
		head = "HEAD"
	}
	if base == "" {
		for _, ref := range []string{"origin/main", "main"} {
			if b, err := g.git("merge-base", ref, head); err == nil {
				base = strings.TrimSpace(b)
				break
			}
		}
		if base == "" {
			return "", fmt.Errorf("no base found for %s (tried origin/main and main)", head)
		}
	}
	// --no-renames lists both paths of a move.
	return g.git("diff", "--name-only", "-z", "--no-renames", base, head, "--")
}

func (g gate) changes() ([]string, error) {
	names, err := g.committed()
	if err != nil {
		return nil, err
	}
	// An unstaged revert must not hide a staged edit.
	if g.getenv("INTELLIGENCE_GATE_SHA") == "" && g.getenv("INTELLIGENCE_LAND_RANGE") == "" {
		index, e1 := g.git("diff", "--cached", "--name-only", "-z", "--no-renames", "HEAD", "--")
		work, e2 := g.git("diff", "--name-only", "-z", "--no-renames", "--")
		newFiles, e3 := g.git("ls-files", "--others", "--exclude-standard", "-z")
		names += index + work + newFiles
		err = errors.Join(e1, e2, e3)
	}
	return strings.FieldsFunc(names, func(r rune) bool { return r == 0 }), err
}

// A failed comparison cannot rule out either group of host tests.
func (g gate) hostTests() (browser, runner, botGate bool, err error) {
	paths, err := g.changes()
	if err != nil {
		return true, true, true, err
	}
	for _, p := range paths {
		switch {
		case strings.HasPrefix(p, "internal/web/"), strings.HasPrefix(p, "internal/bot/"):
			browser = true
		case strings.HasPrefix(p, "internal/runner/"):
			runner, botGate = true, true
		}
		botGate = botGate || slices.Contains(botGateCode, p)
	}
	return browser, runner, botGate, nil
}
