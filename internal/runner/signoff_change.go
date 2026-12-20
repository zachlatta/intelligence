package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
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

// maxHolds bounds the reasons one kind of doubt adds.
const maxHolds = 3

// reviewChange reads the change a sign-off reviews from the checkout: from the merge base of head
// and baseCommit (origin/<base> as ref names it) to the index ienv names (HEAD and the uncommitted
// work). earlier are base commits the run had before (a restored checkpoint's), which baseCommit
// must still contain. Doubts about the ancestry become Hold reasons, never a failed checkpoint;
// a change that cannot be read at all is an error.
func reviewChange(ctx context.Context, env, ienv []string, repo, ref, head, baseCommit string, earlier []string) (*signoff.Diff, error) {
	from, hold := changeBase(ctx, env, repo, ref, head, baseCommit, earlier)
	d, err := readChange(ctx, ienv, repo, from)
	if err != nil {
		return nil, err
	}
	d.Base = from
	if len(hold) == 0 && from != baseCommit {
		hold = overlap(ctx, env, ienv, repo, ref, from, baseCommit, d)
	}
	d.Hold = hold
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

// resetHolds says why ref was reset under the run: a commit it pointed at before (in its reflog,
// which a fresh clone starts, or among earlier) that baseCommit does not contain, or that the
// checkout lacks.
func resetHolds(ctx context.Context, env []string, repo, ref, baseCommit string, earlier []string) []string {
	prior := slices.Clone(earlier)
	if out, err := git(ctx, env, repo, "reflog", "show", "--format=%H", "-n", "100", "refs/remotes/"+ref, "--"); err == nil {
		prior = append(prior, strings.Fields(out)...)
	}
	var hold []string
	seen := map[string]bool{}
	for _, p := range prior {
		if seen[p] || p == baseCommit {
			continue
		}
		seen[p] = true
		if !shaRE.MatchString(p) {
			hold = append(hold, "ancestry: an earlier base of the run is not a commit id")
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

// overlap says why work the base branch gained since mb overlaps the run's change d: a path
// both changed (a rename's old path included) where the run's version, in the index ienv names,
// differs from baseCommit's and so does its HEAD's. A path where either agrees (the run's work already
// landed, with or without an edit on top since) is no overlap.
// A read that fails is a reason too.
func overlap(ctx context.Context, env, ienv []string, repo, ref, mb, baseCommit string, d *signoff.Diff) []string {
	out, err := gitBytes(ctx, env, repo, "diff", "-z", "--name-status", "-M", "--no-ext-diff", mb, baseCommit)
	if err != nil {
		return []string{"overlap: what " + ref + " changed since the merge base could not be read: " + err.Error()}
	}
	theirs := map[string]bool{}
	fields := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	for i := 0; i < len(fields) && fields[i] != ""; {
		n := 1
		if fields[i][0] == 'R' || fields[i][0] == 'C' {
			n = 2
		}
		for _, p := range fields[i+1 : min(i+1+n, len(fields))] {
			theirs[p] = true
		}
		i += 1 + n
	}
	var both []string
	for _, f := range d.Files {
		for _, p := range []string{f.Path, f.OldPath} {
			if p != "" && theirs[p] && !slices.Contains(both, p) {
				both = append(both, p)
			}
		}
	}
	if len(both) == 0 {
		return nil
	}
	// Main's version is the run's own when it matches the run's work (landed already) or the run's
	// HEAD (its commit landed, and any edit on top is the run's alone).
	differs := func(e []string, args ...string) (map[string]bool, error) {
		out, err := gitBytes(ctx, withEnv(e, "GIT_LITERAL_PATHSPECS=1"), repo,
			append(append([]string{"diff", "-z", "--name-only", "--no-renames", "--no-ext-diff"}, args...), append([]string{"--"}, both...)...)...)
		set := map[string]bool{}
		for _, p := range strings.Split(string(out), "\x00") {
			set[p] = true
		}
		return set, err
	}
	fromWork, err := differs(ienv, "--cached", baseCommit)
	if err != nil {
		return []string{"overlap: whether this run's versions of " + listed(both, 10) + " match " + ref + "'s could not be read: " + err.Error()}
	}
	fromHead, err := differs(env, baseCommit, "HEAD")
	if err != nil {
		return []string{"overlap: whether this run's commits' versions of " + listed(both, 10) + " match " + ref + "'s could not be read: " + err.Error()}
	}
	both = slices.DeleteFunc(both, func(p string) bool { return !fromWork[p] || !fromHead[p] })
	if len(both) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("overlap: %s also changed %s since the merge base %s, and this run's version differs; "+
		"rebase on %s so the review reads only this run's change", ref, listed(both, 10), short(mb), ref)}
}
