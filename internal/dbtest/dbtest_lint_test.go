//go:build lint

package dbtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// databasePackages are the directories whose tests use dbtest, and of those, the ones whose
// TestMain clones a template.
func databasePackages(t *testing.T) (uses, clones map[string]bool) {
	t.Helper()
	root := filepath.Join("..", "..")
	uses, clones = map[string]bool{}, map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() && path != root {
			name := e.Name()
			if strings.HasPrefix(name, ".") || name == "node_modules" || name == "android" || name == "docs" || name == "scripts" || name == "testdata" {
				return filepath.SkipDir
			}
		}
		if e.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		dir := filepath.Dir(path)
		if dir == "." {
			return nil // this package
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(src), `"github.com/zachlatta/intelligence/internal/dbtest"`) {
			f, err := parser.ParseFile(fset, path, src, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, imp := range f.Imports {
				if imp.Path.Value == `"github.com/zachlatta/intelligence/internal/dbtest"` {
					uses[dir] = true
					break
				}
			}
		}
		if strings.Contains(string(src), "dbtest.RunWithTemplate(m)") {
			clones[dir] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(uses) == 0 {
		t.Fatal("found no package that uses dbtest: the walk is broken")
	}
	return uses, clones
}

// TestEveryDatabasePackageClonesATemplate: a package whose tests make databases migrates once, in
// TestMain, and clones that template for each test, instead of running every migration per test.
func TestEveryDatabasePackageClonesATemplate(t *testing.T) {
	t.Parallel()
	uses, clones := databasePackages(t)
	var missing []string
	for dir := range uses {
		if !clones[dir] {
			missing = append(missing, dir)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("these packages use dbtest without a TestMain that calls os.Exit(dbtest.RunWithTemplate(m)): %v", missing)
	}
}

// TestEveryDatabasePackageTestRunsInParallel: each test gets its own database, so the tests of a
// package that uses dbtest run side by side. A test that cannot says why in its doc comment, on a
// line starting "Not parallel:".
func TestEveryDatabasePackageTestRunsInParallel(t *testing.T) {
	t.Parallel()
	uses, _ := databasePackages(t)
	fset := token.NewFileSet()
	var serial []string
	for dir := range uses {
		files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range files {
			f, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") {
					continue
				}
				param := testingT(fn)
				if param == "" || callsParallel(fn, param) || notParallel(fn) {
					continue
				}
				serial = append(serial, fset.Position(fn.Pos()).String()+" "+fn.Name.Name)
			}
		}
	}
	sort.Strings(serial)
	if len(serial) > 0 {
		t.Errorf("%d tests do not start with t.Parallel():\n%s", len(serial), strings.Join(serial, "\n"))
	}
}
