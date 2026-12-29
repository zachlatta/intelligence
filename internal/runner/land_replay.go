package runner

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// What a land pushes becomes history, so the host compares each commit of it, and not only the files they end
// with, with what RebaseCommits makes of the commit asked for.

// madeCommit is what a rebase keeps of a commit (about), and the files it has.
type madeCommit struct{ about, tree string }

func readCommit(ctx context.Context, env []string, repo, c string) (m madeCommit, parents []string, err error) {
	out, err := git(ctx, env, repo, "show", "--no-patch", "--no-show-signature", "--date=raw", "--format=%T%n%P%n%an%x00%ae%x00%ad%x00%B", c)
	if err != nil {
		return m, nil, err
	}
	tree, rest, _ := strings.Cut(out, "\n")
	line, about, _ := strings.Cut(rest, "\n")
	return madeCommit{about: strings.TrimSpace(about), tree: tree}, strings.Fields(line), nil
}

// notRebased is why the commits base..landed are not those of commit sha as a land makes them on base, "" when
// they are: a rebase, then the built files built again and the overtaken migrations renamed, in the last. same
// says that not even those differ, so that checks of sha's files can stand for landed's.
func notRebased(ctx context.Context, env []string, repo, sha, base, landed string, now time.Time) (why string, same bool, err error) {
	r := replay{ctx: ctx, env: env, repo: repo, base: base, now: now, landed: landed}
	if r.list, err = landListAt(ctx, env, repo, base); err != nil {
		return "", false, err
	}
	if _, behind := git(ctx, env, repo, "merge-base", "--is-ancestor", base, sha); behind == nil {
		why, same, err = r.onBase(sha)
	} else {
		why, same, err = r.rebased(sha)
	}
	if err != nil || why == "" {
		return "", same, err
	}
	return fmt.Sprintf("%s is not %s as a rebase on %s leaves it: %s. Rebase it in the checkout, then land that",
		short(landed), short(sha), short(base), why), false, nil
}

type replay struct {
	ctx        context.Context
	env        []string
	repo, base string
	landed     string
	list       LandList
	now        time.Time
}

// onlyBuilt says whether commits or trees a and b differ in built files alone; else in what.
func (r replay) onlyBuilt(a, b string) (string, error) {
	paths, err := changedPaths(r.ctx, r.env, r.repo, a, b)
	if err != nil {
		return "", err
	}
	if paths = slices.DeleteFunc(paths, r.list.built); len(paths) > 0 {
		return "they differ in " + listed(paths, 10), nil
	}
	return "", nil
}

// rebuilds says whether a change of from to to has a land build the built files again.
func (r replay) rebuilds(from, to string) (bool, error) {
	paths, err := changedPaths(r.ctx, r.env, r.repo, from, to)
	return err == nil && r.list.Build != "" && slices.ContainsFunc(paths, r.list.built), err
}

// last compares the files of what is pushed, got, with those that the rebase left, want, whose overtaken
// migrations get their names here. built: a build may have changed built files since.
func (r replay) last(want, got string, built bool) (why string, same bool, err error) {
	named, why, err := r.renamed(want)
	if err != nil || why != "" {
		return why, false, err
	}
	if named == got {
		return "", want == got, nil
	}
	if why, err = r.onlyBuilt(named, got); err == nil && why == "" && !built {
		why = "it has built files that no build made"
	}
	return why, false, err
}

// onBase is notRebased for a sha that has all of base. Every commit but its last is the original.
func (r replay) onBase(sha string) (string, bool, error) {
	is, parents, err := readCommit(r.ctx, r.env, r.repo, r.landed)
	if err != nil {
		return "", false, err
	}
	was, before, err := readCommit(r.ctx, r.env, r.repo, sha)
	if err != nil {
		return "", false, err
	}
	built, err := r.touchedBuilt(sha)
	if err != nil {
		return "", false, err
	}
	why, same, err := r.isLast(sha, was, before, is, parents, built)
	if err != nil || why == "" || !built || len(before) != 1 {
		return why, same, err
	}
	// The build undoes a last commit that only edited built files, which goes.
	if other, err := r.onlyBuilt(before[0], sha); err != nil || other != "" {
		return why, false, err
	}
	was, above, err := readCommit(r.ctx, r.env, r.repo, before[0])
	if err != nil {
		return "", false, err
	}
	if other, _, err := r.isLast(before[0], was, above, is, parents, false); err != nil || other == "" {
		return "", false, err
	}
	return why, false, nil
}

// isLast is why what is pushed, is on parents, is not the commit c, was on before, or that one amended.
func (r replay) isLast(c string, was madeCommit, before []string, is madeCommit, parents []string, built bool) (string, bool, error) {
	why, same, err := r.last(was.tree, is.tree, built)
	if err != nil || why != "" {
		return why, false, err
	}
	if c != r.landed && (same || !slices.Equal(parents, before) || is.about != was.about) {
		return "its commits are not the ones asked for", false, nil
	}
	return "", same, nil
}

