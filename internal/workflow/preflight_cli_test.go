package workflow

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// preflightRepo is a git repository whose scripts/preflight prints output and exits with code.
func preflightRepo(t *testing.T, script string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if script != "" {
		os.MkdirAll(filepath.Join(dir, "scripts"), 0o755)
		os.WriteFile(filepath.Join(dir, "scripts", "preflight"), []byte(script), 0o755)
	}
	sub := filepath.Join(dir, "internal", "x")
	os.MkdirAll(sub, 0o755)
	return sub
}

func runCLIIn(t *testing.T, home, pwd string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb strings.Builder
	env := map[string]string{"HOME": home, "PWD": pwd}
	code := CLI(t.Context(), args, func(k string) string { return env[k] }, strings.NewReader(""), &out, &errb, http.DefaultClient)
	return code, out.String(), errb.String()
}

// next and skip carry the worktree's preflight result, so the server can keep a failing branch
// out of the run's first gate; other moves, and repositories with no scripts/preflight, do not.
func TestTheCLIRunsTheWorktreesPreflightOnNextAndSkip(t *testing.T) {
	t.Parallel()
	s, _, moves := fakeServer(t, 200)
	home := boxHome(t, s.URL)
	failing := preflightRepo(t, "#!/bin/sh\necho 'FAIL private: 1 problem'\nexit 1\n")
	passing := preflightRepo(t, "#!/bin/sh\necho 'ok   private'\n")
	none := preflightRepo(t, "")

	runCLIIn(t, home, failing, "next", "--run", "r1")
	runCLIIn(t, home, passing, "skip", "--run", "r1", "--why", "nothing to do")
	runCLIIn(t, home, none, "next", "--run", "r1")
	runCLIIn(t, home, failing, "status", "--run", "r1", "--now", "Building")
	got := *moves
	if len(got) != 4 {
		t.Fatalf("got %d moves", len(got))
	}
	if p := got[0].Preflight; p == nil || p.Passed || !strings.Contains(p.Output, "FAIL private") {
		t.Errorf("failing preflight = %+v", p)
	}
	if p := got[1].Preflight; p == nil || !p.Passed || !strings.Contains(p.Output, "ok   private") {
		t.Errorf("passing preflight = %+v", p)
	}
	if got[2].Preflight != nil || got[3].Preflight != nil {
		t.Errorf("preflight sent without a script or for status: %+v %+v", got[2].Preflight, got[3].Preflight)
	}
}

func TestRepoPreflightKeepsTheEndOfLongOutput(t *testing.T) {
	t.Parallel()
	dir := preflightRepo(t, "#!/bin/sh\ni=0\nwhile [ $i -lt 3000 ]; do echo \"line $i\"; i=$((i+1)); done\necho LAST\nexit 1\n")
	p := repoPreflight(t.Context(), dir)
	if p == nil || p.Passed || len(p.Output) > maxPreflightOutput+200 || !strings.HasSuffix(strings.TrimSpace(p.Output), "LAST") {
		t.Fatalf("preflight = passed %v, %d bytes, ends %q", p != nil && p.Passed, len(p.Output), p.Output[len(p.Output)-10:])
	}
}
