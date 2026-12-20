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
	if err != nil || len(checks) != 2 || checks[0].Name != "preflight" || checks[1].Run != "make test" || !checks[1].Heavy {
		t.Fatalf("%+v %v", checks, err)
	}
	// Any deploy verification it declares is report-only: Intelligence never reverts itself.
	cfg, err := ParseGatesConfig(src)
	if err != nil || (cfg.Deploy != nil && (cfg.Deploy.VersionURL != SelfDeployURL || cfg.Deploy.OnFailure != DeployReport)) {
		t.Fatalf("deploy %+v %v", cfg.Deploy, err)
	}
	// The configuration it is to declare once this binary is deployed (README, Deploy verification
	// (V2)): the runners of a deploy before it refuse SelfDeployURL, so it lands on its own.
	cfg, err = ParseGatesConfig(append([]byte("deploy_version_url: "+SelfDeployURL+"\ndeploy_timeout: 90m\ndeploy_on_failure: report\n"), src...))
	if err != nil || cfg.Deploy == nil || cfg.Deploy.VersionURL != SelfDeployURL || cfg.Deploy.Timeout != 90*time.Minute || len(cfg.Checks) != 2 {
		t.Fatalf("self deploy %+v %v", cfg.Deploy, err)
	}
}

// A commit's change is what it changes since it left the base branch (its merge base with it): an
// ordinary rebase on a base that moved elsewhere in the same file keeps it; an edit, however small,
// does not.
func TestChangeIDSurvivesARebaseNotAnEdit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := gateEnv(t)
	var lines string
	for i := 1; i <= 20; i++ {
		lines += strconv.Itoa(i) + "\n"
	}
	dir, base := gateRepo(t, map[string]string{"a.txt": lines})
	const ref = "refs/remotes/origin/main"
	gitT(t, dir, "update-ref", ref, base)
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(msg string) string {
		t.Helper()
		gitT(t, dir, "add", ".")
		gitT(t, dir, "commit", "-q", "-m", msg)
		return gitT(t, dir, "rev-parse", "HEAD")
	}
	id := func(sha string) string {
		t.Helper()
		c, err := ChangeID(ctx, env, dir, sha, ref)
		if err != nil || c == "" {
			t.Fatalf("change of %s: %q %v", short(sha), c, err)
		}
		return c
	}
	if empty := id(base); empty == "" {
		t.Fatal("no change has no id")
	}

	gitT(t, dir, "switch", "-q", "-c", "work")
	write("a.txt", strings.Replace(lines, "3\n", "three\n", 1))
	write("guide.md", "# Guide\n")
	built := commit("the change")
	want := id(built)
	if id(base) == want {
		t.Fatal("a change has the empty change's id")
	}

	// main moves: a line of the same file away from the change's, and a new file.
	gitT(t, dir, "switch", "-q", "--detach", base)
	write("a.txt", strings.Replace(lines, "14\n15\n", "14\nfifteen\n", 1))
	write("other.txt", "other\n")
	moved := commit("main moved")
	gitT(t, dir, "update-ref", ref, moved)
	gitT(t, dir, "switch", "-q", "work")
	if got := id(built); got != want {
		t.Fatalf("the unrebased commit's change moved with main: %s, want %s", got, want)
	}
	gitT(t, dir, "rebase", "-q", ref)
	rebased := gitT(t, dir, "rev-parse", "HEAD")
	if rebased == built {
		t.Fatal("the rebase made no new commit")
	}
	if got := id(rebased); got != want {
		t.Fatalf("an ordinary rebase changed the change: %s, want %s", got, want)
	}
	gitT(t, dir, "commit", "-q", "--amend", "-m", "the change, reworded")
	if got := id(gitT(t, dir, "rev-parse", "HEAD")); got != want {
		t.Fatalf("a reworded message changed the change: %s, want %s", got, want)
	}

	write("guide.md", "# Guide\n\nA late edit.\n")
	if got := id(commit("late")); got == want {
		t.Fatal("an edit kept the change's id")
	}
	gitT(t, dir, "reset", "-q", "--hard", rebased)
	write("guide.md", "# Guide \n") // whitespace counts too
	if got := id(commit("space")); got == want {
		t.Fatal("a whitespace edit kept the change's id")
	}

	// A base that edited a line within the change's context (two lines from it) is another change
	// in place: the rebase goes back for a fresh review rather than land code nobody read there.
	gitT(t, dir, "switch", "-q", "--detach", moved)
	write("a.txt", strings.Replace(strings.Replace(lines, "14\n15\n", "14\nfifteen\n", 1), "5\n", "five\n", 1))
	near := commit("main moved beside the change")
	gitT(t, dir, "update-ref", ref, near)
	gitT(t, dir, "switch", "-q", "--detach", rebased)
	gitT(t, dir, "rebase", "-q", ref)
	if got := id(gitT(t, dir, "rev-parse", "HEAD")); got == want {
		t.Fatal("a rebase on a base that edited the change's context kept the change's id")
	}
}

// Where a change's lines sit is part of it: moving a guard past the call it guards, or removing a
// different one of several identical lines, adds and removes the same lines but is another change.
// So is the same change rebased on a base that edited the lines right beside it: its context moved,
// and the run goes back for a fresh review rather than land code nobody read in place.
func TestChangeIDKeepsWhereTheLinesSit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := gateEnv(t)
	src := "func f(x *T) {\n\tprepare()\n\tuse(x)\n\tdone()\n}\n"
	dir, base := gateRepo(t, map[string]string{"f.go": src, "dup.txt": "a\nsame\nb\nsame\nc\n"})
	const ref = "refs/remotes/origin/main"
	gitT(t, dir, "update-ref", ref, base)
	change := func(files map[string]string) string {
		t.Helper()
		gitT(t, dir, "switch", "-q", "--detach", base)
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		gitT(t, dir, "commit", "-q", "-am", "change")
		c, err := ChangeID(ctx, env, dir, gitT(t, dir, "rev-parse", "HEAD"), ref)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// The change adds a guard after use(x); an edit moves it before use(x): the same added lines.
	guard := "\tif x == nil {\n\t\treturn\n\t}\n"
	after := change(map[string]string{"f.go": strings.Replace(src, "\tuse(x)\n", "\tuse(x)\n"+guard, 1)})
	before := change(map[string]string{"f.go": strings.Replace(src, "\tuse(x)\n", guard+"\tuse(x)\n", 1)})
	if after == before {
		t.Fatal("moving the added guard past use(x) kept the change's id")
	}
	if again := change(map[string]string{"f.go": strings.Replace(src, "\tuse(x)\n", "\tuse(x)\n"+guard, 1)}); again != after {
		t.Fatalf("the same change twice: %s, then %s", after, again)
	}
	if first, second := change(map[string]string{"dup.txt": "a\nb\nsame\nc\n"}), change(map[string]string{"dup.txt": "a\nsame\nb\nc\n"}); first == second {
		t.Fatal("removing a different one of two identical lines kept the change's id")
	}
}