// touchedBuilt says whether a land of sha builds the built files again: a commit base lacks changes one.
func (r replay) touchedBuilt(sha string) (bool, error) {
	if r.list.Build == "" {
		return false, nil
	}
	if yes, err := r.rebuilds(r.base, sha); err != nil || yes { // what a merge changes counts too
		return yes, err
	}
	out, err := git(r.ctx, r.env, r.repo, "rev-list", "--no-merges", r.base+".."+sha)
	if err != nil {
		return false, err
	}
	for _, c := range strings.Fields(out) {
		if yes, err := r.rebuilds(c+"^", c); err != nil || yes {
			return yes, err
		}
	}
	return false, nil
}

// rebased is notRebased for a sha that lacks some of base: its commits as ontoBase puts them there.
func (r replay) rebased(sha string) (string, bool, error) {
	out, err := git(r.ctx, r.env, r.repo, "rev-list", "--reverse", "--topo-order", "--no-merges", "--cherry-pick", "--right-only", r.base+"..."+sha)
	if err != nil {
		return "", false, err
	}
	commits := strings.Fields(out)
	want, touched, conflict, err := r.each(commits)
	if err != nil || conflict != "" {
		return conflict, false, err
	}
	if out, err = git(r.ctx, r.env, r.repo, "rev-list", "--reverse", "--topo-order", r.base+".."+r.landed); err != nil {
		return "", false, err
	}
	ids := strings.Fields(out)
	var got []madeCommit
	at := r.base
	for _, c := range ids {
		m, parents, err := readCommit(r.ctx, r.env, r.repo, c)
		if err != nil {
			return "", false, err
		}
		if len(parents) != 1 || parents[0] != at {
			return short(c) + " does not follow the one before it alone", false, nil
		}
		got, at = append(got, m), c
	}
	baseTree, err := git(r.ctx, r.env, r.repo, "rev-parse", r.base+"^{tree}")
	if err != nil {
		return "", false, err
	}
	before := func(i int) string { // the files before commit i of want
		if i == 0 {
			return baseTree
		}
		return want[i-1].tree
	}
	if n := len(want); want != nil && touched && len(got) == n-1 {
		// The build undid all of the last one, which goes when it changed nothing else.
		if why, err := r.onlyBuilt(before(n-1), want[n-1].tree); err != nil || why != "" {
			return why, false, err
		}
		want, touched = want[:n-1], false
	} else if touched && n == 0 && len(got) == 1 {
		// Nothing is left of any but what the build made, which has the last one's message.
		last, _, err := readCommit(r.ctx, r.env, r.repo, commits[len(commits)-1])
		if err != nil {
			return "", false, err
		}
		want = []madeCommit{{about: last.about, tree: baseTree}}
	}
	if len(got) != len(want) {
		return fmt.Sprintf("it has %d %s where %d would be", len(got), plural(len(got), "commit", "commits"), len(want)), false, nil
	}
	same := true
	for i, w := range want {
		if got[i].about != w.about {
			return short(ids[i]) + " has another message or author", false, nil
		}
		why := ""
		if i == len(want)-1 {
			why, same, err = r.last(w.tree, got[i].tree, touched)
		} else if got[i].tree != w.tree {
			if why, err = r.onlyBuilt(w.tree, got[i].tree); why == "" {
				why = "it has built files that no build made"
			}
		}
		if err != nil {
			return "", false, err
		}
		if why != "" {
			return "at " + short(ids[i]) + " " + why, false, nil
		}
	}
	return "", same, nil
}

// each puts commits on base one after the other, as rebaser.pick does. touched: one of them changes a built
// file, so a build may follow. conflict is why they do not go on it.
func (r replay) each(commits []string) (made []madeCommit, touched bool, conflict string, err error) {
	at := r.base
	atTree, err := git(r.ctx, r.env, r.repo, "rev-parse", at+"^{tree}")
	if err != nil {
		return nil, false, "", err
	}
	for _, c := range commits {
		m, parents, err := readCommit(r.ctx, r.env, r.repo, c)
		if err != nil {
			return nil, false, "", err
		}
		if len(parents) != 1 {
			return nil, false, short(c) + " has no one parent to rebase it from", nil
		}
		if !touched {
			if touched, err = r.rebuilds(parents[0], c); err != nil {
				return nil, false, "", err
			}
		}
		// A checkout has the attributes of the commit it is at.
		tree, conflicts, err := replayed(r.ctx, attributesOf(r.env, at), r.repo, parents[0], c, at)
		if err != nil {
			return nil, false, "", err
		}
		if slices.ContainsFunc(conflicts, func(p string) bool { return r.list.Build == "" || !r.list.built(p) }) {
			return nil, false, short(c) + " conflicts in " + listed(conflicts, 10), nil
		}
		if len(conflicts) > 0 {
			if tree, err = r.withBase(tree, conflicts); err != nil {
				return nil, false, "", err
			}
		}
		was, err := git(r.ctx, r.env, r.repo, "rev-parse", parents[0]+"^{tree}")
		if err != nil {
			return nil, false, "", err
		}
		if tree == atTree && m.tree != was {
			continue // all of it is there already: the commit goes
		}
		made, atTree = append(made, madeCommit{about: m.about, tree: tree}), tree
		if at, err = git(r.ctx, queueIdentity(r.env), r.repo, "commit-tree", tree, "-p", at, "-m", "replayed"); err != nil {
			return nil, false, "", err
		}
	}
	return made, touched, "", nil
}

