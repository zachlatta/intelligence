package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testLandList = "# where a change needs a second look\n" +
	"uncounted README.md\nuncounted news/\nbuilt dist/\n" +
	"risk core/\nrisk internal/db/migrations/ bot* hosts\n"

func manyLines(edit map[int]string) string {
	var b strings.Builder
	for i := range 40 {
		if s, ok := edit[i]; ok {
			b.WriteString(s + "\n")
			continue
		}
		b.WriteString("line " + strings.Repeat("x", i) + "\n")
	}
	return b.String()
}

// newRuleRig is a landRig whose main has the landing list and some files both sides may change.
func newRuleRig(t *testing.T) *landRig {
	t.Helper()
	g := newLandRig(t, "")
	g.moveMain("files", map[string]string{LandListFile: testLandList, "app.txt": manyLines(nil), "README.md": manyLines(nil),
		"news/entries.json": manyLines(nil), "dist/app.js": manyLines(nil), "core/a.txt": "a\n", "core/b.txt": "b\n",
		"internal/db/migrations/20260101T0000_first.sql": "SELECT 1;\n"})
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	return g
}

// checkRebased rebases the run's clone on origin/main and checks it against the approved commit.
func (g *landRig) checkRebased(approved, reviewed, repo string) LandCheck {
	g.t.Helper()
	gitT(g.t, g.clone, "fetch", "-q", "origin")
	gitT(g.t, g.clone, "rebase", "-q", "origin/main")
	return g.check(approved, reviewed, repo)
}

func (g *landRig) check(approved, reviewed, repo string) LandCheck {
	g.t.Helper()
	c, err := CheckLand(context.Background(), g.env(), g.clone, LandQuery{Approved: approved, Reviewed: reviewed, Head: "HEAD", Base: "origin/main", Repo: repo})
	if err != nil {
		g.t.Fatalf("CheckLand: %v", err)
	}
	return c
}

func wantVerdict(t *testing.T, c LandCheck, want string, says ...string) {
	t.Helper()
	got, why := c.Verdict()
	if got != want {
		t.Fatalf("verdict %s (%s), want %s: %+v", got, why, want, c)
	}
	for _, s := range says {
		if !strings.Contains(why, s) {
			t.Fatalf("why %q does not say %q", why, s)
		}
	}
}

func TestCheckLandRule(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		ours map[string]string
		main map[string]string
		repo string
		want string
		says string
	}{
		{"unrelated", map[string]string{"app.txt": manyLines(map[int]string{3: "ours"})}, map[string]string{"other.txt": "o\n"}, "app", LandRuleLand, ""},
		{"a shared file", map[string]string{"app.txt": manyLines(map[int]string{3: "ours"})}, map[string]string{"app.txt": manyLines(map[int]string{30: "main"})}, "app", LandRuleReview, "app.txt"},
		{"only README, news and built files shared",
			map[string]string{"mine.txt": "m\n", "README.md": manyLines(map[int]string{3: "ours"}), "news/entries.json": manyLines(map[int]string{3: "ours"}), "dist/app.js": manyLines(map[int]string{3: "ours"})},
			map[string]string{"README.md": manyLines(map[int]string{30: "main"}), "news/entries.json": manyLines(map[int]string{30: "main"}), "dist/app.js": manyLines(map[int]string{30: "main"})},
			"app", LandRuleLand, ""},
		{"main alone on the risk list", map[string]string{"mine.txt": "m\n"}, map[string]string{"core/a.txt": "main\n"}, "app", LandRuleLand, ""},
		{"the run alone on the risk list", map[string]string{"core/b.txt": "ours\n"}, map[string]string{"other.txt": "o\n"}, "app", LandRuleLand, ""},
		{"both on the risk list", map[string]string{"core/b.txt": "ours\n"}, map[string]string{"core/a.txt": "main\n"}, "app", LandRuleReview, "risk list"},
		{"a migration of a listed table", map[string]string{"core/b.txt": "ours\n"},
			map[string]string{"internal/db/migrations/20260102T0000_x.sql": "ALTER TABLE bot_turns ADD COLUMN x int;\n"}, "app", LandRuleReview, "20260102T0000_x.sql"},
		{"a migration of another table", map[string]string{"core/b.txt": "ours\n"},
			map[string]string{"internal/db/migrations/20260102T0000_x.sql": "ALTER TABLE plans ADD COLUMN bots int;\n"}, "app", LandRuleLand, ""},
		{"always reviewed", map[string]string{"mine.txt": "m\n"}, map[string]string{"other.txt": "o\n"}, "personal-data-warehouse", LandRuleReview, "every rebase"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := newRuleRig(t)
			approved := g.commit(g.clone, "ours", tt.ours)
			g.moveMain("main", tt.main)
			c := g.checkRebased(approved, "", tt.repo)
			wantVerdict(t, c, tt.want, tt.says)
			// a review of this rebase settles it, until main moves again
			wantVerdict(t, g.check(approved, gitT(t, g.clone, "rev-parse", "HEAD"), tt.repo), LandRuleLand)
		})
	}
}

