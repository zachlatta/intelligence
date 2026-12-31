package webtest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found above %s", dir)
		}
		dir = parent
	}
}

var pinnedBun = sync.OnceValues(func() (string, error) {
	root, err := repoRoot()
	if err != nil {
		return "", err
	}
	bun := filepath.Join(root, "scripts", "bun")
	if out, err := exec.Command(bun, "--version").CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w: %s", err, out)
	}
	return bun, nil
})

func RequireBun(t *testing.T) string {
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

func RunBunTest(t *testing.T, relPath, testNamePattern string) {
	t.Helper()
	bun := RequireBun(t)
	root, err := repoRoot()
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
