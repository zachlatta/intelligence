package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A commit, and a push into a bare repository, start maintenance unless the repositories were made
// from the template. Git's own trace says what each started.
func TestARepositoryFromTheTemplateStartsNoMaintenance(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	started := func(template string) int {
		t.Helper()
		root, trace := t.TempDir(), filepath.Join(t.TempDir(), "trace")
		git := func(env []string, args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = root
			cmd.Env = append(append(os.Environ(), "HOME="+root, "GIT_CONFIG_NOSYSTEM=1", "GIT_TRACE2_EVENT="+trace, "GIT_AUTHOR_NAME=a",
				"GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com"), env...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		var made []string
		if template != "" {
			made = []string{"GIT_TEMPLATE_DIR=" + template}
		}
		git(made, "init", "-q", "--bare", "-b", "main", "origin.git")
		git(made, "clone", "-q", "origin.git", "seed")
		git(nil, "-C", "seed", "commit", "-q", "--allow-empty", "-m", "first")
		git(nil, "-C", "seed", "push", "-q", "origin", "HEAD:main")
		b, err := os.ReadFile(trace)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for line := range strings.Lines(string(b)) {
			if strings.Contains(line, `"event":"child_start"`) && (strings.Contains(line, `"argv":["git","maintenance"`) || strings.Contains(line, `"argv":["git","gc"`)) {
				n++
			}
		}
		return n
	}
	if n := started(""); n != 2 {
		t.Errorf("without the template maintenance started %d times, want 2 (the commit, the push): this test shows nothing", n)
	}
	if n := started(Template(t)); n != 0 {
		t.Errorf("with the template maintenance started %d times, want 0", n)
	}
}
