package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func requireBun(t *testing.T) string {
	t.Helper()
	bun, err := exec.LookPath("bun")
	if err != nil {
		if os.Getenv("CI") != "" || os.Getenv("INTELLIGENCE_REQUIRE_BUN") != "" {
			t.Fatalf("bun is required in CI / INTELLIGENCE_REQUIRE_BUN: %v", err)
		}
		t.Skip("bun not in PATH; skipping bun test (CI and the image build run it)")
	}
	return bun
}

// runBunTest executes a Bun test file (path relative to internal/web, e.g. "ts/submitkeys.test.ts")
// from the repository root, optionally filtered by testNamePattern (-t).
func runBunTest(t *testing.T, relPath, testNamePattern string, extraEnv ...string) {
	t.Helper()
	bun := requireBun(t)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "node_modules", "happy-dom")); err != nil {
		t.Fatalf("happy-dom is not installed (run `bun install --frozen-lockfile --ignore-scripts` or `make test-web`): %v", err)
	}
	args := []string{"test", filepath.Join("internal", "web", relPath)}
	if testNamePattern != "" {
		args = append(args, "-t", testNamePattern)
	}
	cmd := exec.CommandContext(t.Context(), bun, args...)
	cmd.Dir = root
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bun %v failed: %v\n%s", args, err, out)
	}
}
