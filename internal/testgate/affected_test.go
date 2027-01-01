package testgate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAffectedPackagesDependencyGraph(t *testing.T) {
	t.Parallel()
	const mod = "example.com/app"
	pkgs := []PackageInfo{
		{ImportPath: mod + "/internal/leaf", Dir: "/repo/internal/leaf"},
		{ImportPath: mod + "/internal/mid", Dir: "/repo/internal/mid", Imports: []string{mod + "/internal/leaf"}},
		{ImportPath: mod + "/internal/top", Dir: "/repo/internal/top", Imports: []string{mod + "/internal/mid"}},
		{ImportPath: mod + "/internal/testonly", Dir: "/repo/internal/testonly", TestImports: []string{mod + "/internal/leaf"}},
		{ImportPath: mod + "/internal/xtestonly", Dir: "/repo/internal/xtestonly", XTestImports: []string{mod + "/internal/mid"}},
		{ImportPath: mod + "/internal/unrelated", Dir: "/repo/internal/unrelated"},
		{ImportPath: mod + "/internal/web", Dir: "/repo/internal/web", Imports: []string{mod + "/internal/top"}},
	}

	t.Run("direct and transitive reverse dependents including test imports", func(t *testing.T) {
		plan, err := selectPackages([]string{"internal/leaf/foo.go"}, mod, pkgs)
		if err != nil {
			t.Fatal(err)
		}
		got := plan.patterns()
		if plan.full != "" {
			t.Fatal(plan.full)
		}
		want := []string{
			"./internal/leaf",
			"./internal/mid",
			"./internal/testonly",
			"./internal/top",
			"./internal/web",
			"./internal/xtestonly",
		}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("test files cannot affect importing binaries", func(t *testing.T) {
		plan, err := selectPackages([]string{"internal/mid/bar_test.go"}, mod, pkgs)
		if err != nil {
			t.Fatal(err)
		}
		got, full := plan.patterns(), plan.full != ""
		if full {
			t.Fatal("unexpected full fallback")
		}
		want := []string{
			"./internal/mid",
		}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("non-go asset inside package maps to owning package", func(t *testing.T) {
		plan, err := selectPackages([]string{"internal/web/ts/nav.ts"}, mod, pkgs)
		if err != nil {
			t.Fatal(err)
		}
		got, full := plan.patterns(), plan.full != ""
		if full {
			t.Fatal("unexpected full fallback")
		}
		want := []string{"./internal/web"}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("docs without scanners cannot give an empty pass", func(t *testing.T) {
		if _, err := selectPackages([]string{"docs/bots.md"}, mod, pkgs); err == nil {
			t.Fatal("empty pass")
		}
	})
}

func TestAffectedPackagesFallbackRules(t *testing.T) {
	t.Parallel()
	const mod = "example.com/app"
	pkgs := []PackageInfo{
		{ImportPath: mod + "/internal/leaf", Dir: "/repo/internal/leaf"},
	}
	for _, trigger := range []string{
		"go.mod",
		"go.sum",
		"go.work", "go.work.sum", "Makefile", "scripts/with-test-capacity", "scripts/test-cpus",
		"scripts/with-test-postgres", "scripts/browser-tests-last",
	} {
		t.Run(trigger, func(t *testing.T) {
			plan, err := selectPackages([]string{"internal/leaf/a.go", trigger}, mod, pkgs)
			if err != nil {
				t.Fatal(err)
			}
			got, full, reason := plan.patterns(), plan.full != "", plan.full
			if !full || !slices.Equal(got, []string{"./..."}) || !strings.Contains(reason, trigger) {
				t.Errorf("%s: got (%v, full=%v, reason=%q), want full fallback naming %s", trigger, got, full, reason, trigger)
			}
		})
	}
}

func TestAffectedRunUsesGoListAndDiff(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.write("go.mod", "module example.com/app\n\ngo 1.24\n")
	f.write("internal/a/a.go", "package a\nfunc A() int { return 1 }\n")
	f.write("internal/b/b.go", "package b\nimport \"example.com/app/internal/a\"\nfunc B() int { return a.A() }\n")
	f.write("internal/c/c.go", "package c\nfunc C() int { return 3 }\n")
	f.git("add", ".")
	f.git("commit", "-qm", "packages")
	f.git("checkout", "-q", "main")
	f.git("merge", "-q", "--ff-only", "topic")
	f.git("checkout", "-q", "topic")

	runAffected := func(f *fixture) error {
		f.log.Reset()
		f.commands = nil
		g := gate{
			root:   f.root,
			gitEnv: fixtureGitEnv(),
			out:    &f.log,
			getenv: func(k string) string { return f.env[k] },
			docker: func() bool { return f.docker },
			run: func(c command) error {
				f.commands = append(f.commands, c)
				return nil
			},
		}
		return g.checkAffected([]string{"-p", "2"})
	}

	t.Run("only a and its reverse dependent b run", func(t *testing.T) {
		f.write("internal/a/a.go", "package a\nfunc A() int { return 2 }\n")
		if err := runAffected(f); err != nil {
			t.Fatal(err)
		}
		if len(f.commands) != 2 || !slices.Equal(f.commands[0].args, []string{"make", "lint-tests"}) {
			t.Fatalf("commands = %v, want lint and go test", f.commands)
		}
		got := f.commands[1].args
		for _, flag := range []string{"-skip=", "-list=", "-run=", "-count=1", "-p=2"} {
			if !slices.Contains(got, flag) {
				t.Errorf("missing %s in %s", flag, got)
			}
		}
		if !slices.Contains(got, "./internal/a") || !slices.Contains(got, "./internal/b") || slices.Contains(got, "./internal/c") {
			t.Errorf("ran %v, want ./internal/a and ./internal/b without ./internal/c", got)
		}
	})

	t.Run("Makefile edit falls back to ./...", func(t *testing.T) {
		f.write("Makefile", "all:\n\t@true\n")
		if err := runAffected(f); err != nil {
			t.Fatal(err)
		}
		if len(f.commands) != 2 || !slices.Contains(f.commands[1].args, "./...") {
			t.Fatalf("expected ./... fallback, got %v", f.commands)
		}
	})

	t.Run("unresolvable diff stops without a test pass", func(t *testing.T) {
		f.env["INTELLIGENCE_LAND_RANGE"] = "missing..HEAD"
		if err := runAffected(f); err == nil || len(f.commands) > 0 {
			t.Fatalf("err %v commands %v", err, f.commands)
		}
	})
}

func TestAffectedRealDiff(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.write("go.mod", "module example.com/app\n\ngo 1.24\n")
	f.write("internal/reader/check_test.go", `package reader
 import ("os"; "testing")
 func TestOutside(t *testing.T) {_,_=os.ReadFile("../web/base.go")}
 `)
	f.write("internal/db/db.go", "package db")
	f.write("internal/support/db.go", `package support; import _ "example.com/app/internal/db"`)
	f.write("internal/data/data_test.go", `package data_test; import _ "example.com/app/internal/support"`)
	f.write("internal/shell/shell_test.go", `package shell; const env = "TEST_DATABASE_URL"`)
	f.write("internal/leaf/leaf.go", "package leaf")
	f.write("internal/leaf/gone.go", "package leaf")
	f.write("internal/old/old.go", "package old")
	f.write("internal/old/old_test.go", "package old")
	f.write("internal/old/rules.json", "{}")
	f.write("cmd/tool/main.go", "package main")
	f.write("scripts/use-tool", "go run ./cmd/tool")
	f.write("internal/bot/a.go", `package bot; import _ "example.com/app/internal/leaf"`)
	f.write("internal/workflow/b.go", `package workflow; import _ "example.com/app/internal/bot"`)
	f.write("internal/web/a.go", `package example; import _ "example.com/app/internal/workflow"`)
	f.write("internal/web/a_test.go", `package example
 import ("os"; "testing")
 func readSource(){_,_=os.ReadFile("../bot/a.go")}
 func TestRules(t *testing.T){readSource()}
 func TestOther(t *testing.T){_ = os.Symlink("../unrelated", "link")}
 `)
	f.git("add", ".")
	f.git("commit", "-qm", "packages")
	f.env["INTELLIGENCE_GATE_BASE"] = "HEAD"
	g := gate{root: f.root, gitEnv: fixtureGitEnv(), getenv: func(k string) string { return f.env[k] }, out: &f.log, run: func(c command) error { f.commands = append(f.commands, c); return nil }}
	check := func(want, skip []string) {
		t.Helper()
		f.commands = nil
		f.log.Reset()
		if err := g.checkAffected(nil); err != nil {
			t.Fatal(err)
		}
		var args []string
		for _, c := range f.commands {
			args = append(args, c.args...)
		}
		for _, p := range append(want, "reader") {
			if !slices.Contains(args, "./internal/"+p) {
				t.Fatalf("missing %s in %v", p, args)
			}
		}
		for _, p := range skip {
			if slices.Contains(args, "./internal/"+p) || !strings.Contains(f.log.String(), "skip ./internal/"+p) {
				t.Fatalf("expected explained skip of %s: %s", p, &f.log)
			}
		}
		if slices.Contains(args, "./...") {
			t.Fatal(args)
		}
	}
	if err := g.checkAffected(nil); err == nil {
		t.Fatal("empty diff passed")
	}
	f.write("README.md", "docs")
	check(nil, []string{"leaf"})
	if !strings.Contains(f.log.String(), "TestRules") || strings.Contains(f.log.String(), "TestOther") {
		t.Fatal(f.log.String())
	}
	f.write("internal/db/migrations/add.sql", "select 1;")
	check([]string{"data", "db", "shell", "support"}, []string{"leaf", "bot"})
	f.write("internal/unknown/unknown_test.go", `package unknown; import _ "example.com/app/internal/missinghelper"`)
	check([]string{"unknown"}, []string{"leaf"})
	f.write("internal/unknown/unknown_test.go", "package unknown")
	f.write("internal/bad/bad_test.go", "package bad; func broken(")
	check([]string{"bad"}, []string{"leaf"})
	f.write("internal/bad/bad_test.go", "package bad")
	f.git("rm", "-q", "internal/leaf/gone.go")
	check([]string{"leaf", "bot", "workflow", "web"}, nil)
	f.git("restore", "--staged", "--worktree", "internal/leaf/gone.go")
	f.git("mv", "internal/leaf/gone.go", "internal/runner/new.go")
	f.write("internal/runner/new.go", "package example")
	check([]string{"leaf", "runner", "bot", "workflow", "web"}, nil)
	f.git("rm", "-qr", "internal/old") // nothing imports or names it, so nothing can miss it
	check([]string{"leaf", "runner"}, nil)
	f.git("rm", "-qr", "cmd/tool") // no import tells that a script runs it
	if err := g.checkAffected(nil); err == nil || !strings.Contains(f.log.String(), "removed cmd/tool, which scripts/use-tool still names") {
		t.Fatalf("lost command passed: %v, %s", err, &f.log)
	}
	f.git("restore", "--staged", "--worktree", "cmd/tool")
	if err := os.Remove(filepath.Join(f.root, "internal/leaf/leaf.go")); err != nil {
		t.Fatal(err)
	}
	if err := g.checkAffected(nil); err == nil {
		t.Fatal("lost package passed")
	}
	f.write("internal/leaf/leaf.go", "package leaf")
	f.write("future.odd", "unknown")
	if err := g.checkAffected(nil); err == nil {
		t.Fatal("unclassified input passed")
	}
}

func TestAffectedMigrationWithBrokenTestImports(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.write("go.mod", "module example.com/app\n\ngo 1.24\n")
	for _, name := range []string{"inside", "outside"} {
		f.write(name+"/base.go", "package "+name)
		pkg := name
		if name == "outside" {
			pkg += "_test"
		}
		f.write(name+"/broken_test.go", "package "+pkg+`
import ("testing"; _ "example.com/app/missing")
func TestUnknown(t *testing.T) {}
`)
	}
	f.write("internal/agenttext/base.go", "package agenttext")
	f.git("add", ".")
	f.git("commit", "-qm", "broken tests already in the base")
	f.write("internal/db/migrations/add.sql", "select 1;")
	f.env["INTELLIGENCE_GATE_BASE"] = "HEAD"
	g := gate{root: f.root, gitEnv: fixtureGitEnv(), getenv: func(k string) string { return f.env[k] }, out: &f.log}
	plan, err := g.selectAffected()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"./inside", "./outside"} {
		if plan.whole[name] == "" {
			t.Errorf("missing broken %s in migration plan:\n%s", name, &f.log)
		}
	}
	if plan.full != "" || plan.whole[web] != "" {
		t.Fatalf("unexpected expansion:\n%s", &f.log)
	}
}

func TestAffectedIndirectReaderPaths(t *testing.T) {
	t.Parallel()
	f := repo(t)
	f.write("go.mod", "module example.com/app\n\ngo 1.24\n")
	f.write("internal/contracts/paths.go", `package contracts
import "path/filepath"
const source = "../web/base.go"
var file = filepath.Join("..", "web", "base.go")
`)
	f.write("internal/contracts/read_test.go", `package contracts
import ("os"; "testing")
var shared, _ = os.ReadFile(source)
type scanner struct{}
type unrelated struct{}
func (scanner) check() { read(source) }
func (unrelated) check() {}
type generic[T any] struct{}
func (generic[T]) check() { read(source) }
type wrapper struct { generic[string] }
func scan[T any]() { generic[T]{}.check() }
func TestGeneric(t *testing.T) { generic[int]{}.check() }
func TestHelper(t *testing.T) { scan[bool]() }
func TestWrapper(t *testing.T) { wrapper{}.check() }
func TestMethod(t *testing.T) { scanner{}.check() }
func TestUnrelated(t *testing.T) { unrelated{}.check() }
func TestValue(t *testing.T) { _ = shared }
func TestConstant(t *testing.T) { _, _ = os.ReadFile(source) }
func TestVariable(t *testing.T) { _, _ = os.Open(file) }
func read(path string) { _, _ = os.ReadFile(path) }
func TestUnknown(t *testing.T) { read(os.Getenv("SOURCE")) }
func TestOther(t *testing.T) {}
`)
	f.write("internal/initread/read_test.go", `package initread
import ("os"; "testing")
var contents, _ = os.ReadFile(os.Getenv("SOURCE"))
func TestContents(t *testing.T) {}
`)
	mod, pkgs, err := (gate{root: f.root}).listPackages()
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"internal/web/base.go", "docs/routes.md"} {
		plan, err := selectPackages([]string{file}, mod, pkgs)
		if err != nil {
			t.Error(err)
			continue
		}
		want := []string{"TestConstant", "TestGeneric", "TestHelper", "TestMethod", "TestUnknown", "TestValue", "TestVariable", "TestWrapper"}
		if got := plan.partial["./internal/contracts"]; !slices.Equal(got, want) {
			t.Errorf("%s: readers %v, want %v", file, got, want)
		}
		if plan.whole["./internal/initread"] == "" {
			t.Errorf("%s: missing package initializer", file)
		}
	}
}

func TestAffectedSpecialInputs(t *testing.T) {
	t.Parallel()
	const mod = "example.com/app"
	var pkgs []PackageInfo
	for _, d := range []string{"internal/testgate", "internal/web", "internal/web/browsertest", "internal/runtimeimage", "internal/runner", "internal/workflow", "internal/hygiene", "internal/preflight", "internal/testshard", "internal/testcapacity", "deploy/runtime"} {
		pkgs = append(pkgs, PackageInfo{ImportPath: mod + "/" + d})
	}
	for file, owner := range map[string]string{
		"Dockerfile": "internal/hygiene", "Dockerfile.runner": "deploy/runtime", "tools/go.mod": "internal/preflight",
		"scripts/lint-tool":        "internal/testcapacity",
		".github/workflows/ci.yml": "internal/testshard", ".intelligence/gates.yaml": "internal/runner", "scripts/build-web.mjs": "internal/web",
		"bun.lock": "internal/web", "internal/web/ts/app.ts": "internal/web",
		"internal/web/sw.js": "internal/web", "internal/web/mcpapp/review.html": "internal/web",
	} {
		plan, err := selectPackages([]string{file}, mod, pkgs)
		if err != nil || plan.full != "" || plan.whole["./"+owner] == "" || (owner == "internal/web" && !plan.web) {
			t.Errorf("%s: %+v, %v", file, plan, err)
		}
	}
}

func TestAffectedMissingConsumer(t *testing.T) {
	t.Parallel()
	const mod = "example.com/app"
	pkgs := []PackageInfo{{ImportPath: mod + "/internal/hygiene"}}
	if _, err := selectPackages([]string{"bun.lock"}, mod, pkgs); err == nil {
		t.Fatal("lost the web package but passed on hygiene alone")
	}
}

func TestAffectedReaders(t *testing.T) {
	t.Parallel()
	for dir, checks := range map[string][]string{
		"workflow":  {"TestEveryStatusLineWeSuggestIsTaken"},
		"runner":    {"TestTheReadmesGatesParse", "TestThisRepositorysGatesParse", "TestThisQueuesMigrationOnlyAdds", "TestRepositoryTrainChecks", "TestThisRepositorysQueueFile"},
		"bot":       {"TestStripPanelAddresses", "TestTheRollbackStatementTurnsEveryBotOff"},
		"db":        {"TestContractHoldsOnAFreshDatabase", "TestReleaseStatusReadOnlyContract", "TestOneQuestionIsOneRow", "TestShippedMigrationsAreWellNamed"},
		"web":       {"TestAPITypesGen", "TestDocumentedAuditQueriesRun", "TestEveryChangingRouteIsAuditedOrExempt", "TestWriteRoutesAreUnderAPIOrMCP", "TestHandlersUseSharedRequireJSON", "TestPagesAreFramedOnlyByThisSite", "TestBotCardDecisionsAreCounted", "TestCharactersAreTheSameEverywhere", "TestEveryCSSVariableIsDefined"},
		"web/v2web": {"TestV2SelfDeployVerificationUsesTheShippedConfig"},
	} {
		p := PackageInfo{Dir: filepath.Join("..", dir)}
		files, err := filepath.Glob(filepath.Join(p.Dir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			p.TestGoFiles = append(p.TestGoFiles, filepath.Base(f))
		}
		inspectSources(&p)
		for _, check := range checks {
			if !slices.Contains(p.readers, check) {
				t.Errorf("missed %s.%s", dir, check)
			}
		}
	}
}
