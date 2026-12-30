package web

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

// pinnedBun is scripts/bun, once it has the Bun it runs: tests in parallel fetch it one time.
var pinnedBun = sync.OnceValues(func() (string, error) {
	bun, err := filepath.Abs(filepath.Join("..", "..", "scripts", "bun"))
	if err != nil {
		return "", err
	}
	if out, err := exec.Command(bun, "--version").CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w: %s", err, out)
	}
	return bun, nil
})

// requireBun is the Bun the repository pins, whatever version the machine has. INTELLIGENCE_NO_BUN
// skips the tests that need it, as in the Dockerfile's test stage, which has another stage for them.
func requireBun(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping Bun test in -short mode")
	}
	if os.Getenv("INTELLIGENCE_NO_BUN") != "" {
		t.Skip("INTELLIGENCE_NO_BUN is set; skipping what runs under Bun (CI and make test run it)")
	}
	bun, err := pinnedBun()
	if err != nil {
		t.Fatal(err)
	}
	return bun
}

// runBunTest executes a Bun test file (path relative to internal/web, e.g. "ts/submitkeys.test.ts")
// from the repository root, optionally filtered by testNamePattern (-t).
func runBunTest(t *testing.T, relPath, testNamePattern string) {
	t.Helper()
	bun := requireBun(t)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "node_modules", "happy-dom")); err != nil {
		t.Fatalf("happy-dom is not installed (run `make node_modules/.installed`): %v", err)
	}
	args := []string{"test", filepath.Join("internal", "web", relPath)}
	if testNamePattern != "" {
		args = append(args, "-t", testNamePattern)
	}
	cmd := exec.CommandContext(t.Context(), bun, args...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bun %v failed: %v\n%s", args, err, out)
	}
}
