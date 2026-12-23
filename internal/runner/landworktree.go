package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// LandApproval is the approval a run lands on: the approved commit, the base branch's commit it was
// on and its PatchIDs, and the commit whose repeated review at the land step passed last.
type LandApproval struct {
	Sha      string   `json:"sha"`
	Base     string   `json:"base,omitempty"`
	Patch    []string `json:"patch,omitempty"`
	Reviewed string   `json:"reviewed,omitempty"`
	Repo     string   `json:"repo,omitempty"` // the repository's name; LandWorktree reads it from origin
}

func (a LandApproval) query(head, base string) LandQuery {
	return LandQuery{Approved: a.Sha, ApprovedBase: a.Base, Patch: a.Patch, Reviewed: a.Reviewed, Head: head, Base: base, Repo: a.Repo}
}

// WorktreeChange is the commit checked out in dir, the commit of origin's default branch it is on as
// last fetched, and its PatchIDs: what an ask for a sign-off shows.
func WorktreeChange(ctx context.Context, env []string, dir string) (head, base string, patch []string, err error) {
	if head, err = git(ctx, env, dir, "rev-parse", "--verify", "HEAD^{commit}"); err != nil {
		return "", "", nil, err
	}
	if base, err = git(ctx, env, dir, "merge-base", "HEAD", "refs/remotes/origin/"+originBranch(ctx, env, dir)); err != nil {
		return "", "", nil, err
	}
	patch, err = PatchIDs(ctx, env, dir, base, head)
	return head, base, patch, err
}

// originBranch is origin's default branch, as dir's checkout knows it.
func originBranch(ctx context.Context, env []string, dir string) string {
	if ref, err := git(ctx, env, dir, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		if b := strings.TrimPrefix(ref, "refs/remotes/origin/"); ValidBranch(b) {
			return b
		}
	}
	return "main"
}

// repoName is the name of the repository origin is, "" when it has none.
func repoName(ctx context.Context, env []string, dir string) string {
	remote, err := git(ctx, env, dir, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	if u, err := url.Parse(remote); err == nil && u.Path != "" {
		remote = u.Path
	}
	if i := strings.LastIndex(remote, ":"); i >= 0 { // host:owner/name
		remote = remote[i+1:]
	}
	return strings.ToLower(strings.TrimSuffix(path.Base(strings.TrimRight(remote, "/")), ".git"))
}

// landFetchTimeout bounds a land's fetch.
const landFetchTimeout = 5 * time.Minute

// LandWorktree gets the commit checked out in dir ready to land on the approval a, and says how it
// stands (LandCheck): it fetches origin's default branch, rebases on it (or merges it, when the
// branch has merges of its own, which a rebase would redo), compares the result with the approved
// commit and runs the repository's checks on it. It pushes nothing. A conflict leaves the checkout as
// it was. progress hears what takes long. test is the test command to run in a repository that
// declares none; with neither, the error is ErrTestsNotRun.
//
// The error is for a check that could not be made: nothing is known then about the sign-off.
func LandWorktree(ctx context.Context, env []string, dir, test string, a LandApproval, progress io.Writer) (LandCheck, error) {
	c := LandCheck{Approved: a.Sha, Branch: originBranch(ctx, env, dir)}
	a.Repo = repoName(ctx, env, dir)
	for _, p := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD"} {
		if at, err := git(ctx, env, dir, "rev-parse", "--git-path", p); err == nil {
			if !filepath.IsAbs(at) {
				at = filepath.Join(dir, at)
			}
			if _, err := os.Stat(at); err == nil {
				return c, errors.New("a rebase or merge is open in this checkout: finish or abort it first")
			}
		}
	}
	if st, err := git(ctx, env, dir, "status", "--porcelain"); err != nil {
		return c, err
	} else if st != "" {
		return c, fmt.Errorf("this checkout has changes that are not committed, so what is checked would not be what lands: commit or remove them first\n%s", lastLines(st, 20))
	}
	fctx, cancel := context.WithTimeout(ctx, landFetchTimeout)
	defer cancel()
	ref := "refs/remotes/origin/" + c.Branch
	if _, err := git(fctx, env, dir, "fetch", "--quiet", "--no-tags", "origin", "+refs/heads/"+c.Branch+":"+ref); err != nil {
		return c, fmt.Errorf("fetching %s: %w", c.Branch, err)
	}
	var err error
	if c.Base, err = git(ctx, env, dir, "rev-parse", "--verify", ref+"^{commit}"); err != nil {
		return c, err
	}
	head, err := git(ctx, env, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return c, err
	}
	if _, err := git(ctx, env, dir, "merge-base", "--is-ancestor", head, c.Base); err == nil {
		return c, fmt.Errorf("%s already has %s: there is nothing to land", c.Branch, short(head))
	}
	if _, err := git(ctx, env, dir, "merge-base", "--is-ancestor", c.Base, head); err != nil {
		how := []string{"rebase", "--no-autosquash", c.Base}
		if merges, err := git(ctx, env, dir, "rev-list", "--merges", "--max-count=1", c.Base+".."+head); err != nil {
			return c, err
		} else if merges != "" {
			how = []string{"merge", "--no-edit", c.Base}
		}
		wenv := withEnv(env, "GIT_EDITOR=true", "GIT_SEQUENCE_EDITOR=true")
		// Not the repository's commit hooks: the commits passed them, and its checks run below.
		if out, rerr := gitOutput(ctx, wenv, dir, append([]string{"-c", "core.hooksPath=/dev/null"}, how...)...); rerr != nil {
			files, _ := gitPaths(ctx, env, dir, "diff", "-z", "--name-only", "--diff-filter=U")
			_, _ = git(context.WithoutCancel(ctx), wenv, dir, how[0], "--abort")
			if len(files) == 0 {
				return c, fmt.Errorf("the %s on %s did not run: %s", how[0], c.Branch, lastLines(cleanOutput(out), 10))
			}
			c.Conflict = fmt.Sprintf("%s on %s, in %s", short(head), short(c.Base), listed(files, 20))
			return c, nil
		}
		if head, err = git(ctx, env, dir, "rev-parse", "--verify", "HEAD^{commit}"); err != nil {
			return c, err
		}
		if head == c.Base {
			return c, fmt.Errorf("%s already has every change of this run, from other commits: there is nothing to land", c.Branch)
		}
	}
	stale, err := StaleMigrations(ctx, env, dir, head, c.Base)
	if err != nil {
		return c, err
	}
	if len(stale) > 0 {
		return c, fmt.Errorf("%s now has a migration as new as this run's, which must run last. Rename each to the current UTC time (git mv, and wherever its name is used), "+
			"commit only that, and run land again: it counts as the same change\n%s", c.Branch, strings.Join(stale, "\n"))
	}
	branch := c.Branch
	if c, err = CheckLand(ctx, env, dir, a.query(head, c.Base)); err != nil {
		return c, err
	}
	c.Branch = branch
	if c.Changed != "" {
		return c, nil
	}
	err = landChecks(ctx, env, dir, test, &c, !c.Moved && head == a.Sha, progress)
	return c, err
}