// withBase is tree with base's copy of the files paths.
func (r replay) withBase(tree string, paths []string) (string, error) {
	var info strings.Builder
	for _, p := range paths {
		entry, err := gitBytes(r.ctx, r.env, r.repo, "ls-tree", "-z", "--full-tree", r.base, "--", p)
		if err != nil {
			return "", err
		}
		if len(entry) == 0 {
			entry = noEntry(tree, p)
		}
		info.Write(entry)
	}
	return r.withEntries(tree, info.String())
}

// noEntry is the entry that takes path p out of a tree, whose id tells how long one is.
func noEntry(tree, p string) []byte {
	return []byte("0 " + strings.Repeat("0", len(tree)) + "\t" + p + "\x00")
}

// withEntries is tree with entries, as git ls-tree -z has them, in the place of what it has at their paths.
func (r replay) withEntries(tree, entries string) (string, error) {
	env := withEnv(r.env, "GIT_INDEX_FILE="+filepath.Join(r.repo, "replay-index"))
	if _, err := git(r.ctx, env, r.repo, "read-tree", tree); err != nil {
		return "", err
	}
	if _, err := gitInput(r.ctx, env, r.repo, entries, "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	// The packs have only the files that differ somewhere: the rest of the tree is named, not there.
	return git(r.ctx, env, r.repo, "write-tree", "--missing-ok")
}

// landClockSkew is how far a container's clock may be ahead of the host's.
const landClockSkew = 5 * time.Minute

// renamed is tree, which the change leaves on base, with the names that orderMigrations gives its migrations
// when base has overtaken one, and tree itself when it has not. Which they are, their order and where the
// names stand is decided here. Of what is pushed only the first one's time is taken, within when a land
// could have given it. why is set when that has no such time.
func (r replay) renamed(tree string) (now, why string, err error) {
	m, err := addedMigrations(r.ctx, r.env, r.repo, r.base, tree)
	if err != nil || len(m.names) == 0 {
		return tree, "", err
	}
	newest, err := newestMigration(r.ctx, r.env, r.repo, r.base)
	if err != nil || m.names[0] > newest {
		return tree, "", err
	}
	offered, err := addedMigrations(r.ctx, r.env, r.repo, r.base, r.landed)
	if err != nil {
		return "", "", err
	}
	const other = "its overtaken migrations do not have the names a land gives them"
	if !slices.Equal(offered.stems, m.stems) {
		return "", other, nil
	}
	at, err := time.Parse(migrationTime, offered.names[0][:len(migrationTime)])
	if err != nil {
		return "", other, nil
	}
	// As orderMigrations: the time now, or the minute after base's newest.
	after, err := time.Parse(migrationTime, newest[:len(migrationTime)])
	if err != nil || !at.After(after) || at.After(r.now.Add(landClockSkew)) && !at.Equal(after.Add(time.Minute)) {
		return "", other, nil
	}
	moves := migrationMoves(m, at)
	files, err := changedPaths(r.ctx, r.env, r.repo, r.base, tree)
	if err != nil {
		return "", "", err
	}
	var entries strings.Builder
	for _, f := range files {
		entry, err := git(r.ctx, r.env, r.repo, "ls-tree", "--full-tree", tree, "--", f)
		if err != nil {
			return "", "", err
		}
		e := strings.Fields(entry)
		if len(e) < 3 || e[1] != "blob" || !strings.HasPrefix(e[0], "100") {
			continue // deleted, or no file
		}
		was, err := gitBytes(r.ctx, r.env, r.repo, "cat-file", "blob", e[2])
		if err != nil {
			return "", "", err
		}
		id, err := gitInput(r.ctx, r.env, r.repo, string(renamedText(was, moves)), "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return "", "", err
		}
		to := f
		for _, v := range moves {
			if f == migrationsDir+v.From {
				to = migrationsDir + v.To
				entries.Write(noEntry(tree, f))
			}
		}
		entries.WriteString(e[0] + " " + id + "\t" + to + "\x00")
	}
	now, err = r.withEntries(tree, entries.String())
	return now, "", err
}
