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
	ReviewDigest string   `json:"reviewDigest,omitempty"` // automatic risk review's committed paths
	Sha          string   `json:"sha"`
	Base         string   `json:"base,omitempty"`
	Patch        []string `json:"patch,omitempty"`
	Reviewed     string   `json:"reviewed,omitempty"`
	Repo         string   `json:"repo,omitempty"` // the repository's name; LandWorktree reads it from origin
}

func (a LandApproval) query(head, base string) LandQuery {
	return LandQuery{Approved: a.Sha, ApprovedBase: a.Base, ReviewDigest: a.ReviewDigest, Patch: a.Patch, Reviewed: a.Reviewed, Head: head, Base: base, Repo: a.Repo}
}

// v2Query is query for a V2 land, which compares with the approved commit itself.
func (a LandApproval) v2Query(head, base string) LandQuery {
	q := a.query(head, base)
	q.withApproved = true
	return q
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

// settledCheckout is an error when dir has an open rebase or merge, or changes that are not committed.
func settledCheckout(ctx context.Context, env []string, dir string) error {
	for _, p := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD"} {
		if at, err := git(ctx, env, dir, "rev-parse", "--git-path", p); err == nil {
			if !filepath.IsAbs(at) {
				at = filepath.Join(dir, at)
			}
			if _, err := os.Stat(at); err == nil {
				return errors.New("a rebase or merge is open in this checkout: finish or abort it first")
			}
		}
	}
	if st, err := git(ctx, env, dir, "status", "--porcelain"); err != nil {
		return err
	} else if st != "" {
		return fmt.Errorf("this checkout has changes that are not committed, so what is checked would not be what lands: commit or remove them first\n%s", lastLines(st, 20))
	}
	return nil
}

// CheckWorktree runs the repository's checks on the commit checked out in dir, before a sign-off, and
// records a pass where LandWorktree looks for one, for the files of that commit. Tests whose pass was
// recorded before do not run again. An explicit test supplements the declared checks.
func CheckWorktree(ctx context.Context, env []string, dir, test string, progress io.Writer) (LandCheck, error) {
	c := LandCheck{Branch: originBranch(ctx, env, dir)}
	if err := settledCheckout(ctx, env, dir); err != nil {
		return c, err
	}
	var err error
	if c.Head, c.Base, _, err = WorktreeChange(ctx, env, dir); err != nil {
		return c, err
	}
	err = landChecks(ctx, env, dir, test, &c, false, progress)
	return c, err
}

