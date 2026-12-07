package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
)

// Stale branches (README, Workflows, Sibling lands and stale branches). When several runs work on
// one repository, one landing can move main under the others: on 2026-12-06 a repo-wide rename
// landed while another run kept building on the old tree for 41 minutes, and its Meets gate spent
// 25 minutes on the full test suite before sending it back, only to rebase. CheckBase is what a
// gate reads first, in seconds, so a branch that cannot be reviewed as it is goes back for a rebase
// before any full test run.

// MaxBehind is how many commits of the base branch a branch may lack before a gate counts it stale
// even when nothing conflicts: past it, what the gate tests is too far from what would land.
const MaxBehind = 30

// maxListed bounds the conflicts and renames a check or a change summary keeps.
const maxListed = 200

// BaseCheck is how a branch's commit stands against its base branch.
type BaseCheck struct {
	Head      string   `json:"head"`
	Base      string   `json:"base"`                // the base branch's commit it was checked against
	BaseRef   string   `json:"baseRef"`             // the ref it was read from, like origin/main
	Behind    int      `json:"behind"`              // commits of the base the branch lacks
	Conflicts []string `json:"conflicts,omitempty"` // files a merge of the two conflicts in
	Renamed   []string `json:"renamed,omitempty"`   // "old → new": paths the base renamed or moved that the branch changes
	Stale     bool     `json:"stale"`
	Detail    string   `json:"detail,omitempty"` // why it is stale and what to do; empty when it is not
}

// CheckBase reads how head stands against baseRef in repo: how far behind it is, whether merging
// them conflicts (git merge-tree, which writes nothing to the checkout) and whether the base renamed
// or moved a path the branch changes. Stale is any of those, or more than MaxBehind commits behind.
func CheckBase(ctx context.Context, env []string, repo, head, baseRef string) (BaseCheck, error) {
	c := BaseCheck{BaseRef: baseRef}
	var err error
	if c.Head, err = git(ctx, env, repo, "rev-parse", "--verify", "--quiet", head+"^{commit}"); err != nil {
		return c, fmt.Errorf("%s is not a commit in the checkout", head)
	}
	if c.Base, err = git(ctx, env, repo, "rev-parse", "--verify", "--quiet", baseRef+"^{commit}"); err != nil {
		return c, fmt.Errorf("%s is not a commit in the checkout", baseRef)
	}
	n, err := git(ctx, env, repo, "rev-list", "--count", c.Head+".."+c.Base)
	if err != nil {
		return c, err
	}
	if c.Behind, err = strconv.Atoi(n); err != nil || c.Behind == 0 {
		return c, err
	}
	mb, err := git(ctx, env, repo, "merge-base", c.Head, c.Base)
	if err != nil {
		return c, fmt.Errorf("%s and %s share no history", short(c.Head), baseRef)
	}
	if c.Conflicts, err = mergeConflicts(ctx, env, repo, c.Base, c.Head); err != nil {
		return c, err
	}
	if c.Renamed, err = renamedUnder(ctx, env, repo, mb, c.Base, c.Head); err != nil {
		return c, err
	}
	c.Stale = len(c.Conflicts) > 0 || len(c.Renamed) > 0 || c.Behind > MaxBehind
	if c.Stale {
		c.Detail = c.detail()
	}
	return c, nil
}

func (c BaseCheck) detail() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s is %d %s behind %s (%s)", short(c.Head), c.Behind, plural(c.Behind, "commit", "commits"), c.BaseRef, short(c.Base))
	var why []string
	if len(c.Conflicts) > 0 {
		why = append(why, "merging it with "+c.BaseRef+" conflicts in "+listed(c.Conflicts, 20))
	}
	if len(c.Renamed) > 0 {
		why = append(why, c.BaseRef+" renamed or moved paths it changes: "+listed(c.Renamed, 20))
	}
	if len(why) == 0 {
		why = append(why, fmt.Sprintf("more than %d commits", MaxBehind))
	}
	fmt.Fprintf(&b, ": %s. Rebase it on %s now (git fetch origin, then git rebase %s), resolve, run the tests and commit, "+
		"before a gate spends a full test run on the old base.", strings.Join(why, "; "), c.BaseRef, c.BaseRef)
	return b.String()
}

