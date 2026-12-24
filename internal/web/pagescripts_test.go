package web

import (
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

var (
	scriptOpenRe    = regexp.MustCompile(`<script\b[^>]*>`)
	inlineHandlerRe = regexp.MustCompile(`<[a-zA-Z][^>]*\son[a-z]+\s*=`)
)

// TestTemplatesHaveNoExecutableInlineScripts ensures every HTML template keeps executable code in
// TypeScript modules bundled into internal/web/dist/ (only external src= scripts and
// type="application/json" data islands are allowed in templates, and no inline on* handlers).
func TestTemplatesHaveNoExecutableInlineScripts(t *testing.T) {
	t.Parallel()
	paths, err := fs.Glob(sourceFiles, "*.html")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("no HTML templates found")
	}
	for _, p := range paths {
		raw, err := sourceFiles.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, tag := range scriptOpenRe.FindAllString(string(raw), -1) {
			if strings.Contains(tag, "src=") || strings.Contains(tag, `type="application/json"`) {
				continue
			}
			t.Errorf("%s has executable inline script tag %q", p, tag)
		}
		for _, tag := range inlineHandlerRe.FindAllString(string(raw), -1) {
			t.Errorf("%s has an inline event handler in %q", p, tag)
		}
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
