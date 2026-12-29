package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Sign-offs and a moving main (README, Workflows). A sign-off approves a change, not the commit of
// main it sat on: once main moved, CheckLand compares the rebased commit with the approved one and
// says whether the run lands on the approval it has, needs its review gate again, or needs a new
// sign-off. Git proves every part of it; nothing here is an agent's account of its work.

// What a land does about the run's sign-off (LandCheck.Verdict).
const (
	LandRuleLand    = "land"    // land on the sign-off it has
	LandRuleReview  = "review"  // run the review gate again, and keep the sign-off
	LandRuleSignoff = "signoff" // go back to the sign-off
)

// LandListFile is where a repository lists its risky, uncounted and built files. It is read at the
// base branch's commit, so a run cannot change the rule it lands under.
const LandListFile = ".intelligence/landing.txt"

// alwaysReview are the repositories whose review gate runs again after every rebase, by name: edits
// that do not overlap still collide there.
var alwaysReview = []string{"personal-data-warehouse"}

// LandListEntry is a path of a LandList: a folder when it ends in /, else a path.Match pattern.
// Tables (risk only) limit it to SQL that changes one of them.
type LandListEntry struct {
	Path   string
	Tables []string
}

type LandList struct {
	exactNames             bool // release assemblies never rewrite signed migration names
	Risk, Uncounted, Built []LandListEntry
	Build                  string // the command that makes the built files again; "" none
}

// landListBuild starts the line that names the build command. It reads as a comment to a version
// that does not know it, which would refuse any other new word, and with it every land.
const landListBuild = "#!build"

// A trailing slash means a literal prefix. All other paths use path.Match.
func validRepoPattern(pattern string) bool {
	p := strings.TrimSuffix(pattern, "/")
	if p == "" || p == "." || !utf8.ValidString(p) || strings.TrimSpace(pattern) != pattern ||
		strings.ContainsAny(p, "\\:\x00\r\n\t") || path.Clean("/"+p) != "/"+p {
		return false
	}
	if pattern != p && strings.ContainsAny(p, "*?[") {
		return false
	}
	_, err := path.Match(p, "")
	return err == nil
}

func ParseLandList(src []byte) (LandList, error) {
	var l LandList
	for i, line := range strings.Split(string(src), "\n") {
		f := strings.Fields(line)
		bad := func(why string) (LandList, error) {
			return LandList{}, fmt.Errorf("%s line %d: %s", LandListFile, i+1, why)
		}
		if len(f) > 0 && strings.HasPrefix(f[0], "#!") {
			command := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), landListBuild))
			if f[0] != landListBuild || command == "" || l.Build != "" {
				return bad("want " + landListBuild + ", once, then the command that makes the built files")
			}
			l.Build = command
			continue
		}
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if len(f) < 2 {
			return bad("want risk, uncounted or built, then a path")
		}
		if slices.ContainsFunc(f[2:], func(w string) bool { return strings.HasPrefix(w, "#") }) {
			return bad("put the comment on its own line") // read as tables, it would switch the path off
		}
		e := LandListEntry{Path: f[1], Tables: f[2:]}
		if !validRepoPattern(e.Path) {
			return bad(fmt.Sprintf("%q is not a path in the repository", e.Path))
		}
		for _, table := range e.Tables {
			if strings.Contains(table, "/") || !validRepoPattern(table) {
				return bad(fmt.Sprintf("%q is not a table pattern", table))
			}
		}
		switch {
		case f[0] == "risk":
			l.Risk = append(l.Risk, e)
		case len(e.Tables) > 0:
			return bad("only risk takes tables")
		case f[0] == "uncounted":
			l.Uncounted = append(l.Uncounted, e)
		case f[0] == "built":
			l.Built = append(l.Built, e)
		default:
			return bad(fmt.Sprintf("%q: want risk, uncounted or built", f[0]))
		}
	}
	return l, nil
}

func (e LandListEntry) matches(p string) bool {
	if strings.HasSuffix(e.Path, "/") {
		return strings.HasPrefix(p, e.Path)
	}
	ok, _ := path.Match(e.Path, p)
	return ok
}

func anyMatches(es []LandListEntry, p string) bool {
	return slices.ContainsFunc(es, func(e LandListEntry) bool { return e.matches(p) })
}

