package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// worktree gets the run's clone ready to land on the approval of approved.
func (g *landRig) worktree(approved string) (LandCheck, error) {
	g.t.Helper()
	env := append(g.env(), "GIT_AUTHOR_NAME=Run", "GIT_AUTHOR_EMAIL=run@example.com")
	return LandWorktree(context.Background(), env, g.clone, "true", LandApproval{Sha: approved}, io.Discard)
}

func TestLandChecksFileLimits(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "make"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, file string
		size       int
		tooLarge   bool
	}{
		{"long instructions", gatesAgents, 100 << 10, false},
		{"instructions at limit", gatesAgents, 1 << 20, false},
		{"instructions over limit", gatesAgents, 1<<20 + 1, true},
		{"gates over limit", GatesFile, 64<<10 + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, "")
			const line = "Keep changes small and review them carefully.\n"
			const end = "Run make test before committing.\n"
			body := strings.Repeat(line, tc.size/len(line)+1)[:tc.size-len(end)] + end
			if tc.file == GatesFile {
				body = "#" + strings.Repeat("x", tc.size-1)
			}
			head := g.commit(g.clone, "instructions", map[string]string{tc.file: body})
			c := LandCheck{Head: head}
			env := g.env()
			env = withEnv(env, "PATH="+bin+string(os.PathListSeparator)+envOf(env, "PATH"))
			if err := landChecks(t.Context(), env, g.clone, "", &c, false, io.Discard); err != nil {
				t.Fatal(err)
			}
			if tc.tooLarge {
				if c.Tested || !strings.Contains(c.Failed, "configuration exceeds byte limit") {
					t.Fatalf("expected a size refusal, got %+v", c)
				}
			} else if !c.Tested || c.Failed != "" || !strings.Contains(c.Checks, "make test passed") {
				t.Fatalf("expected the check at the end of the instructions to run, got %+v", c)
			}
		})
	}
}

