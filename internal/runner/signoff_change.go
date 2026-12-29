package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"

	"github.com/zachlatta/intelligence/internal/signoff"
)

// The change a V2 sign-off reviews (README, Sign-off policy) is the run's own: its commits and
// uncommitted work since the merge base of HEAD and origin/<base>. Read from the base branch's tip
// instead, everything the base branch gained while the run worked would count as the run's,
// reversed (a migration landed by other work showing as one the run deletes). The checkpoint's
// bundle and delivery still go from the tip (Meta.BaseCommit); only the review reads from the
// merge base. Where the run's own change cannot be told apart with confidence, the change is held
// for a human (signoff.Diff.Hold) and nothing about it is approved automatically.
//
// A base branch reset under the run (main moved back, or rewritten, after the run was cut from it)
// would make commits main dropped look like the run's. The reflog of origin/<base> cannot show it
// alone: a fresh clone starts with no entry for where the branch was. So Prepare records the commit
// the run started from in the checkout's git config (startBaseKey), every checkpoint carries it
// (Meta.StartBase), a restore puts it back, and the review holds the change when the record is
// missing, is not a commit id, names a commit the checkout lacks, or origin/<base> no longer
// contains it.

// startBaseKey is the checkout's git config key holding the commit of origin/<base> the run
// started from.
const startBaseKey = "intelligence.startBase"

// maxHolds bounds the reasons one kind of doubt adds.
const maxHolds = 3

// maxInvolved bounds the paths an overlap check compares; past it the change is held.
const maxInvolved = 1000

// setStartBase records sha as the commit the run started from in repo ("" records that it is
// unknown, which holds every review).
func setStartBase(ctx context.Context, env []string, repo, sha string) error {
	_, err := git(ctx, env, repo, "config", "--local", "--replace-all", startBaseKey, sha)
	return err
}

// readStartBase is the commit the run started from as repo records it ("" when it records none);
// more than one record is an error.
func readStartBase(ctx context.Context, env []string, repo string) (string, error) {
	out, code := gitCode(ctx, env, repo, "config", "--local", "--get-all", startBaseKey)
	switch {
	case code == 1:
		return "", nil
	case code != 0:
		return "", fmt.Errorf("git config exited %d", code)
	case strings.Contains(out, "\n"):
		return "", errors.New("it is recorded more than once")
	}
	return out, nil
}

// gitCode runs git and returns its output and exit code (-1 when it did not run).
func gitCode(ctx context.Context, env []string, repo string, args ...string) (string, int) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = repo, env
	out, err := cmd.Output()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return strings.TrimSpace(string(out)), 0
	case errors.As(err, &ee):
		return "", ee.ExitCode()
	}
	return "", -1
}

