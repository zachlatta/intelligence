package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// worktree gets the run's clone ready to land on the approval of approved.
func (g *landRig) worktree(approved string) (LandCheck, error) {
	g.t.Helper()
	env := append(g.env(), "GIT_AUTHOR_NAME=Run", "GIT_AUTHOR_EMAIL=run@example.com")
	return LandWorktree(context.Background(), env, g.clone, "true", LandApproval{Sha: approved}, io.Discard)
}

// A migration that main overtook is renamed by hand, once: land says which, and takes the rename as
// the same change.
func TestLandWorktreeNamesAnOvertakenMigration(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	g := newRuleRig(t)
	approved := g.commit(g.clone, "ours", map[string]string{dir + "20260102T0000_ours.sql": "SELECT 2;\n"})
	g.moveMain("main", map[string]string{dir + "20260103T0000_theirs.sql": "SELECT 3;\n"})
	if _, err := g.worktree(approved); err == nil || !strings.Contains(err.Error(), dir+"20260102T0000_ours.sql") || !strings.Contains(err.Error(), "same change") {
		t.Fatalf("an overtaken migration: %v", err)
	}
	gitT(t, g.clone, "mv", dir+"20260102T0000_ours.sql", dir+"20260104T0000_ours.sql")
	gitT(t, g.clone, "commit", "-q", "-m", "rename")
	c, err := g.worktree(approved)
	if err != nil {
		t.Fatal(err)
	}
	wantVerdict(t, c, LandRuleLand)
}

// A branch with a merge of its own is merged with main, not rebased: a rebase would redo its merges.
func TestLandWorktreeMergesABranchWithMerges(t *testing.T) {
	t.Parallel()
	g := newRuleRig(t)
	g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
	g.moveMain("first", map[string]string{"one.txt": "1\n"})
	gitT(t, g.clone, "fetch", "-q", "origin")
	gitT(t, g.clone, "merge", "-q", "--no-edit", "origin/main")
	approved := gitT(t, g.clone, "rev-parse", "HEAD")
	g.moveMain("second", map[string]string{"two.txt": "2\n"})
	c, err := g.worktree(approved)
	if err != nil {
		t.Fatal(err)
	}
	wantVerdict(t, c, LandRuleLand)
	gitT(t, g.clone, "merge-base", "--is-ancestor", approved, "HEAD") // still in the history
}

// Work that is not committed would not be what lands, and a conflict leaves the checkout as it was.
func TestLandWorktreeLeavesTheCheckoutAlone(t *testing.T) {
	t.Parallel()
	g := newRuleRig(t)
	approved := g.commit(g.clone, "ours", map[string]string{"app.txt": "ours\n"})
	g.moveMain("main", map[string]string{"app.txt": "theirs\n"})
	loose := filepath.Join(g.clone, "loose.txt")
	if err := os.WriteFile(loose, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := g.worktree(approved); err == nil || !strings.Contains(err.Error(), "loose.txt") {
		t.Fatalf("a checkout with loose work: %v", err)
	}
	if err := os.Remove(loose); err != nil {
		t.Fatal(err)
	}
	c, err := g.worktree(approved)
	if err != nil {
		t.Fatal(err)
	}
	wantVerdict(t, c, LandRuleSignoff, "app.txt")
	if head := gitT(t, g.clone, "rev-parse", "HEAD"); head != approved {
		t.Errorf("the checkout is at %s, want %s", head, approved)
	}
	if st := gitT(t, g.clone, "status", "--porcelain"); st != "" {
		t.Errorf("the checkout is dirty: %s", st)
	}
}

// A check of what is published, or one that may fail, is not the repository's tests.
func TestLandWorktreeWantsTestsBesideAPublicCheck(t *testing.T) {
	t.Parallel()
	for name, checks := range map[string]string{
		"public":   "checks:\n  - {name: private, run: 'true', public: true}\n",
		"optional": "checks:\n  - {name: slow, run: 'true', required: false}\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, checks)
			approved := g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
			land := func(test string) (LandCheck, error) {
				return LandWorktree(context.Background(), g.env(), g.clone, test, LandApproval{Sha: approved}, io.Discard)
			}
			if c, err := land(""); !errors.Is(err, ErrTestsNotRun) || c.Tested {
				t.Fatalf("with no tests: %+v %v", c, err)
			}
			c, err := land("test -f ours.txt")
			if err != nil || !c.Tested || c.Checks != "true, test -f ours.txt passed" {
				t.Fatalf("with its tests: %+v %v", c, err)
			}
		})
	}
}
