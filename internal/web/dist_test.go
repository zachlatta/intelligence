package web

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestWebDistMatchesTS checks that every TypeScript entry in internal/web/ts has a committed
// IIFE bundle in internal/web/dist with the same base name (a React app in ts/*.tsx, a style sheet too), no orphaned dist bundles remain, and
// (where Bun is installed, and always in CI) the committed dist/ bytes match `bun scripts/build-web.mjs --check`.
func TestWebDistMatchesTS(t *testing.T) {
	t.Parallel()

	tsEntries, err := filepath.Glob(filepath.Join("ts", "*.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tsEntries) == 0 {
		t.Fatal("no TypeScript entry files found in internal/web/ts/*.ts")
	}

	wantDist := make(map[string]bool, len(tsEntries))
	for _, p := range tsEntries {
		// scripts/build-web.mjs bundles neither declaration files nor tests.
		if strings.HasSuffix(p, ".d.ts") || strings.HasSuffix(p, ".test.ts") {
			continue
		}
		base := strings.TrimSuffix(filepath.Base(p), ".ts") + ".js"
		wantDist[base] = true
		info, err := os.Stat(filepath.Join("dist", base))
		if err != nil {
			t.Errorf("missing built bundle internal/web/dist/%s for %s: %v", base, p, err)
			continue
		}
		if info.Size() == 0 {
			t.Errorf("empty built bundle internal/web/dist/%s", base)
		}
	}

	// each React app (ts/<app>.tsx) is a bundle and a style sheet
	apps, err := filepath.Glob(filepath.Join("ts", "*.tsx"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range apps {
		if strings.HasSuffix(p, ".test.tsx") {
			continue
		}
		app := strings.TrimSuffix(filepath.Base(p), ".tsx")
		for _, base := range []string{app + ".js", app + ".css"} {
			wantDist[base] = true
			if info, err := os.Stat(filepath.Join("dist", base)); err != nil || info.Size() == 0 {
				t.Errorf("missing or empty internal/web/dist/%s for %s: %v", base, p, err)
			}
		}
	}

	distFiles, err := filepath.Glob(filepath.Join("dist", "*.*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range distFiles {
		base := filepath.Base(p)
		if !wantDist[base] {
			t.Errorf("orphaned bundle internal/web/dist/%s has no matching internal/web/ts/*.ts or *.tsx source", base)
		}
	}

	bun, err := exec.LookPath("bun")
	if err != nil {
		if os.Getenv("CI") != "" || os.Getenv("INTELLIGENCE_REQUIRE_BUN") != "" {
			t.Fatalf("bun not found in PATH (required in CI / INTELLIGENCE_REQUIRE_BUN): %v", err)
		}
		t.Skip("bun not in PATH; skipping bundle drift check (CI and the image build run it)")
	}

	script := filepath.Join("..", "..", "scripts", "build-web.mjs")
	out, err := exec.Command(bun, script, "--check").CombinedOutput()
	// another Bun than the one build-web.mjs pins (exit 3) cannot tell a stale bundle; CI and the
	// image build run the pinned one, where this must pass
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 3 &&
		os.Getenv("CI") == "" && os.Getenv("INTELLIGENCE_REQUIRE_BUN") == "" {
		t.Skipf("skipping bundle drift check: %s", strings.TrimSpace(string(out)))
	}
	if err != nil {
		t.Fatalf("internal/web/dist is out of date with internal/web/ts (run `make build-web`): %v\n%s", err, out)
	}
}
