package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// commit-check is what the host's commit hooks run in a public repository's workflow worktree: it
// refuses a message or staged line that names one of the account's recent runs (from the file the
// host client keeps, or the worktree's own run), a private repository or a host, says what to write
// instead, and leaves the repository's own rules (hygiene) to its own hooks.
func TestCommitCheckRefusesAccountStrings(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "intelligence")
	files := hostclient.PrivateFiles{Repos: filepath.Join(dir, hostclient.PrivateReposFileName),
		IDs: filepath.Join(dir, hostclient.RecentIDsFileName), Secrets: filepath.Join(dir, hostclient.SecretNamesFileName)}
	if err := hostclient.WritePrivate(files, &hostclient.FleetPrivate{Repos: []string{"example-org/example-private"},
		IDs:     []hostclient.RecentID{{Kind: "run", ID: "a1b2c3d4-e5f6-4a0b-8c9d-0e1f2a3b4c5d"}},
		Secrets: []string{"billing/API_KEY"}}); err != nil {
		t.Fatal(err)
	}
	if err := hostclient.WriteFleetHosts(filepath.Join(dir, hostclient.FleetHostsFileName), []string{"host-b", "quokka-dev"}); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	// the worktree's own run, newer than the ids the server last sent
	git("config", "intelligence.run", "d4e5f6a7-b8c9-4d0e-8f1a-2b3c4d5e6f7a")
	t.Chdir(repo)
	env := map[string]string{"HOME": home}
	check := func(kind, msg string) (int, string) {
		t.Helper()
		file := filepath.Join(t.TempDir(), "MSG")
		os.WriteFile(file, []byte(msg), 0o644)
		args := []string{kind}
		if kind == "commit-msg" {
			args = append(args, file)
		}
		var stderr bytes.Buffer
		code := runCommitCheck(context.Background(), args, func(k string) string { return env[k] },
			func() (string, error) { return "host-a", nil }, &stderr)
		return code, stderr.String()
	}
	for msg, want := range map[string]string{
		"Fix run a1b2c3d4\n":                 `write "a run"`,
		"Follow up on d4e5f6a7-b8c9\n":       `write "a run"`,
		"Port it from example-private\n":     `write "a private repo"`,
		"Deployed from host-b\n":             `write "a host"`,
		"From example-org/example-private\n": `write "a private repo"`,
		"Read billing/API_KEY\n":             `write "a secret"`,
		"Name it quokka-hash\n":              `write "a host"`,
	} {
		code, out := check("commit-msg", msg)
		if code != 1 || !strings.Contains(out, want) || !strings.Contains(out, "Public repo check") {
			t.Errorf("%q: exit %d, want 1 with %s:\n%s", msg, code, want, out)
		}
	}
	// git's merge subject naming a workflow branch (which holds its run's id) is git's, not the author's
	if code, out := check("commit-msg", "Merge remote-tracking branch 'origin/main' into wf-task-a1b2c3d4e5f6\n"); code != 0 {
		t.Errorf("a merge of main refused: exit %d\n%s", code, out)
	}
	// a private repository's bare name this public repository already holds is an ordinary word here
	os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Example private things\n\nSee example-private docs.\n"), 0o644)
	git("add", "README.md")
	git("-c", "user.name=someone", "-c", "user.email=someone@example.com", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "base")
	if code, out := check("commit-msg", "Reword the example-private docs\n"); code != 0 {
		t.Errorf("a published word refused: exit %d\n%s", code, out)
	}
	if code, _ := check("commit-msg", "Port example-org/example-private\n"); code != 1 {
		t.Errorf("owner/name not refused: exit %d", code)
	}
	if code, _ := check("commit-msg", "As in example-private 03 §3\n"); code != 1 {
		t.Errorf("a published name used as a reference not refused: exit %d", code)
	}
	// this repository's hygiene rules are its own hooks' to apply
	if code, out := check("commit-msg", "Write to someone"+"@example.org about it\n"); code != 0 {
		t.Errorf("a clean message refused: exit %d\n%s", code, out)
	}

	os.WriteFile(filepath.Join(repo, "x.go"), []byte("package x\n\n// Seen in run a1b2c3d4\n"), 0o644)
	git("add", "x.go")
	if code, out := check("pre-commit", ""); code != 1 || !strings.Contains(out, "x.go:3") {
		t.Errorf("pre-commit: exit %d, want 1 naming x.go:3:\n%s", code, out)
	}
	if code, _ := check("pre-push", ""); code != 2 {
		t.Errorf("an unknown hook: exit %d, want 2", code)
	}
}
