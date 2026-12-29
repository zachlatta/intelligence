package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// earlyFailure is a suite that fails early and then prints 200 green lines, as a run of many packages
// does when the red one finishes first.
const earlyFailure = "echo '--- FAIL: TestWidget (0.00s)'\n" +
	"echo '    widget_test.go:12: got 1, want 2'\n" +
	"echo 'FAIL\texample.com/app/widget\t0.012s'\n" +
	"i=0\nwhile [ $i -lt 200 ]; do echo \"ok  \texample.com/app/pkg$i\t0.01s\"; i=$((i+1)); done\n" +
	"exit 1\n"

// suiteGates declares one check that runs suite.sh.
const suiteGates = "checks:\n  - {name: test, run: 'sh suite.sh'}\n"

var logPathRE = regexp.MustCompile(`(?m)whole output is in (\S+\.log)$`)

// logPath is the log file a check's progress names, "" when it names none.
func logPath(progress string) string {
	if m := logPathRE.FindStringSubmatch(progress); m != nil {
		return m[1]
	}
	return ""
}

// checkLogsIn is the folder of check logs in the checkout at dir.
func checkLogsIn(t *testing.T, dir string) string {
	t.Helper()
	return filepath.Join(gitT(t, dir, "rev-parse", "--absolute-git-dir"), "intelligence-check-logs")
}

