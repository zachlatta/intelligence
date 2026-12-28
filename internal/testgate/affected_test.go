package testgate

import (
	"bytes"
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
		got, full, reason := AffectedPackages([]string{"internal/leaf/foo.go"}, "/repo", mod, pkgs)
		if full || reason != "" {
			t.Fatalf("unexpected fallback: full=%v reason=%q", full, reason)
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

	t.Run("mid change excludes leaf and unrelated", func(t *testing.T) {
		got, full, _ := AffectedPackages([]string{"internal/mid/bar_test.go"}, "/repo", mod, pkgs)
		if full {
			t.Fatal("unexpected full fallback")
		}
		want := []string{
			"./internal/mid",
			"./internal/top",
			"./internal/web",
			"./internal/xtestonly",
		}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("non-go asset inside package maps to owning package", func(t *testing.T) {
		got, full, _ := AffectedPackages([]string{"internal/web/ts/nav.ts"}, "/repo", mod, pkgs)
		if full {
			t.Fatal("unexpected full fallback")
		}
		want := []string{"./internal/web"}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("docs-only change selects no Go packages", func(t *testing.T) {
		got, full, _ := AffectedPackages([]string{"README.md", "docs/bots.md", "AGENTS.md"}, "/repo", mod, pkgs)
		if full {
			t.Fatal("unexpected full fallback")
		}
		if len(got) != 0 {
			t.Errorf("got %v, want no packages", got)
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
		"Dockerfile",
		"Makefile",
		"internal/db/migrations/20261228T2030_add_col.sql",
		"tools/go.mod",
		"tools/go.sum",
		".bun-version",
		"package.json",
		"bun.lock",
		"scripts/build-web.mjs",
		"scripts/with-test-postgres",
		".intelligence/release.json",
		".intelligence/queue.txt",
		".intelligence/landing.txt",
		".github/workflows/ci.yml",
	} {
		t.Run(trigger, func(t *testing.T) {
			got, full, reason := AffectedPackages([]string{"internal/leaf/a.go", trigger}, "/repo", mod, pkgs)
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
		if len(f.commands) != 1 {
			t.Fatalf("commands = %v, want 1", f.commands)
		}
		got := f.commands[0].args
		if !slices.Contains(got, "./internal/a") || !slices.Contains(got, "./internal/b") || slices.Contains(got, "./internal/c") {
			t.Errorf("ran %v, want ./internal/a and ./internal/b without ./internal/c", got)
		}
	})

	t.Run("Makefile edit falls back to ./...", func(t *testing.T) {
		f.write("Makefile", "all:\n\t@true\n")
		if err := runAffected(f); err != nil {
			t.Fatal(err)
		}
		if len(f.commands) != 1 || !slices.Contains(f.commands[0].args, "./...") {
			t.Fatalf("expected ./... fallback, got %v", f.commands)
		}
	})

	t.Run("unresolvable diff falls back to ./...", func(t *testing.T) {
		f.env["INTELLIGENCE_LAND_RANGE"] = "missing..HEAD"
		defer delete(f.env, "INTELLIGENCE_LAND_RANGE")
		if err := runAffected(f); err != nil {
			t.Fatal(err)
		}
		if len(f.commands) != 1 || !slices.Contains(f.commands[0].args, "./...") {
			t.Fatalf("expected ./... fallback on unresolvable diff, got %v", f.commands)
		}
		if !bytes.Contains(f.log.Bytes(), []byte("./...")) {
			t.Errorf("log %q should mention fallback to ./...", f.log.String())
		}
	})
}
