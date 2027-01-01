package testgate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Keep ordinary imports separate from the dependencies of the compiled test
// binary. A test import affects the importing test, never its own importers.
type PackageInfo struct {
	ImportPath, Dir, ForTest                 string
	Imports, TestImports, XTestImports, Deps []string
	GoFiles, TestGoFiles, XTestGoFiles       []string
	Incomplete                               bool
	Error                                    *struct{}
	DepsErrors                               []struct{}
	Module                                   *struct{ Path string }
	database                                 bool
	readsAtInit                              bool
	readers                                  []string
}

func (p PackageInfo) rel(module string) string {
	if p.ImportPath == module {
		return "."
	}
	return strings.TrimPrefix(p.ImportPath, module+"/")
}

func packagePattern(dir string) string {
	if dir == "." {
		return "."
	}
	return "./" + dir
}

func fullSuiteTrigger(p string) string {
	switch p {
	case "go.mod", "go.sum", "go.work", "go.work.sum":
		return p + " controls Go dependency or toolchain resolution"
	case "Makefile":
		return p + " defines the test commands and compiler flags"
	case "scripts/with-test-capacity", "scripts/test-cpus":
		return p + " controls test isolation and parallelism"
	case "scripts/with-test-postgres":
		return p + " launches the test command and provisions its database"
	case "scripts/browser-tests-last":
		return p + " enumerates and schedules the Go suite"
	}
	return ""
}

type selection struct {
	whole   map[string]string // package pattern -> reason
	partial map[string][]string
	web     bool
	full    string
}

func (s selection) patterns() []string {
	if s.full != "" {
		return []string{"./..."}
	}
	return slices.Sorted(maps.Keys(s.whole))
}

func bunInput(p string) bool {
	switch p {
	case ".bun-version", "package.json", "bun.lock", "bunfig.toml",
		"tsconfig.json", "tsconfig.strict.json", "tsconfig.sw.json", "scripts/bun", "scripts/bun.sha256", "scripts/build-web.mjs", "scripts/typecheck.mjs":
		return true
	}
	return false
}

// External inputs with known consumers. The lint checks and source readers
// still run for every one of these paths.
func external(p string) (owners []string, known bool) {
	if bunInput(p) {
		return []string{"internal/web", "internal/web/browsertest", "internal/preflight", "internal/hygiene"}, true
	}
	switch p {
	case "Dockerfile.runner", ".dockerignore":
		return []string{"deploy/runtime", "internal/runtimeimage", "internal/runner"}, true
	case "Dockerfile", "scripts/base-images", ".github/workflows/ci.yml", ".github/workflows/base-image-drift.yml":
		return []string{"internal/hygiene", "internal/testshard", "internal/testcapacity"}, true
	case "scripts/lint-tool":
		return []string{"internal/hygiene", "internal/preflight", "internal/testcapacity"}, true
	case "scripts/gofmt-check", "scripts/skip-unchanged", "scripts/preflight",
		".githooks/pre-commit", ".githooks/commit-msg", "tools/go.mod", "tools/go.sum",
		".golangci.yml", ".gitleaks.toml", ".gitleaksignore", ".gitignore":
		return []string{"internal/hygiene", "internal/preflight"}, true
	case "AGENTS.md", "README.md", "LICENSE":
		return nil, true
	}
	switch {
	case strings.HasPrefix(p, "docs/") && strings.HasSuffix(p, ".md"):
		return nil, true
	case strings.HasPrefix(p, ".intelligence/"):
		return []string{"internal/runner", "internal/workflow", "internal/web"}, true
	case strings.HasPrefix(p, "android/"):
		return []string{"internal/web"}, true
	}
	return nil, false
}

