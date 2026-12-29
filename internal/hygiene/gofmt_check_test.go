package hygiene

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	formattedGo   = "package a\n\nfunc f() {}\n"
	unformattedGo = "package a\nfunc  f( ) {}\n"
)

// gofmtCheck runs scripts/gofmt-check in dir with bin, when set, first in PATH, and returns its
// output and whether it passed.
func gofmtCheck(t *testing.T, dir, bin string) (string, bool) {
	t.Helper()
	return repoScript(t, dir, bin, "sh", "scripts/gofmt-check")
}

// repoScript runs the repository's script with shell and args in dir, bin, when set, first in PATH,
// and returns its output and whether it passed.
func repoScript(t *testing.T, dir, bin, shell, script string, args ...string) (string, bool) {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	if gofmt, err := exec.LookPath("gofmt"); err == nil {
		path = filepath.Dir(gofmt) + string(os.PathListSeparator) + path
	} else if root, err := exec.CommandContext(t.Context(), "go", "env", "GOROOT").Output(); err == nil {
		path = filepath.Join(strings.TrimSpace(string(root)), "bin") + string(os.PathListSeparator) + path
	}
	if bin != "" {
		path = bin + string(os.PathListSeparator) + path
	}
	cmd := exec.CommandContext(t.Context(), shell, append([]string{filepath.Join(root, script)}, args...)...)
	cmd.Dir = dir
	// The telemetry child of "go env" can still be writing to HOME when TempDir cleans it up.
	cmd.Env = append(os.Environ(), "PATH="+path, "HOME="+t.TempDir(), "GIT_CONFIG_NOSYSTEM=1",
		"TEST_TELEMETRY_DIR="+os.DevNull, "CI=", "INTELLIGENCE_NO_SKIP=0")
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

// writeFiles writes files (path: content) under dir.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for p, body := range files {
		p = filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// checkout is a new repository with a formatted Go file committed, an ignored scratch folder and
// files written on top, uncommitted.
func checkout(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	writeFiles(t, dir, map[string]string{".gitignore": ".factory-scratch/\n", "app/app.go": formattedGo, "app/gone.go": formattedGo})
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "start")
	if err := os.Remove(filepath.Join(dir, "app", "gone.go")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, files)
	return dir
}

// The formatting check reads the Go files Git tracks or would add, so a leftover file in an ignored
// folder fails nothing, and every other unformatted file fails it.
func TestGofmtCheckReadsWhatGitWouldCommit(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		files map[string]string
		fails string // the file it names, "" when it passes
	}{
		"an ignored leftover":        {files: map[string]string{".factory-scratch/leftover.go": unformattedGo}},
		"a tracked file":             {files: map[string]string{"app/app.go": unformattedGo}, fails: "app/app.go"},
		"a new file":                 {files: map[string]string{"app/new/new.go": unformattedGo}, fails: "app/new/new.go"},
		"a name with a space":        {files: map[string]string{"app/my file.go": unformattedGo}, fails: "app/my file.go"},
		"a formatted name with one":  {files: map[string]string{"app/my file.go": formattedGo}},
		"a file at the top":          {files: map[string]string{"top.go": unformattedGo}, fails: "top.go"},
		"one Go cannot read":         {files: map[string]string{"app/broken.go": "package a\nfunc {\n"}, fails: "broken.go"},
		"a tracked file and a stray": {files: map[string]string{"app/app.go": unformattedGo, ".factory-scratch/x.go": unformattedGo}, fails: "app/app.go"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := checkout(t, tt.files)
			out, ok := gofmtCheck(t, dir, "")
			if tt.fails == "" {
				if !ok {
					t.Fatalf("the check failed:\n%s", out)
				}
				return
			}
			if ok || !strings.Contains(out, tt.fails) {
				t.Fatalf("the check passed or does not name %s:\n%s", tt.fails, out)
			}
			if strings.Contains(out, ".factory-scratch") {
				t.Errorf("the check names an ignored file:\n%s", out)
			}
			if name != "one Go cannot read" && !strings.HasSuffix(out, tt.fails+"\ngofmt needed\n") {
				t.Errorf("the check does not end with the files and gofmt needed:\n%s", out)
			}
		})
	}
}