func (l LandList) built(p string) bool { return anyMatches(l.Built, p) }

// counted says p is one of the files a change is about: not README, What's New or a built file.
func (l LandList) counted(p string) bool { return !l.built(p) && !anyMatches(l.Uncounted, p) }

// sqlTable finds the tables an SQL file changes: the name after TABLE, INTO, UPDATE, DELETE FROM or ON.
var sqlTable = regexp.MustCompile(`(?i)\b(?:table|into|update|delete\s+from|on)\s+(?:if\s+(?:not\s+)?exists\s+)?(?:only\s+)?(?:public\.)?"?([a-z_][a-z0-9_]*)`)

// risky says p, whose contents read gives (nil: none), is on the risk list.
func (l LandList) risky(p string, read func() string) bool {
	return slices.ContainsFunc(l.Risk, func(e LandListEntry) bool {
		if !e.matches(p) {
			return false
		}
		if len(e.Tables) == 0 {
			return true
		}
		if read == nil {
			return false
		}
		for _, m := range sqlTable.FindAllStringSubmatch(read(), -1) {
			for _, t := range e.Tables {
				if ok, _ := path.Match(t, strings.ToLower(m[1])); ok {
					return true
				}
			}
		}
		return false
	})
}

// inTree says whether commit has anything at path p. A tree that cannot be read is an error, and so is
// reading the file later when its content is missing: neither is a commit without the file.
func inTree(ctx context.Context, env []string, repo, commit, p string) (bool, error) {
	entry, err := git(ctx, env, repo, "ls-tree", "--full-tree", commit, "--", p)
	return entry != "", err
}

// landListAt is the repository's list at commit base; with no file, only README.md is uncounted.
func landListAt(ctx context.Context, env []string, repo, base string) (LandList, error) {
	if there, err := inTree(ctx, env, repo, base, LandListFile); err != nil {
		return LandList{}, err
	} else if !there {
		return LandList{Uncounted: []LandListEntry{{Path: "README.md"}}}, nil
	}
	src, err := configBlob(ctx, env, repo, base+":"+LandListFile)
	if err != nil {
		return LandList{}, err
	}
	return ParseLandList(src)
}

// Migrations take the time they land, so one the run adds may be renamed past main's newest
// (internal/preflight's migrations check) and stay the same change.
const migrationsDir = "internal/db/migrations/"

var migrationFile = regexp.MustCompile(`^` + regexp.QuoteMeta(migrationsDir) + `([0-9]{8}T[0-9]{4}_([a-z0-9_]+))\.sql$`)

// migrationNames is the migrations head adds since base, in the order they run: each name (no
// folder or .sql), and what it is called without its time. ok is false when two share the latter.
type migrationNames struct {
	names, stems []string
}

func addedMigrations(ctx context.Context, env []string, repo, base, head string) (migrationNames, error) {
	var m migrationNames
	added, err := gitPaths(ctx, env, repo, "diff", "-z", "--name-only", "--no-renames", "--diff-filter=A", base, head, "--", migrationsDir)
	if err != nil {
		return m, err
	}
	slices.Sort(added)
	for _, p := range added {
		if f := migrationFile.FindStringSubmatch(p); f != nil {
			m.names, m.stems = append(m.names, f[1]), append(m.stems, f[2])
		}
	}
	return m, nil
}

func (l LandList) migrationNames(ctx context.Context, env []string, repo, base, head string) (migrationNames, error) {
	if l.exactNames {
		return migrationNames{}, nil
	}
	return addedMigrations(ctx, env, repo, base, head)
}

// timeless replaces the names of the migrations in s with names that carry no time. Migrations that
// share a stem keep theirs: which is which could not be told.
func (m migrationNames) timeless(s string) string {
	for i, n := range m.names {
		if slices.Index(m.stems, m.stems[i]) == i && !slices.Contains(m.stems[i+1:], m.stems[i]) {
			s = strings.ReplaceAll(s, n, "migration_"+m.stems[i])
		}
	}
	return s
}

