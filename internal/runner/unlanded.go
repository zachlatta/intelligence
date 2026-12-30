package runner

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxUnlanded bounds the commits an Unlanded lists; Count has them all.
const maxUnlanded = 200

// Unlanded is what a checkout holds of a run's own commits against its base branch (README,
// Workflows, Finishing).
type Unlanded struct {
	BaseRef string   `json:"baseRef,omitempty"` // origin/main, or main in a repository with no remote
	Head    string   `json:"head,omitempty"`    // "" in a repository with no commit
	Count   int      `json:"count,omitempty"`   // own commits the base branch does not have in any form
	Commits []string `json:"commits,omitempty"` // their ids, newest first, at most maxUnlanded
	Newest  int64    `json:"newest,omitempty"`  // when the newest of them was committed, a Unix time
	Landed  []string `json:"landed,omitempty"`  // own commits it has, as they are or in another form, at most maxUnlanded
	Pushed  []string `json:"pushed"`            // those of Landed that it has as they are, newest first; nil from a client that did not say
}

// ReadUnlanded reads the commits of the run that has repo as its workspace, on branch, since since.
// Its own are those made in this checkout, which the reflogs tell from commits it only read, and
// those on its own branch. The base branch has one when it is an ancestor, when a commit there makes
// the same change (a rebased or cherry-picked landing), or when it has the whole change of the tip
// (a squash). Who wrote a commit, when, and its subject are no evidence. base names origin's default
// branch when the caller knows it. before are commits the run made in a checkout it had before this
// one (MadeIn), which these reflogs do not have. It fails when there is work and no base branch to
// compare it with.
func ReadUnlanded(ctx context.Context, env []string, repo, branch, base string, since time.Time, before ...string) (Unlanded, error) {
	var u Unlanded
	head, code := gitCode(ctx, env, repo, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if code != 0 {
		ref, err := git(ctx, env, repo, "symbolic-ref", "--quiet", "HEAD")
		if err != nil {
			return u, fmt.Errorf("the checkout's HEAD cannot be read: %w", err)
		}
		if _, code := gitCode(ctx, env, repo, "show-ref", "--verify", "--quiet", ref); code != 1 {
			return u, errors.New("the checkout's HEAD cannot be read")
		}
		return u, nil // no commit yet
	}
	made, left, logged := madeHere(ctx, env, repo, "HEAD", since)
	own := "" // the tip of the run's own branch
	if ValidBranch(branch) {
		if tip, code := gitCode(ctx, env, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); code == 0 {
			own = tip
			more, _, _ := madeHere(ctx, env, repo, "refs/heads/"+branch, since)
			made = append(made, more...)
		}
	}
	made = append(made, present(ctx, env, repo, before)...)
	mine := map[string]bool{}
	made = slices.DeleteFunc(made, func(c string) bool { seen := mine[c]; mine[c] = true; return seen })

	u.BaseRef = baseRefOf(ctx, env, repo, branch, base, left)
	if u.BaseRef == "" {
		if len(made) > 0 || !logged {
			return u, errors.New("the repository's base branch could not be found")
		}
		return u, nil
	}
	baseSha, err := git(ctx, env, repo, "rev-parse", "--verify", "--quiet", u.BaseRef+"^{commit}")
	if err != nil {
		return u, err
	}
	u.Head = head
	landed, err := landedAsMade(func(args ...string) (string, error) { return git(ctx, env, repo, args...) }, made, baseSha)
	if err != nil {
		return u, err
	}
	u.Landed, u.Pushed = landed, append([]string{}, landed...)

	tips := []string{head}
	if own != "" {
		tips = append(tips, own)
	}
	for _, b := range left { // work on a branch it has since left
		if tip, code := gitCode(ctx, env, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+b+"^{commit}"); code == 0 {
			tips = append(tips, tip)
		}
	}
	seen := map[string]bool{}
	for _, tip := range tips {
		if seen["tip "+tip] {
			continue
		}
		seen["tip "+tip] = true
		past, err := commitsSince(ctx, env, repo, baseSha, tip, since)
		if err != nil {
			return u, err
		}
		// With no reflog, what HEAD has is taken for the run's: better asked about than lost.
		past = slices.DeleteFunc(past, func(c commitAt) bool {
			return seen[c.sha] || tip != own && logged && !mine[c.sha]
		})
		if len(past) == 0 {
			continue
		}
		on, err := onBase(ctx, env, repo, baseSha, tip)
		if err != nil {
			return u, err
		}
		for _, c := range past {
			seen[c.sha] = true
			switch on(c.sha) {
			case onBaseYes:
				u.Landed = append(u.Landed, c.sha)
			case onBaseNo:
				u.Count++
				u.Newest = max(u.Newest, c.at)
				if len(u.Commits) < maxUnlanded {
					u.Commits = append(u.Commits, c.sha)
				}
			case onBaseNothing: // neither landed nor left to land
			}
		}
	}
	u.Landed = u.Landed[:min(len(u.Landed), maxUnlanded)]
	return u, nil
}

// madeRE matches the reflog entries that made a commit, and not those that moved to one someone
// else made (a checkout, a reset, a fast-forward, the start of a rebase).
var madeRE = regexp.MustCompile(`^(commit( \([a-z-]+\))?|cherry-pick|revert|am|rebase): |\((pick|reword|edit|squash|fixup|continue|merge)\): |: Merge made by `)

// reflogArgs reads ref's reflog as parseReflog takes it.
func reflogArgs(ref string) []string {
	return []string{"log", "-g", "--date=unix", "--format=%H%x09%gd%x09%gs", ref, "--"}
}

// parseReflog is, of the entries since since, newest first, the commits made and the branches left.
func parseReflog(out string, since time.Time) (made, left []string) {
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 {
			continue
		}
		_, at, _ := strings.Cut(f[1], "@{")
		sec, err := strconv.ParseInt(strings.TrimSuffix(at, "}"), 10, 64)
		if err != nil || sec < since.Unix() { // Git keeps whole seconds
			continue
		}
		if from, ok := strings.CutPrefix(f[2], "checkout: moving from "); ok {
			if from, _, _ = strings.Cut(from, " to "); ValidBranch(from) && !slices.Contains(left, from) {
				left = append(left, from)
			}
		} else if madeRE.MatchString(f[2]) && f[2] != "cherry-pick: fast-forward" {
			made = append(made, f[0])
		}
	}
	return made, left
}

