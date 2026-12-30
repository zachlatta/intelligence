package web

import (
	"io/fs"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	scriptOpenRe    = regexp.MustCompile(`(?i)<script\b[^>]*>`)
	inlineHandlerRe = regexp.MustCompile(`(?i)<[a-z][^<>]*\son[a-z]+\s*=|(?:href|src|action)\s*=\s*["']?\s*javascript:`)
)

// TestTemplatesHaveNoExecutableInlineScripts ensures every page, whether a template or written in Go, keeps
// executable code in files of its own: only external src= scripts and type="application/json" data islands are
// allowed, and no inline on* handlers or javascript: addresses. The strict page policy (strictPolicy) stops
// the rest.
func TestTemplatesHaveNoExecutableInlineScripts(t *testing.T) {
	t.Parallel()
	seen := map[string]int{} // script tags, by the kind of file
	err := fs.WalkDir(sourceFiles, ".", func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		ext := filepath.Ext(path)
		if e.IsDir() || ext != ".html" && ext != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		// the documents of MCP Apps, which are served in an opaque origin with a policy of their own
		if path == "mcpapp/review.html" || path == "pdw_review.go" {
			return nil
		}
		raw, err := sourceFiles.ReadFile(path)
		if err != nil {
			return err
		}
		for _, tag := range scriptOpenRe.FindAllString(string(raw), -1) {
			seen[ext]++
			if !strings.Contains(tag, " src=") && !strings.Contains(tag, `type="application/json"`) {
				t.Errorf("%s has executable inline script tag %q", path, tag)
			}
		}
		for _, tag := range inlineHandlerRe.FindAllString(string(raw), -1) {
			t.Errorf("%s has an inline event handler or javascript: address in %q", path, tag)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen[".html"] == 0 || seen[".go"] == 0 {
		t.Errorf("script tags read: %v, want some in templates and in Go", seen)
	}
}

func TestPageScriptsAreServed(t *testing.T) {
	t.Parallel()
	h := dictationServer(t, "", "")
	for _, path := range []string{
		"/proposalsbadge.js",
		"/archive.js",
		"/email.js",
		"/hosts.js",
		"/account.js",
		"/proposals.js",
		"/schedules.js",
		"/spawn.js",
		"/transcript.js",
		"/workflows_list.js",
		"/workflows_editor.js",
		"/workflows_run.js",
	} {
		rec := get(t, h, path, nil)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/javascript") ||
			rec.Header().Get("ETag") == "" || rec.Body.Len() == 0 {
			t.Errorf("%s: %d %q etag=%q len=%d", path, rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("ETag"), rec.Body.Len())
		}
	}
}