// listed is up to n of items, joined, and how many more there are.
func listed(items []string, n int) string {
	if len(items) <= n {
		return strings.Join(items, ", ")
	}
	return strings.Join(items[:n], ", ") + fmt.Sprintf(" and %d more", len(items)-n)
}

// mergeConflicts is the files a merge of base and head conflicts in. A git too old for
// merge-tree --write-tree (before 2.38) finds none rather than failing the check.
func mergeConflicts(ctx context.Context, env []string, repo, base, head string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", base, head)
	cmd.Dir, cmd.Env = repo, env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return nil, nil
	case errors.As(err, &ee) && ee.ExitCode() == 1:
		// the tree, then each conflicted file
		fields := strings.Split(strings.TrimRight(out.String(), "\x00"), "\x00")
		var files []string
		for _, f := range fields[1:] {
			if f != "" && !slices.Contains(files, f) && len(files) < maxListed {
				files = append(files, f)
			}
		}
		return files, nil
	case errors.As(err, &ee) && ee.ExitCode() == 129:
		return nil, nil // an older git: no merge-tree --write-tree
	}
	return nil, fmt.Errorf("git merge-tree: %v: %s", err, Redact(strings.TrimSpace(errb.String())))
}

// renames is what diff -M --name-status -z reports between a and b: every changed path, and each
// rename as old → new.
func renames(ctx context.Context, env []string, repo, a, b string) (files int, renamed [][2]string, err error) {
	out, err := gitBytes(ctx, env, repo, "diff", "-z", "--name-status", "-M", a, b)
	if err != nil {
		return 0, nil, err
	}
	fields := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	for i := 0; i < len(fields); {
		status := fields[i]
		if status == "" {
			break
		}
		switch status[0] {
		case 'R', 'C':
			if i+2 >= len(fields) {
				return files, renamed, nil
			}
			if status[0] == 'R' {
				renamed = append(renamed, [2]string{fields[i+1], fields[i+2]})
			}
			i += 3
		default:
			i += 2
		}
		files++
	}
	return files, renamed, nil
}

// renamedUnder is the renames base made since mb ("old → new") of a path head changes since mb, or
// of a file in a folder head adds to that base moved away entirely.
func renamedUnder(ctx context.Context, env []string, repo, mb, base, head string) ([]string, error) {
	_, theirs, err := renames(ctx, env, repo, mb, base)
	if err != nil || len(theirs) == 0 {
		return nil, err
	}
	ours, err := gitBytes(ctx, env, repo, "diff", "-z", "--name-only", "--no-renames", mb, head)
	if err != nil {
		return nil, err
	}
	changed := map[string]bool{}
	dirs := map[string]bool{}
	for _, p := range strings.Split(string(ours), "\x00") {
		if p != "" {
			changed[p] = true
			for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
				dirs[d] = true
			}
		}
	}
	gone := map[string]bool{} // folders the base no longer has
	isGone := func(d string) bool {
		if v, ok := gone[d]; ok {
			return v
		}
		_, err := git(ctx, env, repo, "cat-file", "-e", base+":"+d)
		gone[d] = err != nil
		return gone[d]
	}
	var out []string
	for _, r := range theirs {
		d := path.Dir(r[0])
		if changed[r[0]] || (d != "." && dirs[d] && isGone(d)) {
			if len(out) < maxListed {
				out = append(out, r[0]+" → "+r[1])
			}
		}
	}
	return out, nil
}

// ChangeSummary is what base..landed changed: how many files, and the renames and moves in it as
// "old → new" (at most 200).
func ChangeSummary(ctx context.Context, env []string, repo, base, landed string) (int, []string, error) {
	files, rs, err := renames(ctx, env, repo, base, landed)
	if err != nil {
		return 0, nil, err
	}
	var renamed []string
	for _, r := range rs {
		if len(renamed) < maxListed {
			renamed = append(renamed, r[0]+" → "+r[1])
		}
	}
	return files, renamed, nil
}
