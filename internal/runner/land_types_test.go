package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	typesFile = "internal/web/ts/api/types.gen.ts"
	// typesMake stands in for this repository's Makefile: the types are every Go file of internal/web.
	typesMake = "build-generated:\n\tcat internal/web/*.go > " + typesFile + "\nbuild-web:\n\t@true\n"
)

// goLines is a Go source long enough that a line added to it meets no other file's in the types.
func goLines(name, added string) string {
	return strings.Repeat("// "+name+"\n", 8) + added + strings.Repeat("// "+name+" end\n", 8)
}

// eachTypesLand is eachLand in a repository with this one's landing list. main's types lack the line
// that a.go has already.
func eachTypesLand(t *testing.T, test func(t *testing.T, g *landRig, land func() landing)) {
	t.Helper()
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("no make")
	}
	list, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(LandListFile)))
	if err != nil {
		t.Fatal(err)
	}
	eachLand(t, map[string]string{
		LandListFile: string(list), "Makefile": typesMake,
		"internal/web/a.go": goLines("a", "// field A\n"), "internal/web/b.go": goLines("b", ""),
		typesFile: goLines("a", "") + goLines("b", ""),
	}, test)
}

func (g *landRig) wantTypes(landed, want string) {
	g.t.Helper()
	if got := gitT(g.t, g.remote, "show", landed+":"+typesFile); got != strings.TrimSpace(want) {
		g.t.Fatalf("the types that landed are not the generated ones:\n%s", got)
	}
}

// main has one of the lines the change adds to the generated types already, so the rebased patch
// lacks it: the types are no part of what was approved.
func TestLandTypesMainHasALineOf(t *testing.T) {
	t.Parallel()
	eachTypesLand(t, func(t *testing.T, g *landRig, land func() landing) {
		a, b := goLines("a", "// field A\n"), goLines("b", "// field B\n")
		g.commit(g.clone, "ours", map[string]string{"internal/web/b.go": b, typesFile: a + b})
		g.moveMain("main's types were out of date", map[string]string{typesFile: a + goLines("b", "")})
		l := land()
		wantLanded(t, l)
		g.wantTypes(l.landed, a+b)
	})
}

func TestLandTypesConflict(t *testing.T) {
	t.Parallel()
	ours := func(g *landRig) (string, string) {
		a, b := goLines("a", "// field A\n"), goLines("b", "// field B\n")
		g.commit(g.clone, "ours", map[string]string{"internal/web/b.go": b, typesFile: a + b})
		return a, b
	}
	t.Run("alone is built again", func(t *testing.T) {
		t.Parallel()
		eachTypesLand(t, func(t *testing.T, g *landRig, land func() landing) {
			a, b := ours(g)
			c := "// field C\n"
			g.moveMain("main", map[string]string{"internal/web/c.go": c, typesFile: strings.Replace(a+goLines("b", ""), "// b end\n", c+"// b end\n", 1)})
			l := land()
			wantLanded(t, l)
			g.wantTypes(l.landed, a+b+c)
		})
	})
	t.Run("with a Go file goes back", func(t *testing.T) {
		t.Parallel()
		eachTypesLand(t, func(t *testing.T, g *landRig, land func() landing) {
			a, _ := ours(g)
			b := goLines("b", "// another field\n")
			g.moveMain("main", map[string]string{"internal/web/b.go": b, typesFile: a + b})
			wantStopped(t, land(), "conflicts", "internal/web/b.go", typesFile)
		})
	})
}

func TestLandTypesEditedByHand(t *testing.T) {
	t.Parallel()
	eachTypesLand(t, func(t *testing.T, g *landRig, land func() landing) {
		a, b := goLines("a", "// field A\n"), goLines("b", "// field B\n")
		g.commit(g.clone, "ours", map[string]string{"internal/web/b.go": b, typesFile: a + b + "// by hand\n"})
		l := land()
		wantLanded(t, l)
		g.wantTypes(l.landed, a+b)
	})
}

// The merge queue builds in a train's container, before the checks: with the container's own tools
// and home, and the environment main's file gives, not the bare PATH of a host's release.
func TestTrainPrepareBuildsWithTheContainersEnvironment(t *testing.T) {
	t.Parallel()
	rules := defaultContainerTrainRules()
	rules.Preflight, rules.Suite = `test "$(cat dist/out)" = "built a"`, ""
	repo := newTrainTestRepo(t, rules, "mode land\n", "", map[string]string{
		LandListFile:    "built dist/\n#!build sh build.sh\n",
		"build.sh":      "set -e\ntest \"$FROM_FILE\" = yes\ntest -n \"$HOME\"\nonly-in-container\necho \"built $(cat src)\" > dist/out\n",
		"src":           "main\n",
		"dist/out":      "built main\n",
		EnvironmentFile: "version: 1\nenv:\n  FROM_FILE: \"yes\"\n",
	})
	bin, bundles := t.TempDir(), filepath.Join(t.TempDir(), "bundles")
	if err := os.WriteFile(filepath.Join(bin, "only-in-container"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	item, _ := repo.makeItem(1, 961, "ours", map[string]string{"src": "a\n", "dist/out": "by hand\n"}, bundles)
	env := withEnv(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := trainPrepareWithEnv(t.Context(), env, TrainPrepareInput{TrainID: testTrainID, Repo: repo.remoteURL(), Branch: "main",
		Rules: rules, RulesDigest: TrainDigest(rules), Items: []ContainerTrainItem{item}, BundlesDir: bundles, WorkDir: filepath.Join(t.TempDir(), "train")})
	if err != nil || out.Outcome != TrainOutcomeReady {
		t.Fatalf("outcome %q: %s %+v (%v)", out.Outcome, out.Detail, out.Items, err)
	}
}