// StaleMigrations is the migrations head adds that do not order after every one on base: each is to
// be renamed to the current time before the run lands.
func StaleMigrations(ctx context.Context, env []string, repo, head, base string) ([]string, error) {
	mb, err := git(ctx, env, repo, "merge-base", base, head)
	if err != nil {
		return nil, err
	}
	m, err := addedMigrations(ctx, env, repo, mb, head)
	if err != nil || len(m.names) == 0 {
		return nil, err
	}
	newest, err := newestMigration(ctx, env, repo, base)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range m.names {
		if n <= newest {
			out = append(out, migrationsDir+n+".sql")
		}
	}
	return out, nil
}

// newestMigration is the name of the last migration commit has, "" for none.
func newestMigration(ctx context.Context, env []string, repo, commit string) (string, error) {
	have, err := gitPaths(ctx, env, repo, "ls-tree", "-z", "--name-only", commit, "--", migrationsDir)
	newest := ""
	for _, p := range have {
		if f := migrationFile.FindStringSubmatch(p); f != nil {
			newest = max(newest, f[1])
		}
	}
	return newest, err
}

func gitPaths(ctx context.Context, env []string, repo string, args ...string) ([]string, error) {
	out, err := gitBytes(ctx, env, repo, args...)
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), nil
}

func changedPaths(ctx context.Context, env []string, repo, a, b string) ([]string, error) {
	view, cleanup, err := reviewGit(ctx, env, repo)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return reviewPaths(ctx, view, envOf(view, "GIT_DIR"), a, b)
}

func reviewPaths(ctx context.Context, view []string, repo, a, b string) ([]string, error) {
	return gitPaths(ctx, view, repo, "diff-tree", "-r", "-z", "--no-commit-id", "--name-only", "--no-renames", "--ignore-submodules=none", a, b, "--")
}

// MaxPatchFiles bounds the patch ids kept of one change; a larger one keeps a single id for all.
const MaxPatchFiles = 2000

// PatchIDs identifies the change from base to head whatever base is: one "<id> <path>" for each file
// it changes, the id a hash of its added and removed lines, as git patch-id hashes a patch but with
// no context lines, which main may change. Built files are left out, and the migrations it adds are
// named without their time.
func PatchIDs(ctx context.Context, env []string, repo, base, head string) ([]string, error) {
	env = asPushed(env)
	list, err := landListAt(ctx, env, repo, base)
	if err != nil {
		return nil, err
	}
	return patchIDs(ctx, env, repo, base, head, list)
}

func patchIDs(ctx context.Context, env []string, repo, base, head string, list LandList) ([]string, error) {
	if err := fetchReviewed(ctx, env, repo, "diff-tree", "-r", "-z", "--raw", "--no-renames", base, head); err != nil {
		return nil, err
	}
	view, cleanup, err := reviewGit(ctx, env, repo)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	viewDir := envOf(view, "GIT_DIR")
	names, err := list.migrationNames(ctx, view, viewDir, base, head)
	if err != nil {
		return nil, err
	}
	paths, err := reviewPaths(ctx, view, viewDir, base, head)
	if err != nil {
		return nil, err
	}
	diff, err := gitBytes(ctx, view, viewDir, "--attr-source="+head, "diff", "--no-color", "--no-ext-diff",
		"--no-textconv", "--no-renames", "--ignore-submodules=none", "--unified=0", "--binary", base, head, "--")
	if err != nil {
		return nil, err
	}
	// git lists the files of both in one order; a file's part starts at its header, and every line
	// of content has a prefix, so no content looks like one.
	parts := strings.Split("\n"+string(diff), "\ndiff --git ")[1:]
	if len(parts) != len(paths) {
		return nil, fmt.Errorf("reading the change %s..%s: %d files, %d patches", short(base), short(head), len(paths), len(parts))
	}
	out := []string{}
	for i, p := range paths {
		if list.built(p) {
			continue
		}
		h := sha256.New()
		for _, line := range strings.SplitAfter(names.timeless(strings.TrimSuffix(parts[i], "\n")), "\n") {
			if !strings.HasPrefix(line, "@@ ") && !strings.HasPrefix(line, "index ") {
				h.Write([]byte(line))
			}
		}
		out = append(out, hex.EncodeToString(h.Sum(nil)[:20])+" "+names.timeless(p))
	}
	slices.Sort(out)
	if len(out) > MaxPatchFiles {
		sum := sha256.Sum256([]byte(strings.Join(out, "\n")))
		out = []string{hex.EncodeToString(sum[:20]) + fmt.Sprintf(" (%d files)", len(out))}
	}
	return out, nil
}

