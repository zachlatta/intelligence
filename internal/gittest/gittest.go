// Package gittest helps tests that make git repositories.
package gittest

import (
	"os"
	"path/filepath"
	"testing"
)

// config is what every repository made from Template starts with.
const config = "[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n"

// Template makes a git template directory (GIT_TEMPLATE_DIR, or --template of git init and git
// clone) whose repositories never start maintenance by themselves. A commit, and a push in the
// repository that receives it, otherwise start it in the background, where it still makes and
// removes files such as objects/maintenance.lock after the command has ended, and a copy of the
// repository made meanwhile fails on a file that is gone. The setting is in the repository's own
// config, so it holds whoever commits there or pushes to it.
func Template(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{"hooks", "info"} { // as git's own template has them
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}