// logFiles are the check logs in the checkout at dir, oldest first.
func logFiles(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(checkLogsIn(t, dir), "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// checkSuite runs `intelligence workflow checks` in a new run's clone whose suite.sh is suite, and
// returns what it found and what it said.
func checkSuite(t *testing.T, suite string) (*landRig, LandCheck, string) {
	t.Helper()
	g := newLandRig(t, suiteGates)
	g.commit(g.clone, "suite", map[string]string{"suite.sh": suite})
	var progress bytes.Buffer
	c, err := CheckWorktree(t.Context(), g.env(), g.clone, "", &progress)
	if err != nil || c.Tested {
		t.Fatalf("checks: %+v %v\n%s", c, err, progress.String())
	}
	return g, c, progress.String()
}

// wantLog says the log a check's progress names is the checkout's own, readable only by its owner,
// and has every line of the check's output in it.
func wantLog(t *testing.T, g *landRig, progress string, has ...string) string {
	t.Helper()
	p := logPath(progress)
	if p == "" {
		t.Fatalf("the progress names no log:\n%s", progress)
	}
	if filepath.Dir(p) != checkLogsIn(t, g.clone) {
		t.Errorf("the log %s is not in the checkout's git folder", p)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("the log's mode is %v, want 0600", fi.Mode().Perm())
	}
	if di, err := os.Stat(filepath.Dir(p)); err != nil || di.Mode().Perm() != 0o700 {
		t.Errorf("the log folder's mode: %v %v, want 0700", di, err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range has {
		if !strings.Contains(string(b), s) {
			t.Errorf("the log does not have %q:\n%s", s, b)
		}
	}
	return string(b)
}

// A check that fails early and then prints a long green tail names its failure, and the file that
// keeps its whole output.
func TestCheckWorktreeNamesAnEarlyFailure(t *testing.T) {
	t.Parallel()
	g, c, progress := checkSuite(t, earlyFailure)
	for _, want := range []string{"test (sh suite.sh): fail", "--- FAIL: TestWidget", "widget_test.go:12: got 1, want 2", "FAIL\texample.com/app/widget"} {
		if !strings.Contains(c.Failed, want) {
			t.Errorf("the failure does not say %q:\n%s", want, c.Failed)
		}
	}
	if len(c.Failed) > maxGateOutput {
		t.Errorf("the failure is %d bytes, more than %d", len(c.Failed), maxGateOutput)
	}
	log := wantLog(t, g, progress, "ok  \texample.com/app/pkg199\t0.01s\n")
	if !strings.HasPrefix(log, "--- FAIL: TestWidget") {
		t.Errorf("the log does not start with the output's start:\n%s", log)
	}
	if st := gitT(t, g.clone, "status", "--porcelain", "--ignored"); st != "" {
		t.Errorf("the log shows in git status: %s", st)
	}
}

// land says what checks says, and sends the server no more than before: the log stays where it is.
func TestLandWorktreeNamesAFailureAsChecksDoes(t *testing.T) {
	t.Parallel()
	_, checked, _ := checkSuite(t, earlyFailure)
	g := newLandRig(t, suiteGates)
	approved := g.commit(g.clone, "suite", map[string]string{"suite.sh": earlyFailure})
	g.moveMain("main", map[string]string{"theirs.txt": "theirs\n"})
	var progress bytes.Buffer
	c, err := LandWorktree(t.Context(), g.env(), g.clone, "", LandApproval{Sha: approved}, &progress)
	if err != nil || c.Tested {
		t.Fatalf("land: %+v %v", c, err)
	}
	if c.Failed != checked.Failed {
		t.Errorf("land says\n%s\nwhere checks says\n%s", c.Failed, checked.Failed)
	}
	wantVerdict(t, c, LandRuleSignoff, "--- FAIL: TestWidget", "FAIL\texample.com/app/widget")
	wantLog(t, g, progress.String(), "--- FAIL: TestWidget")
	p := logPath(progress.String())
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > maxGateOutput+1024 {
		t.Errorf("the land check the server gets is %d bytes", len(b))
	}
	if strings.Contains(string(b), filepath.Base(p)) || strings.Contains(string(b), checkLogFolder) || strings.Contains(string(b), "pkg199") {
		t.Errorf("the server gets the log or its place: %s", b)
	}
}

// A token is redacted in the log and in what the check says, also when it comes in two writes.
func TestCheckLogRedactsASplitToken(t *testing.T) {
	t.Parallel()
	// Repeated letters, so a scan for secrets does not take the made-up token for a real one.
	first, second := strings.Repeat("ab", 5), strings.Repeat("cd", 8)
	secret := first + second
	g, c, progress := checkSuite(t, "printf 'panic: key irt_"+first+"'\nsleep 0.2\nprintf '"+second+" was refused\\n'\nexit 1\n")
	log := wantLog(t, g, progress, "panic: key irt_… was refused")
	if strings.Contains(log, secret) || strings.Contains(c.Failed, secret) || strings.Contains(progress, secret) {
		t.Errorf("the token is not redacted:\nlog: %s\nfailed: %s", log, c.Failed)
	}
	if !strings.Contains(c.Failed, "panic: key irt_… was refused") {
		t.Errorf("the failure: %s", c.Failed)
	}
}

// The lines that name a failure are found wherever they are, and the last lines stand in for them
// when there are none.
func TestCheckLogNamesTheFailingLines(t *testing.T) {
	t.Parallel()
	green := "i=0\nwhile [ $i -lt 200 ]; do echo \"ok  \texample.com/app/pkg$i\t0.01s\"; i=$((i+1)); done\n"
	for name, tt := range map[string]struct {
		suite     string
		want, not []string
	}{
		"a panic": {suite: "echo 'panic: runtime error: index out of range [3] with length 3'\necho ''\necho 'goroutine 7 [running]:'\n" + green + "exit 2\n",
			want: []string{"panic: runtime error: index out of range", "goroutine 7 [running]:"}, not: []string{"pkg199"}},
		"a data race": {suite: "echo '=================='\necho 'WARNING: DATA RACE'\necho 'Write at 0x00c000 by goroutine 8:'\n" + green + "echo 'FAIL\texample.com/app/cache\t1.2s'\nexit 1\n",
			want: []string{"WARNING: DATA RACE", "Write at 0x00c000 by goroutine 8:", "FAIL\texample.com/app/cache"}},
		"a build error": {suite: "echo '# example.com/app/widget'\necho 'widget/widget.go:3:2: undefined: frob'\n" + green + "echo 'FAIL\texample.com/app/widget [build failed]'\nexit 1\n",
			want: []string{"# example.com/app/widget", "widget/widget.go:3:2: undefined: frob", "FAIL\texample.com/app/widget [build failed]"}},
		"files gofmt wants": {suite: "echo 'internal/a/a.go'\necho 'internal/b/b b.go'\necho 'gofmt needed'\necho 'make[1]: *** [Makefile:83: fmt-vet] Error 1'\n" + green + "echo 'make: *** [Makefile:44: test] Error 2'\nexit 2\n",
			want: []string{"internal/a/a.go\ninternal/b/b b.go\ngofmt needed", "make[1]: *** [Makefile:83: fmt-vet] Error 1", "make: *** [Makefile:44: test] Error 2"}, not: []string{"pkg0\t"}},
		"only make's error": {suite: "echo '(fail) the widget renders'\necho '1 fail'\necho 'make[1]: *** [Makefile:90: test-web] Error 1'\n" + green + "echo 'make: *** [Makefile:44: test] Error 2'\nexit 2\n",
			want: []string{"(fail) the widget renders\n1 fail\nmake[1]: *** [Makefile:90: test-web] Error 1\nmake: *** [Makefile:44: test] Error 2"}, not: []string{"pkg199"}},
		"a build error with no place": {suite: "echo '# example.com/app/widget'\necho 'link: duplicated definition of symbol frob'\n" + green + "echo 'FAIL\texample.com/app/widget [build failed]'\nexit 1\n",
			want: []string{"# example.com/app/widget\nlink: duplicated definition of symbol frob\nFAIL\texample.com/app/widget [build failed]"}},
		"a build error alone": {suite: "echo '# example.com/app/widget'\necho 'link: duplicated definition of symbol frob'\n" + green + "exit 1\n",
			want: []string{"# example.com/app/widget\nlink: duplicated definition of symbol frob"}, not: []string{"pkg199"}},
		"headings": {suite: "echo '# Lint'\necho '# Checking the app'\n" + green + "echo 'the app is broken'\nexit 1\n",
			want: []string{"pkg199", "the app is broken"}, not: []string{"# Lint", "# Checking"}},
		"no such line": {suite: "echo 'starting'\n" + green + "echo 'the app is broken'\nexit 1\n",
			want: []string{"pkg199", "the app is broken"}, not: []string{"starting"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, c, progress := checkSuite(t, tt.suite)
			for _, s := range tt.want {
				if !strings.Contains(c.Failed, s) {
					t.Errorf("the failure does not say %q:\n%s", s, c.Failed)
				}
			}
			for _, s := range tt.not {
				if strings.Contains(c.Failed, s) {
					t.Errorf("the failure says %q:\n%s", s, c.Failed)
				}
			}
			if n := strings.Count(c.Failed, "\n"); n > 22 {
				t.Errorf("the failure has %d lines:\n%s", n, c.Failed)
			}
			wantLog(t, g, progress, "pkg0\t", "pkg199\t")
		})
	}
}

// A check that runs out of time, or is stopped, names its log and what it said before.
func TestCheckLogNamesAStoppedCheck(t *testing.T) {
	t.Parallel()
	t.Run("out of time", func(t *testing.T) {
		t.Parallel()
		g := newLandRig(t, "checks:\n  - {name: test, run: 'sh suite.sh', timeout: 300ms}\n")
		g.commit(g.clone, "suite", map[string]string{"suite.sh": "echo '--- FAIL: TestSlow (0.00s)'\necho 'ok  \texample.com/app/fast\t0.01s'\nsleep 30\n"})
		var progress bytes.Buffer
		c, err := CheckWorktree(t.Context(), g.env(), g.clone, "", &progress)
		if err != nil || c.Tested {
			t.Fatalf("checks: %+v %v", c, err)
		}
		for _, s := range []string{"test (sh suite.sh): " + GateTimeout, "--- FAIL: TestSlow", "[stopped after its timeout"} {
			if !strings.Contains(c.Failed, s) {
				t.Errorf("the failure does not say %q:\n%s", s, c.Failed)
			}
		}
		wantLog(t, g, progress.String(), "--- FAIL: TestSlow", "[stopped after its timeout")
	})
	t.Run("stopped", func(t *testing.T) {
		t.Parallel()
		g := newLandRig(t, suiteGates)
		g.commit(g.clone, "suite", map[string]string{"suite.sh": "echo '--- FAIL: TestSlow (0.00s)'\ntouch \"$(git rev-parse --git-dir)/started\"\nsleep 30\n"})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(filepath.Join(g.clone, ".git", "started")); err == nil {
					time.Sleep(50 * time.Millisecond)
					cancel()
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		var progress bytes.Buffer
		c, err := CheckWorktree(ctx, g.env(), g.clone, "", &progress)
		if c.Tested || err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
			t.Fatalf("checks: %+v %v", c, err)
		}
		if !strings.Contains(progress.String(), "--- FAIL: TestSlow") {
			t.Errorf("the progress does not say what the check said:\n%s", progress.String())
		}
		wantLog(t, g, progress.String(), "--- FAIL: TestSlow")
		g.wantNoRecord()
	})
}

// Checks run one after the other keep a log each, and only the last few are kept.
func TestCheckLogsOneAfterTheOther(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, "checks:\n  - {name: first, run: 'echo first said this'}\n  - {name: second, run: 'echo second said this; exit 1', heavy: true}\n")
	g.commit(g.clone, "ours", map[string]string{"ours.txt": "ours\n"})
	dir := checkLogsIn(t, g.clone)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		name := fmt.Sprintf("2000010%dT000000.000000000Z-old%02d.log", i/10+1, i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not a log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var said []string
	for range 2 {
		var progress bytes.Buffer
		c, err := CheckWorktree(t.Context(), g.env(), g.clone, "", &progress)
		if err != nil || c.Tested || !strings.HasPrefix(c.Failed, "second (") {
			t.Fatalf("checks: %+v %v", c, err)
		}
		if strings.Count(progress.String(), "whole output is in") != 1 {
			t.Errorf("want only the failed check's log named:\n%s", progress.String())
		}
		said = append(said, wantLog(t, g, progress.String(), "second said this"))
	}
	logs := logFiles(t, g.clone)
	if len(logs) != 10 {
		t.Fatalf("%d logs are kept, want 10: %v", len(logs), logs)
	}
	var news []string
	for _, p := range logs {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != "old\n" {
			news = append(news, string(b))
		}
	}
	if want := []string{"first said this\n", "second said this\n", "second said this\n"}; /* the first passed: not run again */ strings.Join(news, "|") != strings.Join(want, "|") {
		t.Errorf("the new logs, oldest first: %q, want %q", news, want)
	}
	if strings.Join(said, "|") != "second said this\n|second said this\n" {
		t.Errorf("the named logs: %q", said)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); err != nil {
		t.Errorf("a file that is no log was removed: %v", err)
	}
}

// A log that cannot be written is said to be so, and the check's own result counts all the same.
func TestCheckLogCannotBeWritten(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		suite  string
		passes bool
	}{
		"a failing check": {suite: earlyFailure},
		"a passing check": {suite: "echo fine\n", passes: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, suiteGates)
			g.commit(g.clone, "suite", map[string]string{"suite.sh": tt.suite})
			// A file where the folder goes: no folder can be made there, whoever runs it.
			if err := os.WriteFile(checkLogsIn(t, g.clone), []byte("in the way\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var progress bytes.Buffer
			c, err := CheckWorktree(t.Context(), g.env(), g.clone, "", &progress)
			if err != nil || c.Tested != tt.passes {
				t.Fatalf("checks: %+v %v", c, err)
			}
			if !strings.Contains(progress.String(), "could not be kept in a file") || logPath(progress.String()) != "" {
				t.Errorf("the progress does not say the log could not be written:\n%s", progress.String())
			}
			if !tt.passes && (!strings.Contains(c.Failed, "--- FAIL: TestWidget") || !strings.Contains(c.Failed, "FAIL\texample.com/app/widget")) {
				t.Errorf("the failure is not named: %s", c.Failed)
			}
		})
	}
}

// A check that passes says what it said before, and nothing more.
func TestGreenCheckSaysWhatItDidBefore(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, suiteGates)
	head := g.commit(g.clone, "suite", map[string]string{"suite.sh": "echo fine\n"})
	var progress bytes.Buffer
	c, err := CheckWorktree(t.Context(), g.env(), g.clone, "", &progress)
	if err != nil || !c.Tested || c.Failed != "" || c.Checks != "run now: sh suite.sh passed" {
		t.Fatalf("checks: %+v %v", c, err)
	}
	if want := "Running the repository's checks (" + GatesFile + ") at " + short(head) + ": sh suite.sh\n"; progress.String() != want {
		t.Errorf("checks said %q, want %q", progress.String(), want)
	}
}

// The logs are in the checkout's git folder, a linked worktree's own included, where Git never
// shows, stages, commits or bundles them.
func TestCheckLogsStayOutOfGit(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, suiteGates)
	g.commit(g.clone, "suite", map[string]string{"suite.sh": earlyFailure})
	linked := filepath.Join(t.TempDir(), "linked")
	gitT(t, g.clone, "worktree", "add", "-q", "--detach", linked)
	for _, dir := range []string{g.clone, linked} {
		var progress bytes.Buffer
		if c, err := CheckWorktree(t.Context(), g.env(), dir, "", &progress); err != nil || c.Tested {
			t.Fatalf("checks in %s: %+v %v", dir, c, err)
		}
		p := logPath(progress.String())
		if p == "" || filepath.Dir(p) != checkLogsIn(t, dir) {
			t.Fatalf("the log in %s is at %q", dir, p)
		}
		gitT(t, dir, "add", "-A")
		if st := gitT(t, dir, "status", "--porcelain", "--ignored", "--untracked-files=all"); st != "" {
			t.Errorf("git shows the log in %s: %s", dir, st)
		}
	}
	if logs := logFiles(t, linked); len(logs) != 1 {
		t.Errorf("the linked worktree keeps %d logs, want its own one", len(logs))
	}
	bundle := filepath.Join(t.TempDir(), "all.bundle")
	gitT(t, g.clone, "bundle", "create", "-q", bundle, "--all")
	out := filepath.Join(t.TempDir(), "out")
	gitT(t, filepath.Dir(out), "clone", "-q", bundle, out)
	objects := gitT(t, out, "cat-file", "--batch-all-objects", "--batch-check")
	for _, line := range strings.Split(objects, "\n") {
		sha, _, _ := strings.Cut(line, " ")
		if body := gitT(t, out, "cat-file", "-p", sha); strings.Contains(body, "pkg199\t") || strings.Contains(body, "intelligence-check-logs") {
			t.Errorf("the bundle has the log in %s: %s", sha, body)
		}
	}
	err := filepath.WalkDir(out, func(p string, d os.DirEntry, err error) error {
		if err == nil && (strings.HasSuffix(p, ".log") || d.Name() == "intelligence-check-logs") {
			t.Errorf("the clone of the bundle has %s", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// An optional check that fails says what failed, and fails nothing.
func TestOptionalCheckNamesItsFailure(t *testing.T) {
	t.Parallel()
	g := newLandRig(t, "checks:\n  - {name: extra, run: 'sh suite.sh', required: false}\n  - {name: test, run: 'echo fine'}\n")
	g.commit(g.clone, "suite", map[string]string{"suite.sh": earlyFailure})
	var progress bytes.Buffer
	c, err := CheckWorktree(t.Context(), g.env(), g.clone, "", &progress)
	if err != nil || !c.Tested || c.Failed != "" {
		t.Fatalf("checks: %+v %v\n%s", c, err, progress.String())
	}
	for _, s := range []string{"extra (sh suite.sh), an optional check: fail", "--- FAIL: TestWidget", "FAIL\texample.com/app/widget"} {
		if n := strings.Count(progress.String(), s); n != 1 {
			t.Errorf("the progress says %q %d times, want once:\n%s", s, n, progress.String())
		}
	}
	if strings.Contains(progress.String(), "pkg199") {
		t.Errorf("the progress has the green lines:\n%s", progress.String())
	}
	wantLog(t, g, progress.String(), "pkg199\t")
}

// A --test command that sh cannot run, or that ends as one does, still decides nothing, and says the
// lines that name what went wrong.
func TestTestCommandNotFoundNamesItsFailure(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"126", "127"} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			g := newLandRig(t, "")
			g.commit(g.clone, "suite", map[string]string{"suite.sh": strings.Replace(earlyFailure, "exit 1", "exit "+code, 1)})
			var progress bytes.Buffer
			c, err := CheckWorktree(t.Context(), g.env(), g.clone, "sh suite.sh", &progress)
			if !errors.Is(err, ErrTestsNotRun) || c.Tested || c.Failed != "" {
				t.Fatalf("checks: %+v %v", c, err)
			}
			for _, s := range []string{"--test 'sh suite.sh' is not a command here", "--- FAIL: TestWidget", "FAIL\texample.com/app/widget"} {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("the error does not say %q: %v", s, err)
				}
			}
			if strings.Contains(err.Error(), "pkg199") {
				t.Errorf("the error has the green lines: %v", err)
			}
			wantLog(t, g, progress.String(), "pkg199\t")
			g.wantNoRecord()
		})
	}
}

// A browser subtest that fails prints its script's traceback, whose error is its last line. The
// summary names the subtest and that error, and the log has all of it, however much comes after.
func TestCheckLogNamesABrowserSubtest(t *testing.T) {
	t.Parallel()
	const (
		subtest = "    --- FAIL: TestBrowserMenu/opens_on_a_phone (3.10s)"
		failed  = "        menu_browser_test.go:70: menu browser check failed: exit status 1"
		reason  = "            playwright._impl._errors.TimeoutError: Locator.click: Timeout 3000ms exceeded."
		later   = 600
	)
	suite := `cat <<'EOF'
--- FAIL: TestBrowserMenu (4.20s)
` + subtest + `
` + failed + `
            Traceback (most recent call last):
              File "testdata/menu_browser.py", line 88, in <module>
                main()
              File "testdata/menu_browser.py", line 52, in main
                page.get_by_role("button", name="Menu").click()
` + reason + `
            Call log:
              - waiting for get_by_role("button", name="Menu")
FAIL
FAIL	example.com/app/web/browsertest	4.312s
EOF
i=0
while [ $i -lt ` + fmt.Sprint(later) + ` ]; do echo "ok  	example.com/app/pkg$i	0.01s"; i=$((i+1)); done
echo 'make: *** [Makefile:44: test] Error 1'
exit 2
`
	g, c, progress := checkSuite(t, suite)
	for _, s := range []string{"--- FAIL: TestBrowserMenu (4.20s)", subtest, failed, reason, "FAIL\texample.com/app/web/browsertest", "make: *** [Makefile:44: test] Error 1"} {
		if !strings.Contains(c.Failed, s) {
			t.Errorf("the failure does not say %q:\n%s", s, c.Failed)
		}
	}
	if strings.Contains(c.Failed, "example.com/app/pkg") || len(c.Failed) > maxGateOutput {
		t.Errorf("the failure is not short (%d bytes):\n%s", len(c.Failed), c.Failed)
	}
	// wantLog reads the file the progress names, and wants it private to its owner.
	log := wantLog(t, g, progress, subtest+"\n"+failed+"\n", reason+"\n", fmt.Sprintf("example.com/app/pkg%d\t", later-1))
	if _, after, _ := strings.Cut(log, reason); len(after) <= 16<<10 {
		t.Errorf("only %d bytes come after the error, too few to show it is not in the tail", len(after))
	}
}

// A Docker build puts its step, and mostly a time, before each line, and mixes the lines of its steps.
// The summary names what failed as if they were not there, and the log has the lines as they came.
func TestCheckLogReadsADockerBuild(t *testing.T) {
	t.Parallel()
	const out = `#11 [build 3/4] RUN fetch-parts
#11 100.9 fetching parts
#11 ...

#14 [test 2/4] RUN go test ./...
#14 101.2 ok  	example.com/house/attic	0.2s
#14 101.2 --- FAIL: TestLampTurnsOn (1.20s)
#11 101.3 parts 40%
#14 101.2     lamp_test.go:21: the lamp is off
#14 101.2
#11 101.4     parts 60%
#14 101.2         the switch is on
#14 101.2 FAIL
#14 101.2 FAIL	example.com/house/lamp	1.3s
#14 --- FAIL: TestDoorOpens (0.40s)
#14 ...

#11 [build 3/4] RUN fetch-parts
#11 102.0 parts 100%
#11 DONE 4.0s

#14 [test 2/4] RUN go test ./...
#14     door_test.go:9: the door is stuck
#14 102.4 FAIL	example.com/house/door	0.5s
#14 102.4 FAIL
#14 ERROR: process "/bin/sh -c go test ./..." did not complete successfully: exit code: 1
------
 > [test 2/4] RUN go test ./...:
102.4 FAIL
------
Dockerfile:8
--------------------
   7 |     COPY . .
   8 | >>> RUN go test ./...
   9 |     # nothing else
--------------------
ERROR: failed to build: failed to solve: exit code: 1
make: *** [Makefile:12: image] Error 1
`
	g, c, progress := checkSuite(t, "cat <<'EOF'\n"+out+"EOF\nexit 2\n")
	want := `test (sh suite.sh): fail

--- FAIL: TestLampTurnsOn (1.20s)
    lamp_test.go:21: the lamp is off
        the switch is on
FAIL	example.com/house/lamp	1.3s
--- FAIL: TestDoorOpens (0.40s)
    door_test.go:9: the door is stuck
FAIL	example.com/house/door	0.5s
make: *** [Makefile:12: image] Error 1`
	if c.Failed != want {
		t.Errorf("the failure is\n%s\nwant\n%s", c.Failed, want)
	}
	if log := wantLog(t, g, progress); log != out {
		t.Errorf("the log is not the output as it came:\n%s", log)
	}
}
