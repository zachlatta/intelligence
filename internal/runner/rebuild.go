package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Built files and a moving main (README, Workflows, Approved changes and holds). Two changes of
// different sources conflict in the files a build makes of them, and nobody can merge those by hand.
// So a rebase takes the base branch's copy of a built file that conflicts, and builds them all again
// once every commit is on. The list of built files and the command that builds them come from the
// base branch (LandListFile), never from the change.

// buildTimeout bounds one run of the build command.
const buildTimeout = 10 * time.Minute

type RebaseOptions struct {
	// ListAt is the commit whose LandListFile says what is built, and by what command; "" is the base.
	// A base that is not on the base branch yet, as in a queue of changes, needs the branch's own.
	ListAt   string
	Progress io.Writer // hears that a build runs; nil: nobody

	// onConflict hears what git said of a conflict that stops the rebase, while it is still open.
	onConflict func(said string)
	isolation  TrainIsolation
}

// Rebased is how a rebase ended: at Head, or stopped by Conflict.
type Rebased struct {
	Head     string
	Conflict []string // the files that conflict, built ones among them; none: the rebase is done
	Built    bool     // the build command ran
	Changed  bool     // and changed what the commits had: Head's last commit has the result
}

// BuildError is a build that gave nothing to land: it failed, or did more than build.
type BuildError struct {
	Command string
	Outcome GateOutcome
}

func (e *BuildError) Error() string {
	return fmt.Sprintf("building the built files again (%s, from %s on the base branch) failed, so there is nothing to land: %s",
		e.Command, LandListFile, lastLines(strings.TrimSpace(e.Outcome.Output), 20))
}

// RebaseCommits puts commits, oldest first and none of them a merge, on base in the checkout dir,
// which has no loose work. A conflict in built files alone takes base's copy of them. When a commit
// changes a built file the build command runs at the end, conflict or not, so an edit made there by
// hand never stays, and what it makes goes into the last of the commits. A commit left with no
// change is dropped, unless it had none from the start; so are all when the build undoes all they did.
//
// The checkout, and the branch it is on, move to the result. After a conflict or an error (a
// *BuildError when the build gave nothing to land) they are where they were.
func RebaseCommits(ctx context.Context, env []string, dir, base string, commits []string, o RebaseOptions) (Rebased, error) {
	return rebuilding(ctx, env, dir, base, o, func(r *rebaser) (Rebased, error) {
		if len(commits) == 0 {
			return Rebased{Head: r.base}, r.checkout(ctx, r.base)
		}
		touched, err := r.touchBuilt(ctx, commits)
		if err != nil {
			return Rebased{}, err
		}
		rest, at, err := r.alreadyOn(ctx, commits)
		if err != nil {
			return Rebased{}, err
		}
		if err := r.checkout(ctx, at); err != nil {
			return Rebased{}, err
		}
		for _, c := range rest {
			if files, err := r.pick(ctx, c); err != nil || len(files) > 0 {
				return Rebased{Conflict: files}, err
			}
		}
		return r.finish(ctx, touched, commits[len(commits)-1])
	})
}

// mergeBase puts base under a branch that has merges of its own, which a rebase would redo: it
// merges base into head (nothing to do when head has it), with built files as RebaseCommits has them.
func mergeBase(ctx context.Context, env []string, dir, base, head string, o RebaseOptions) (Rebased, error) {
	return rebuilding(ctx, env, dir, base, o, func(r *rebaser) (Rebased, error) {
		from, err := r.git(ctx, "merge-base", r.base, head)
		if err != nil {
			return Rebased{}, err
		}
		changed, err := changedPaths(ctx, r.env, dir, from, head)
		if err != nil {
			return Rebased{}, err
		}
		if err := r.checkout(ctx, head); err != nil {
			return Rebased{}, err
		}
		if out, merr := r.run(ctx, "merge", "--no-edit", r.base); merr != nil {
			if files, err := r.takeBase(ctx, "merge", out); err != nil || len(files) > 0 {
				return Rebased{Conflict: files}, err
			}
			// strip: git's own list of the conflicts is in the message, as comments
			if _, err := r.git(ctx, "commit", "--quiet", "--no-verify", "--no-edit", "--cleanup=strip"); err != nil {
				return Rebased{}, err
			}
		}
		return r.finish(ctx, slices.ContainsFunc(changed, r.list.built), head)
	})
}