type LandQuery struct {
	ReviewDigest string // of the committed paths an automatic risk review read ("" when a person approved)
	exactNames   bool
	withApproved bool     // the approved commit itself has to be there: Patch does not stand for it
	Approved     string   // the commit the sign-off approved
	ApprovedBase string   // the base branch's commit it was on, and its PatchIDs, as the approval kept them:
	Patch        []string // used when the checkout no longer has the commit
	Reviewed     string   // the commit whose review at the land step passed last ("" none)
	ReviewedOn   string   // or the base branch's commit that review was on, for who does not have the reviewed one
	Head, Base   string   // the rebased commit, and the base branch it is on
	Repo         string   // the repository's name
}

// LandCheck is how a commit about to land stands against the approved one.
type LandCheck struct {
	Commits  []string `json:"commits,omitempty"` // complete Base..Head history from the worktree, when available
	Approved string   `json:"approved"`
	Head     string   `json:"head"`
	Base     string   `json:"base"`
	Branch   string   `json:"branch,omitempty"` // the base branch
	From     string   `json:"from"`             // the base branch's commit that was approved, or last reviewed at the land step
	Moved    bool     `json:"moved"`            // the base branch moved since From
	// Why the sign-off does not hold: the rebase conflicted, the patch is not the approved one, or
	// the checks failed on the rebased commit.
	Conflict string `json:"conflict,omitempty"`
	Changed  string `json:"changed,omitempty"`
	Failed   string `json:"failed,omitempty"`
	// Why the review gate runs again.
	Shared   []string `json:"shared,omitempty"`   // the run's files that main changed since From
	RiskMain []string `json:"riskMain,omitempty"` // files on the risk list main changed since From, and the run changes
	RiskRun  []string `json:"riskRun,omitempty"`
	Always   bool     `json:"always,omitempty"` // the repository reviews again after every rebase
	Tested   bool     `json:"tested,omitempty"` // the checks passed on Head: run now, or its tests by a recorded pass
	Checks   string   `json:"checks,omitempty"` // which they are, and which of the two it was
}

// Verdict is what the land does about the sign-off, and why.
func (c LandCheck) Verdict() (string, string) {
	switch {
	case c.Conflict != "":
		return LandRuleSignoff, "the rebase on the base branch conflicts: " + c.Conflict
	case c.Changed != "":
		return LandRuleSignoff, "the change is not the approved one: " + c.Changed
	case c.Failed != "":
		return LandRuleSignoff, "the checks failed on the rebased commit: " + c.Failed
	case !c.Moved:
		return LandRuleLand, "the base branch has not moved since " + short(c.From)
	}
	since := " since " + short(c.From)
	var why []string
	if len(c.Shared) > 0 {
		why = append(why, "the base branch changed files this run changes"+since+": "+listed(c.Shared, 10))
	}
	if len(c.RiskMain) > 0 && len(c.RiskRun) > 0 {
		why = append(why, "both changed files on the risk list ("+LandListFile+"): the base branch "+listed(c.RiskMain, 5)+", this run "+listed(c.RiskRun, 5))
	}
	if c.Always {
		why = append(why, "this repository's review runs again after every rebase")
	}
	if len(why) > 0 {
		return LandRuleReview, strings.Join(why, "; ")
	}
	return LandRuleLand, "a clean rebase of the approved change, and the base branch changed none of its files" + since
}

// verifyReview binds an automatic decision to the whole signed range. Both landing
// paths call it with the branch they just fetched, before accepting a rebase.
func verifyReview(ctx context.Context, env []string, repo, remote, head, base, digest string) string {
	env = asPushed(env)
	bases, err := mergeBases(ctx, env, repo, remote, head)
	if err != nil || len(bases) != 1 || bases[0] != base {
		return "the automatic review needs a verified merge base on the fetched branch"
	}
	paths, err := changedPaths(ctx, env, repo, base, head)
	if err != nil {
		return "the committed paths could not be read"
	}
	slices.Sort(paths)
	if TrainDigest(paths) != digest {
		return "the automatic review must cover all committed paths"
	}
	return ""
}

