package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestWebDistMatchesTS checks that every TypeScript entry in internal/web/ts has a built
// IIFE bundle in internal/web/dist with the same base name (a React app in ts/*.tsx, a style sheet too), no orphaned dist bundles remain, and
// (unless INTELLIGENCE_NO_BUN is set) the built dist/ bytes match `scripts/build-web.mjs --check`.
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
		if strings.HasPrefix(base, ".") {
			continue
		}
		if !wantDist[base] {
			t.Errorf("orphaned bundle internal/web/dist/%s has no matching internal/web/ts/*.ts or *.tsx source", base)
		}
	}

	bun := requireBun(t)
	if _, err := os.Stat(filepath.Join("..", "..", "node_modules", "tailwindcss")); err != nil {
		t.Fatalf("tailwindcss is not installed (run `make node_modules/.installed`): %v", err)
	}
	out, err := exec.Command(bun, filepath.Join("..", "..", "scripts", "build-web.mjs"), "--check").CombinedOutput()
	if err != nil {
		t.Fatalf("internal/web/dist is out of date with internal/web/ts (run `make build-web`): %v\n%s", err, out)
	}
}
