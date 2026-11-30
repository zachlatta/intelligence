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