// ontoBase puts the change from base's branch to head on base, as a land does: its commits that
// base lacks, as git rebase picks them, or a merge when merge is set.
func ontoBase(ctx context.Context, env []string, dir, base, head string, merge bool, o RebaseOptions) (Rebased, error) {
	if merge {
		return mergeBase(ctx, env, dir, base, head, o)
	}
	out, err := git(ctx, env, dir, "rev-list", "--reverse", "--topo-order", "--no-merges", "--cherry-pick", "--right-only", base+"..."+head)
	if err != nil {
		return Rebased{}, err
	}
	return RebaseCommits(ctx, env, dir, base, strings.Fields(out), o)
}

// hasMerges says whether head has a merge that base lacks.
func hasMerges(ctx context.Context, env []string, dir, base, head string) (bool, error) {
	out, err := git(ctx, env, dir, "rev-list", "--merges", "--max-count=1", base+".."+head)
	return out != "", err
}

// rebaser is one rebase in a checkout, with its HEAD detached.
type rebaser struct {
	env       []string // git's
	buildEnv  []string
	dir, base string
	list      LandList
	o         RebaseOptions
	building  bool // the build command started: what it left loose is its own
}

// rebuilding runs do with dir's HEAD detached, then moves dir's branch to the result, or puts dir
// back as it was when there is none.
func rebuilding(ctx context.Context, env []string, dir, base string, o RebaseOptions, do func(*rebaser) (Rebased, error)) (Rebased, error) {
	r := &rebaser{env: withEnv(env, "GIT_EDITOR=true", "GIT_SEQUENCE_EDITOR=true", "GIT_LITERAL_PATHSPECS=1"), buildEnv: env, dir: dir, o: o}
	loose, err := r.loose(ctx)
	if err != nil {
		return Rebased{}, err
	}
	if len(loose) > 0 {
		return Rebased{}, fmt.Errorf("the checkout has changes that are not committed: %s", listed(loose, 10))
	}
	if r.base, err = r.git(ctx, "rev-parse", "--verify", "--quiet", base+"^{commit}"); err != nil {
		return Rebased{}, fmt.Errorf("%s is not a commit in the checkout", base)
	}
	at := o.ListAt
	if at == "" {
		at = r.base
	}
	if r.list, err = landListAt(ctx, r.env, dir, at); err != nil {
		return Rebased{}, err
	}
	was, err := r.git(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return Rebased{}, err
	}
	branch, _ := r.git(ctx, "symbolic-ref", "--quiet", "HEAD") // none: detached already
	res, err := do(r)
	// The context may be over: the checkout goes back to its branch all the same.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err == nil && len(res.Conflict) == 0 {
		if branch == "" {
			return res, nil
		}
		// was: a branch that something else moved meanwhile is not overwritten.
		if _, err = r.git(cctx, "update-ref", "-m", "land: on "+short(r.base), branch, res.Head, was); err == nil {
			_, err = r.git(cctx, "symbolic-ref", "HEAD", branch)
			return res, err
		}
	}
	return Rebased{Conflict: res.Conflict}, errors.Join(err, r.restore(cctx, was, branch))
}

// restore puts the checkout back at was, on branch.
func (r *rebaser) restore(ctx context.Context, was, branch string) error {
	_, err := r.git(ctx, "reset", "--quiet", "--hard")
	if r.building {
		_, cerr := r.git(ctx, "clean", "--quiet", "-fd") // nothing was loose before the build
		err = errors.Join(err, cerr)
	}
	err = errors.Join(err, r.checkout(ctx, was))
	if branch != "" {
		_, serr := r.git(ctx, "symbolic-ref", "HEAD", branch)
		err = errors.Join(err, serr)
	}
	if err != nil {
		return fmt.Errorf("putting the checkout back at %s: %w", short(was), err)
	}
	return nil
}

