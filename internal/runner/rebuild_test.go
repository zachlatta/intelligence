package runner

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func (g *landRig) rebase(base string, commits []string, o RebaseOptions) (Rebased, error) {
	g.t.Helper()
	return RebaseCommits(context.Background(), g.env(), g.clone, base, commits, o)
}

// change makes a branch off main with one built change of a source, and returns its commit.
func (g *landRig) change(name, body string) string {
	g.t.Helper()
	gitT(g.t, g.clone, "checkout", "-q", "-B", "change-"+name, "origin/main")
	g.built(g.clone, name, body)
	return g.commit(g.clone, "change "+name, nil)
}

// A merge queue puts several changes on main in a row, each on what the last one gave, under the
// list of main itself: a change that is not on main yet decides nothing for the ones behind it.
func TestRebaseCommitsSeveralChangesInARow(t *testing.T) {
	t.Parallel()
	g := newBuildRig(t, nil)
	main := gitT(t, g.clone, "rev-parse", "origin/main")
	ran := filepath.Join(t.TempDir(), "ran")
	changes := []string{g.change("a", "a one\n"), g.change("b", "b two\n"), g.change("c", "c three\n")}
	gitT(t, g.clone, "checkout", "-q", "change-a")
	g.write(g.clone, map[string]string{LandListFile: testLandList + "#!build touch " + ran + "\n"})
	gitT(t, g.clone, "commit", "-q", "--amend", "--no-edit", "-a")
	changes[0] = gitT(t, g.clone, "rev-parse", "HEAD")
	gitT(t, g.clone, "checkout", "-q", "--detach", main)

	base := main
	for i, c := range changes {
		r, err := g.rebase(base, []string{c}, RebaseOptions{ListAt: main})
		if err != nil || len(r.Conflict) > 0 {
			t.Fatalf("change %d: %+v %v", i, r, err)
		}
		if parent := gitT(t, g.clone, "rev-parse", r.Head+"^"); parent != base {
			t.Fatalf("change %d is on %s, want %s", i, parent, base)
		}
		if at := gitT(t, g.clone, "rev-parse", "HEAD"); at != r.Head {
			t.Fatalf("the checkout is at %s, want %s", at, r.Head)
		}
		g.wantFresh(g.clone, r.Head)
		base = r.Head
	}
	if got := gitT(t, g.clone, "show", base+":dist/app.js"); got != "a one\nb two\nc three" {
		t.Fatalf("built %q", got)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("a queued change's build command ran (%v)", err)
	}

	// All of them in one call give the same tree, and one that conflicts leaves the checkout alone.
	r, err := g.rebase(main, changes, RebaseOptions{})
	if err != nil || len(r.Conflict) > 0 {
		t.Fatalf("in one call: %+v %v", r, err)
	}
	if one, row := gitT(t, g.clone, "rev-parse", r.Head+"^{tree}"), gitT(t, g.clone, "rev-parse", base+"^{tree}"); one != row {
		t.Fatalf("in one call the tree is %s, in a row %s", one, row)
	}
	other := g.change("a", "a another\n")
	gitT(t, g.clone, "checkout", "-q", "--detach", base)
	r, err = g.rebase(base, []string{other}, RebaseOptions{ListAt: main})
	if err != nil || !slices.Contains(r.Conflict, "src/a.txt") {
		t.Fatalf("a conflicting change: %+v %v", r, err)
	}
	if at := gitT(t, g.clone, "rev-parse", "HEAD"); at != base {
		t.Fatalf("the checkout is at %s, want %s", at, base)
	}
}

// A commit of built files alone goes when the rebuild makes them as they were, and the rest of the
// change takes the built files; a commit that was empty from the start stays.
func TestRebaseCommitsDropsWhatTheRebuildUndoes(t *testing.T) {
	t.Parallel()
	g := newBuildRig(t, nil)
	main := g.mainBuilds("b", "b main's\n")
	gitT(t, g.clone, "commit", "-q", "--allow-empty", "-m", "empty")
	empty := gitT(t, g.clone, "rev-parse", "HEAD")
	source := g.commit(g.clone, "source", map[string]string{"src/a.txt": "a ours\n"})
	dist := g.commit(g.clone, "dist alone", map[string]string{"dist/app.js": "a by hand\nb\nc\n"})
	gitT(t, g.clone, "fetch", "-q", "origin")
	r, err := g.rebase(main, []string{empty, source, dist}, RebaseOptions{})
	if err != nil || len(r.Conflict) > 0 {
		t.Fatalf("%+v %v", r, err)
	}
	g.wantFresh(g.clone, r.Head)
	if got := gitT(t, g.clone, "log", "--reverse", "--format=%s", main+".."+r.Head); got != "empty\nsource" {
		t.Fatalf("the commits: %q", got)
	}
}

// A change that is only the rebuild main lacks keeps its commit, though taking main's copy emptied it.
func TestRebaseCommitsKeepsARebuildMainLacks(t *testing.T) {
	t.Parallel()
	g := newBuildRig(t, nil)
	g.moveMain("sources only", map[string]string{"src/a.txt": "a new\n"})
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	g.built(g.clone, "a", "a new\n")
	dist := g.commit(g.clone, "rebuild", nil)
	main := g.moveMain("half a rebuild", map[string]string{"dist/app.js": "a half\nb\nc\n"})
	gitT(t, g.clone, "fetch", "-q", "origin")
	r, err := g.rebase(main, []string{dist}, RebaseOptions{})
	if err != nil || len(r.Conflict) > 0 {
		t.Fatalf("%+v %v", r, err)
	}
	g.wantFresh(g.clone, r.Head)
	if got := gitT(t, g.clone, "log", "--format=%s by %an", main+".."+r.Head); got != "rebuild by t" {
		t.Fatalf("the commits: %q", got)
	}
}

