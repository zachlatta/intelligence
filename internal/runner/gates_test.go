package runner

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// .intelligence/gates.yaml declares a repository's mechanical checks: block or flow mappings in a
// list under checks, with a name and a command each, optional timeout, heavy and required.
func TestParseGates(t *testing.T) {
	t.Parallel()
	src := `# The checks a V2 run's gates run at HEAD.
checks:
  - name: test
    run: make test   # the whole suite
    timeout: 45m
    heavy: true
  - {name: preflight, run: "make preflight"}
  - name: lint
    run: 'echo ''lint'' # not a comment'
    required: false
`
	got, err := ParseGates([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := []GateCheck{
		{Name: "test", Run: "make test", Timeout: 45 * time.Minute, Heavy: true, Required: true},
		{Name: "preflight", Run: "make preflight", Timeout: DefaultGateTimeout, Required: true},
		{Name: "lint", Run: "echo 'lint' # not a comment", Timeout: DefaultGateTimeout, Required: false},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("check %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// A list at the top level is the checks.
	top, err := ParseGates([]byte("- {name: test, run: go test ./...}\n"))
	if err != nil || len(top) != 1 || top[0].Run != "go test ./..." {
		t.Fatalf("top-level list: %+v %v", top, err)
	}
}

func TestParseGatesRefusesWhatItCannotRun(t *testing.T) {
	t.Parallel()
	for name, src := range map[string]string{
		"empty":           "",
		"no checks":       "checks:\n",
		"unknown key":     "checks:\n  - name: t\n    run: x\n    tiemout: 5m\n",
		"unknown top key": "gates:\n  - name: t\n    run: x\n",
		"no run":          "checks:\n  - name: t\n",
		"no name":         "checks:\n  - run: x\n",
		"bad name":        "checks:\n  - name: 'two words'\n    run: x\n",
		"duplicate":       "checks:\n  - {name: t, run: x}\n  - {name: t, run: y}\n",
		"bad timeout":     "checks:\n  - {name: t, run: x, timeout: soon}\n",
		"long timeout":    "checks:\n  - {name: t, run: x, timeout: 5h}\n",
		"bad bool":        "checks:\n  - {name: t, run: x, heavy: maybe}\n",
		"unclosed flow":   "checks:\n  - {name: t, run: x\n",
		"unclosed quote":  "checks:\n  - {name: t, run: \"x}\n",
		"tab indent":      "checks:\n\t- {name: t, run: x}\n",
		"nested":          "checks:\n  - name: t\n    run:\n      - x\n",
	} {
		if _, err := ParseGates([]byte(src)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	var many strings.Builder
	many.WriteString("checks:\n")
	for i := range MaxGateChecks + 1 {
		many.WriteString("  - {name: c" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ", run: x}\n")
	}
	if _, err := ParseGates([]byte(many.String())); err == nil {
		t.Errorf("%d checks accepted", MaxGateChecks+1)
	}
}

// gateRepo is a checkout with one commit; files are written and committed in it.
func gateRepo(t *testing.T, files map[string]string) (dir, head string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "app")
	gitT(t, filepath.Dir(dir), "init", "-q", "-b", "main", dir)
	for name, body := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-q", "-m", "first")
	return dir, gitT(t, dir, "rev-parse", "HEAD")
}

func gateEnv(t *testing.T) []string {
	return append(os.Environ(), "HOME="+t.TempDir(), "GIT_CONFIG_NOSYSTEM=1")
}

// The checks run on a clean checkout of the commit, never the agent's working tree: an
// uncommitted fix does not make a failing check pass, and an uncommitted break does not fail one.
func TestRunGatesChecksTheCommitNotTheWorkingTree(t *testing.T) {
	t.Parallel()
	dir, head := gateRepo(t, map[string]string{
		".intelligence/gates.yaml": "checks:\n  - {name: built, run: test -f built.txt}\n  - {name: clean, run: '! test -f broken.txt'}\n",
	})
	// Uncommitted: built.txt would pass the first check, broken.txt fail the second.
	_ = os.WriteFile(filepath.Join(dir, "built.txt"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "broken.txt"), []byte("x"), 0o644)
	res, err := RunGates(t.Context(), gateEnv(t), dir, head, filepath.Join(t.TempDir(), "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Head != head || res.Source != GatesFile || len(res.Checks) != 2 {
		t.Fatalf("result %+v", res)
	}
	if c := res.Checks[0]; c.Name != "built" || c.Result != GateFail || c.ExitCode == 0 {
		t.Errorf("built = %+v: an uncommitted file passed it", c)
	}
	// The first required check failed: the rest do not run.
	if c := res.Checks[1]; c.Name != "clean" || c.Result != GateSkipped {
		t.Errorf("clean = %+v", c)
	}
	if res.Passed() {
		t.Error("a failing result passed")
	}
	// Its scratch checkout is gone, and the agent's checkout is as it was.
	if out := gitT(t, dir, "worktree", "list"); strings.Count(out, "\n") != 0 {
		t.Errorf("worktrees left: %s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "broken.txt")); err != nil {
		t.Error("the agent's uncommitted file went")
	}

	gitT(t, dir, "add", "built.txt")
	gitT(t, dir, "commit", "-q", "-m", "built")
	head2 := gitT(t, dir, "rev-parse", "HEAD")
	res, err = RunGates(t.Context(), gateEnv(t), dir, head2, filepath.Join(t.TempDir(), "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Passed() || res.Checks[0].Result != GatePass || res.Checks[1].Result != GatePass || res.Checks[0].DurationMS < 0 {
		t.Fatalf("at the fixed commit: %+v", res)
	}
}

// A gate that runs again at the same commit runs only what did not pass there before, and a public check,
// which reads the range to be pushed. A check whose command changed is another check.
func TestGateRunsAgainOnlyWhatDidNotPass(t *testing.T) {
	t.Parallel()
	ran := filepath.Join(t.TempDir(), "ran")
	say := func(name, then string) string { return "echo " + name + " >> " + ran + then }
	dir, head := gateRepo(t, map[string]string{
		".intelligence/gates.yaml": "checks:\n" +
			"  - {name: public, run: '" + say("public", "") + "', public: true}\n" +
			"  - {name: lint, run: '" + say("lint", "") + "'}\n" +
			"  - {name: suite, run: '" + say("suite", "") + "', heavy: true}\n",
	})
	env := gateEnv(t)
	res, err := runGates(t.Context(), env, env, dir, head, filepath.Join(t.TempDir(), "scratch"),
		[]string{say("public", ""), say("lint", ""), say("suite", "; exit 0")})
	if err != nil || !res.Passed() || len(res.Checks) != 3 {
		t.Fatalf("gate = %+v %v", res, err)
	}
	if b, _ := os.ReadFile(ran); string(b) != "public\nsuite\n" {
		t.Errorf("ran %q, want the public check and the suite", b)
	}
	if c := res.Checks[1]; c.Name != "lint" || c.Result != GatePass || !strings.Contains(c.Output, "did not run again") {
		t.Errorf("lint = %+v", c)
	}
	if got := gatePassed(func(string) string { return `["a b","c"]` }); len(got) != 2 || got[0] != "a b" {
		t.Errorf("read %q", got)
	}
	if got := gatePassed(func(string) string { return "not a list" }); got != nil {
		t.Errorf("read %q from what is no list", got)
	}
}

// Heavy checks run after the others, so a quick failure comes back first; an optional check's
// failure does not fail the result, and a check over its timeout is stopped.
func TestRunGatesOrderOptionalAndTimeout(t *testing.T) {
	t.Parallel()
	dir, head := gateRepo(t, map[string]string{
		".intelligence/gates.yaml": "checks:\n" +
			"  - {name: slow, run: 'echo slow', heavy: true}\n" +
			"  - {name: style, run: 'echo nit; exit 3', required: false}\n" +
			"  - {name: quick, run: 'echo quick'}\n",
	})
	res, err := RunGates(t.Context(), gateEnv(t), dir, head, filepath.Join(t.TempDir(), "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range res.Checks {
		names = append(names, c.Name+":"+c.Result)
	}
	if got := strings.Join(names, ","); got != "style:fail,quick:pass,slow:pass" || !res.Passed() {
		t.Fatalf("checks %s passed %v", got, res.Passed())
	}
	if !strings.Contains(res.Checks[0].Output, "nit") || res.Checks[0].ExitCode != 3 {
		t.Errorf("style = %+v", res.Checks[0])
	}

	dir, head = gateRepo(t, map[string]string{".intelligence/gates.yaml": "checks:\n  - {name: hang, run: 'sleep 30', timeout: 1s}\n"})
	start := time.Now()
	res, err = RunGates(t.Context(), gateEnv(t), dir, head, filepath.Join(t.TempDir(), "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Checks[0].Result != GateTimeout || res.Passed() || time.Since(start) > 20*time.Second {
		t.Fatalf("hang = %+v after %s", res.Checks[0], time.Since(start))
	}
}

// With no gates.yaml, a repository whose AGENTS.md runs `make test` gets that one check; one with
// neither has no checks, which pass. A commit that is not there is an error.
func TestRunGatesFallback(t *testing.T) {
	t.Parallel()
	dir, head := gateRepo(t, map[string]string{"AGENTS.md": "Run `make test` before every commit.\n",
		"Makefile": "test:\n\t@echo ran the tests\n"})
	res, err := RunGates(t.Context(), gateEnv(t), dir, head, filepath.Join(t.TempDir(), "scratch"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != "AGENTS.md" || len(res.Checks) != 1 || res.Checks[0].Name != "test" || res.Checks[0].Run != "make test" {
		t.Fatalf("fallback %+v", res)
	}

	dir, head = gateRepo(t, map[string]string{"README.md": "hi\n"})
	res, err = RunGates(t.Context(), gateEnv(t), dir, head, filepath.Join(t.TempDir(), "scratch"))
	if err != nil || res.Source != GatesNone || len(res.Checks) != 0 || !res.Passed() {
		t.Fatalf("no checks: %+v %v", res, err)
	}

	if _, err := RunGates(t.Context(), gateEnv(t), dir, strings.Repeat("0", 40), filepath.Join(t.TempDir(), "scratch")); err == nil {
		t.Fatal("a missing commit ran")
	}
	if _, err := RunGates(t.Context(), gateEnv(t), dir, "HEAD", filepath.Join(t.TempDir(), "scratch")); err == nil {
		t.Fatal("a ref, not a commit's id, ran")
	}
}

// `intelligence runner head` prints the checkout's HEAD, and `runner gate` writes its result.
func TestMainHeadAndGate(t *testing.T) {
	t.Parallel()
	c := testConfig(t, "https://github.com/acme/app")
	dir := filepath.Join(c.Work, "app")
	if err := os.MkdirAll(c.Work, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, c.Work, "init", "-q", "-b", "main", dir)
	_ = os.MkdirAll(filepath.Join(dir, ".intelligence"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".intelligence", "gates.yaml"), []byte("checks:\n  - {name: ok, run: 'true'}\n"), 0o644)
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-q", "-m", "first")
	head := gitT(t, dir, "rev-parse", "HEAD")
	env := map[string]string{EnvRunID: c.RunID, EnvRepo: c.Repo, EnvBranch: c.Branch, EnvIO: c.IO, EnvWork: c.Work}
	getenv := func(k string) string { return env[k] }

	var out, errb strings.Builder
	if code := Main(t.Context(), []string{"head"}, getenv, &out, &errb); code != 0 || strings.TrimSpace(out.String()) != head {
		t.Fatalf("head: %d %q %q", code, out.String(), errb.String())
	}
	out.Reset()
	gateOut := filepath.Join(c.IO, "gate")
	if code := Main(t.Context(), []string{"gate", "--sha", head, "--out", gateOut}, getenv, &out, &errb); code != 0 {
		t.Fatalf("gate: %d %q", code, errb.String())
	}
	res, err := ReadGateResult(gateOut)
	if err != nil || res.Head != head || !res.Passed() || len(res.Checks) != 1 {
		t.Fatalf("gate result %+v %v", res, err)
	}
	if code := Main(t.Context(), []string{"gate", "--sha", "main", "--out", gateOut}, getenv, &out, &errb); code != 2 {
		t.Fatalf("gate of a ref: %d", code)
	}
}

// This repository's own gates.yaml parses: a V2 run on it would fail its gate otherwise.
func TestThisRepositorysGatesParse(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile(filepath.Join("..", "..", GatesFile))
	if err != nil {
		t.Fatal(err)
	}
	checks, err := ParseGates(src)
	want := []GateCheck{
		{Name: "preflight", Run: "scripts/preflight -fetch=false", Timeout: 10 * time.Minute, Required: true, Public: true},
		{Name: "lint-go", Run: "make lint-go", Timeout: DefaultGateTimeout, Required: true, Heavy: true},
	}
	if err != nil || len(checks) != len(want) {
		t.Fatalf("%+v %v", checks, err)
	}
	for i, c := range checks {
		if c != want[i] {
			t.Fatalf("check %d: %+v, want %+v", i, c, want[i])
		}
	}
	// Every land is verified against the Intelligence server itself (README, Deploy verification
	// (V2)): its own health through the run's agent socket, reported and never reverted. The image
	// build runs no tests, so it and its rollout fit in the default time.
	cfg, err := ParseGatesConfig(src)
	if cfg.RebaseRecheck != RecheckAlways {
		t.Fatalf("a changed tree must run lint again, got rebase_recheck %q", cfg.RebaseRecheck)
	}
	if err != nil || cfg.Deploy == nil {
		t.Fatalf("deploy %+v %v", cfg.Deploy, err)
	}
	if d := *cfg.Deploy; d != (DeployConfig{VersionURL: SelfDeployURL, Timeout: SelfDeployTimeout, OnFailure: DeployReport}) {
		t.Fatalf("deploy %+v", d)
	}
	if len(cfg.smokeChecks()) != 0 {
		t.Fatalf("smoke checks %+v", cfg.smokeChecks())
	}
}

// The workflow docs' example of the file is one that a repository can copy.
func TestTheReadmesGatesParse(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile(filepath.Join("..", "..", "docs", "workflows.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, example, _ := strings.Cut(string(src), "- **Declaring checks.**")
	_, example, _ = strings.Cut(example, "```yaml\n")
	example, _, ok := strings.Cut(example, "```")
	checks, err := ParseGates([]byte(strings.ReplaceAll("\n"+example, "\n  ", "\n")))
	if !ok || err != nil || len(checks) != 2 || !checks[0].Public || !checks[1].Heavy {
		t.Errorf("%+v %v:\n%s", checks, err, example)
	}
}

// rebaseRepo is a repository whose main (also refs/remotes/origin/main) holds files, for RebaseOf.
type rebaseRepo struct {
	t    *testing.T
	dir  string
	base string
	env  []string
}

const originMain = "refs/remotes/origin/main"

func newRebaseRepo(t *testing.T, files map[string]string) *rebaseRepo {
	t.Helper()
	dir, base := gateRepo(t, files)
	gitT(t, dir, "update-ref", originMain, base)
	return &rebaseRepo{t: t, dir: dir, base: base, env: gateEnv(t)}
}

// commitOn commits files (path to content, applied with edit) on a detached HEAD at parent.
func (g *rebaseRepo) commitOn(parent, msg string, edit func(name, body string) string, names ...string) string {
	g.t.Helper()
	gitT(g.t, g.dir, "switch", "-q", "--detach", parent)
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(g.dir, name))
		if err != nil && !os.IsNotExist(err) {
			g.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(g.dir, name), []byte(edit(name, string(b))), 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
	gitT(g.t, g.dir, "add", ".")
	gitT(g.t, g.dir, "commit", "-q", "-m", msg)
	return gitT(g.t, g.dir, "rev-parse", "HEAD")
}

// moveMain moves origin/main to sha, as a fetch after another land would.
func (g *rebaseRepo) moveMain(sha string) { gitT(g.t, g.dir, "update-ref", originMain, sha) }

// rebase is sha rebased on origin/main, as an agent's `git rebase origin/main` makes it.
func (g *rebaseRepo) rebase(sha string) string {
	g.t.Helper()
	gitT(g.t, g.dir, "switch", "-q", "--detach", sha)
	gitT(g.t, g.dir, "rebase", "-q", originMain)
	return gitT(g.t, g.dir, "rev-parse", "HEAD")
}

// covers says head is an ordinary rebase of reviewed (RebaseOf lists it).
func (g *rebaseRepo) covers(head, reviewed string) bool {
	g.t.Helper()
	got := RebaseOf(g.t.Context(), g.env, g.dir, head, originMain, []string{reviewed})
	return len(got) == 1 && got[0] == reviewed
}

func replaceIn(old, new string) func(string, string) string {
	return func(_, body string) string { return strings.Replace(body, old, new, 1) }
}

// A commit is an ordinary rebase of a reviewed one only when git proves it: the reviewed commit
// replayed on the commit's own base (a descendant of the one it was reviewed on) merges cleanly
// to exactly the commit's whole tree. Rewording it, or rebasing it on a main that moved, even
// beside the change, is one; any edit is not, nor moving a line past code that did not change, nor
// a commit on an older base.
func TestRebaseOfNeedsTheWholeTree(t *testing.T) {
	t.Parallel()
	var lines string
	for i := 1; i <= 20; i++ {
		lines += strconv.Itoa(i) + "\n"
	}
	g := newRebaseRepo(t, map[string]string{"a.txt": lines, "f.go": "func f(x *T) {\n\tprepare()\n\tuse(x)\n\tdone()\n}\n"})
	reviewed := g.commitOn(g.base, "the change", func(name, body string) string {
		if name == "guide.md" {
			return "# Guide\n"
		}
		return strings.Replace(body, "3\n", "three\n", 1)
	}, "a.txt", "guide.md")

	if g.covers(reviewed, reviewed) {
		t.Fatal("RebaseOf lists the commit itself: the server compares that")
	}
	gitT(t, g.dir, "switch", "-q", "--detach", reviewed)
	gitT(t, g.dir, "commit", "-q", "--amend", "-m", "the change, reworded")
	if reworded := gitT(t, g.dir, "rev-parse", "HEAD"); !g.covers(reworded, reviewed) {
		t.Fatal("a reworded commit is not covered")
	}
	if edited := g.commitOn(reviewed, "late", replaceIn("# Guide\n", "# Guide\n\nA late edit.\n"), "guide.md"); g.covers(edited, reviewed) {
		t.Fatal("an edit on top of the reviewed commit is covered")
	}

	// main moves twice: elsewhere, then right beside the change (lines 1 and 5).
	far := g.commitOn(g.base, "main far", replaceIn("14\n15\n", "14\nfifteen\n"), "a.txt")
	g.moveMain(far)
	rebased := g.rebase(reviewed)
	if !g.covers(rebased, reviewed) {
		t.Fatal("an ordinary rebase on a main that moved elsewhere is not covered")
	}
	near := g.commitOn(far, "main near", func(_, body string) string {
		return strings.Replace(strings.Replace(body, "1\n2\n", "one\n2\n", 1), "4\n5\n", "4\nfive\n", 1)
	}, "a.txt")
	g.moveMain(near)
	if again := g.rebase(rebased); !g.covers(again, reviewed) || !g.covers(again, rebased) {
		t.Fatal("a clean rebase on a main that edited lines beside the change is not covered")
	}
	if edited := g.commitOn(g.rebase(reviewed), "late", replaceIn("three\n", "THREE\n"), "a.txt"); g.covers(edited, reviewed) {
		t.Fatal("an edit made with a rebase is covered")
	}
	// A commit on an older base than the reviewed one's is not its rebase.
	if g.covers(reviewed, rebased) {
		t.Fatal("the reviewed commit, on the older base, counts as a rebase of its rebase")
	}

	// The change adds a guard after use(x); an edit moves it before use(x): the same added lines.
	guard := "\tif x == nil {\n\t\treturn\n\t}\n"
	after := g.commitOn(g.base, "guard", replaceIn("\tuse(x)\n", "\tuse(x)\n"+guard), "f.go")
	before := g.commitOn(g.base, "guard moved", replaceIn("\tuse(x)\n", guard+"\tuse(x)\n"), "f.go")
	if g.covers(before, after) {
		t.Fatal("moving the added guard past use(x) is covered")
	}
	if got := RebaseOf(t.Context(), g.env, g.dir, rebased, originMain, []string{"main", reviewed, strings.Repeat("0", 40), after}); len(got) != 1 || got[0] != reviewed {
		t.Fatalf("RebaseOf of a list: %v, want only %s", got, short(reviewed))
	}
}

// Two functions with the same body and the same lines around it, named apart outside any diff's
// context: editing one is not editing the other, on the same base or across a rebase, though a
// diff with its context lines reads the same for both.
func TestRebaseOfTellsRepeatedBlocksApart(t *testing.T) {
	t.Parallel()
	block := func(name string) string {
		return "// " + name + " is kept in step with its twin.\n//\n//\n//\n//\nfunc " + name + "() {\n" +
			"\tstep1()\n\tstep2()\n\tstep3()\n\tstep4()\n\tcheck()\n\tstep5()\n\tstep6()\n\tstep7()\n\tstep8()\n}\n\n\n\n\n"
	}
	src := block("first") + block("second")
	g := newRebaseRepo(t, map[string]string{"twins.go": src})
	edit := func(name string) func(string, string) string {
		return func(_, body string) string {
			i := strings.Index(body, "func "+name+"()")
			j := i + strings.Index(body[i:], "\tcheck()\n")
			return body[:j] + "\tverify()\n" + body[j+len("\tcheck()\n"):]
		}
	}
	first := g.commitOn(g.base, "replace the first check", edit("first"), "twins.go")
	second := g.commitOn(g.base, "replace the second check", edit("second"), "twins.go")
	d1 := gitT(t, g.dir, "diff", "-U3", g.base, first)
	d2 := gitT(t, g.dir, "diff", "-U3", g.base, second)
	strip := func(d string) string {
		var keep []string
		for _, l := range strings.Split(d, "\n") {
			if !strings.HasPrefix(l, "@@") && !strings.HasPrefix(l, "index ") {
				keep = append(keep, l)
			}
		}
		return strings.Join(keep, "\n")
	}
	if strip(d1) != strip(d2) {
		t.Fatalf("the fixture's two edits read differently in a context diff:\n%s\n---\n%s", d1, d2)
	}
	if g.covers(second, first) || g.covers(first, second) {
		t.Fatal("editing one twin is covered by a review of editing the other, on the same base")
	}
	main := g.commitOn(g.base, "main moved", func(_, body string) string { return body + "// more\n" }, "twins.go")
	g.moveMain(main)
	if g.covers(g.rebase(second), first) {
		t.Fatal("editing the other twin, rebased, is covered by a review of editing the first")
	}
	if !g.covers(g.rebase(first), first) {
		t.Fatal("the reviewed edit, rebased, is not covered")
	}
}

// SelfDeployTimeout is this repository's own deploy_timeout (.intelligence/gates.yaml).
const SelfDeployTimeout = 30 * time.Minute