// reviewGit shares Git's object store. Review and landing use a private Git
// directory and configuration, with attributes supplied by the reviewed tree.
// Run reads from that directory so Git uses the stored, clean-filtered blobs.
func reviewGit(ctx context.Context, env []string, repo string) ([]string, func(), error) {
	source, err := git(ctx, asPushed(env), repo, "rev-parse", "--show-object-format", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, nil, err
	}
	format, objects, ok := strings.Cut(source, "\n")
	if !ok || objects == "" {
		return nil, nil, errors.New("cannot locate the repository's object store")
	}
	dir, err := os.MkdirTemp("", "review-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	view := asPushed([]string{"PATH=" + envOf(env, "PATH"), "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_ATTR_NOSYSTEM=1"})
	if _, err := git(ctx, view, dir, "init", "-q", "--bare", "--template=", "--object-format="+format); err != nil {
		cleanup()
		return nil, nil, err
	}
	return append(view, "GIT_DIR="+dir, "GIT_OBJECT_DIRECTORY="+objects), cleanup, nil
}

// fetchReviewed has the checkout fetch the file contents a comparison (diff-tree's or diff-index's
// arguments) names and a blobless clone may lack: a reviewGit view has no origin to ask.
func fetchReviewed(ctx context.Context, env []string, repo string, compare ...string) error {
	raw, err := gitBytes(ctx, env, repo, append(compare, "--")...)
	if err != nil {
		return err
	}
	var ids strings.Builder
	fields := strings.Split(string(raw), "\x00") // ":<modes> <ids> <status>", then its path
	for i := 0; i+1 < len(fields); i += 2 {
		f := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(f) != 5 {
			return errors.New("git's list of changed files could not be read")
		}
		for side := range 2 {
			if mode, id := f[side], f[side+2]; mode != "160000" && strings.Trim(id, "0") != "" {
				ids.WriteString(id + "\n")
			}
		}
	}
	if ids.Len() == 0 {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", "cat-file", "--batch-check")
	cmd.Dir, cmd.Env, cmd.Stdin = repo, env, strings.NewReader(ids.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git cat-file: %w: %s", err, Redact(strings.TrimSpace(string(out))))
	}
	return nil
}

// reviewChange reads the change a sign-off reviews from the checkout: from the merge base of head
// and baseCommit (origin/<base> as ref names it) to head and then the working index.
// start is the commit the run started from (startBaseKey; startErr when it could not be
// read) and earlier other base commits the run had (a restored checkpoint's): baseCommit must
// still contain each. Doubts about the ancestry become Hold reasons, never a failed checkpoint;
// a change that cannot be read at all is an error.
func reviewChange(ctx context.Context, env, view []string, repo, ref, head, baseCommit, start string, startErr error, earlier []string) (*signoff.Diff, error) {
	var hold []string
	switch {
	case startErr != nil:
		hold = append(hold, "ancestry: the record of the commit this run started from could not be read: "+startErr.Error())
	case start == "":
		hold = append(hold, "ancestry: the checkout has no record of the commit this run started from, so a reset of "+ref+
			" under the run cannot be ruled out")
	default:
		earlier = append([]string{start}, earlier...)
	}
	from, ancestry := changeBase(ctx, env, repo, ref, head, baseCommit, earlier)
	hold = append(hold, ancestry...)
	d := &signoff.Diff{Base: from, Head: head, Files: []signoff.File{}}
	viewDir := envOf(view, "GIT_DIR")
	if err := fetchReviewed(ctx, env, repo, "diff-tree", "-r", "-z", "--raw", "--no-renames", from, head); err != nil {
		return nil, err
	}
	if err := appendChange(ctx, view, viewDir, from, head, d); err != nil {
		return nil, err
	}
	if err := appendChange(ctx, view, viewDir, head, "", d); err != nil {
		return nil, err
	}
	if len(hold) == 0 && from != baseCommit {
		hold = overlap(ctx, view, viewDir, ref, from, baseCommit, d)
	}
	d.Hold = hold
	// Of the commits, unlike the rest: they are what lands, whatever the index and the working tree hold.
	d.Environment = readEnvironmentChange(ctx, env, repo, from, head)
	return d, nil
}

// changeBase is the commit to read the run's change from, the merge base of head and baseCommit
// when there is exactly one (else baseCommit, as before), and why that is in doubt: a shallow
// checkout, no or several merge bases, or a base branch that no longer contains a commit it held.
func changeBase(ctx context.Context, env []string, repo, ref, head, baseCommit string, earlier []string) (string, []string) {
	var hold []string
	if s, err := git(ctx, env, repo, "rev-parse", "--is-shallow-repository"); err != nil || s != "false" {
		hold = append(hold, "ancestry: the checkout is shallow, so its merge base with "+ref+" cannot be verified")
	}
	hold = append(hold, resetHolds(ctx, env, repo, ref, baseCommit, earlier)...)
	bases, err := mergeBases(ctx, env, repo, head, baseCommit)
	switch {
	case err != nil:
		return baseCommit, append(hold, "ancestry: the merge base of HEAD and "+ref+" could not be read: "+err.Error())
	case len(bases) == 0:
		return baseCommit, append(hold, fmt.Sprintf("ancestry: HEAD (%s) and %s (%s) share no history, so this run's own change cannot be told apart",
			short(head), ref, short(baseCommit)))
	case len(bases) > 1:
		return baseCommit, append(hold, fmt.Sprintf("ancestry: HEAD (%s) and %s (%s) have %d merge bases (a criss-cross merge), so this run's own change is ambiguous",
			short(head), ref, short(baseCommit), len(bases)))
	}
	return bases[0], hold
}

// mergeBases is every merge base of a and b (none when they share no history).
func mergeBases(ctx context.Context, env []string, repo, a, b string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "merge-base", "--all", a, b)
	cmd.Dir, cmd.Env = repo, env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee) && ee.ExitCode() == 1 && strings.TrimSpace(out.String()) == "" && strings.TrimSpace(errb.String()) == "":
		return nil, nil
	default:
		return nil, fmt.Errorf("git merge-base: %v: %s", err, Redact(strings.TrimSpace(errb.String())))
	}
	bases := strings.Fields(out.String())
	for _, s := range bases {
		if !shaRE.MatchString(s) {
			return nil, fmt.Errorf("git merge-base: unexpected output %q", short(s))
		}
	}
	return bases, nil
}

