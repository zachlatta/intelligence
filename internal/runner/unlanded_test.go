package runner

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/gittest"
)

// unlandedRig is a checkout of an origin with branch, where a run works on branch run since start.
type unlandedRig struct {
	t              *testing.T
	origin, dir    string
	start          time.Time
	env            []string
	base, dirOther string
}

func newUnlandedRig(t *testing.T, base string) *unlandedRig {
	t.Helper()
	root := t.TempDir()
	g := &unlandedRig{t: t, origin: filepath.Join(root, "origin.git"), dir: filepath.Join(root, "run"), dirOther: filepath.Join(root, "other"),
		start: time.Now().Add(-time.Hour), base: base, env: os.Environ()}
	gitT(t, root, "init", "-q", "--template="+gittest.Template(t), "--bare", "-b", base, g.origin)
	gitT(t, root, "clone", "-q", g.origin, g.dirOther)
	g.write(g.dirOther, "a.txt", "a\n")
	gitT(t, g.dirOther, "checkout", "-q", "-B", base)
	g.commit(g.dirOther, "start")
	gitT(t, g.dirOther, "push", "-q", "origin", "HEAD:"+base)
	gitT(t, root, "clone", "-q", g.origin, g.dir)
	gitT(t, g.dir, "checkout", "-q", "-b", "run")
	return g
}

func (g *unlandedRig) write(dir, name, body string) {
	g.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		g.t.Fatal(err)
	}
}

func (g *unlandedRig) commit(dir, msg string, args ...string) string {
	g.t.Helper()
	gitT(g.t, dir, "add", ".")
	gitT(g.t, dir, append([]string{"commit", "-q", "-m", msg, "--date=2026-01-02T03:04:05Z"}, args...)...)
	return gitT(g.t, dir, "rev-parse", "HEAD")
}

func (g *unlandedRig) read(count, landed int) Unlanded {
	g.t.Helper()
	gitT(g.t, g.dir, "fetch", "-q", "origin")
	u, err := ReadUnlanded(g.t.Context(), g.env, g.dir, "run", "", g.start)
	if err != nil {
		g.t.Fatal(err)
	}
	if u.Count != count || len(u.Landed) != landed {
		g.t.Fatalf("read %+v, want %d not landed and %d landed", u, count, landed)
	}
	return u
}

// Who wrote a commit, when, and what it is called are no evidence that its change landed.
func TestUnlandedGoesByWhatACommitChanges(t *testing.T) {
	t.Parallel()
	g := newUnlandedRig(t, "main")
	g.write(g.dir, "mine.txt", "mine\n")
	g.commit(g.dir, "same words")
	g.write(g.dirOther, "theirs.txt", "theirs\n")
	g.commit(g.dirOther, "same words")
	gitT(t, g.dirOther, "push", "-q", "origin", "HEAD:main")
	g.read(1, 0)

	// The same change under other words is the landing, and an amended one is new.
	gitT(t, g.dirOther, "fetch", "-q", g.dir, "run")
	gitT(t, g.dirOther, "cherry-pick", "--no-commit", "FETCH_HEAD")
	g.commit(g.dirOther, "other words", "--author=Someone <someone@example.com>")
	gitT(t, g.dirOther, "push", "-q", "origin", "HEAD:main")
	g.read(0, 1)
	g.write(g.dir, "mine.txt", "mine, amended\n")
	g.commit(g.dir, "same words", "--amend")
	g.read(1, 0)
}

func TestUnlandedTellsTheRunsCommitsFromThoseItRead(t *testing.T) {
	t.Parallel()
	g := newUnlandedRig(t, "trunk") // origin's default branch is found whatever it is called
	gitT(t, g.dir, "remote", "set-head", "origin", "--delete")
	g.write(g.dirOther, "theirs.txt", "theirs\n")
	g.commit(g.dirOther, "being written now")
	gitT(t, g.dirOther, "push", "-q", "origin", "HEAD:theirs")
	gitT(t, g.dirOther, "push", "-q", "origin", "HEAD~1:trunk")
	gitT(t, g.dir, "fetch", "-q", "origin")
	gitT(t, g.dir, "checkout", "-q", "theirs")
	u, err := ReadUnlanded(t.Context(), g.env, g.dir, "run", "trunk", g.start)
	if err != nil || u.Count != 0 || len(u.Landed) != 0 || u.BaseRef != "origin/trunk" {
		t.Fatalf("reading another's branch: %+v %v", u, err)
	}
	// A commit of its own on top is its own, also once it left that branch.
	g.write(g.dir, "fix.txt", "fix\n")
	fix := g.commit(g.dir, "a fix")
	gitT(t, g.dir, "checkout", "-q", "run")
	u, err = ReadUnlanded(t.Context(), g.env, g.dir, "run", "trunk", g.start)
	if err != nil || !slices.Equal(u.Commits, []string{fix}) {
		t.Fatalf("a commit on a branch it left: %+v %v", u, err)
	}
	// With work, and nothing to say which branch is the base, it does not guess.
	gitT(t, g.dir, "remote", "set-head", "origin", "--delete") // a fetch sets it again
	if _, err := ReadUnlanded(t.Context(), g.env, g.dir, "run", "", g.start); err == nil {
		t.Fatal("read with no base branch")
	}
}

