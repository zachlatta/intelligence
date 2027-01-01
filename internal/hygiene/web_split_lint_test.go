//go:build lint

package hygiene

import (
	"path/filepath"
	"testing"
)

// Keep internal/web free of Playwright/Chromium browser tests so make test-host can run browser
// coverage solely in internal/web/browsertest without compiling the internal/web test binary.
func TestNoBrowserTestsInInternalWeb(t *testing.T) {
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	findings, err := checkNoWebBrowserTests(filepath.Join(root, "internal", "web"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Errorf("internal/web/%s", f)
	}
}

// Cap internal/web/*_test.go total lines so the package cannot silently regrow into a monolithic
// single-threaded -race compile bottleneck (it peaked at ~140.4k LOC before splitting into
// browsertest, mcpweb, hostsweb, botsweb, workflowsweb, and v2web). Place new domain integration
// tests in the matching internal/web/*web subpackage using internal/web/webtest, webtest/app, or
// webtest/v2rig.
func TestInternalWebTestLOCCap(t *testing.T) {
	t.Parallel()
	const maxInternalWebTestLOC = 109000
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkWebTestLOCCap(filepath.Join(root, "internal", "web"), maxInternalWebTestLOC); err != nil {
		t.Error(err)
	}
}