// Not the repository's hooks: the commits passed them, and its checks run on the result. Nor a
// conflict git remembers how somebody resolved: that is nothing the sign-off saw.
var rebaseGit = slices.Concat(noHooks, []string{"-c", "rerere.enabled=false"})

func (r *rebaser) git(ctx context.Context, args ...string) (string, error) {
	return git(ctx, r.env, r.dir, slices.Concat(rebaseGit, args)...)
}

// run is git with all it said, also on failure.
func (r *rebaser) run(ctx context.Context, args ...string) (string, error) {
	return gitOutput(ctx, r.env, r.dir, slices.Concat(rebaseGit, args)...)
}

func (r *rebaser) checkout(ctx context.Context, commit string) error {
	_, err := r.git(ctx, "checkout", "--quiet", "--detach", commit)
	return err
}

// loose is every file with a change that is not committed, one git does not know included.
func (r *rebaser) loose(ctx context.Context) ([]string, error) {
	entries, err := gitPaths(ctx, r.env, r.dir, slices.Concat(rebaseGit, []string{"status", "--porcelain", "-z", "--no-renames", "--untracked-files=all"})...)
	for i, e := range entries {
		entries[i] = e[min(len(e), len("XY ")):]
	}
	return entries, err
}

// touchBuilt says whether any of commits changes a built file.
func (r *rebaser) touchBuilt(ctx context.Context, commits []string) (bool, error) {
	for _, c := range commits {
		paths, err := gitPaths(ctx, r.env, r.dir, "diff-tree", "--root", "-r", "-z", "--no-commit-id", "--name-only", "--no-renames", c)
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(paths, r.list.built) {
			return true, nil
		}
	}
	return false, nil
}

// alreadyOn is the commits past those that sit on base as they are, and the commit to start them from.
func (r *rebaser) alreadyOn(ctx context.Context, commits []string) (rest []string, at string, err error) {
	at = r.base
	on := true
	for i, c := range commits {
		parents, err := r.git(ctx, "rev-list", "--parents", "--max-count=1", c)
		if err != nil {
			return nil, "", err
		}
		ids := strings.Fields(parents)
		if len(ids) > 2 {
			return nil, "", fmt.Errorf("%s is a merge: a rebase takes none", short(c))
		}
		if on = on && len(ids) == 2 && ids[1] == at; on {
			at = ids[0]
			continue
		}
		if rest == nil {
			rest = commits[i:]
		}
	}
	return rest, at, nil
}

// pick puts commit c on HEAD. files are those whose conflict stops the rebase.
func (r *rebaser) pick(ctx context.Context, c string) (files []string, err error) {
	out, perr := r.run(ctx, "cherry-pick", "--allow-empty", c)
	if perr == nil {
		return nil, nil
	}
	if files, err := r.takeBase(ctx, "cherry-pick", out); err != nil || len(files) > 0 {
		return files, err
	}
	same, err := r.stagedNothing(ctx, "HEAD")
	if err != nil {
		return nil, err
	}
	if same {
		_, err = r.git(ctx, "reset", "--quiet", "--hard") // HEAD has it all: the commit goes
		return nil, err
	}
	return nil, r.commitAs(ctx, c)
}

// commitAs commits what is staged with c's message, author and date.
func (r *rebaser) commitAs(ctx context.Context, c string) error {
	_, err := r.git(ctx, "commit", "--quiet", "--no-verify", "--cleanup=verbatim", "-C", c)
	return err
}