func selectPackages(changed []string, module string, pkgs []PackageInfo) (selection, error) {
	s := selection{whole: map[string]string{}, partial: map[string][]string{}}
	if len(changed) == 0 || len(pkgs) == 0 {
		return s, errors.New("empty diff or package inventory; refusing an empty test run")
	}
	for _, p := range changed {
		if why := fullSuiteTrigger(p); why != "" {
			s.full = why
		}
		// Bun tests also read classic scripts and the review template.
		if strings.HasPrefix(p, "internal/web/ts/") || strings.HasPrefix(p, "internal/web/testdata/") ||
			(path.Dir(p) == "internal/web" && path.Ext(p) == ".js") || p == "internal/web/mcpapp/review.html" || bunInput(p) {
			s.web = true
		}
	}
	if s.full != "" {
		return s, nil
	}
	dirs := map[string]string{}
	for _, pkg := range pkgs {
		dirs[pkg.rel(module)] = pkg.ImportPath
	}
	changedCode := map[string]string{}
	local := map[string]string{}
	migration := false
	for _, p := range changed {
		if strings.HasPrefix(p, "internal/db/migrations/") && strings.HasSuffix(p, ".sql") {
			migration = true
			continue
		}
		if strings.HasPrefix(p, "deploy/runtime/") {
			local[dirs["internal/web"]] = p
			local[dirs["internal/runner"]] = p
		}
		if owners, known := external(p); known {
			for _, d := range owners {
				local[dirs[d]] = p
			}
			continue
		}
		dir := path.Dir(p)
		if !strings.HasSuffix(p, ".go") {
			for dirs[dir] == "" && dir != "." && dir != "/" {
				dir = path.Dir(dir)
			}
		}
		imp := dirs[dir]
		if imp == "" {
			return s, fmt.Errorf("cannot assign %q to a package (unknown input or deleted package)", p)
		}
		if strings.HasSuffix(p, "_test.go") {
			local[imp] = p
		} else {
			changedCode[imp] = p
		}
	}
	if p := local[""]; p != "" {
		return s, fmt.Errorf("missing consumer of %q in package inventory", p)
	}
	// Close production imports only. Tests and test-only helpers are leaves.
	for again := true; again; {
		again = false
		for _, pkg := range pkgs {
			if changedCode[pkg.ImportPath] != "" {
				continue
			}
			for _, dep := range pkg.Imports {
				if changedCode[dep] != "" {
					changedCode[pkg.ImportPath] = "imports " + dep
					again = true
					break
				}
			}
		}
	}
	for _, pkg := range pkgs {
		pattern := packagePattern(pkg.rel(module))
		if why := changedCode[pkg.ImportPath]; why != "" {
			s.whole[pattern] = why
		}
		if why := local[pkg.ImportPath]; why != "" {
			s.whole[pattern] = why
		}
		if pkg.Incomplete {
			s.whole[pattern] = "incomplete package or unreadable source"
		}
		// Running any selected test already executes init and TestMain.
		if pkg.readsAtInit && len(pkg.readers) == 0 {
			s.whole[pattern] = "possible repository read during test setup"
		}
		if s.whole[pattern] != "" {
			continue
		}
		for _, dep := range slices.Concat(pkg.TestImports, pkg.XTestImports) {
			if changedCode[dep] != "" {
				s.whole[pattern] = "tests import " + dep
				break
			}
		}
		if migration && pkg.database {
			s.whole[pattern] = "migration: database dependency or test environment"
		}
		if s.whole[pattern] != "" {
			continue
		}
		switch pattern {
		case "./internal/agenttext", "./internal/hygiene", "./internal/preflight", "./internal/dbtest",
			"./internal/testgate", "./internal/testshard", "./internal/testcapacity", "./internal/redact",
			"./internal/whatsnew", "./internal/runtimeimage", "./deploy/devbox", "./deploy/devbox/refreshversions",
			"./deploy/runtime", "./deploy/proxy":
			s.whole[pattern] = "repository checks and cross-package fixtures"
		default:
			if len(pkg.readers) > 0 {
				s.partial[pattern] = pkg.readers
			}
		}
	}
	if len(s.whole)+len(s.partial) == 0 {
		return s, errors.New("no packages or repository checks selected")
	}
	return s, nil
}