func TestCheckLandUnmovedMain(t *testing.T) {
	t.Parallel()
	g := newRuleRig(t)
	approved := g.commit(g.clone, "ours", map[string]string{"app.txt": manyLines(map[int]string{3: "ours"})})
	c := g.check(approved, "", "personal-data-warehouse")
	wantVerdict(t, c, LandRuleLand)
	if c.Moved {
		t.Fatalf("main did not move: %+v", c)
	}
}

func TestCheckLandChangedPatch(t *testing.T) {
	t.Parallel()
	t.Run("an edit after the approval", func(t *testing.T) {
		g := newRuleRig(t)
		approved := g.commit(g.clone, "ours", map[string]string{"mine.txt": "m\n"})
		g.moveMain("main", map[string]string{"other.txt": "o\n"})
		g.commit(g.clone, "more", map[string]string{"mine.txt": "m\nmore\n"})
		wantVerdict(t, g.checkRebased(approved, "", "app"), LandRuleSignoff, "mine.txt")
	})
	t.Run("a line moved elsewhere in its file", func(t *testing.T) {
		g := newRuleRig(t)
		approved := g.commit(g.clone, "ours", map[string]string{"app.txt": "new\n" + manyLines(nil)})
		g.commit(g.clone, "move", map[string]string{"app.txt": manyLines(nil) + "new\n"})
		wantVerdict(t, g.check(approved, "", "app"), LandRuleSignoff, "app.txt")
	})
	t.Run("main took part of it", func(t *testing.T) {
		g := newRuleRig(t)
		g.commit(g.clone, "one", map[string]string{"one.txt": "1\n"})
		approved := g.commit(g.clone, "two", map[string]string{"two.txt": "2\n"})
		g.moveMain("main took one", map[string]string{"one.txt": "1\n"})
		wantVerdict(t, g.checkRebased(approved, "", "app"), LandRuleSignoff, "one.txt")
	})
	t.Run("a rebuilt built file is the same patch", func(t *testing.T) {
		g := newRuleRig(t)
		approved := g.commit(g.clone, "ours", map[string]string{"mine.txt": "m\n", "dist/app.js": manyLines(map[int]string{3: "ours"})})
		g.commit(g.clone, "rebuild", map[string]string{"dist/app.js": manyLines(map[int]string{3: "ours", 9: "rebuilt"})})
		wantVerdict(t, g.check(approved, "", "app"), LandRuleLand)
	})
	t.Run("squashed or reworded commits are the same patch", func(t *testing.T) {
		g := newRuleRig(t)
		g.commit(g.clone, "one", map[string]string{"one.txt": "1\n"})
		approved := g.commit(g.clone, "two", map[string]string{"two.txt": "2\n"})
		gitT(t, g.clone, "reset", "-q", "--soft", "origin/main")
		gitT(t, g.clone, "commit", "-q", "-m", "both")
		wantVerdict(t, g.check(approved, "", "app"), LandRuleLand)
	})
}

func TestCheckLandRenamedMigration(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	rename := func(g *landRig, from, to string) {
		gitT(g.t, g.clone, "mv", dir+from, dir+to)
	}
	t.Run("renamed past main's newest, with its mentions", func(t *testing.T) {
		g := newRuleRig(t)
		approved := g.commit(g.clone, "ours", map[string]string{dir + "20260102T0000_ours.sql": "SELECT 2;\n", "doc.txt": "see 20260102T0000_ours.sql\n"})
		g.moveMain("main", map[string]string{dir + "20260103T0000_theirs.sql": "SELECT 3;\n"})
		gitT(t, g.clone, "fetch", "-q", "origin")
		gitT(t, g.clone, "rebase", "-q", "origin/main")
		stale, err := StaleMigrations(context.Background(), g.env(), g.clone, "HEAD", "origin/main")
		if err != nil || !slices.Equal(stale, []string{dir + "20260102T0000_ours.sql"}) {
			t.Fatalf("stale migrations %v (%v)", stale, err)
		}
		rename(g, "20260102T0000_ours.sql", "20260104T0000_ours.sql")
		g.commit(g.clone, "rename", map[string]string{"doc.txt": "see 20260104T0000_ours.sql\n"})
		wantVerdict(t, g.check(approved, "", "app"), LandRuleLand)
		if stale, err := StaleMigrations(context.Background(), g.env(), g.clone, "HEAD", "origin/main"); err != nil || len(stale) != 0 {
			t.Fatalf("after the rename: %v (%v)", stale, err)
		}
	})
	t.Run("renamed and edited", func(t *testing.T) {
		g := newRuleRig(t)
		approved := g.commit(g.clone, "ours", map[string]string{dir + "20260102T0000_ours.sql": "SELECT 2;\n"})
		rename(g, "20260102T0000_ours.sql", "20260104T0000_ours.sql")
		g.commit(g.clone, "rename", map[string]string{dir + "20260104T0000_ours.sql": "SELECT 4;\n"})
		wantVerdict(t, g.check(approved, "", "app"), LandRuleSignoff, "migration")
	})
	t.Run("two migrations swapped", func(t *testing.T) {
		g := newRuleRig(t)
		approved := g.commit(g.clone, "ours", map[string]string{dir + "20260102T0000_a.sql": "SELECT 1;\n", dir + "20260102T0001_b.sql": "SELECT 2;\n"})
		rename(g, "20260102T0000_a.sql", "20260102T0002_a.sql")
		gitT(t, g.clone, "commit", "-q", "-m", "swap")
		wantVerdict(t, g.check(approved, "", "app"), LandRuleSignoff, "order")
	})
}