func madeHere(ctx context.Context, env []string, repo, ref string, since time.Time) (made, left []string, logged bool) {
	out, code := gitCode(ctx, env, repo, reflogArgs(ref)...)
	if code != 0 || out == "" {
		return nil, nil, false
	}
	made, left = parseReflog(out, since)
	return made, left, true
}

// MaxMadeIn bounds the commits MadeIn lists.
const MaxMadeIn = 100

// MadeIn is the commits that the run whose own checkout repo is, on branch, made there and tip has,
// newest first: what a checkout that takes over from this one at tip passes to ReadUnlanded.
func MadeIn(ctx context.Context, env []string, repo, branch, tip string) ([]string, error) {
	made, _, _ := madeHere(ctx, env, repo, "HEAD", time.Time{}) // the checkout is the run's from its start
	more, _, _ := madeHere(ctx, env, repo, "refs/heads/"+branch, time.Time{})
	seen := map[string]bool{}
	made = slices.DeleteFunc(append(made, more...), func(c string) bool { was := seen[c]; seen[c] = true; return was })
	has, err := landedAsMade(func(args ...string) (string, error) { return git(ctx, env, repo, args...) }, present(ctx, env, repo, made), tip)
	return has[:min(len(has), MaxMadeIn)], err
}

// present is which of commits, in order, repo has.
func present(ctx context.Context, env []string, repo string, commits []string) []string {
	if len(commits) == 0 {
		return nil
	}
	out, _ := gitCode(ctx, env, repo, append([]string{"rev-list", "--ignore-missing", "--no-walk=unsorted"}, commits...)...)
	return strings.Fields(out)
}

// landedAsMade is which of made, commits newest first, base has as they are: pushed there, or
// fast-forwarded to. run runs git in the checkout.
func landedAsMade(run func(args ...string) (string, error), made []string, base string) ([]string, error) {
	made = made[:min(len(made), maxUnlanded)]
	if len(made) == 0 {
		return nil, nil
	}
	out, err := run(append(append([]string{"rev-list"}, made...), "--not", base, "--")...)
	if err != nil {
		return nil, err
	}
	lacks := strings.Fields(out)
	return slices.DeleteFunc(slices.Clone(made), func(c string) bool { return slices.Contains(lacks, c) }), nil
}

// newestLanded is the newest commit made in a V2 run's checkout that base has as it is, "" for none.
func newestLanded(run func(args ...string) (string, error), base string) string {
	out, err := run(reflogArgs("HEAD")...)
	if err != nil {
		return ""
	}
	made, _ := parseReflog(out, time.Time{}) // the checkout is the run's from its start
	if landed, err := landedAsMade(run, made, base); err == nil && len(landed) > 0 {
		return landed[0]
	}
	return ""
}