// Built files only one side has: deleted on main and edited by the run, and the reverse.
func TestRebaseCommitsRebuildsDeletedBuiltFiles(t *testing.T) {
	t.Parallel()
	g := newBuildRig(t, nil)
	gitT(t, g.other, "pull", "-q", "--rebase", "origin", "main")
	gitT(t, g.other, "rm", "-q", "src/c.txt")
	g.built(g.other, "a", "a\n")
	main := g.commit(g.other, "main: no c", nil)
	gitT(t, g.other, "push", "-q", "origin", "HEAD:main")
	gitT(t, g.clone, "rm", "-q", "src/b.txt")
	g.built(g.clone, "a", "a ours\n")
	ours := g.commit(g.clone, "ours", map[string]string{"dist/c.js": "by hand\n"})
	gitT(t, g.clone, "fetch", "-q", "origin")
	r, err := g.rebase(main, []string{ours}, RebaseOptions{})
	if err != nil || len(r.Conflict) > 0 {
		t.Fatalf("%+v %v", r, err)
	}
	g.wantFresh(g.clone, r.Head)
	if got := gitT(t, g.clone, "ls-tree", "--name-only", r.Head, "dist/"); got != "dist/a.js\ndist/app.js" {
		t.Fatalf("built %q", got)
	}
}

// A commit message is the run's own to the letter, and a checkout with loose work is refused.
func TestRebaseCommitsKeepsMessagesAndLooseWork(t *testing.T) {
	t.Parallel()
	g := newBuildRig(t, nil)
	g.built(g.clone, "a", "a ours\n")
	gitT(t, g.clone, "add", "-A")
	gitT(t, g.clone, "commit", "-q", "--cleanup=verbatim", "-m", "ours\n\n# not a comment\n\n\nend")
	ours := gitT(t, g.clone, "rev-parse", "HEAD")
	main := g.mainBuilds("b", "b main's\n")
	gitT(t, g.clone, "fetch", "-q", "origin")
	g.write(g.clone, map[string]string{"loose.txt": "x\n"})
	if _, err := g.rebase(main, []string{ours}, RebaseOptions{}); err == nil || !strings.Contains(err.Error(), "loose.txt") {
		t.Fatalf("a checkout with loose work: %v", err)
	}
	if err := os.Remove(filepath.Join(g.clone, "loose.txt")); err != nil {
		t.Fatal(err)
	}
	r, err := g.rebase(main, []string{ours}, RebaseOptions{})
	if err != nil || len(r.Conflict) > 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if was, now := gitT(t, g.clone, "log", "-1", "--format=%B%an %ad", ours), gitT(t, g.clone, "log", "-1", "--format=%B%an %ad", r.Head); was != now {
		t.Fatalf("the message was %q, now %q", was, now)
	}
}

func TestParseLandListBuildCommand(t *testing.T) {
	t.Parallel()
	l, err := ParseLandList([]byte("# a comment\n#! \nbuilt dist/\n"))
	if err == nil {
		t.Errorf("a directive with no name parsed: %+v", l)
	}
	for _, bad := range []string{"#!build\n", "#!build make a\n#!build make b\n", "#!biuld make\n", "build make\n"} {
		if _, err := ParseLandList([]byte(bad)); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	l, err = ParseLandList([]byte("built dist/\n  #!build   make  'a  b'  \n"))
	if err != nil || l.Build != "make  'a  b'" {
		t.Errorf("build command %q, %v", l.Build, err)
	}
}

// The repository's own build command is a make target that installs what the build needs: a land's
// scratch checkout starts with none of it. A host still on an older version, which refuses words it
// does not know, reads the command's line as a comment.
func TestThisRepositorysBuildCommand(t *testing.T) {
	t.Parallel()
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(p)))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	l, err := ParseLandList([]byte(read(LandListFile)))
	if err != nil || l.Build != "make build-generated" {
		t.Fatalf("build command %q, %v", l.Build, err)
	}
	if !regexp.MustCompile(`(?m)^build-web: node_modules/\.installed$`).MatchString(read("Makefile")) {
		t.Error("make build-web does not install what it needs (node_modules/.installed)")
	}
	// The types first, since the bundles are made of them; and before both, the bundles internal/web embeds.
	for _, rule := range []string{`(?m)^build-generated: gen-web-types\n\t@\$\(MAKE\) --no-print-directory build-web$`, `(?m)^gen-web-types: \$\(WEB_DIST\)$`} {
		if !regexp.MustCompile(rule).MatchString(read("Makefile")) {
			t.Errorf("the Makefile has no rule %s", rule)
		}
	}
	if !l.built("internal/web/ts/api/types.gen.ts") || l.built("internal/web/ts/api/client.ts") {
		t.Error("of the browser's API files, the generated types alone are built")
	}
	for _, line := range strings.Split(read(LandListFile), "\n") {
		if strings.Contains(line, l.Build) && !strings.HasPrefix(line, "#") {
			t.Errorf("an older version cannot read %q", line)
		}
	}
}
