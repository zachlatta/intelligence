package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The CLI's side of sibling lands (workflow/sibling_lands.go): what it reads in the worktree.

const baseFetchTimeout = time.Minute

// repoBaseCheck reads how the branch checked out in dir stands against origin's default branch,
// after fetching it; nil when dir is in no git checkout with that branch.
func repoBaseCheck(ctx context.Context, dir string) *runner.BaseCheck {
	top := gitTop(ctx, dir)
	if top == "" {
		return nil
	}
	branch := fetchOrigin(ctx, top)
	c, err := runner.CheckBase(ctx, os.Environ(), top, "HEAD", "origin/"+branch)
	if err != nil {
		return nil
	}
	return &c
}

// repoLandReport reads the push base..landed (rng) in dir's checkout.
func repoLandReport(ctx context.Context, dir string, rng *workflow.LandReport) (*workflow.LandReport, error) {
	top := gitTop(ctx, dir)
	if top == "" {
		return nil, errors.New("landed runs in the run's worktree, a git checkout")
	}
	resolve := func(rev string) (string, error) {
		out, err := exec.CommandContext(ctx, "git", "-C", top, "rev-parse", "--verify", "--quiet", rev+"^{commit}").Output()
		if err != nil || strings.TrimSpace(rev) == "" || strings.HasPrefix(rev, "-") {
			return "", fmt.Errorf("%q is not a commit in this checkout: fetch first", rev)
		}
		return strings.TrimSpace(string(out)), nil
	}
	base, err := resolve(rng.Base)
	if err != nil {
		return nil, err
	}
	landed, err := resolve(rng.Landed)
	if err != nil {
		return nil, err
	}
	files, renamed, err := runner.ChangeSummary(ctx, os.Environ(), top, base, landed)
	if err != nil {
		return nil, err
	}
	return &workflow.LandReport{Base: base, Landed: landed, Files: files, Renamed: renamed}, nil
}

// originDefault is origin's default branch as the checkout at top knows it, "" when it does not.
func originDefault(ctx context.Context, top string) string {
	if ref, err := exec.CommandContext(ctx, "git", "-C", top, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD").Output(); err == nil {
		if b := strings.TrimPrefix(strings.TrimSpace(string(ref)), "refs/remotes/origin/"); runner.ValidBranch(b) {
			return b
		}
	}
	return ""
}

func gitTop(ctx context.Context, dir string) string {
	if dir == "" {
		return ""
	}
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