// When git or gofmt fails, so does the check: it never passes on a list it could not make.
func TestGofmtCheckFailsWhenItsToolsDo(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"git", "gofmt"} {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			dir := checkout(t, nil)
			bin := t.TempDir()
			writeFiles(t, bin, map[string]string{tool: "#!/bin/sh\necho broken >&2\nexit 3\n"})
			if err := os.Chmod(filepath.Join(bin, tool), 0o755); err != nil {
				t.Fatal(err)
			}
			if out, ok := gofmtCheck(t, dir, bin); ok {
				t.Fatalf("the check passed with a broken %s:\n%s", tool, out)
			}
		})
	}
}

// Where the source has no .git, as in the Dockerfile's test stage, the check reads the whole folder.
func TestGofmtCheckWithoutGit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"app/app.go": formattedGo})
	if out, ok := gofmtCheck(t, dir, ""); !ok {
		t.Fatalf("formatted files failed:\n%s", out)
	}
	writeFiles(t, dir, map[string]string{"app/my file.go": unformattedGo})
	if out, ok := gofmtCheck(t, dir, ""); ok || !strings.Contains(out, "app/my file.go\ngofmt needed") {
		t.Fatalf("an unformatted file passed:\n%s", out)
	}
}

// oddNames are names Git takes and quotes when it lists them in lines.
var oddNames = []string{`app/a "quoted" name.go`, `app/back\slash.go`, "app/a\ttab.go", "app/new\nline.go", "app/caf\u00e9.go", "-dash.go"}

// The check reads a file whatever its name, tracked or new: formatted it passes, unformatted it fails.
func TestGofmtCheckReadsAnyName(t *testing.T) {
	t.Parallel()
	for _, name := range oddNames {
		for _, tracked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q tracked %v", name, tracked), func(t *testing.T) {
				t.Parallel()
				dir := checkout(t, map[string]string{name: formattedGo})
				if tracked {
					gitIn(t, dir, "add", "-A")
				}
				if out, ok := gofmtCheck(t, dir, ""); !ok {
					t.Fatalf("a formatted file failed:\n%s", out)
				}
				writeFiles(t, dir, map[string]string{name: unformattedGo})
				if out, ok := gofmtCheck(t, dir, ""); ok || out != name+"\ngofmt needed\n" {
					t.Fatalf("an unformatted file passed or is not named: %q", out)
				}
			})
		}
	}
}

// scripts/skip-unchanged runs its command again after a change to a file, whatever the file's name.
func TestSkipUnchangedSeesAnyName(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash here, and make test, its only caller, needs it")
	}
	run := func(t *testing.T, dir string) bool {
		t.Helper()
		out, ok := repoScript(t, dir, "", "bash", "scripts/skip-unchanged", "any", ":(glob)**/*.go", "--", "echo", "it ran")
		if !ok {
			t.Fatalf("skip-unchanged failed:\n%s", out)
		}
		return strings.Contains(out, "it ran")
	}
	for _, name := range append([]string{"app/plain.go"}, oddNames...) {
		for _, tracked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q tracked %v", name, tracked), func(t *testing.T) {
				t.Parallel()
				dir := checkout(t, map[string]string{name: formattedGo})
				if tracked {
					gitIn(t, dir, "add", "-A")
				}
				if !run(t, dir) {
					t.Fatal("the first run was skipped")
				}
				if name == "app/plain.go" && run(t, dir) {
					t.Error("nothing changed, and it ran again")
				}
				writeFiles(t, dir, map[string]string{name: unformattedGo})
				if !run(t, dir) {
					t.Error("the file changed, and it was skipped")
				}
			})
		}
	}
}
