//go:build lint

package hygiene

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The image build type-checks internal/web in its typecheck stage, and scripts/typecheck.mjs runs
// every tsconfig*.json project at the repository root. A project the stage does not copy fails
// only when the image builds, so every one must be copied there.
func TestDockerTypecheckStageCopiesEveryTSConfig(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	configs, err := filepath.Glob(filepath.Join(root, "tsconfig*.json"))
	if err != nil || len(configs) == 0 {
		t.Fatalf("no tsconfig*.json at the repository root (%v)", err)
	}
	dockerfile, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	stage := regexp.MustCompile(`(?ms)^FROM \S+ AS typecheck$(.*?)^FROM `).FindSubmatch(dockerfile)
	if stage == nil {
		t.Fatal("Dockerfile has no typecheck stage")
	}
	copied := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^COPY (.+)$`).FindAllSubmatch(stage[1], -1) {
		fields := strings.Fields(string(m[1]))
		for _, f := range fields[:len(fields)-1] { // the last field is the destination
			copied[f] = true
		}
	}
	script, err := os.ReadFile(filepath.Join(root, "scripts", "typecheck.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range configs {
		name := filepath.Base(path)
		if !copied[name] {
			t.Errorf("the Dockerfile typecheck stage does not copy %s", name)
		}
		if !strings.Contains(string(script), `"`+name+`"`) {
			t.Errorf("scripts/typecheck.mjs does not run %s", name)
		}
	}
	if !copied["scripts/build-web.mjs"] {
		t.Error("the Dockerfile typecheck stage does not copy scripts/build-web.mjs")
	}
	if !strings.Contains(string(stage[1]), "scripts/build-web.mjs --check") {
		t.Error("the Dockerfile typecheck stage does not run scripts/build-web.mjs --check")
	}
	if !strings.Contains(string(stage[1]), "bun test internal/web/ts") {
		t.Error("the Dockerfile typecheck stage does not run bun test internal/web/ts")
	}
}

// Browser-script behaviour tests run under Bun with happy-dom (internal/web/ts/*.test.ts, through
// runBunTest), not as Node harnesses inside Go tests: the image's test stage has no Node, so such a
// harness would only skip there.
func TestBrowserTestsDoNotShellOutToNode(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	harness := regexp.MustCompile(`exec\.LookPath\("node"\)|vm\.runInNewContext|"node", "-e"|requireNode\(`)
	err = filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "hygiene" {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if m := harness.Find(src); m != nil {
			rel, _ := filepath.Rel(root, path)
			t.Errorf("%s runs a Node harness (%s): port it to a bun test in internal/web/ts and call it with runBunTest", rel, m)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The image build runs the tests in the Dockerfile's test stage, on Alpine with BusyBox's tools.
// CI runs that stage itself (docker build --target test ., as make test-docker does), so a test
// that passes on GNU tools and fails there fails the branch, not the deploy after it lands.
func TestCIRunsTheDockerTestStage(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	read := func(p string) string {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !regexp.MustCompile(`(?m)^FROM \S+ AS test$`).MatchString(read("Dockerfile")) {
		t.Fatal("the Dockerfile has no stage named test")
	}
	if !regexp.MustCompile(`(?m)^test-docker:\n\t(scripts/with-test-capacity )?docker build --target test \.$`).MatchString(read("Makefile")) {
		t.Error("the Makefile's test-docker target does not run `docker build --target test .`")
	}
	if !regexp.MustCompile(`(?m)^\s+run: docker build --target test \.$`).MatchString(read(".github/workflows/ci.yml")) {
		t.Error("CI (.github/workflows/ci.yml) does not run `docker build --target test .`, the Dockerfile's test stage")
	}
}
