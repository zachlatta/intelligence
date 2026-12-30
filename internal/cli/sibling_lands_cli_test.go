package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/gittest"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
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

func TestCLINextSaysACleanHead(t *testing.T) {
	t.Parallel()
	s, _, moves := fakeServer(t, 200)
	home := boxHome(t, s.URL)
	work, _, _, _ := siblingRepos(t)
	head := siblingGit(t, work, "rev-parse", "HEAD")
	next := func(dir string) *workflow.SignoffChange {
		t.Helper()
		if code, _, errb := runCLIIn(t, home, dir, "next", "--run", "r1"); code != 0 {
			t.Fatal(errb)
		}
		return (*moves)[len(*moves)-1].Change
	}
	if c := next(work); c == nil || c.Head != head {
		t.Fatalf("next says %+v, want %s", c, head)
	}
	if err := os.WriteFile(filepath.Join(work, "uncommitted"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if c := next(work); c != nil {
		t.Fatalf("next says %s with uncommitted work", c.Head)
	}
	if c := next(t.TempDir()); c != nil {
		t.Fatalf("next says %s outside a checkout", c.Head)
	}
}

func TestTrainExplicitCLI(t *testing.T) {
	t.Parallel()
	s, _, moves := fakeServer(t, 200)
	work, _, _, _ := siblingRepos(t)
	home := boxHome(t, s.URL)
	if code, _, errb := runCLIIn(t, home, work, "land", "--run", "r1", "--train"); code != 0 {
		t.Fatal(errb)
	}
	if len(*moves) != 1 || !(*moves)[0].Train || (*moves)[0].Change == nil || (*moves)[0].Check != nil {
		t.Fatal("missing explicit handover")
	}
	if code, _, _ := runCLIIn(t, home, work, "next", "--run", "r1", "--train"); code == 0 {
		t.Fatal("non-land handover")
	}
}

// What an agent reads before it lands: a recorded pass counts and an approval does not, how to record
// one, that land runs the checks itself after a rebase, and that a check's time limit runs in the line.
func TestLandTextsTellOfRecordedPasses(t *testing.T) {
	t.Parallel()
	if !strings.Contains(CLIUsage, "--test adds a required command") {
		t.Error("checks help must explain how to request an extra suite")
	}
	flat := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	_, help, _ := strings.Cut(flat(CLIUsage), " land --run <id> ")
	help, _, _ = strings.Cut(help, " checks [--test")
	for name, tt := range map[string]struct {
		text string
		says []string
	}{
		"LandChecksRule":   {workflow.LandChecksRule, []string{"After a rebase, land runs the declared checks itself", "land ignores supplementary --test", "must not run the repository's suite", "time limit", "wait for the host's test slot"}},
		"LandApprovalRule": {workflow.LandApprovalRule, []string{"recorded pass", "intelligence workflow checks", "refuses", "after a rebase it runs them itself", "time limit"}},
		"land's help":      {help, []string{"recorded pass", "refuses", "record one with checks", "After a rebase it runs them itself"}},
	} {
		for _, say := range tt.says {
			if !strings.Contains(tt.text, say) {
				t.Errorf("%s does not say %q:\n%s", name, say, tt.text)
			}
		}
	}
}

// ask's hand-over and checks both leave CLI before the moves are read: each does its own work, on a
// run's worktree, and neither is taken for a move.
func TestCLICommandsBesideTheMoves(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	origin, work := filepath.Join(dir, "app.git"), filepath.Join(dir, "work")
	siblingGit(t, dir, "init", "-q", "--bare", "-b", "main", origin)
	siblingGit(t, dir, "clone", "-q", origin, work)
	siblingGit(t, work, "checkout", "-q", "-B", "main")
	base := siblingCommit(t, work, "first", map[string]string{runner.QueueFile: "mode shadow\n",
		runner.GatesFile: "checks:\n  - {name: test, run: 'test -f ours.txt'}\n"})
	siblingGit(t, work, "push", "-q", "origin", "main")
	head := siblingCommit(t, work, "ours", map[string]string{"ours.txt": "ours\n"})

	const run = "11111111-2222-4333-8444-555555555555"
	var asked []string // by the CLI's one request at a time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte("{}")) // no upload URL: it has the change
	}))
	t.Cleanup(srv.Close)
	key := filepath.Join(dir, "host.key")
	if err := os.WriteFile(key, []byte("not-a-real-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": key, "HOME": dir, "PWD": work}
	cli := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := CLI(t.Context(), args, func(k string) string { return env[k] }, strings.NewReader(""), &out, &errb, srv.Client())
		return code, out.String(), errb.String()
	}
	record := filepath.Join(work, ".git", "intelligence-land-checks")

	if code, out, errs := cli(handOverCommand, run, base, head); code != 0 || out+errs != "" {
		t.Fatalf("hand-over: exit %d\n%s%s", code, out, errs)
	}
	if want := []string{"POST /api/workflow-runs/" + run + "/change-bundle"}; !slices.Equal(asked, want) {
		t.Errorf("hand-over asked %q, want %q", asked, want)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Errorf("hand-over recorded a pass: %v", err)
	}
	if code, _, errs := cli(handOverCommand, "not-a-run"); code != 2 || !strings.Contains(errs, "hand-over is started by ask") {
		t.Errorf("hand-over of no run: exit %d\n%s", code, errs)
	}

	asked = nil
	if code, out, errs := cli("checks"); code != 0 || !strings.Contains(out, "run now: test -f ours.txt passed") {
		t.Fatalf("checks: exit %d\n%s%s", code, out, errs)
	}
	if b, err := os.ReadFile(record); err != nil || string(b) != "tree "+siblingGit(t, work, "rev-parse", head+"^{tree}")+"\ntest -f ours.txt" {
		t.Errorf("checks recorded %q (%v)", b, err)
	}
	if code, _, errs := cli("checks", "--test", "exit 7"); code != 1 || !strings.Contains(errs, "exit 7") {
		t.Fatalf("checks ignored the extra suite: exit %d\n%s", code, errs)
	}
	if len(asked) != 0 {
		t.Errorf("checks asked the server %q", asked)
	}
}