func (g gate) listPackages() (string, []PackageInfo, error) {
	cmd := exec.Command("go", "list", "-e", "-test", "-json=ImportPath,Module,ForTest,Dir,Imports,TestImports,XTestImports,Deps,GoFiles,TestGoFiles,XTestGoFiles,Incomplete,Error,DepsErrors", "./...")
	cmd.Dir = g.root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", nil, fmt.Errorf("go list: %w: %s", err, stderr.String())
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	var pkgs []PackageInfo
	var module string
	binaries := map[string]PackageInfo{}
	brokenTests := map[string]bool{}
	for {
		var p PackageInfo
		if err := dec.Decode(&p); err != nil {
			if err == io.EOF {
				break
			}
			return "", nil, fmt.Errorf("decode go list: %w", err)
		}
		// A .test binary can report Incomplete=false even when one of
		// its internal or external test variants has a missing import.
		p.Incomplete = p.Incomplete || p.Error != nil || len(p.DepsErrors) != 0
		if p.ForTest != "" {
			if p.Incomplete {
				brokenTests[p.ForTest] = true
			}
			continue
		}
		if name, ok := strings.CutSuffix(p.ImportPath, ".test"); ok {
			binaries[name] = p
			continue
		}
		if p.Module == nil || p.Module.Path == "" {
			return "", nil, fmt.Errorf("missing module for %s", p.ImportPath)
		}
		module = p.Module.Path
		pkgs = append(pkgs, p)
	}
	if module == "" {
		return "", nil, errors.New("go list returned no module")
	}
	for i := range pkgs {
		p := &pkgs[i]
		binary, ok := binaries[p.ImportPath]
		if brokenTests[p.ImportPath] || binary.Incomplete || (!ok && len(p.TestGoFiles)+len(p.XTestGoFiles) > 0) {
			p.Incomplete = true
		}
		// Go computes Deps for the actual test binary, including external tests,
		// indirect helpers and package initialization, even outside this module.
		for _, dep := range slices.Concat([]string{p.ImportPath}, p.Deps, binary.Deps) {
			dep, _, _ = strings.Cut(dep, " ")
			if dep == module+"/internal/db" || dep == module+"/internal/dbtest" || dep == "database/sql" || strings.HasPrefix(dep, "github.com/jackc/pgx") || strings.HasSuffix(dep, "/testdb") {
				p.database = true
			}
		}
		inspectSources(p)
	}
	// A helper may use the database only via environment or a subprocess.
	for i := range pkgs {
		p := &pkgs[i]
		for _, helper := range pkgs {
			if (helper.database || helper.Incomplete) && (slices.Contains(p.Deps, helper.ImportPath) || slices.Contains(binaries[p.ImportPath].Deps, helper.ImportPath)) {
				p.database = true
			}
		}
	}
	return module, pkgs, nil
}

// withoutRemoved leaves out the files of packages whose directory is gone and that nothing misses: what
// imported one is in the diff too, and it has no tests left. One that is still imported, or that a file
// other than a document still names (`go run ./cmd/x`), stays, and stops the selection.
func (g gate) withoutRemoved(paths []string, module string, pkgs []PackageInfo) ([]string, error) {
	imported := map[string]bool{}
	for _, p := range pkgs {
		for _, dep := range slices.Concat(p.Imports, p.TestImports, p.XTestImports) {
			imported[dep] = true
		}
	}
	removed := map[string]bool{}
	for _, p := range paths {
		dir := path.Dir(p)
		if _, known := removed[dir]; known || path.Ext(p) != ".go" || imported[module+"/"+dir] {
			continue
		}
		if _, err := os.Stat(filepath.Join(g.root, dir)); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		named, err := g.git("ls-files", "-z", "--", ".", ":!*.md")
		if err != nil {
			return nil, err
		}
		removed[dir] = true
		for f := range strings.SplitSeq(strings.TrimRight(named, "\x00"), "\x00") {
			if b, err := os.ReadFile(filepath.Join(g.root, f)); err == nil && names(string(b), "./"+dir) {
				removed[dir] = false
				fmt.Fprintf(g.out, "removed %s, which %s still names\n", dir, f)
				break
			}
		}
		if removed[dir] {
			fmt.Fprintf(g.out, "removed %s: nothing imports or names it\n", dir)
		}
	}
	return slices.DeleteFunc(slices.Clone(paths), func(p string) bool {
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			if removed[d] {
				return true
			}
		}
		return false
	}), nil
}

