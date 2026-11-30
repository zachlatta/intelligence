//go:build lint

package preflight

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every shell script a Go test names uses only options BusyBox takes, except on lines marked
// gnu-only, so a GNU-only option fails make lint and CI on a GNU host too, not only the Docker
// image's test stage. It walks the files, not Git, since the image build has no .git.
func TestScriptsUnderTestUseNoGNUOnlyOptions(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repository root not found at %s: %v", root, err)
	}
	scripts := map[string]string{}
	var names []string
	tests := map[string]string{}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(strings.TrimPrefix(p, root+string(filepath.Separator)))
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", ".factory-scratch", "work", "scratch":
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.HasSuffix(rel, "_test.go") {
			tests[rel] = string(data)
		} else if isShellScript(rel, data) {
			scripts[rel] = string(data)
			names = append(names, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	under := scriptsUnderTest(names, tests)
	if len(under) == 0 {
		t.Fatal("no shell script is named by a test: the scan is broken")
	}
	for p, test := range under {
		for _, f := range scanScript(scripts[p]) {
			t.Errorf("%s:%d: `%s`: %s, and %s runs this script, which the Docker image's test stage runs on BusyBox. Fix: %s "+
				"If the line never runs under a test, end it with `# gnu-only: <where it runs>`.", p, f.line, f.what, f.why, test, f.fix)
		}
	}
}