// ErrTestsNotRun is a land whose tests did not run, so nothing is decided about the sign-off.
var ErrTestsNotRun = errors.New("the repository's tests have not run on this commit")

// landChecks runs the checks the repository declares on c's commit, checked out in dir, unless they
// passed on it before: a land that waited for a review does not run them twice. test is the test
// command for a repository that declares no test of its own.
func landChecks(ctx context.Context, env []string, dir, test string, c *LandCheck, approved bool, progress io.Writer) error {
	cfg, source, err := gatesConfigAt(ctx, env, dir, c.Head)
	if err != nil {
		c.Failed = Redact(err.Error())
		return nil
	}
	checks := cfg.gateChecks()
	// A public check reads what is published, and an optional one may fail: neither is its tests.
	declared := slices.ContainsFunc(checks, func(k GateCheck) bool { return k.Required && !k.Public })
	if declared && approved {
		c.Tested, c.Checks = true, "not run again, this is the approved commit on the base it was approved on"
		return nil
	}
	if declared && test != "" {
		_, _ = fmt.Fprintf(progress, "--test is not used: the repository declares its checks (%s)\n", source)
		test = ""
	}
	if test != "" {
		source = "--test"
		checks = append(checks, GateCheck{Name: "test", Run: test, Timeout: 45 * time.Minute, Heavy: true, Required: true})
	}
	passed, err := git(ctx, env, dir, "rev-parse", "--git-path", "intelligence-land-checks")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(passed) {
		passed = filepath.Join(dir, passed)
	}
	var names []string
	for _, k := range checks {
		names = append(names, k.Run)
	}
	ran, at := strings.Join(names, ", "), c.Head+" "+c.Base+"\n"
	if b, err := os.ReadFile(passed); err == nil {
		// With no command given, the one that passed on this commit stands.
		if before, ok := strings.CutPrefix(string(b), at); ok && (before == ran || (!declared && test == "")) {
			c.Tested, c.Checks = true, before+" passed"
			return nil
		}
	}
	if !declared && test == "" {
		return fmt.Errorf("%w (%s), and it declares none for land to run (%s): run land again with --test '<command>', "+
			"the repository's normal test command as its AGENTS.md or README names it. Do not push before", ErrTestsNotRun, short(c.Head), GatesFile)
	}
	_, _ = fmt.Fprintf(progress, "Running the repository's checks (%s) at %s: %s\n", source, short(c.Head), ran)
	out, ok := runCheckList(ctx, withEnv(env, "INTELLIGENCE_GATE_SHA="+c.Head, "INTELLIGENCE_LAND_BASE="+c.Base, "INTELLIGENCE_LAND_RANGE="+c.Base+".."+c.Head), dir, checks)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if ok {
		c.Tested, c.Checks = true, ran+" passed"
		return os.WriteFile(passed, []byte(at+ran), 0o600)
	}
	for _, o := range out {
		if o.Required && o.Result != GatePass && o.Result != GateSkipped {
			if test != "" && o.Run == test && (o.ExitCode == 126 || o.ExitCode == 127) { // sh found no such command
				return fmt.Errorf("%w (%s): --test '%s' is not a command here. Run land again with the right one\n%s",
					ErrTestsNotRun, short(c.Head), test, lastLines(strings.TrimSpace(o.Output), 20))
			}
			c.Failed = strings.TrimSpace(fmt.Sprintf("%s (%s): %s\n\n%s", o.Name, o.Run, o.Result, lastLines(strings.TrimSpace(o.Output), 20)))
			break
		}
	}
	return nil
}
