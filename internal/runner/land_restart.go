package runner

import (
	"context"
	"fmt"
	"io"
)

// A check may read the base branch itself, as preflight reads origin/main, which every worktree of a
// clone shares: when it moves under a check that then fails, the failure may be about a base the land
// is not on. That is no answer about the change, so the land starts again on the new base.

// landWorktreeTries is how many times LandWorktree starts on a base that keeps moving.
const landWorktreeTries = 3

// LandWorktree is landWorktreeOnce, started again when a check failed and the base branch has moved
// past the base it ran on. When it moved under every try, the error says so: nothing is decided about
// the sign-off.
func LandWorktree(ctx context.Context, env []string, dir, test string, a LandApproval, progress io.Writer) (LandCheck, error) {
	for try := 1; ; try++ {
		c, err := landWorktreeOnce(ctx, env, dir, test, a, progress)
		if err != nil || c.Failed == "" || !movedPast(ctx, env, dir, "origin", c.Branch, c.Base) {
			return c, err
		}
		if try == landWorktreeTries {
			return c, fmt.Errorf("%s moved while the checks ran, in each of %d tries, so their failure decides nothing about the sign-off. Run land again. The last one said: %s",
				c.Branch, try, c.Failed)
		}
		_, _ = fmt.Fprintf(progress, "%s moved past %s while the checks ran, so their failure says nothing sure about this change: starting again on the new base. It was: %s\n",
			c.Branch, short(c.Base), c.Failed)
	}
}

// movedPast says whether remote's branch now has commits on top of base. When it cannot be fetched,
// what the checkout knows of it decides, which another worktree may have fetched.
func movedPast(ctx context.Context, env []string, dir, remote, branch, base string) bool {
	ref := "refs/remotes/origin/" + branch
	fctx, cancel := context.WithTimeout(ctx, landFetchTimeout)
	defer cancel()
	_, _ = git(fctx, env, dir, "fetch", "--quiet", "--no-tags", remote, "+refs/heads/"+branch+":"+ref)
	now, err := git(ctx, env, dir, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil || now == base {
		return false
	}
	_, err = git(ctx, env, dir, "merge-base", "--is-ancestor", base, now)
	return err == nil
}
