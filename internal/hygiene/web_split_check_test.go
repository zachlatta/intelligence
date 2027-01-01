package hygiene

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var webBrowserCodeRe = regexp.MustCompile(`(?i)\b(playwright|chromium|headless-shell|runBrowser|runPlaywright)\b`)

func checkNoWebBrowserTests(webDir string) ([]string, error) {
	var findings []string
	entries, err := os.ReadDir(webDir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, "_test.go") {
			continue
		}
		if strings.HasSuffix(name, "_browser_test.go") {
			findings = append(findings, fmt.Sprintf("%s: browser test file belongs in internal/web/browsertest", name))
		}
		src, err := os.ReadFile(filepath.Join(webDir, name))
		if err != nil {
			return nil, err
		}
		for i, line := range strings.Split(string(src), "\n") {
			code := line
			if idx := strings.Index(code, "//"); idx >= 0 {
				code = code[:idx]
			}
			if webBrowserCodeRe.MatchString(code) {
				findings = append(findings, fmt.Sprintf("%s:%d references browser automation in internal/web; move browser tests to internal/web/browsertest: %s", name, i+1, strings.TrimSpace(line)))
			}
		}
	}
	pyDrivers, err := filepath.Glob(filepath.Join(webDir, "testdata", "*.py"))
	if err != nil {
		return nil, err
	}
	for _, p := range pyDrivers {
		findings = append(findings, fmt.Sprintf("testdata/%s: Python browser driver belongs in internal/web/browsertest/testdata/", filepath.Base(p)))
	}
	return findings, nil
}

func countWebTestLOC(webDir string) (int, error) {
	entries, err := os.ReadDir(webDir)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(webDir, e.Name()))
		if err != nil {
			return 0, err
		}
		total += bytes.Count(src, []byte{'\n'})
		if len(src) > 0 && src[len(src)-1] != '\n' {
			total++
		}
	}
	return total, nil
}

func checkWebTestLOCCap(webDir string, maxLOC int) (int, error) {
	loc, err := countWebTestLOC(webDir)
	if err != nil {
		return 0, err
	}
	if loc > maxLOC {
		return loc, fmt.Errorf("internal/web/*_test.go has %d lines, exceeding cap of %d; add new domain integration tests under internal/web/{browsertest,mcpweb,hostsweb,botsweb,workflowsweb,v2web} (using internal/web/webtest, webtest/app, or webtest/v2rig) instead of growing internal/web", loc, maxLOC)
	}
	return loc, nil
}

func TestCheckNoWebBrowserTests(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Clean package passes.
	if err := os.WriteFile(filepath.Join(dir, "ok_test.go"), []byte("package web\n// mentions playwright in a comment\nfunc TestOK(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if findings, err := checkNoWebBrowserTests(dir); err != nil || len(findings) != 0 {
		t.Fatalf("clean dir = %v, %v; want no findings", findings, err)
	}

	// Browser test filename is flagged.
	if err := os.WriteFile(filepath.Join(dir, "foo_browser_test.go"), []byte("package web\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Playwright invocation in code is flagged.
	if err := os.WriteFile(filepath.Join(dir, "pw_test.go"), []byte("package web\nfunc f() { _ = \"playwright\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Python browser driver under testdata/ is flagged.
	if err := os.MkdirAll(filepath.Join(dir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "testdata", "demo.py"), []byte("import playwright\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	findings, err := checkNoWebBrowserTests(dir)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(findings, "\n")
	for _, want := range []string{"foo_browser_test.go", "pw_test.go", "testdata/demo.py"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected finding for %s, got:\n%s", want, joined)
		}
	}
}

func TestCheckWebTestLOC(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a_test.go"), []byte("package web\nline2\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b_test.go"), []byte("package web\nno-trailing-newline"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "prod.go"), []byte("package web\n1\n2\n3\n4\n5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	loc, err := countWebTestLOC(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loc != 5 {
		t.Fatalf("countWebTestLOC = %d, want 5", loc)
	}
	if got, err := checkWebTestLOCCap(dir, 5); err != nil || got != 5 {
		t.Fatalf("checkWebTestLOCCap(cap=5) = %d, %v; want 5, nil", got, err)
	}
	if got, err := checkWebTestLOCCap(dir, 4); err == nil || got != 5 || !strings.Contains(err.Error(), "exceeding cap of 4") {
		t.Fatalf("checkWebTestLOCCap(cap=4) = %d, %v; want error mentioning exceeding cap of 4", got, err)
	}
}
