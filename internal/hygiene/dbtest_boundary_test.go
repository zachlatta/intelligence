package hygiene

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const dbtestImportPath = "github.com/zachlatta/intelligence/internal/dbtest"

// allowedDBTestPackages lists the DB-backed packages allowed to import internal/dbtest.
// Every other package is pure and must stay DB-free so `make test-unit` runs without Postgres.
// Remove an entry here as soon as a package no longer imports internal/dbtest.
var allowedDBTestPackages = map[string]bool{
	"deploy/proxy":               true,
	"internal/accounts":          true,
	"internal/audit":             true,
	"internal/bot":               true,
	"internal/cli":               true,
	"internal/db":                true,
	"internal/deploy":            true,
	"internal/devbox":            true,
	"internal/email":             true,
	"internal/fleet":             true,
	"internal/gateway":           true,
	"internal/gatewayauth":       true,
	"internal/gatewaybudget":     true,
	"internal/gatewayhealth":     true,
	"internal/hostwatch":         true,
	"internal/lead":              true,
	"internal/pdwtokens":         true,
	"internal/plans":             true,
	"internal/repolimit":         true,
	"internal/runcreds":          true,
	"internal/runtimeimage":      true,
	"internal/schedule":          true,
	"internal/scheduler":         true,
	"internal/secretbroker":      true,
	"internal/subbroker":         true,
	"internal/timing":            true,
	"internal/voicememo":         true,
	"internal/web":               true,
	"internal/web/botsweb":       true,
	"internal/web/browsertest":   true,
	"internal/web/hostsweb":      true,
	"internal/web/mcpweb":        true,
	"internal/web/v2web":         true,
	"internal/web/webtest":       true,
	"internal/web/webtest/app":   true,
	"internal/web/webtest/v2rig": true,
	"internal/web/workflowsweb":  true,
	"internal/webpush":           true,
	"internal/whatsnew":          true,
	"internal/workflow":          true,
}

func checkPurePackagesDoNotImportDBTest(root string, allowed map[string]bool) ([]string, error) {
	fset := token.NewFileSet()
	firstFile := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && path != root {
			name := d.Name()
			if strings.HasPrefix(name, ".") || name == "node_modules" || name == "android" ||
				name == "docs" || name == "scripts" || name == "testdata" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		relFile, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		relDir := filepath.ToSlash(filepath.Dir(relFile))
		if relDir == "internal/dbtest" {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return fmt.Errorf("parse %s: %w", relFile, err)
		}
		for _, imp := range f.Imports {
			unquoted, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if unquoted == dbtestImportPath {
				if _, seen := firstFile[relDir]; !seen {
					firstFile[relDir] = filepath.ToSlash(relFile)
				}
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var problems []string
	var dirs []string
	for dir := range firstFile {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		if !allowed[dir] {
			problems = append(problems, fmt.Sprintf("%s imports %s (%s); keep pure packages DB-free or add a genuinely DB-backed package to allowedDBTestPackages in internal/hygiene/dbtest_boundary_test.go", dir, dbtestImportPath, firstFile[dir]))
		}
	}

	var allowedDirs []string
	for dir := range allowed {
		allowedDirs = append(allowedDirs, dir)
	}
	sort.Strings(allowedDirs)
	for _, dir := range allowedDirs {
		if _, ok := firstFile[dir]; !ok {
			problems = append(problems, fmt.Sprintf("%s is in allowedDBTestPackages but does not import %s; remove the stale entry", dir, dbtestImportPath))
		}
	}
	return problems, nil
}

func TestCheckPurePackagesDoNotImportDBTest(t *testing.T) {
	t.Parallel()
	writeFile := func(t *testing.T, root, rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	root := t.TempDir()
	writeFile(t, root, "internal/dbtest/dbtest.go", "package dbtest\n")
	writeFile(t, root, "internal/dbtest/dbtest_test.go", "package dbtest_test\nimport _ \"github.com/zachlatta/intelligence/internal/dbtest\"\n")
	writeFile(t, root, "internal/allowed/a_test.go", "package allowed\nimport _ \"github.com/zachlatta/intelligence/internal/dbtest\"\n")
	writeFile(t, root, "internal/pure_ok/p.go", "package pure_ok\n// mentions \"github.com/zachlatta/intelligence/internal/dbtest\" in comment\nconst s = \"github.com/zachlatta/intelligence/internal/dbtest\"\n")
	writeFile(t, root, "internal/pure_bad_prod/p.go", "package pure_bad_prod\nimport _ \"github.com/zachlatta/intelligence/internal/dbtest\"\n")
	writeFile(t, root, "internal/pure_bad_test/p_test.go", "package pure_bad_test\nimport _ \"github.com/zachlatta/intelligence/internal/dbtest\"\n")
	writeFile(t, root, "testdata/ignored_test.go", "package ignored\nimport _ \"github.com/zachlatta/intelligence/internal/dbtest\"\n")

	allowed := map[string]bool{
		"internal/allowed": true,
		"internal/stale":   true,
	}
	problems, err := checkPurePackagesDoNotImportDBTest(root, allowed)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(problems, "\n")
	for _, want := range []string{"internal/pure_bad_prod", "internal/pure_bad_test", "internal/stale"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected finding mentioning %q, got:\n%s", want, joined)
		}
	}
	for _, unwanted := range []string{"internal/dbtest", "internal/allowed", "internal/pure_ok", "testdata"} {
		for _, p := range problems {
			if strings.HasPrefix(p, unwanted+" ") || strings.HasPrefix(p, unwanted+"/") {
				t.Errorf("unexpected finding for %q: %s", unwanted, p)
			}
		}
	}
	if len(problems) != 3 {
		t.Errorf("got %d findings, want 3:\n%s", len(problems), joined)
	}
}
