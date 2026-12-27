package workflow

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/runner"
)

func siblingGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TEMPLATE_DIR="+gittest.Template(t), "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func siblingCommit(t *testing.T, dir, msg string, files map[string]string) string {
	t.Helper()
	for name, body := range files {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	siblingGit(t, dir, "add", ".")
	siblingGit(t, dir, "commit", "-q", "-m", msg)
	return siblingGit(t, dir, "rev-parse", "HEAD")
}

// siblingRepos is a fake origin, a run's worktree on a branch of it, and another run's clone that
// lands a rename of the folder the first run's branch changes.
func siblingRepos(t *testing.T) (work, other, before, after string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	src, bare := filepath.Join(root, "src"), filepath.Join(root, "app.git")
	siblingGit(t, root, "init", "-q", "-b", "main", src)
	siblingCommit(t, src, "first", map[string]string{"README.md": "hello\n", "pkg/growth/warehouse.go": "package growth\n"})
	siblingGit(t, root, "clone", "-q", "--bare", src, bare)
	work, other = filepath.Join(root, "work"), filepath.Join(root, "other")
	siblingGit(t, root, "clone", "-q", bare, work)
	siblingGit(t, root, "clone", "-q", bare, other)
	siblingGit(t, work, "checkout", "-q", "-b", "wf-enrich")
	siblingCommit(t, work, "enrich", map[string]string{"pkg/growth/warehouse.go": "package growth\n\nvar Enriched = true\n"})
	before = siblingGit(t, other, "rev-parse", "HEAD")
	siblingGit(t, other, "mv", "pkg/growth", "pkg/crm")
	after = siblingCommit(t, other, "rename to crm", map[string]string{"NOTES.md": "crm\n"})
	siblingGit(t, other, "push", "-q", "origin", "HEAD:main")
	return work, other, before, after
}

// `landed` reports a push the run made itself, with what it changed, read from the worktree;
// `base-check`, next and skip carry how the worktree's branch stands against origin's main, read
// after fetching it.
func TestTheCLIReportsLandsAndHowTheBranchStands(t *testing.T) {
	t.Parallel()
	s, _, moves := fakeServer(t, 200)
	home := boxHome(t, s.URL)
	work, other, before, after := siblingRepos(t)

	if code, _, errb := runCLIIn(t, home, other, "landed", "--run", "r1", "--range", before[:7]+".."+after[:7]); code != 0 {
		t.Fatalf("landed: %d %s", code, errb)
	}
	if code, _, errb := runCLIIn(t, home, work, "base-check", "--run", "r1"); code != 0 {
		t.Fatalf("base-check: %d %s", code, errb)
	}
	runCLIIn(t, home, work, "next", "--run", "r1")
	got := *moves
	if len(got) != 3 {
		t.Fatalf("got %d moves", len(got))
	}
	l := got[0].Landed
	if got[0].Move != "landed" || l == nil || l.Base != before || l.Landed != after || l.Files != 2 ||
		!slices.Equal(l.Renamed, []string{"pkg/growth/warehouse.go → pkg/crm/warehouse.go"}) {
		t.Fatalf("landed report: %+v", l)
	}
	for _, m := range got[1:] {
		b := m.Base
		if b == nil || !b.Stale || b.Behind != 1 || b.Base != after || b.BaseRef != "origin/main" ||
			!slices.Contains(b.Renamed, "pkg/growth/warehouse.go → pkg/crm/warehouse.go") {
			t.Fatalf("%s's base check: %+v", m.Move, b)
		}
	}

	// Outside a repository there is nothing to check or report.
	if code, _, _ := runCLIIn(t, home, t.TempDir(), "base-check", "--run", "r1"); code == 0 {
		t.Error("base-check outside a repository passed")
	}
	if code, _, _ := runCLIIn(t, home, work, "landed", "--run", "r1"); code == 0 {
		t.Error("landed without --range passed")
	}
	if code, _, _ := runCLIIn(t, home, work, "landed", "--run", "r1", "--range", "nope..HEAD"); code == 0 {
		t.Error("landed with a range of no commits passed")
	}
}

// The gates before the one that rebases on main check the base before any full test run; the
// rebase gate and those after it do not (rebasing is their work). The land step says to report a
// push the run makes itself.
func TestStepsSayWhenToCheckTheBaseAndReportALand(t *testing.T) {
	t.Parallel()
	v := Vars{Run: "run-x"}
	for i, s := range Starting.Steps {
		msg := mustStepMessage(t, Starting, i, v)
		checks := strings.Contains(msg, "intelligence workflow base-check --run run-x")
		if want := s.ID == "meets" || s.ID == "fit"; checks != want {
			t.Errorf("step %s: base-check rule %t, want %t", s.ID, checks, want)
		}
		reports := strings.Contains(msg, "intelligence workflow landed --run run-x --range")
		if want := s.ID == LandStepID; reports != want {
			t.Errorf("step %s: landed rule %t, want %t", s.ID, reports, want)
		}
	}
	// A workflow with no rebase or land step checks the base at every gate.
	d := Definition{Steps: []Step{{ID: "b", Kind: KindStep}, {ID: "g1", Kind: KindGate}, {ID: "g2", Kind: KindGate}}}
	if baseCheckGate(d, 0) || !baseCheckGate(d, 1) || !baseCheckGate(d, 2) || baseCheckGate(d, 3) {
		t.Error("baseCheckGate without a rebase step")
	}
	// It sends every stale branch back there; Meets and Fits leave a branch that is only behind or
	// conflicts to Up to date with main, but not one that changes a renamed path.
	behind := runner.BaseCheck{Behind: 40, Stale: true, Detail: "behind"}
	conflicts := runner.BaseCheck{Behind: 2, Conflicts: []string{"a.go"}, Stale: true, Detail: "conflicts"}
	renamed := runner.BaseCheck{Behind: 2, Conflicts: []string{"a.go"}, Renamed: []string{"a.go → b.go"}, Stale: true, Detail: "renamed"}
	for _, c := range []runner.BaseCheck{behind, conflicts, renamed} {
		if _, ok := rebaseLater(d, 1, c); ok {
			t.Errorf("no rebase step, yet %s is left for later", c.Detail)
		}
	}
	meets, fit := Starting.Index("meets"), Starting.Index("fit")
	for _, i := range []int{meets, fit} {
		for _, c := range []runner.BaseCheck{behind, conflicts} {
			if at, ok := rebaseLater(Starting, i, c); !ok || Starting.Steps[at].ID != "main" {
				t.Errorf("step %d: %s not left for Up to date with main (%d %t)", i, c.Detail, at, ok)
			}
		}
		if _, ok := rebaseLater(Starting, i, renamed); ok {
			t.Errorf("step %d: a renamed path is left for later", i)
		}
	}
	if _, ok := rebaseLater(Starting, Starting.Index("main"), conflicts); ok {
		t.Error("Up to date with main is not a gate that checks the base")
	}
}

// Runs on one repository are found as one, whether it is a V2 run's URL or a V1 run's checkout
// with an https or ssh origin; checkouts with no origin are one repository only on one host.
func TestRepoIdentityFindsOneRepositoryInEveryForm(t *testing.T) {
	t.Parallel()
	want := "example.com/acme/app"
	for _, c := range [][2]string{
		{"https://example.com/Acme/app", ""},
		{"/srv/a/dev/app", "https://example.com/acme/app.git"},
		{"/srv/app", "git@example.com:acme/app.git"},
		{"/srv/app", "ssh://git@example.com/acme/app"},
		{"/srv/app", "https://x-access-token:redacted@example.com/acme/app.git"},
	} {
		if got, _ := repoIdentity(c[0], "host-1", c[1]); got != want {
			t.Errorf("repoIdentity(%q, %q) = %q, want %q", c[0], c[1], got, want)
		}
	}
	a, shown := repoIdentity("/w/app", "host-1", "")
	b, _ := repoIdentity("/w/app/", "host-1", "")
	c, _ := repoIdentity("/w/app", "host-2", "")
	if a != b || a == c || shown != "/w/app" {
		t.Errorf("checkouts with no origin: %q %q %q (%q)", a, b, c, shown)
	}
}

func TestNoticeTextAdvisesTargetedTestsAndNoFullSuite(t *testing.T) {
	t.Parallel()
	n := landNotice{
		runID:   "11111111-1111-4111-8111-111111111111",
		title:   "Update billing module",
		base:    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		landed:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		files:   3,
		renamed: []string{"pkg/a.go → pkg/b.go"},
	}
	what, text := noticeText(n, "example.com/acme/app")
	if what != "Another run landed on this repository's main" {
		t.Fatalf("what = %q", what)
	}
	for _, want := range []string{
		"paseo send",
		"git fetch origin",
		"git diff --stat " + n.base + " " + n.landed,
		"targeted tests",
		"git rebase origin/main",
		"waste work",
		"Do not run the full test suite on a sibling landing",
		"when the run is next to land",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("noticeText missing %q:\n%s", want, text)
		}
	}
	for _, unwanted := range []string{
		"re-runs its tests and commits",
		"it rebases now",
	} {
		if strings.Contains(text, unwanted) {
			t.Errorf("noticeText still contains old wording %q:\n%s", unwanted, text)
		}
	}
}

func TestTheCLISendsWorktreeHeadOnSkip(t *testing.T) {
	t.Parallel()
	s, _, moves := fakeServer(t, 200)
	home := boxHome(t, s.URL)
	work, _, before, _ := siblingRepos(t)
	workHead := siblingGit(t, work, "rev-parse", "HEAD")

	if code, _, errb := runCLIIn(t, home, work, "skip", "--run", "r1", "--why", "already approved"); code != 0 {
		t.Fatalf("skip in worktree: %d %s", code, errb)
	}
	if code, _, errb := runCLIIn(t, home, t.TempDir(), "skip", "--run", "r1", "--why", "outside checkout"); code != 0 {
		t.Fatalf("skip outside checkout: %d %s", code, errb)
	}
	got := *moves
	if len(got) != 2 {
		t.Fatalf("got %d moves, want 2", len(got))
	}
	if c := got[0].Change; c == nil || c.Head != workHead || c.Base != before || len(c.Patch) == 0 {
		t.Fatalf("skip change in worktree = %+v, want head=%s base=%s with patch", c, workHead, before)
	}
	if got[1].Change != nil {
		t.Fatalf("skip change outside checkout = %+v, want nil", got[1].Change)
	}
}