// A migration that main overtook and somebody renamed by hand is the same change still, and keeps the
// name they gave it.
func TestLandWorktreeTakesAMigrationRenamedByHand(t *testing.T) {
	t.Parallel()
	const dir = "internal/db/migrations/"
	g := newRuleRig(t)
	approved := g.commit(g.clone, "ours", map[string]string{dir + "20260102T0000_ours.sql": "SELECT 2;\n"})
	g.moveMain("main", map[string]string{dir + "20260103T0000_theirs.sql": "SELECT 3;\n"})
	gitT(t, g.clone, "mv", dir+"20260102T0000_ours.sql", dir+"20260104T0000_ours.sql")
	gitT(t, g.clone, "commit", "-q", "-m", "rename")
	c, err := g.worktree(approved)
	if err != nil {
		t.Fatal(err)
	}
	wantVerdict(t, c, LandRuleLand)
	gitT(t, g.clone, "cat-file", "-e", "HEAD:"+dir+"20260104T0000_ours.sql")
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
	if !slices.Contains(c.Commits, approved) || !slices.Contains(c.Commits, c.Head) || slices.Contains(c.Commits, c.Base) {
		t.Fatalf("missing worktree history: %v", c.Commits)
	}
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

// A repository that declares only its public check asks a land for no test run. That check runs on every
// range that is pushed, also of the approved commit on a base that has not moved.
func TestLandWorktreeWantsNoTestsBesideAPublicCheck(t *testing.T) {
	t.Parallel()
	const gates = "checks:\n  - {name: private, run: 'echo \"$INTELLIGENCE_LAND_RANGE\" >> \"$(git rev-parse --git-dir)/ranges\"; ! git grep -q PRIVATE HEAD -- leak.txt', public: true}\n"
	g := newLandRig(t, gates)
	approved := g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
	land := func() LandCheck {
		t.Helper()
		c, err := LandWorktree(t.Context(), g.env(), g.clone, "", LandApproval{Sha: approved}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	var want string
	for range 2 {
		c := land()
		if !c.Tested || !strings.HasPrefix(c.Checks, "run now: ") {
			t.Fatalf("%+v", c)
		}
		wantVerdict(t, c, LandRuleLand)
		want += c.Base + ".." + c.Head + "\n"
	}
	g.moveMain("main", map[string]string{"theirs.txt": "theirs\n"})
	c := land()
	want += c.Base + ".." + c.Head + "\n"
	if got, err := os.ReadFile(filepath.Join(g.clone, ".git", "ranges")); err != nil || string(got) != want || !c.Tested {
		t.Fatalf("the public check read %q, want %q (%v)", got, want, err)
	}
	approved = g.commit(g.clone, "leak", map[string]string{"leak.txt": "PRIVATE\n"})
	c = land()
	if c.Tested {
		t.Error("a private string passed")
	}
	wantVerdict(t, c, LandRuleSignoff, "private")
}

// The public check runs also where the tests' pass is recorded, and a pass of it is none of theirs.
func TestLandWorktreeRunsThePublicCheckBesideARecordedPass(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, tallyGates+"  - {name: private, run: 'test ! -e LEAK', public: true}\n")
	g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
	if c, err := g.checks(t.Context(), ""); err != nil || !c.Tested {
		t.Fatalf("checks: %+v %v", c, err)
	}
	// The same files in another commit: a full run that passed is not asked for again.
	gitT(t, g.clone, "commit", "-q", "--amend", "-m", "ours, in other words")
	approved := gitT(t, g.clone, "rev-parse", "HEAD")
	c, err := g.worktree(approved)
	if err != nil || !c.Tested || g.tally() != 1 || !strings.HasPrefix(c.Checks, "a recorded pass, not run again: ") || !strings.HasSuffix(c.Checks, "run now: test ! -e LEAK passed") {
		t.Fatalf("land after %d runs: %+v %v", g.tally(), c, err)
	}
	approved = g.commit(g.clone, "leak", map[string]string{"LEAK": "x\n"})
	if c, err := g.checks(t.Context(), ""); err != nil || c.Tested || !strings.Contains(c.Failed, "private") {
		t.Fatalf("checks with a leak: %+v %v", c, err)
	}
	if _, err := g.worktree(approved); !errors.Is(err, ErrTestsNotRun) {
		t.Fatalf("a failed public check left a recorded pass: %v", err)
	}
}

// After updating to a moved main, the final review requests the full suite
// explicitly. A lint pass alone cannot satisfy that request.
func TestCheckWorktreeFullSuiteAfterMainMoved(t *testing.T) {
	t.Parallel()
	gates, err := os.ReadFile("../../" + GatesFile)
	if err != nil {
		t.Fatal(err)
	}
	g := newLandRig(t, string(gates))
	bin := t.TempDir()
	log := filepath.Join(bin, "calls")
	if err := os.WriteFile(filepath.Join(bin, "make"), []byte(`#!/bin/sh
echo "$1" >> "$CALLS"
test "$1" != test || test -z "$FAIL_SUITE"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	env := withEnv(g.env(), "PATH="+bin+":"+os.Getenv("PATH"), "CALLS="+log)
	scripts := filepath.Join(g.clone, "scripts")
	if err := os.Mkdir(scripts, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scripts, "preflight"), []byte("#!/bin/sh\necho preflight >> \"$CALLS\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	g.commit(g.clone, "ours", nil)
	base := g.moveMain("other change", map[string]string{"other.txt": "new\n"})
	gitT(t, g.clone, "pull", "--rebase", "origin", "main")
	if c, err := CheckWorktree(t.Context(), withEnv(env, "FAIL_SUITE=1"), g.clone, "make test", io.Discard); err != nil || c.Tested || !strings.Contains(c.Failed, "make test") {
		t.Fatalf("a failing explicit suite must block the pass: %+v %v", c, err)
	}
	g.wantNoRecord()
	if lint, err := CheckWorktree(t.Context(), env, g.clone, "make lint-go", io.Discard); err != nil || !lint.Tested {
		t.Fatalf("declared lint: %+v %v", lint, err)
	}
	c, err := CheckWorktree(t.Context(), env, g.clone, "make test", io.Discard)
	if err != nil || !c.Tested || c.Base != base || !strings.Contains(c.Checks, "make test") {
		t.Fatalf("checks after rebase: %+v %v", c, err)
	}
	if again, err := CheckWorktree(t.Context(), env, g.clone, "make test", io.Discard); err != nil || !again.Tested {
		t.Fatalf("repeat checks: %+v %v", again, err)
	}
	land, err := LandWorktree(t.Context(), env, g.clone, "", LandApproval{Sha: c.Head}, io.Discard)
	if err != nil || !land.Tested {
		t.Fatalf("land: %+v %v", land, err)
	}
	want := "preflight\nlint-go\ntest\ntest\npreflight\n" // each passed once on this commit and base; the land reads its range again
	if got, err := os.ReadFile(log); err != nil || string(got) != want {
		t.Fatalf("ran %q, want %q (%v)", got, want, err)
	}
}

// Where every declared check may fail, nothing says that the tests passed.
func TestLandWorktreeWantsTestsBesideAnOptionalCheck(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, "checks:\n  - {name: slow, run: 'true', required: false}\n")
	approved := g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
	land := func(test string) (LandCheck, error) {
		return LandWorktree(t.Context(), g.env(), g.clone, test, LandApproval{Sha: approved}, io.Discard)
	}
	if c, err := land(""); !errors.Is(err, ErrTestsNotRun) || c.Tested {
		t.Fatalf("with no tests: %+v %v", c, err)
	}
	if c, err := land("test -f ours.txt"); err != nil || !c.Tested || c.Checks != "run now: true, test -f ours.txt passed" {
		t.Fatalf("with its tests: %+v %v", c, err)
	}
}

// tallyGates declares one required check that notes each run in the checkout's git folder and fails
// where BROKEN is committed.
const tallyGates = "checks:\n  - {name: test, run: 'echo ran >> \"$(git rev-parse --git-dir)/tally\"; test ! -e BROKEN'}\n"

// tally is how often tallyGates' check ran in the run's clone.
func (g *landRig) tally() int {
	g.t.Helper()
	b, err := os.ReadFile(filepath.Join(g.clone, ".git", "tally"))
	if err != nil && !os.IsNotExist(err) {
		g.t.Fatal(err)
	}
	return strings.Count(string(b), "ran\n")
}

// An approval is not a test run: the approved commit on a base that has not moved is not tested until
// a pass is recorded for it, and land says so rather than start a suite nobody asked for there.
func TestLandWorktreeDoesNotTakeAnApprovalForAPass(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, tallyGates)
	approved := g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
	c, err := g.worktree(approved)
	if c.Tested {
		t.Errorf("tested with no recorded pass: %q", c.Checks)
	}
	if !errors.Is(err, ErrTestsNotRun) || !strings.Contains(err.Error(), "no pass") || !strings.Contains(err.Error(), "intelligence workflow checks") {
		t.Errorf("land says %v, want that no pass is recorded and how to get one", err)
	}
	if n := g.tally(); n != 0 {
		t.Errorf("land ran the checks %d times on the approved commit, want 0", n)
	}
}

// checks runs the repository's checks in the run's clone as `intelligence workflow checks` does.
func (g *landRig) checks(ctx context.Context, test string) (LandCheck, error) {
	g.t.Helper()
	return CheckWorktree(ctx, g.env(), g.clone, test, io.Discard)
}

// wantNoRecord says no pass is recorded in the run's clone.
func (g *landRig) wantNoRecord() {
	g.t.Helper()
	if b, err := os.ReadFile(filepath.Join(g.clone, ".git", "intelligence-land-checks")); !os.IsNotExist(err) {
		g.t.Errorf("a pass is recorded: %q %v", b, err)
	}
}

// A suite that passed before the sign-off is the land's: neither checks nor land runs it again.
func TestLandWorktreeTakesARecordedPass(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, tallyGates)
	approved := g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
	c, err := g.checks(t.Context(), "")
	if err != nil || !c.Tested || c.Head != approved || c.Base != g.remoteMain() || !strings.HasPrefix(c.Checks, "run now: ") {
		t.Fatalf("checks: %+v %v", c, err)
	}
	if c, err = g.checks(t.Context(), ""); err != nil || !c.Tested || !strings.HasPrefix(c.Checks, "a recorded pass") {
		t.Fatalf("checks again: %+v %v", c, err)
	}
	if c, err = g.worktree(approved); err != nil || !c.Tested || !strings.HasPrefix(c.Checks, "a recorded pass") {
		t.Fatalf("land: %+v %v", c, err)
	}
	wantVerdict(t, c, LandRuleLand)
	if n := g.tally(); n != 1 {
		t.Errorf("the checks ran %d times, want 1", n)
	}
}

// A pass counts for its commit, on its base, with its commands, and for nothing else.
func TestLandWorktreeTakesNoOtherPass(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		change func(g *landRig) // after the pass, before the land
		runs   bool             // land runs the checks itself, on the rebased commit
	}{
		"another commit": {change: func(g *landRig) { g.commit(g.clone, "more", map[string]string{"more.txt": "more\n"}) }},
		"other commands": {change: func(g *landRig) {
			p := filepath.Join(g.clone, ".git", "intelligence-land-checks")
			b, err := os.ReadFile(p)
			if err == nil {
				err = os.WriteFile(p, append(b, ", true"...), 0o600)
			}
			if err != nil {
				g.t.Fatal(err)
			}
		}},
		"a base that moved": {change: func(g *landRig) { g.moveMain("main", map[string]string{"theirs.txt": "theirs\n"}) }, runs: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, tallyGates)
			g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
			if c, err := g.checks(t.Context(), ""); err != nil || !c.Tested {
				t.Fatalf("checks: %+v %v", c, err)
			}
			tt.change(g)
			c, err := g.worktree(gitT(t, g.clone, "rev-parse", "HEAD"))
			if tt.runs {
				if err != nil || !c.Tested || !strings.HasPrefix(c.Checks, "run now: ") || g.tally() != 2 {
					t.Fatalf("land did not run the checks again (%d runs): %+v %v", g.tally(), c, err)
				}
				return
			}
			if !errors.Is(err, ErrTestsNotRun) || c.Tested || g.tally() != 1 {
				t.Fatalf("land took the pass, or ran the checks (%d runs): %+v %v", g.tally(), c, err)
			}
		})
	}
}

// Checks that fail, are stopped, run out of time or run while the checkout changes record no pass.
func TestCheckWorktreeRecordsOnlyAWholePass(t *testing.T) {
	t.Parallel()
	const first = "checks:\n  - {name: first, run: 'true'}\n"
	for name, tt := range map[string]struct {
		gates string
		stop  bool
		want  string // in what it says
	}{
		"fails after one passed": {gates: first + "  - {name: second, run: 'echo app is broken; exit 1', heavy: true}\n", want: "app is broken"},
		"runs out of time":       {gates: first + "  - {name: second, run: 'sleep 30', timeout: 100ms, heavy: true}\n", want: GateTimeout},
		"is stopped":             {gates: first + "  - {name: second, run: 'touch \"$(git rev-parse --git-dir)/started\"; sleep 30', heavy: true}\n", stop: true, want: context.Canceled.Error()},
		"a commit meanwhile":     {gates: first + "  - {name: second, run: 'git commit -q --allow-empty -m meanwhile'}\n", want: "the checkout changed"},
		"an edit meanwhile":      {gates: first + "  - {name: second, run: 'echo more >> README.md'}\n", want: "README.md"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, tt.gates)
			g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.stop {
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(filepath.Join(g.clone, ".git", "started")); err == nil {
							cancel()
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}
			env := append(g.env(), "GIT_AUTHOR_NAME=Run", "GIT_AUTHOR_EMAIL=run@example.com")
			c, err := CheckWorktree(ctx, env, g.clone, "", io.Discard)
			says := c.Failed
			if err != nil {
				says = err.Error()
			}
			if c.Tested || !strings.Contains(says, tt.want) {
				t.Errorf("checks: %+v %v, want %q", c, err, tt.want)
			}
			g.wantNoRecord()
		})
	}
}

// After one check failed, only that one runs again on the same files: each pass is kept by itself. On other
// files, or after a run whose checkout changed, all of them run.
func TestCheckWorktreeRunsOnlyWhatDidNotPass(t *testing.T) {
	t.Parallel()
	const tally = `echo %s >> "$(git rev-parse --git-dir)/ran"`
	run := func(name, then string) string { return fmt.Sprintf(tally, name) + then }
	const broken = ` && test ! -e "$(git rev-parse --git-dir)/broken"`
	gates := "checks:\n" +
		"  - {name: lint, run: '" + run("lint", "") + "'}\n" +
		"  - {name: extra, run: '" + run("extra", "; exit 1") + "', required: false}\n" +
		"  - {name: suite, run: '" + run("suite", broken) + "', heavy: true}\n"
	g := newLandRig(t, gates)
	approved := g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
	mark := filepath.Join(g.clone, ".git", "broken")
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(passes bool, wantRan string) LandCheck {
		t.Helper()
		_ = os.Remove(filepath.Join(g.clone, ".git", "ran"))
		c, err := CheckWorktree(t.Context(), g.env(), g.clone, "", io.Discard)
		if err != nil || c.Tested != passes {
			t.Fatalf("checks: %+v %v", c, err)
		}
		b, _ := os.ReadFile(filepath.Join(g.clone, ".git", "ran"))
		if got := strings.Join(strings.Fields(string(b)), " "); got != wantRan {
			t.Fatalf("ran %q, want %q", got, wantRan)
		}
		return c
	}
	check(false, "lint extra suite")
	g.wantNoRecord()
	check(false, "extra suite") // the pass stands while the other still fails
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	if c := check(true, "extra suite"); !strings.Contains(c.Checks, "not run again") || !strings.Contains(c.Checks, "run now: ") {
		t.Errorf("it says %q", c.Checks)
	}
	if c := check(true, ""); !strings.HasPrefix(c.Checks, "a recorded pass") {
		t.Errorf("with every pass recorded it says %q", c.Checks)
	}
	if c, err := g.worktree(approved); err != nil || !c.Tested {
		t.Fatalf("land does not take the pass: %+v %v", c, err)
	}
	g.commit(g.clone, "more", map[string]string{"ours.txt": "more\n"})
	check(true, "lint extra suite")
}

// A land's own run that fails records nothing either, and is a reason to go back to the sign-off.
func TestLandWorktreeRecordsNoFailedRun(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, tallyGates)
	approved := g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
	g.moveMain("main", map[string]string{"BROKEN": "yes\n"})
	c, err := g.worktree(approved)
	if err != nil || c.Tested {
		t.Fatalf("land: %+v %v", c, err)
	}
	wantVerdict(t, c, LandRuleSignoff, "the checks failed on the rebased commit")
	g.wantNoRecord()
}

// A land that waited for a repeated review does not run the checks twice.
func TestLandWorktreeChecksOnceAroundAReview(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, tallyGates)
	g.moveMain("files", map[string]string{"app.txt": manyLines(nil)})
	gitT(t, g.clone, "pull", "-q", "--rebase", "origin", "main")
	approved := g.commit(g.clone, "ours", map[string]string{"app.txt": manyLines(map[int]string{3: "ours"})})
	g.moveMain("main", map[string]string{"app.txt": manyLines(map[int]string{30: "main"})})
	c, err := g.worktree(approved)
	if err != nil || !c.Tested || !strings.HasPrefix(c.Checks, "run now: ") {
		t.Fatalf("land: %+v %v", c, err)
	}
	wantVerdict(t, c, LandRuleReview, "app.txt")
	c, err = LandWorktree(t.Context(), g.env(), g.clone, "", LandApproval{Sha: approved, Reviewed: c.Head}, io.Discard)
	if err != nil || !c.Tested || !strings.HasPrefix(c.Checks, "a recorded pass") {
		t.Fatalf("land after the review: %+v %v", c, err)
	}
	wantVerdict(t, c, LandRuleLand)
	if n := g.tally(); n != 1 {
		t.Errorf("the checks ran %d times, want 1", n)
	}
}

// A repository that declares no checks is as it was: a test command must be named, land runs it on the
// approved commit too, and a pass of it stands when none is named again.
func TestLandWorktreeWithNoDeclaredChecks(t *testing.T) {
	t.Parallel()
	const test = `echo ran >> "$(git rev-parse --git-dir)/tally"`
	for _, before := range []bool{false, true} {
		t.Run(map[bool]string{false: "land runs it", true: "run before the sign-off"}[before], func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, "")
			approved := g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
			land := func(test string) (LandCheck, error) {
				return LandWorktree(t.Context(), g.env(), g.clone, test, LandApproval{Sha: approved}, io.Discard)
			}
			for _, run := range []func() (LandCheck, error){func() (LandCheck, error) { return land("") }, func() (LandCheck, error) { return g.checks(t.Context(), "") }} {
				if c, err := run(); !errors.Is(err, ErrTestsNotRun) || !strings.Contains(err.Error(), "--test") || c.Tested {
					t.Fatalf("with no test command: %+v %v", c, err)
				}
			}
			run := land
			if before {
				run = func(test string) (LandCheck, error) { return g.checks(t.Context(), test) }
			}
			if c, err := run(test); err != nil || !c.Tested || !strings.HasPrefix(c.Checks, "run now: ") {
				t.Fatalf("with a test command: %+v %v", c, err)
			}
			if c, err := land(""); err != nil || !c.Tested || !strings.HasPrefix(c.Checks, "a recorded pass") || g.tally() != 1 {
				t.Fatalf("land after a pass (%d runs): %+v %v", g.tally(), c, err)
			}
		})
	}
}
