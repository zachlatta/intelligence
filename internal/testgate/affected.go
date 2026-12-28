package testgate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// PackageInfo holds the fields from `go list -json ./...` needed to compute reverse dependencies.
type PackageInfo struct {
	ImportPath   string
	Dir          string
	Imports      []string
	Deps         []string
	TestImports  []string
	XTestImports []string
	Module       *struct {
		Path string
		Dir  string
	}
}

// fullSuiteTrigger returns a reason if path changes build, module or schema inputs shared across
// the whole repository and therefore requires running ./... .
func fullSuiteTrigger(p string) string {
	switch p {
	case "go.mod", "go.sum", "tools/go.mod", "tools/go.sum", "Dockerfile", "Dockerfile.runner", "Makefile",
		".bun-version", "package.json", "bun.lock":
		return p + " changed"
	}
	for _, prefix := range []string{"internal/db/migrations/", "scripts/", ".intelligence/", ".github/"} {
		if strings.HasPrefix(p, prefix) {
			return "shared config/script changed (" + p + ")"
		}
	}
	return ""
}

// AffectedPackages maps changed repository-relative paths to the Go packages (as ./<rel> patterns)
// that contain them or depend on them directly or transitively (including test imports).
// It falls back to []string{"./..."} with full=true whenever a global build, dependency or schema
// file changed.
func AffectedPackages(changed []string, root, module string, pkgs []PackageInfo) (selected []string, full bool, reason string) {
	for _, p := range changed {
		if why := fullSuiteTrigger(p); why != "" {
			return []string{"./..."}, true, why
		}
	}

	dirToImport := make(map[string]string, len(pkgs))
	importToRel := make(map[string]string, len(pkgs))
	revDeps := make(map[string][]string, len(pkgs))
	cleanRoot := filepath.ToSlash(filepath.Clean(root))

	for _, pkg := range pkgs {
		rel := packageRel(cleanRoot, pkg.Dir, module, pkg.ImportPath)
		dirToImport[rel] = pkg.ImportPath
		importToRel[pkg.ImportPath] = rel

		seen := map[string]bool{}
		addDeps := func(deps []string) {
			for _, dep := range deps {
				if dep == pkg.ImportPath || seen[dep] {
					continue
				}
				if dep != module && !strings.HasPrefix(dep, module+"/") {
					continue
				}
				seen[dep] = true
				revDeps[dep] = append(revDeps[dep], pkg.ImportPath)
			}
		}
		addDeps(pkg.Imports)
		addDeps(pkg.Deps)
		addDeps(pkg.TestImports)
		addDeps(pkg.XTestImports)
	}

	direct := map[string]bool{}
	for _, p := range changed {
		cur := path.Dir(filepath.ToSlash(p))
		for {
			if imp, ok := dirToImport[cur]; ok {
				direct[imp] = true
				break
			}
			if cur == "." || cur == "/" || cur == "" {
				break
			}
			next := path.Dir(cur)
			if next == cur {
				break
			}
			cur = next
		}
	}
	if len(direct) == 0 {
		return nil, false, ""
	}

	visited := make(map[string]bool, len(direct))
	queue := make([]string, 0, len(direct))
	for imp := range direct {
		visited[imp] = true
		queue = append(queue, imp)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, dependent := range revDeps[cur] {
			if !visited[dependent] {
				visited[dependent] = true
				queue = append(queue, dependent)
			}
		}
	}

	selected = make([]string, 0, len(visited))
	for imp := range visited {
		rel := importToRel[imp]
		if rel == "." || rel == "" {
			selected = append(selected, ".")
		} else {
			selected = append(selected, "./"+rel)
		}
	}
	slices.Sort(selected)
	return selected, false, ""
}

func packageRel(cleanRoot, pkgDir, module, importPath string) string {
	if pkgDir != "" {
		cleanDir := filepath.ToSlash(filepath.Clean(pkgDir))
		if cleanDir == cleanRoot {
			return "."
		}
		if rest, ok := strings.CutPrefix(cleanDir, cleanRoot+"/"); ok {
			return rest
		}
	}
	if importPath == module {
		return "."
	}
	return strings.TrimPrefix(importPath, module+"/")
}

func (g gate) listPackages() (string, []PackageInfo, error) {
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = g.root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", nil, fmt.Errorf("go list -json ./...: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	var pkgs []PackageInfo
	var module string
	for {
		var p PackageInfo
		if err := dec.Decode(&p); err != nil {
			if err == io.EOF {
				break
			}
			return "", nil, fmt.Errorf("decode go list output: %w", err)
		}
		if module == "" && p.Module != nil {
			module = p.Module.Path
		}
		pkgs = append(pkgs, p)
	}
	if module == "" {
		return "", nil, fmt.Errorf("go list -json ./... returned no module path")
	}
	return module, pkgs, nil
}

func (g gate) selectAffected() ([]string, bool, string) {
	paths, err := g.changes()
	if err != nil {
		return []string{"./..."}, true, err.Error()
	}
	for _, p := range paths {
		if why := fullSuiteTrigger(p); why != "" {
			return []string{"./..."}, true, why
		}
	}
	module, pkgs, err := g.listPackages()
	if err != nil {
		return []string{"./..."}, true, err.Error()
	}
	rootAbs, err := filepath.Abs(g.root)
	if err != nil {
		rootAbs = g.root
	}
	return AffectedPackages(paths, rootAbs, module, pkgs)
}

// ListAffected returns the affected Go package patterns for the current checkout diff.
func ListAffected() ([]string, bool, string) {
	g := gate{root: ".", getenv: os.Getenv, out: os.Stdout, run: execute}
	return g.selectAffected()
}

// RunAffected runs go test only on packages affected by the current diff (plus reverse dependents),
// falling back to ./... when global build/dependency/migration files change or diff resolution fails.
func RunAffected(flags []string) error {
	g := gate{root: ".", getenv: os.Getenv, out: os.Stdout, run: execute,
		docker: func() bool { return exec.Command("docker", "info").Run() == nil }}
	return g.checkAffected(flags)
}

func (g gate) checkAffected(flags []string) error {
	pkgs, full, reason := g.selectAffected()
	if len(pkgs) == 0 {
		fmt.Fprintln(g.out, "No Go packages affected by these changes.")
		return nil
	}
	if full {
		fmt.Fprintf(g.out, "Affected-package selection falling back to ./... (%s).\n", reason)
	} else {
		fmt.Fprintf(g.out, "Running tests for %d affected Go package(s): %s\n", len(pkgs), strings.Join(pkgs, " "))
	}

	wrapper := "scripts/with-test-postgres"
	if g.getenv("TEST_DATABASE_URL") != "" {
		wrapper = "scripts/with-test-capacity"
	}
	args := []string{wrapper}
	if !full {
		args = append(args, "--package")
	}
	args = append(args, "go", "test")
	args = append(args, flags...)
	args = append(args, pkgs...)
	fmt.Fprintln(g.out, strings.Join(args, " "))
	return g.run(command{args: args})
}