// names is whether text has the path dir, and not only a longer one that begins with it.
func names(text, dir string) bool {
	for rest := text; ; {
		_, after, found := strings.Cut(rest, dir)
		if !found {
			return false
		}
		if after == "" || !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-", rune(after[0])) {
			return true
		}
		rest = after
	}
}

func (g gate) selectAffected() (selection, error) {
	paths, err := g.changes()
	if err != nil {
		return selection{}, fmt.Errorf("cannot determine diff: %w", err)
	}
	module, pkgs, err := g.listPackages()
	if err != nil {
		return selection{}, err
	}
	left, err := g.withoutRemoved(paths, module, pkgs)
	if err != nil {
		return selection{}, err
	}
	s, err := selectPackages(left, module, pkgs)
	if err != nil {
		return s, err
	}
	fmt.Fprintf(g.out, "Diff: %s\n", strings.Join(paths, ", "))
	fmt.Fprintln(g.out, "run make lint-tests: all lint-tagged repository checks")
	if s.web {
		fmt.Fprintln(g.out, "run make test-web: browser script inputs changed")
	}
	if s.full != "" {
		fmt.Fprintf(g.out, "run ./... (all packages): %s\n", s.full)
		return s, nil
	}
	for _, p := range pkgs {
		name := packagePattern(p.rel(module))
		switch {
		case s.whole[name] != "":
			fmt.Fprintf(g.out, "run %s: %s\n", name, s.whole[name])
		case len(s.partial[name]) > 0:
			fmt.Fprintf(g.out, "run %s repository checks only: %s (remaining tests outside diff)\n", name, strings.Join(s.partial[name], ", "))
		default:
			fmt.Fprintf(g.out, "skip %s: no changed input, import path to changed code, repository check or applicable database dependency\n", name)
		}
	}
	return s, nil
}

func ListAffected() ([]string, error) {
	g := gate{root: ".", getenv: os.Getenv, out: os.Stderr}
	s, err := g.selectAffected()
	return slices.Concat(s.patterns(), slices.Sorted(maps.Keys(s.partial))), err
}

func RunAffected(flags []string) error {
	g := gate{root: ".", getenv: os.Getenv, out: os.Stdout, run: execute}
	return g.checkAffected(flags)
}

func (g gate) checkAffected(flags []string) error {
	s, err := g.selectAffected()
	if err != nil {
		return err
	}
	if err := g.run(command{args: []string{"make", "lint-tests"}}); err != nil {
		return err
	}
	if s.web {
		err = g.run(command{args: []string{"make", "test-web"}})
	}
	wrapper := "scripts/with-test-postgres"
	if g.getenv("TEST_DATABASE_URL") != "" {
		wrapper = "scripts/with-test-capacity"
	}
	run := func(patterns []string, filter string) error {
		args := []string{wrapper}
		if s.full == "" {
			args = append(args, "--package")
		}
		args = append(args, "go", "test")
		args = append(args, flags...)
		args = append(args, "-p=2", "-run="+filter, "-skip=", "-list=", "-count=1")
		args = append(args, patterns...)
		fmt.Fprintln(g.out, strings.Join(args, " "))
		return g.run(command{args: args})
	}
	if len(s.partial) > 0 {
		var names []string
		partial := slices.Sorted(maps.Keys(s.partial))
		for _, name := range partial {
			names = append(names, s.partial[name]...)
		}
		err = errors.Join(err, run(partial, "^("+strings.Join(names, "|")+")$"))
	}
	if whole := s.patterns(); len(whole) > 0 {
		err = errors.Join(err, run(whole, ""))
	}
	return err
}
