package runner

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// renameOnMain moves from to to on the remote's main from the other clone, as a repo-wide rename
// landed by another run does.
func (g *landRig) renameOnMain(from, to string) string {
	g.t.Helper()
	gitT(g.t, g.other, "pull", "-q", "--rebase", "origin", "main")
	gitT(g.t, g.other, "mv", from, to)
	gitT(g.t, g.other, "commit", "-q", "-m", "rename "+from)
	gitT(g.t, g.other, "push", "-q", "origin", "HEAD:main")
	return gitT(g.t, g.other, "rev-parse", "HEAD")
}

func (g *landRig) checkBase(head string) BaseCheck {
	g.t.Helper()
	gitT(g.t, g.clone, "fetch", "-q", "origin")
	c, err := CheckBase(g.t.Context(), g.env(), g.clone, head, "origin/main")
	if err != nil {
		g.t.Fatal(err)
	}
	return c
}

// A branch is stale for a gate when merging it with main conflicts, when main renamed or moved a
// path the branch changes, or when main is far ahead; a branch a few unrelated commits behind is
// not, so a gate does not send back work that would rebase cleanly.
func TestCheckBaseFindsWhatMakesABranchStale(t *testing.T) {
	t.Parallel()

	t.Run("current", func(t *testing.T) {
		t.Parallel()
		g := newLandRig(t, "")
		head := g.commit(g.clone, "change", map[string]string{"src/app.go": "package app\n"})
		c := g.checkBase(head)
		if c.Stale || c.Behind != 0 || c.Head != head || c.Base != g.remoteMain() {
			t.Fatalf("a branch on main's tip: %+v", c)
		}
	})

	t.Run("a few unrelated commits behind", func(t *testing.T) {
		t.Parallel()
		g := newLandRig(t, "")
		head := g.commit(g.clone, "change", map[string]string{"src/app.go": "package app\n"})
		for i := range 3 {
			g.moveMain(fmt.Sprintf("other %d", i), map[string]string{fmt.Sprintf("other-%d.txt", i): "x\n"})
		}
		if c := g.checkBase(head); c.Stale || c.Behind != 3 || len(c.Conflicts) != 0 || len(c.Renamed) != 0 {
			t.Fatalf("three unrelated commits behind: %+v", c)
		}
	})

	t.Run("main renamed a file the branch changes", func(t *testing.T) {
		t.Parallel()
		g := newLandRig(t, "")
		g.moveMain("add", map[string]string{"pkg/growth/warehouse.go": "package growth\n"})
		gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
		head := g.commit(g.clone, "enrich", map[string]string{"pkg/growth/warehouse.go": "package growth\n\nvar Enriched = true\n"})
		g.renameOnMain("pkg/growth", "pkg/crm")
		c := g.checkBase(head)
		if !c.Stale || !slices.Contains(c.Renamed, "pkg/growth/warehouse.go → pkg/crm/warehouse.go") {
			t.Fatalf("a rename of a changed file: %+v", c)
		}
		if !strings.Contains(c.Detail, "pkg/growth/warehouse.go → pkg/crm/warehouse.go") || !strings.Contains(c.Detail, "rebase") {
			t.Fatalf("the detail does not say what moved and to rebase: %s", c.Detail)
		}
	})

	t.Run("main moved the folder the branch adds files to", func(t *testing.T) {
		t.Parallel()
		g := newLandRig(t, "")
		g.moveMain("add", map[string]string{"pkg/growth/warehouse.go": "package growth\n"})
		gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
		head := g.commit(g.clone, "new file", map[string]string{"pkg/growth/enrich.go": "package growth\n"})
		g.renameOnMain("pkg/growth", "pkg/crm")
		if c := g.checkBase(head); !c.Stale || len(c.Renamed) == 0 {
			t.Fatalf("a new file in a folder main moved: %+v", c)
		}
	})

	t.Run("conflict", func(t *testing.T) {
		t.Parallel()
		g := newLandRig(t, "")
		head := g.commit(g.clone, "reword", map[string]string{"README.md": "hello from the branch\n"})
		g.moveMain("reword", map[string]string{"README.md": "hello from main\n"})
		c := g.checkBase(head)
		if !c.Stale || !slices.Contains(c.Conflicts, "README.md") || !strings.Contains(c.Detail, "README.md") {
			t.Fatalf("a conflicting branch: %+v", c)
		}
	})

	t.Run("far behind", func(t *testing.T) {
		t.Parallel()
		g := newLandRig(t, "")
		head := g.commit(g.clone, "change", map[string]string{"src/app.go": "package app\n"})
		for i := range MaxBehind + 1 {
			g.moveMain(fmt.Sprintf("other %d", i), map[string]string{"other.txt": fmt.Sprintf("%d\n", i)})
		}
		c := g.checkBase(head)
		if !c.Stale || c.Behind != MaxBehind+1 || !strings.Contains(c.Detail, fmt.Sprintf("%d commits behind", MaxBehind+1)) {
			t.Fatalf("far behind: %+v", c)
		}
	})
}

// What a land changed, as other runs on the repository are told: how many files, and which were
// renamed or moved.
func TestChangeSummaryCountsFilesAndRenames(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, "")
	g.moveMain("add", map[string]string{"pkg/growth/a.go": "package growth\n\nvar A = 1\n", "pkg/growth/b.go": "package growth\n\nvar B = 2\n"})
	base := g.remoteMain()
	gitT(t, g.other, "mv", "pkg/growth", "pkg/crm")
	g.commit(g.other, "rename and add", map[string]string{"NOTES.md": "notes\n"})
	gitT(t, g.other, "push", "-q", "origin", "HEAD:main")
	landed := g.remoteMain()
	files, renamed, err := ChangeSummary(t.Context(), g.env(), g.other, base, landed)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"pkg/growth/a.go → pkg/crm/a.go", "pkg/growth/b.go → pkg/crm/b.go"}
	if files != 3 || !slices.Equal(renamed, want) {
		t.Fatalf("files %d, renamed %q; want 3 and %q", files, renamed, want)
	}
}

// A land the runner pushes says what it changed.
func TestRunLandReportsWhatItChanged(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, landGates)
	sha := g.commit(g.clone, "change", map[string]string{"one.txt": "1\n", "two.txt": "2\n"})
	res := g.land(sha, "", nil)
	if res.Outcome != LandLanded || res.Files != 2 || len(res.Renamed) != 0 {
		t.Fatalf("landed %s: files %d, renamed %q", res.Outcome, res.Files, res.Renamed)
	}
}