// landWorktreeOnce gets the commit checked out in dir ready to land on the approval a, and says how it
// stands (LandCheck): it fetches origin's default branch, rebases on it (or merges it, when the
// branch has merges of its own, which a rebase would redo), compares the result with the approved
// commit and runs the repository's checks on it. A conflict in built files alone does not stop it, and
// a change of built files is built again (RebaseCommits); a migration that a newer one on the base
// branch overtook is renamed (renameOvertaken). It pushes nothing. A conflict, or a build
// that fails, leaves the checkout as it was. progress hears what takes long. test is the test command
// to run in a repository that declares none; with neither, the error is ErrTestsNotRun.
//
// The error is for a check that could not be made: nothing is known then about the sign-off.
func landWorktreeOnce(ctx context.Context, env []string, dir, test string, a LandApproval, progress io.Writer) (LandCheck, error) {
	c := LandCheck{Approved: a.Sha, Branch: originBranch(ctx, env, dir)}
	a.Repo = repoName(ctx, env, dir)
	if err := settledCheckout(ctx, env, dir); err != nil {
		return c, err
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
	merges, err := hasMerges(ctx, env, dir, c.Base, head)
	if err != nil {
		return c, err
	}
	r, err := ontoBase(ctx, env, dir, c.Base, head, merges, RebaseOptions{Progress: progress})
	if err != nil {
		return c, err
	}
	if len(r.Conflict) > 0 {
		c.Conflict = fmt.Sprintf("%s on %s, in %s", short(head), short(c.Base), listed(r.Conflict, 20))
		return c, nil
	}
	was := head
	if head = r.Head; head == c.Base {
		if _, err := git(ctx, env, dir, "reset", "--quiet", "--hard", was); err != nil {
			return c, err
		}
		return c, fmt.Errorf("%s already has every change of this run, from other commits or its build: there is nothing to land", c.Branch)
	}
	if head, _, err = renameOvertaken(ctx, env, dir, c.Base, head, progress); err != nil {
		return c, err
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
	// The protected branch may advance to an intermediate commit of
	// this push. Only the worktree necessarily has its unpublished head.
	// Omit the history entirely if it is incomplete or too large.
	if c.Tested {
		if shallow, readErr := git(ctx, env, dir, "rev-parse", "--is-shallow-repository"); readErr == nil && shallow == "false" {
			out, readErr := git(ctx, env, dir, "--no-replace-objects", "rev-list", "--max-count=4097", c.Base+".."+c.Head)
			if commits := strings.Fields(out); readErr == nil && len(commits) <= 4096 {
				c.Commits = commits
			}
		}
	}
	return c, err
}

// ErrTestsNotRun is a commit whose tests have no pass here, so nothing is decided about the sign-off.
var ErrTestsNotRun = errors.New("the repository's tests have not run on this commit")

// landChecks runs the checks the repository declares on c's commit, checked out in dir. Its public ones
// read the range that is pushed, so a land runs them every time; checks before it take a pass of theirs on the same
// commit and base. Its tests run unless a pass of the same
// commands is recorded for the same files: a suite that passed before the sign-off, or before a land
// waited for a review, does not run twice. Only a run of them here that passed writes the record, in
// dir's own git folder. Each one's pass is kept too (checkPasses), so after one failed only that one runs
// again. approved says c is the approved commit on a base that has not moved: an approval
// is no pass, and land does not start a suite for it, which this machine may not be the one to run.
// On checks, test is an explicit suite to run alongside the declared checks. On land,
// it is the fallback for repositories without required non-public checks.
func landChecks(ctx context.Context, env []string, dir, test string, c *LandCheck, approved bool, progress io.Writer) error {
	cfg, source, err := gatesConfigAt(ctx, env, dir, c.Head)
	if err != nil {
		c.Failed = Redact(err.Error())
		return nil
	}
	var public, tests []GateCheck
	declared, wanted := false, false
	for _, k := range cfg.gateChecks() {
		declared = declared || k.Required
		if k.Required && k.Run == test {
			test = "" // an identical required command already blocks a pass on failure
		}
		if k.Public {
			public = append(public, k)
			continue
		}
		tests, wanted = append(tests, k), wanted || k.Required
	}
	if wanted && test != "" && c.Approved != "" {
		_, _ = fmt.Fprintf(progress, "--test is not used: the repository declares its checks (%s)\n", source)
		test = ""
	}
	passed, err := git(ctx, env, dir, "rev-parse", "--git-path", "intelligence-land-checks")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(passed) {
		passed = filepath.Join(dir, passed)
	}
	tree, err := git(ctx, env, dir, "rev-parse", c.Head+"^{tree}")
	if err != nil {
		return err
	}
	commands := func(checks []GateCheck) string {
		var names []string
		for _, k := range checks {
			names = append(names, k.Run)
		}
		return strings.Join(names, ", ")
	}
	// Gate commands are single lines. Keep the extra suite separate so a plain
	// land can accept the declared pass, but a lint-only pass cannot satisfy
	// an explicit suite request. Preserve existing records without extra tests.
	at := "tree " + tree + "\n"
	const extra = "\n--test "
	ran := ""
	if test != "" {
		suite := GateCheck{Name: "test", Run: test, Timeout: 45 * time.Minute, Heavy: true, Required: true}
		if wanted {
			source += " and --test"
			ran = commands(tests) + extra + test
			suite.Name = "--test" // cannot collide with a declared name
		} else {
			source = "--test"
		}
		tests = append(tests, suite)
	}
	if ran == "" {
		ran = commands(tests)
	}
	recorded := ""
	if b, err := os.ReadFile(passed); err == nil {
		// With no command given, the one that passed on these files stands.
		if before, ok := strings.CutPrefix(string(b), at); ok {
			required, _, _ := strings.Cut(before, extra)
			if before == ran || (test == "" && (!wanted || required == ran)) {
				recorded, tests = "a recorded pass, not run again: "+strings.Replace(before, extra, ", ", 1)+" passed", nil
			}
		}
	}
	if recorded == "" && wanted && approved {
		return fmt.Errorf("%w: no pass of its checks (%s) is recorded in this checkout for the files of %s. The approval does not count as one, and land did not start them. "+
			"If this machine may run them, run intelligence workflow checks here, then land again: it does not repeat them. "+
			"If it may not, do not run them and do not push: tell the run's orchestrator. A pass made in another checkout or on another machine does not count here",
			ErrTestsNotRun, ran, short(c.Head))
	}
	if recorded == "" && !declared && test == "" {
		return fmt.Errorf("%w (%s), and it declares none (%s): run this command again with --test '<command>', "+
			"the repository's normal test command as its AGENTS.md or README names it. Do not push before", ErrTestsNotRun, short(c.Head), GatesFile)
	}
	each := checkPasses{file: passed + "-each", at: at}
	var stand, publicStand []string
	without := func(checks []GateCheck, passed []string, stand *[]string) []GateCheck {
		return slices.DeleteFunc(checks, func(k GateCheck) bool {
			if !slices.Contains(passed, k.Run) {
				return false
			}
			*stand = append(*stand, k.Run)
			return true
		})
	}
	ranged := checkPasses{file: passed + "-range", at: "range " + c.Base + ".." + c.Head + "\n"}
	if c.Approved == "" {
		public = without(public, ranged.read(), &publicStand)
	}
	if recorded == "" {
		tests = without(tests, each.read(), &stand)
	}
	if all := append(slices.Clone(publicStand), stand...); len(all) > 0 {
		names := strings.Join(all, ", ")
		if recorded == "" {
			recorded = "a recorded pass, not run again: " + names + " passed"
		} else {
			recorded += ", as did " + names
		}
		_, _ = fmt.Fprintf(progress, "Passed on these files before, not run again: %s\n", names)
	}
	checks := append(slices.Clone(public), tests...)
	if len(checks) == 0 {
		if len(stand) > 0 { // each passed by itself, so all did
			if err := writeFileAtomic(passed, []byte(at+ran), 0o600); err != nil {
				return err
			}
		}
		c.Tested, c.Checks = true, recorded
		return nil
	}
	_, _ = fmt.Fprintf(progress, "Running the repository's checks (%s) at %s: %s\n", source, short(c.Head), commands(checks))
	out, logs, ok := runLoggedChecks(ctx, withEnv(env, "INTELLIGENCE_GATE_SHA="+c.Head, "INTELLIGENCE_LAND_BASE="+c.Base, "INTELLIGENCE_LAND_RANGE="+c.Base+".."+c.Head), dir, checks, progress)
	if ctx.Err() != nil {
		// Stopped: nothing else says what the check that ran said.
		for _, o := range out {
			if o.Result != GatePass && o.Result != GateSkipped {
				_, _ = fmt.Fprintf(progress, "%s (%s) was stopped:\n%s\n", o.Name, o.Run, checkFailure(o, logs[o.Name]))
			}
		}
		return ctx.Err()
	}
	// An edit or commit made while they ran was tested in part.
	now, err := git(ctx, env, dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	st, err := git(ctx, env, dir, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return err
	}
	changed := now != c.Head || st != ""
	if ok && changed {
		return fmt.Errorf("%w: the checkout changed while they ran on %s, so their pass is not recorded. It is at %s now\n%s", ErrTestsNotRun, short(c.Head), short(now), lastLines(st, 20))
	}
	if !changed {
		for _, o := range out {
			if o.Result == GatePass && slices.ContainsFunc(public, func(k GateCheck) bool { return k.Name == o.Name && k.Run == o.Run }) {
				publicStand = append(publicStand, o.Run)
			}
		}
		if err := ranged.write(publicStand); err != nil {
			return err
		}
	}
	if !changed && len(tests) > 0 {
		for _, o := range out {
			if o.Result == GatePass && slices.ContainsFunc(tests, func(k GateCheck) bool { return k.Name == o.Name && k.Run == o.Run }) {
				stand = append(stand, o.Run)
			}
		}
		if err := each.write(stand); err != nil {
			return err
		}
	}
	if ok {
		if len(tests) > 0 || len(stand) > 0 {
			if err := writeFileAtomic(passed, []byte(at+ran), 0o600); err != nil {
				return err
			}
		}
		c.Tested, c.Checks = true, "run now: "+commands(checks)+" passed"
		if recorded != "" {
			c.Checks = recorded + "; " + c.Checks
		}
		return nil
	}
	for _, o := range out {
		if o.Required && o.Result != GatePass && o.Result != GateSkipped {
			if test != "" && o.Run == test && (o.ExitCode == 126 || o.ExitCode == 127) { // sh found no such command
				return fmt.Errorf("%w (%s): --test '%s' is not a command here. Run this again with the right one\n%s",
					ErrTestsNotRun, short(c.Head), test, checkFailure(o, logs[o.Name]))
			}
			c.Failed = strings.TrimSpace(fmt.Sprintf("%s (%s): %s\n\n%s", o.Name, o.Run, o.Result, checkFailure(o, logs[o.Name])))
			break
		}
	}
	return nil
}

// checkPasses is the record of which checks passed on the files that at names, one command a line below it.
type checkPasses struct{ file, at string }

// read are the commands that passed on these files, none when the record is of others.
func (p checkPasses) read() []string {
	b, err := os.ReadFile(p.file)
	if err != nil {
		return nil
	}
	runs, ok := strings.CutPrefix(string(b), p.at)
	if !ok {
		return nil
	}
	return strings.Split(runs, "\n")
}

func (p checkPasses) write(runs []string) error {
	return writeFileAtomic(p.file, []byte(p.at+strings.Join(runs, "\n")), 0o600)
}

// runLoggedChecks runs checks in dir as runCheckList does, each one's whole output kept in a log in
// dir's git folder (checkLogs). progress hears where the log of a check that did not pass is, what an
// optional one that failed said (no one else tells it), and that a log could not be kept, or not all
// of it, which changes no check's result.
func runLoggedChecks(ctx context.Context, env []string, dir string, checks []GateCheck, progress io.Writer) ([]GateOutcome, map[string]*checkLog, bool) {
	return runChecksLoggedIn(ctx, env, dir, checks, progress, openCheckLogs(ctx, env, dir))
}

func runChecksLoggedIn(ctx context.Context, env []string, dir string, checks []GateCheck, progress io.Writer, logs *checkLogs) ([]GateOutcome, map[string]*checkLog, bool) {
	kept := map[string]*checkLog{}
	out, ok := runChecksWith(checks, func(k GateCheck) GateOutcome {
		lg := logs.open(k.Name)
		o := runLoggedCheck(ctx, withEnv(env, "INTELLIGENCE_GATE_CHECK="+k.Name), dir, k, lg)
		kept[k.Name] = lg
		switch err := lg.Close(); {
		case err != nil && lg.path == "":
			_, _ = fmt.Fprintf(progress, "The output of %s (%s) could not be kept in a file: %s. Its result counts all the same\n", k.Name, k.Run, Redact(err.Error()))
		case err != nil:
			_, _ = fmt.Fprintf(progress, "Only part of the output of %s (%s) could be kept, in %s: %s. Its result counts all the same\n", k.Name, k.Run, lg.path, Redact(err.Error()))
		case o.Result != GatePass && lg.leftOut() > 0:
			_, _ = fmt.Fprintf(progress, "%s (%s): %s; the start and the end of its output are in %s\n", k.Name, k.Run, o.Result, lg.path)
		case o.Result != GatePass:
			_, _ = fmt.Fprintf(progress, "%s (%s): %s; its whole output is in %s\n", k.Name, k.Run, o.Result, lg.path)
		}
		// A required check's failure is LandCheck.Failed, and a stopped one's is said by landChecks.
		if !k.Required && o.Result != GatePass && ctx.Err() == nil {
			_, _ = fmt.Fprintf(progress, "%s (%s), an optional check: %s\n\n%s\n\n", k.Name, k.Run, o.Result, checkFailure(o, lg))
		}
		return o
	})
	return out, kept, ok
}

// checkFailure is what a check that did not pass says: the lines of its output that name the failure,
// else its last lines, as before.
func checkFailure(o GateOutcome, lg *checkLog) string {
	if lg != nil {
		if s := lg.failure(); s != "" {
			return cleanOutput(s)
		}
	}
	return lastLines(strings.TrimSpace(o.Output), failureLines)
}