// resetHolds says why ref was reset under the run: a commit it pointed at before (earlier, then
// its reflog when it has one) that baseCommit does not contain, or that the checkout lacks. A
// reflog that exists but cannot be read is a reason too.
func resetHolds(ctx context.Context, env []string, repo, ref, baseCommit string, earlier []string) []string {
	var hold []string
	prior := slices.Clone(earlier)
	switch _, code := gitCode(ctx, env, repo, "reflog", "exists", "refs/remotes/"+ref); code {
	case 0:
		out, err := git(ctx, env, repo, "reflog", "show", "--format=%H", "-n", "100", "refs/remotes/"+ref, "--")
		if err != nil {
			hold = append(hold, "ancestry: the reflog of "+ref+" could not be read: "+err.Error())
		}
		prior = append(prior, strings.Fields(out)...)
	case 1: // no reflog: the start base is the evidence
	default:
		hold = append(hold, "ancestry: whether "+ref+" has a reflog could not be read")
	}
	seen := map[string]bool{}
	for _, p := range prior {
		if seen[p] || p == baseCommit {
			continue
		}
		seen[p] = true
		if !shaRE.MatchString(p) {
			hold = append(hold, "ancestry: a recorded base of the run is not a commit id")
		} else if _, err := git(ctx, env, repo, "merge-base", "--is-ancestor", p, baseCommit); err != nil {
			hold = append(hold, fmt.Sprintf("ancestry: %s no longer contains %s, which it pointed at before (a reset or rewritten base branch), "+
				"so this run's base is not verified", ref, short(p)))
		}
		if len(hold) == maxHolds {
			break
		}
	}
	return hold
}

// overlap says why work the base branch gained since mb overlaps the run's change d. The two
// collide on a path both changed (a rename's old path included), and on a file one side changed
// where the other changed something inside a folder of that name (a slash-delimited prefix, so
// docs/guide and docs/guide-2/page.md do not). Such a path is no overlap when the run's version
// of it, in the working index or at its HEAD, is baseCommit's: the run's work
// already landed, with or without an edit on top since. A read that fails is a reason too.
func overlap(ctx context.Context, env []string, repo, ref, mb, baseCommit string, d *signoff.Diff) []string {
	// Tree entries give us both paths of a rename without needing either
	// file's contents, which a blobless checkout may not have fetched.
	paths, err := reviewPaths(ctx, env, repo, mb, baseCommit)
	if err != nil {
		return []string{"overlap: what " + ref + " changed since the merge base could not be read: " + err.Error()}
	}
	theirs := map[string]bool{}
	under := map[string][]string{} // a folder → the paths the base branch changed in it
	for _, p := range paths {
		theirs[p] = true
		for dir := path.Dir(p); dir != "." && dir != "/"; dir = path.Dir(dir) {
			under[dir] = append(under[dir], p)
		}
	}
	var involved []string
	seen := map[string]bool{}
	add := func(ps ...string) {
		for _, p := range ps {
			if !seen[p] {
				seen[p] = true
				involved = append(involved, p)
			}
		}
	}
	for _, f := range d.Files {
		for _, p := range []string{f.Path, f.OldPath} {
			if p == "" {
				continue
			}
			if theirs[p] {
				add(p)
			}
			for _, q := range under[p] { // the base branch changed paths inside the run's file's name
				add(p, q)
				if len(involved) > maxInvolved {
					break
				}
			}
			for dir := path.Dir(p); dir != "." && dir != "/"; dir = path.Dir(dir) {
				if theirs[dir] { // the base branch changed a file named as the run's folder
					add(p, dir)
				}
			}
		}
		if len(involved) > maxInvolved {
			return []string{fmt.Sprintf("overlap: %s changed more than %d paths this run's change collides with; rebase on %s so the review "+
				"reads only this run's change", ref, maxInvolved, ref)}
		}
	}
	if len(involved) == 0 {
		return nil
	}
	differs := func(args ...string) (map[string]bool, error) {
		out, err := gitBytes(ctx, withEnv(env, "GIT_LITERAL_PATHSPECS=1"), repo,
			append(append([]string{"diff", "-z", "--name-only", "--no-renames", "--no-ext-diff", "--ignore-submodules=none"}, args...), append([]string{"--"}, involved...)...)...)
		set := map[string]bool{}
		for _, p := range strings.Split(string(out), "\x00") {
			set[p] = true
		}
		return set, err
	}
	fromWork, err := differs("--cached", baseCommit)
	if err != nil {
		return []string{"overlap: whether this run's versions of " + listed(involved, 10) + " match " + ref + "'s could not be read: " + err.Error()}
	}
	fromHead, err := differs(baseCommit, d.Head)
	if err != nil {
		return []string{"overlap: whether this run's commits' versions of " + listed(involved, 10) + " match " + ref + "'s could not be read: " + err.Error()}
	}
	conflicted := slices.DeleteFunc(involved, func(p string) bool { return !fromWork[p] || !fromHead[p] })
	if len(conflicted) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("overlap: %s also changed %s since the merge base %s, and this run's version differs; "+
		"rebase on %s so the review reads only this run's change", ref, listed(conflicted, 10), short(mb), ref)}
}