// CheckLand compares q.Head, on q.Base, with the approved commit. The patch is the approved one when
// its lines are the same in each file (PatchIDs) and its tree is exactly the approved commit
// replayed on the base, so an edit or a line moved elsewhere shows; built files and the
// time in the name of a migration it adds may differ.
func CheckLand(ctx context.Context, env []string, repo string, q LandQuery) (LandCheck, error) {
	env = asPushed(env)
	c := LandCheck{Approved: q.Approved, Always: slices.Contains(alwaysReview, strings.ToLower(q.Repo))}
	if !shaRE.MatchString(q.Approved) || (q.Reviewed != "" && !shaRE.MatchString(q.Reviewed)) {
		return c, errors.New("a land check needs the approved commit's id")
	}
	var err error
	if c.Head, err = git(ctx, env, repo, "rev-parse", "--verify", "--quiet", q.Head+"^{commit}"); err != nil {
		return c, fmt.Errorf("%s is not a commit in the checkout", q.Head)
	}
	if c.Base, err = git(ctx, env, repo, "rev-parse", "--verify", "--quiet", q.Base+"^{commit}"); err != nil {
		return c, fmt.Errorf("%s is not a commit in the checkout", q.Base)
	}
	if _, err := git(ctx, env, repo, "merge-base", "--is-ancestor", c.Base, c.Head); err != nil {
		return c, fmt.Errorf("%s is not on %s (%s): rebase it first", short(c.Head), q.Base, short(c.Base))
	}
	list, err := landListAt(ctx, env, repo, c.Base)
	if err != nil {
		return c, err
	}
	list.exactNames = q.exactNames
	from := q.ApprovedBase
	if q.ReviewDigest != "" {
		if why := verifyReview(ctx, env, repo, c.Base, q.Approved, from, q.ReviewDigest); why != "" {
			c.From, c.Changed = c.Base, why
			return c, nil
		}
	}
	_, missing := git(ctx, env, repo, "cat-file", "-e", q.Approved+"^{commit}")
	if missing == nil {
		if from, err = git(ctx, env, repo, "merge-base", c.Base, q.Approved); err != nil {
			c.From, c.Changed = c.Base, fmt.Sprintf("the approved commit %s shares no history with the base branch", short(q.Approved))
			return c, nil
		}
		if q.Patch, err = patchIDs(ctx, env, repo, from, q.Approved, list); err != nil {
			return c, err
		}
	} else if q.withApproved {
		c.From, c.Changed = c.Base, fmt.Sprintf("the approved commit %s is not there to compare it with", short(q.Approved))
		return c, nil
	} else if !shaRE.MatchString(from) || len(q.Patch) == 0 {
		c.From, c.Changed = c.Base, fmt.Sprintf("the checkout does not have the approved commit %s, and the approval kept no patch to compare", short(q.Approved))
		return c, nil
	}
	c.From = from
	now, err := patchIDs(ctx, env, repo, c.Base, c.Head, list)
	if err != nil {
		return c, err
	}
	if c.Changed = patchDiffers(q.Patch, now); c.Changed == "" && missing == nil {
		if c.Changed, err = treeDiffers(ctx, env, repo, from, q.Approved, c.Base, c.Head, list); err != nil {
			return c, err
		}
	}
	if q.Reviewed != "" {
		if mb, err := git(ctx, env, repo, "merge-base", c.Base, q.Reviewed); err == nil {
			c.From = mb
		}
	}
	if shaRE.MatchString(q.ReviewedOn) {
		if _, err := git(ctx, env, repo, "merge-base", "--is-ancestor", q.ReviewedOn, c.Base); err == nil {
			c.From = q.ReviewedOn
		}
	}
	c.Moved = c.From != c.Base
	if !c.Moved {
		return c, nil
	}
	theirs, err := changedPaths(ctx, env, repo, c.From, c.Base)
	if err != nil {
		return c, err
	}
	ours, err := changedPaths(ctx, env, repo, c.Base, c.Head)
	if err != nil {
		return c, err
	}
	var unread error
	read := func(commits ...string) func(string) func() string {
		return func(p string) func() string {
			return func() string {
				var all strings.Builder
				for _, at := range commits { // either side of a deletion counts
					entry, err := git(ctx, env, repo, "ls-tree", "--full-tree", at, "--", p)
					if m := strings.Fields(entry); err == nil && len(m) > 2 && m[1] == "blob" {
						var b []byte
						b, err = gitBytes(ctx, env, repo, "cat-file", "blob", m[2])
						all.Write(b)
					}
					unread = errors.Join(unread, err)
				}
				return all.String()
			}
		}
	}
	readTheirs, readOurs := read(c.From, c.Base), read(c.Base, c.Head)
	for _, p := range ours {
		if list.counted(p) && slices.Contains(theirs, p) {
			c.Shared = append(c.Shared, p)
		}
		if list.risky(p, readOurs(p)) {
			c.RiskRun = append(c.RiskRun, p)
		}
	}
	if len(c.RiskRun) > 0 {
		for _, p := range theirs {
			if list.risky(p, readTheirs(p)) {
				c.RiskMain = append(c.RiskMain, p)
			}
		}
	}
	if unread != nil {
		return c, fmt.Errorf("reading the files on the risk list: %w", unread)
	}
	c.Shared, c.RiskMain, c.RiskRun = clipPaths(c.Shared), clipPaths(c.RiskMain), clipPaths(c.RiskRun)
	return c, nil
}