func TestUnlandedKnowsADirectPushFromCatchingUp(t *testing.T) {
	t.Parallel()
	g := newUnlandedRig(t, "main")
	g.write(g.dirOther, "theirs.txt", "theirs\n")
	g.commit(g.dirOther, "theirs")
	gitT(t, g.dirOther, "push", "-q", "origin", "HEAD:main")
	gitT(t, g.dir, "pull", "-q", "--rebase", "origin", "main")
	g.read(0, 0)
	g.write(g.dir, "mine.txt", "mine\n")
	mine := g.commit(g.dir, "mine")
	gitT(t, g.dir, "push", "-q", "origin", "HEAD:main")
	if u := g.read(0, 1); u.Landed[0] != mine {
		t.Fatalf("landed %v, want %s", u.Landed, mine)
	}
	// A commit and its undoing leave nothing to land.
	g.write(g.dir, "oops.txt", "oops\n")
	g.commit(g.dir, "oops")
	gitT(t, g.dir, "revert", "--no-edit", "HEAD")
	g.read(0, 1)
}

// A run that goes on in another checkout has no reflog there of the commits it made in the first: that
// one lists them (MadeIn), and with the list they are the run's in the second.
func TestUnlandedKnowsWhatTheRunMadeInACheckoutBefore(t *testing.T) {
	t.Parallel()
	g := newUnlandedRig(t, "main")
	g.write(g.dirOther, "theirs.txt", "theirs\n")
	theirs := g.commit(g.dirOther, "theirs")
	gitT(t, g.dirOther, "push", "-q", "origin", "HEAD:main")
	gitT(t, g.dir, "pull", "-q", "--ff-only", "origin", "main")
	g.write(g.dir, "mine.txt", "first try\n")
	dropped := g.commit(g.dir, "mine")
	g.write(g.dir, "mine.txt", "mine\n")
	mine := g.commit(g.dir, "mine", "--amend")
	g.write(g.dir, "more.txt", "more\n")
	more := g.commit(g.dir, "more")
	made, err := MadeIn(t.Context(), g.env, g.dir, "run", more)
	if err != nil || !slices.Equal(made, []string{more, mine}) {
		t.Fatalf("made %v %v, want %s and %s, not %s (dropped) or %s (read)", made, err, more, mine, dropped, theirs)
	}
	if made, err = MadeIn(t.Context(), g.env, g.dir, "run", mine); err != nil || !slices.Equal(made, []string{mine}) {
		t.Fatalf("up to %s it made %v %v", mine, made, err)
	}

	next := filepath.Join(filepath.Dir(g.dir), "next")
	gitT(t, filepath.Dir(next), "clone", "-q", g.origin, next)
	gitT(t, next, "fetch", "-q", g.dir, "run")
	gitT(t, next, "checkout", "-q", "-b", "run", more)
	before := []string{more, mine, dropped} // the last never came
	read := func(before ...string) Unlanded {
		t.Helper()
		gitT(t, next, "fetch", "-q", "origin")
		u, err := ReadUnlanded(t.Context(), g.env, next, "run", "", g.start, before...)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	if u := read(before...); u.Count != 2 || len(u.Landed) != 0 {
		t.Fatalf("before they land: %+v, want 2 not landed", u)
	}
	// Under another name, only the list says whose they are.
	gitT(t, next, "checkout", "-q", "-b", "renamed")
	gitT(t, next, "branch", "-q", "-D", "run")
	if u := read(before...); !slices.Equal(u.Commits, []string{more, mine}) {
		t.Fatalf("on another branch: %+v, want both not landed", u)
	}
	// Landed as they are, the base branch has them, and only the list says that the run made them.
	gitT(t, next, "push", "-q", "origin", "HEAD:main")
	if u := read(); u.Count != 0 || len(u.Landed) != 0 {
		t.Fatalf("without the list: %+v", u)
	}
	if u := read(before...); u.Count != 0 || !slices.Equal(u.Landed, []string{more, mine}) {
		t.Fatalf("once landed: %+v, want both landed", u)
	}
}