// Only a conflict sends the run back to its sign-off: any other failure of git (one too old for
// merge-tree --merge-base, say) says nothing about the change.
func TestTreeDiffersTellsAConflictFromAFailedGit(t *testing.T) {
	t.Parallel()
	g := newRuleRig(t)
	from := gitT(t, g.clone, "rev-parse", "HEAD")
	approved := g.commit(g.clone, "ours", map[string]string{"core/a.txt": "ours\n"})
	g.moveMain("main", map[string]string{"core/a.txt": "theirs\n"})
	gitT(t, g.clone, "fetch", "-q", "origin")
	base := gitT(t, g.clone, "rev-parse", "origin/main")
	differs, err := treeDiffers(context.Background(), g.env(), g.clone, from, approved, base, base, LandList{})
	if err != nil || !strings.Contains(differs, "conflicts") {
		t.Fatalf("a conflict: %q %v", differs, err)
	}
	if differs, err := treeDiffers(context.Background(), g.env(), g.clone, strings.Repeat("0", 40), approved, base, base, LandList{}); err == nil {
		t.Fatalf("a git that failed counts as another change: %q", differs)
	}
}

func TestCheckLandNeedsARebasedCommit(t *testing.T) {
	t.Parallel()
	g := newRuleRig(t)
	approved := g.commit(g.clone, "ours", map[string]string{"mine.txt": "m\n"})
	g.moveMain("main", map[string]string{"other.txt": "o\n"})
	gitT(t, g.clone, "fetch", "-q", "origin")
	if _, err := CheckLand(context.Background(), g.env(), g.clone, LandQuery{Approved: approved, Head: "HEAD", Base: "origin/main", Repo: "app"}); err == nil {
		t.Fatal("a commit not on the base passed")
	}
}

func TestParseLandList(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"risky core/\n", "risk\n", "built dist/ words\n", "risk ../x\n", "risk [\n",
		"risk internal/db/migrations/ accounts/\n", "risk schema/ some/table\n", "risk schema/ [\n",
	} {
		if _, err := ParseLandList([]byte(bad)); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	l, err := ParseLandList([]byte("risk schema/ account*\n"))
	if err != nil || !l.risky("schema/change.sql", func() string { return "ALTER TABLE accounts ADD note text;" }) {
		t.Fatalf("table wildcard did not request review: %v", err)
	}
}

// A comment after a path would be read as tables, and a risk path with tables counts only for SQL.
func TestParseLandListRefusesACommentAfterAPath(t *testing.T) {
	t.Parallel()
	for _, line := range []string{"risk core/ # a reason", "risk core/ #reason", "risk core/ hosts # a reason", "uncounted news/ # a reason", "built dist/ # a reason"} {
		_, err := ParseLandList([]byte("# a comment of its own\n" + line + "\n"))
		if err == nil || !strings.Contains(err.Error(), "line 2: ") || !strings.Contains(err.Error(), "put the comment on its own line") {
			t.Errorf("%q: %v", line, err)
		}
	}
	l, err := ParseLandList([]byte("  # a reason\nrisk core/ hosts\n"))
	if err != nil || len(l.Risk) != 1 || !slices.Equal(l.Risk[0].Tables, []string{"hosts"}) {
		t.Errorf("a comment on its own line: %+v %v", l, err)
	}
}

// The repository's own risk list names files that exist, so a move or rename cannot empty it.
func TestThisRepositorysLandList(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(LandListFile)))
	if err != nil {
		t.Fatal(err)
	}
	l, err := ParseLandList(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range slices.Concat(l.Risk, l.Uncounted, l.Built) {
		matches, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(strings.TrimSuffix(p.Path, "/"))))
		if err != nil || len(matches) == 0 {
			t.Errorf("%s names no file (%v)", p.Path, err)
		}
	}
	for path, want := range map[string]bool{"internal/hostclient/bots.go": true, "internal/bot/engine.go": true, "internal/bot/prompt.go": false, "README.md": false, LandListFile: true} {
		if got := l.risky(path, nil); got != want {
			t.Errorf("risky(%s) = %v, want %v", path, got, want)
		}
	}
	if l.counted("README.md") || l.counted("internal/whatsnew/entries.json") || l.counted("internal/web/dist/bots_next.js") || !l.counted("internal/web/bots.go") {
		t.Error("README, What's New and built files must not count, and code must")
	}
}