func clipPaths(ps []string) []string { return ps[:min(len(ps), maxListed)] }

// patchDiffers says which files two sets of patch ids disagree on, "" when none.
func patchDiffers(was, now []string) string {
	var out []string
	add := func(ids, others []string) {
		for _, id := range ids {
			if _, p, _ := strings.Cut(id, " "); !slices.Contains(others, id) && !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	add(was, now)
	add(now, was)
	if len(out) == 0 {
		return ""
	}
	return "the patch differs in " + listed(out, 10)
}

// treeDiffers says how head's tree differs from the approved commit replayed from its base onto
// base (git merge-tree, as a rebase does), "" when it does not. A conflict in a built file does not
// count: a build made what head has.
func treeDiffers(ctx context.Context, env []string, repo, approvedBase, approved, base, head string, list LandList) (string, error) {
	want := approved
	if approvedBase != base {
		tree, conflicts, err := replayed(ctx, env, repo, approvedBase, approved, base)
		if err != nil {
			return "", err
		}
		if slices.ContainsFunc(conflicts, func(p string) bool { return !list.built(p) }) {
			return "replaying the approved commit on the base branch conflicts, so how the conflict was resolved is not approved", nil
		}
		want = tree
	}
	was, err := list.migrationNames(ctx, env, repo, approvedBase, approved)
	if err != nil {
		return "", err
	}
	now, err := list.migrationNames(ctx, env, repo, base, head)
	if err != nil {
		return "", err
	}
	if !slices.Equal(was.stems, now.stems) {
		return "its migrations run in another order", nil
	}
	paths, err := changedPaths(ctx, env, repo, want, head)
	if err != nil {
		return "", err
	}
	entry := func(tree, p string, names migrationNames) (string, error) {
		at, err := git(ctx, env, repo, "ls-tree", tree, "--", p)
		if err != nil || at == "" {
			return "", err
		}
		mode, _, _ := strings.Cut(at, " ")
		if mode == "160000" {
			return at, nil // a submodule's commit
		}
		b, err := gitBytes(ctx, env, repo, "cat-file", "blob", tree+":"+p)
		return mode + " " + names.timeless(string(b)), err
	}
	wants, haves := map[string]string{}, map[string]string{}
	for _, p := range paths {
		if list.built(p) {
			continue
		}
		w, err := entry(want, p, was)
		if err != nil {
			return "", err
		}
		h, err := entry(head, p, now)
		if err != nil {
			return "", err
		}
		if w != "" {
			wants[was.timeless(p)] = w
		}
		if h != "" {
			haves[now.timeless(p)] = h
		}
	}
	var differ []string
	for _, p := range paths {
		if list.built(p) {
			continue
		}
		if w, n := was.timeless(p), now.timeless(p); wants[w] != haves[w] || wants[n] != haves[n] {
			differ = append(differ, p)
		}
	}
	if len(differ) == 0 {
		return "", nil
	}
	return "it was edited in " + listed(differ, 10), nil
}