// stagedNothing says whether the index is commit's tree.
func (r *rebaser) stagedNothing(ctx context.Context, commit string) (bool, error) {
	_, err := r.git(ctx, "diff", "--cached", "--quiet", commit)
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// takeBase settles a stopped cherry-pick or merge (how) that conflicts in built files alone, with
// base's copy of them, staged; else it gives the files that conflict. said is git's output.
func (r *rebaser) takeBase(ctx context.Context, how, said string) ([]string, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	files, err := gitPaths(ctx, r.env, r.dir, "diff", "-z", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		// A commit that HEAD already has all of stops too. Anything else is not a conflict.
		if _, open := r.git(ctx, "rev-parse", "--verify", "--quiet", "CHERRY_PICK_HEAD"); open == nil {
			if same, err := r.stagedNothing(ctx, "HEAD"); err != nil || same {
				return nil, err
			}
		}
		return nil, fmt.Errorf("the %s on %s did not run: %s", how, short(r.base), lastLines(cleanOutput(said), 10))
	}
	if r.list.Build == "" || slices.ContainsFunc(files, func(p string) bool { return !r.list.built(p) }) {
		if r.o.onConflict != nil {
			r.o.onConflict(said)
		}
		return files, nil
	}
	for _, p := range files {
		there, err := r.git(ctx, "ls-tree", "--name-only", r.base, "--", p)
		if err != nil {
			return nil, err
		}
		take := []string{"checkout", "--quiet", r.base, "--", p}
		if there == "" {
			take = []string{"rm", "--quiet", "--force", "--", p}
		}
		if _, err := r.git(ctx, take...); err != nil {
			return nil, fmt.Errorf("taking the base branch's %s: %w", p, err)
		}
	}
	return nil, nil
}

// finish builds the built files again when the change touches any, and puts what changes into its
// last commit: HEAD, or last again when the rebase left none of the change's commits.
func (r *rebaser) finish(ctx context.Context, build bool, last string) (Rebased, error) {
	res := Rebased{}
	if build && r.list.Build != "" {
		res.Built = true
		var err error
		if res.Changed, err = r.build(ctx); err != nil {
			return res, err
		}
	}
	if res.Changed {
		if err := r.amend(ctx, last); err != nil {
			return res, err
		}
	}
	var err error
	res.Head, err = r.git(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	return res, err
}

func (r *rebaser) amend(ctx context.Context, last string) error {
	if _, err := r.git(ctx, "add", "--all"); err != nil { // only built files: build saw to it
		return err
	}
	line, err := r.git(ctx, "rev-list", "--parents", "--max-count=1", "HEAD")
	if err != nil {
		return err
	}
	ids := strings.Fields(line)
	if ids[0] == r.base {
		return r.commitAs(ctx, last)
	}
	if same, err := r.stagedNothing(ctx, r.base); err != nil {
		return err
	} else if same { // all of the commits were edits the build undoes
		_, err = r.git(ctx, "reset", "--quiet", "--hard", r.base)
		return err
	}
	if len(ids) == 2 {
		if same, err := r.stagedNothing(ctx, ids[1]); err != nil {
			return err
		} else if same { // the commit was an edit the build undoes, and nothing else
			_, err = r.git(ctx, "reset", "--quiet", "--hard", ids[1])
			return err
		}
	}
	_, err = r.git(ctx, "commit", "--quiet", "--no-verify", "--amend", "--no-edit", "--cleanup=verbatim")
	return err
}

// build runs the build command on HEAD and says whether it changed anything. It may change built
// files only.
func (r *rebaser) build(ctx context.Context) (bool, error) {
	head, err := r.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	if r.o.Progress != nil {
		_, _ = fmt.Fprintf(r.o.Progress, "Building the built files again (%s) at %s\n", r.list.Build, short(head))
	}
	r.building = true
	check := GateCheck{Name: "build", Run: r.list.Build, Timeout: buildTimeout, Required: true}
	var out GateOutcome
	if r.o.isolation != nil {
		out, err = r.o.isolation.Run(ctx, nil, r.dir, trainCheckEnv(), check)
		if err != nil {
			return false, err
		}
	} else {
		out = runCheck(ctx, r.buildEnv, r.dir, check)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	fail := func(why string) (bool, error) {
		// Only a successful command that violated the build rules needs
		// a new verdict. Preserve startup errors and timeouts for retry.
		if out.Result == GatePass {
			out.Result = GateFail
		}
		out.Output = strings.TrimSpace(out.Output + "\n" + why)
		return false, &BuildError{Command: r.list.Build, Outcome: out}
	}
	if out.Result != GatePass {
		return fail(fmt.Sprintf("[%s, exit code %d]", out.Result, out.ExitCode))
	}
	if now, err := r.git(ctx, "rev-parse", "HEAD"); err != nil {
		return false, err
	} else if now != head {
		return fail("it made a commit or moved HEAD: it may only write built files")
	}
	changed, err := r.loose(ctx)
	if err != nil {
		return false, err
	}
	if other := slices.DeleteFunc(slices.Clone(changed), r.list.built); len(other) > 0 {
		return fail("it changed files that are not listed as built: " + listed(other, 10))
	}
	return len(changed) > 0, nil
}

// replayed is approved, from its base approvedBase, put on base as one change (git merge-tree):
// the tree, and the files that conflict in it, which hold git's markers there.
func replayed(ctx context.Context, env []string, repo, approvedBase, approved, base string) (tree string, conflicts []string, err error) {
	cmd := exec.CommandContext(ctx, "git", "merge-tree", "--write-tree", "-z", "--name-only", "--no-messages", "--merge-base="+approvedBase, base, approved)
	cmd.Dir, cmd.Env = repo, env
	out, err := cmd.Output()
	var ee *exec.ExitError
	if err != nil && (!errors.As(err, &ee) || ee.ExitCode() != 1) { // not a conflict: a git too old for --merge-base (before 2.40), say
		said := ""
		if ee != nil {
			said = ": " + Redact(strings.TrimSpace(string(ee.Stderr)))
		}
		return "", nil, fmt.Errorf("replaying the approved commit on the base branch: %w%s", err, said)
	}
	tree, files, _ := strings.Cut(string(out), "\x00")
	return tree, strings.FieldsFunc(files, func(r rune) bool { return r == 0 }), nil
}

// landRebase puts the commit of a V2 land on its base in the scratch checkout and gives the result.
// over says the land ended there, with nothing pushed: res says why. A commit the build changed is
// not one whose checks passed, so its attestation is dropped from o. own, with ownEnv, is landOnce's.
func landRebase(ctx context.Context, env, ownEnv []string, own, scratch string, o *LandOptions, res *LandResult) (landed string, over bool, err error) {
	merges := false
	if _, behind := git(ctx, ownEnv, own, "merge-base", "--is-ancestor", res.Base, o.Sha); behind == nil {
		// On the base already: its merges stay as they are. Else a rebase flattens them.
		if merges, err = hasMerges(ctx, ownEnv, own, res.Base, o.Sha); err != nil {
			return "", false, err
		}
	}
	r, err := ontoBase(ctx, env, scratch, res.Base, o.Sha, merges, RebaseOptions{onConflict: func(said string) {
		res.Conflict = conflictText(ctx, env, scratch, *o, res.Base, said)
	}})
	var failed *BuildError
	switch {
	case errors.As(err, &failed) && failed != nil:
		res.Checks = []GateOutcome{failed.Outcome}
		if failed.Outcome.Result == GateError || failed.Outcome.Result == GateTimeout {
			res.Outcome = LandNotRun
			res.Detail = fmt.Sprintf("the build did not complete (%s) before any push. Check the host and retry the land", failed.Outcome.Result)
			return "", true, nil
		}
		res.Outcome = LandChecksFailed
		res.Detail = fmt.Sprintf("building the built files again (%s) failed on %s rebased on %s (%s)", failed.Command, short(o.Sha), o.Branch, short(res.Base))
		return "", true, nil
	case err != nil:
		return "", false, err
	case len(r.Conflict) > 0:
		res.Outcome = LandConflict
		res.Detail = fmt.Sprintf("rebasing %s on %s (%s) conflicts", short(o.Sha), o.Branch, short(res.Base))
		return "", true, nil
	}
	if r.Changed {
		o.Attested = ""
	}
	return r.Head, false, nil
}