// baseRefOf is the ref of repo's base branch: origin's default branch (named, or as the checkout has
// it), or without an origin the local main or master, or else the branch the run's was made from.
// left are the branches the checkout was on before. "" when nothing says which it is.
func baseRefOf(ctx context.Context, env []string, repo, branch, named string, left []string) string {
	has := func(ref string) bool {
		_, code := gitCode(ctx, env, repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
		return code == 0
	}
	list := func(prefix string) []string {
		out, _ := gitCode(ctx, env, repo, "for-each-ref", "--format=%(refname)", prefix)
		var names []string
		for _, ref := range strings.Fields(out) {
			if n := strings.TrimPrefix(ref, prefix); n != "HEAD" {
				names = append(names, n)
			}
		}
		return names
	}
	if _, code := gitCode(ctx, env, repo, "remote", "get-url", "origin"); code == 0 {
		const prefix = "refs/remotes/origin/"
		ref, _ := gitCode(ctx, env, repo, "symbolic-ref", "--quiet", prefix+"HEAD")
		names := []string{named, strings.TrimPrefix(ref, prefix), "main", "master"}
		if all := list(prefix); len(all) == 1 {
			names = append(names, all[0])
		}
		for _, n := range names {
			if n != "" && has(prefix+n) {
				return "origin/" + n
			}
		}
		return ""
	}
	const prefix = "refs/heads/"
	on, _ := gitCode(ctx, env, repo, "symbolic-ref", "--quiet", "HEAD")
	on = strings.TrimPrefix(on, prefix)
	names := []string{"main", "master"}
	for _, b := range []string{branch, on} { // "branch: Created from trunk"
		if !ValidBranch(b) {
			continue
		}
		out, _ := gitCode(ctx, env, repo, "log", "-g", "--format=%gs", prefix+b, "--")
		_, from, _ := strings.Cut(out[strings.LastIndex(out, "\n")+1:], "Created from ")
		names = append(names, strings.TrimPrefix(from, prefix))
	}
	for _, b := range slices.Backward(left) { // the first it was on, first
		names = append(names, b)
	}
	if trees, code := gitCode(ctx, env, repo, "worktree", "list", "--porcelain"); code == 0 { // the first is the main one
		first, _, _ := strings.Cut(trees, "\n\n")
		_, main, _ := strings.Cut(first, "\nbranch "+prefix)
		main, _, _ = strings.Cut(main, "\n")
		names = append(names, main)
	}
	all := list(prefix)
	if len(all) == 1 {
		return all[0]
	}
	for _, n := range names {
		if slices.Contains(all, n) && n != branch {
			return n
		}
	}
	return ""
}

type commitAt struct {
	sha string
	at  int64
}

// commitsSince is the commits of tip that base lacks, committed at since or later, newest first.
func commitsSince(ctx context.Context, env []string, repo, base, tip string, since time.Time) ([]commitAt, error) {
	out, err := git(ctx, env, repo, "log", "--format=%H %ct", tip, "--not", base, "--")
	if err != nil {
		return nil, err
	}
	var past []commitAt
	for _, line := range strings.Split(out, "\n") {
		sha, at, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		sec, err := strconv.ParseInt(at, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("git log: unexpected line %q", line)
		}
		if sec >= since.Unix() {
			past = append(past, commitAt{sha, sec})
		}
	}
	return past, nil
}

type onBaseAnswer int

const (
	onBaseNo      onBaseAnswer = iota
	onBaseYes                  // as another commit
	onBaseNothing              // tip changes nothing: there is nothing of it to land
)

// onBase says which commits of tip base has as other commits, by what they change.
func onBase(ctx context.Context, env []string, repo, base, tip string) (func(string) onBaseAnswer, error) {
	all := func(string) onBaseAnswer { return onBaseYes }
	rest := onBaseNo
	if mb, code := gitCode(ctx, env, repo, "merge-base", base, tip); code == 0 {
		if _, code := gitCode(ctx, env, repo, "diff", "--quiet", mb, tip, "--"); code == 0 {
			rest = onBaseNothing
		} else {
			// One commit on base makes tip's whole change (a squash), though later ones changed it again.
			squash, err := git(ctx, withEnv(env, "GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@example.com", "GIT_COMMITTER_NAME=x",
				"GIT_COMMITTER_EMAIL=x@example.com", "GIT_AUTHOR_DATE=@0 +0000", "GIT_COMMITTER_DATE=@0 +0000"),
				repo, "commit-tree", tip+"^{tree}", "-p", mb, "-m", "squash")
			if err != nil {
				return nil, err
			}
			if out, err := git(ctx, env, repo, "cherry", base, squash); err == nil && strings.HasPrefix(out, "- ") {
				return all, nil
			}
			// Merging tip would change nothing: base has it all, whatever commits brought it.
			if tree, err := git(ctx, env, repo, "rev-parse", base+"^{tree}"); err == nil {
				if merged, code := gitCode(ctx, env, repo, "merge-tree", "--write-tree", base, tip); code == 0 && merged == tree {
					return all, nil
				}
			}
		}
	}
	out, err := git(ctx, env, repo, "cherry", base, tip)
	if err != nil {
		return nil, err
	}
	same := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if c, ok := strings.CutPrefix(line, "- "); ok {
			same[c] = true
		}
	}
	return func(c string) onBaseAnswer {
		if same[c] {
			return onBaseYes
		}
		return rest
	}, nil
}
