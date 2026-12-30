package botsweb

import (
	"net/http"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The page the service worker keeps has nothing of an account in it, is the same signed in or out, and is the
// page GET /bots sends otherwise: its scripts, styles and page switcher. Each file is asked for by its content,
// which the server answers with, or with nothing.
func TestBotsShellIsStaticAndNamesItsFiles(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = "throwaway" })
	seedBotPages(t, h)
	in, out := get(t, h, "/bots-shell", nil), get(t, anon(h), "/bots-shell", nil)
	page := out.Body.String()
	if in.Code != http.StatusOK || out.Code != http.StatusOK || in.Body.String() != page {
		t.Fatalf("signed in %d, out %d; the same: %v", in.Code, out.Code, in.Body.String() == page)
	}
	if got := out.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control %q", got)
	}
	if got := out.Result().Cookies(); len(got) > 0 {
		t.Errorf("it sets cookies: %v", got)
	}
	for _, private := range []string{"Chief", "chief", "Helper", "bots-next-data", "Weekly"} {
		if strings.Contains(page, private) {
			t.Errorf("the static page says %q", private)
		}
	}
	if !strings.Contains(page, `<div id="bots-next" data-offline-shell="1"></div>`) {
		t.Error("the app cannot tell that it is the static page")
	}

	files := regexp.MustCompile(`(?:src|href)="(/[\w.-]+\.(?:js|css))(\?shell=[0-9a-f]{16})?"`)
	names := func(page string) (out []string, versioned int) {
		for _, m := range files.FindAllStringSubmatch(page, -1) {
			out = append(out, m[1])
			if m[2] != "" {
				versioned++
			}
		}
		return out, versioned
	}
	want, _ := names(get(t, h, "/bots", nil).Body.String())
	// The static shell alone paints saved messages while the full app starts.
	if !strings.Contains(page, `<script src="/bots_saved.js?shell=`) {
		t.Error("no script to show the saved messages before the app starts")
	}
	want = append(want, "/bots_saved.js")
	got, versioned := names(page)
	first, rest, ok := strings.Cut(page, "</script>")
	if !ok || !strings.Contains(first, "/bots_saved.js?") || !strings.Contains(rest, "/bots_next.js?") {
		t.Error("the static page should be able to show the saved rows before requesting the app")
	}
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(got, " ") != strings.Join(want, " ") || versioned != len(got) || len(got) < 10 {
		t.Errorf("the static page has the files %v (%d by content), the page of today %v", got, versioned, want)
	}
	for _, m := range files.FindAllStringSubmatch(page, -1) {
		for _, gzip := range []string{"", "gzip"} {
			rec := get(t, anon(h), m[1]+m[2], map[string]string{"Accept-Encoding": gzip})
			if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
				t.Errorf("%s%s = %d, Cache-Control %q", m[1], m[2], rec.Code, rec.Header().Get("Cache-Control"))
			}
			if rec = get(t, anon(h), m[1]+"?shell=0123456789abcdef", map[string]string{"Accept-Encoding": gzip}); rec.Code != http.StatusNotFound {
				t.Errorf("%s of another version = %d, want 404", m[1], rec.Code)
			}
		}
		if rec := get(t, anon(h), m[1], nil); rec.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%s by its name alone has Cache-Control %q", m[1], rec.Header().Get("Cache-Control"))
		}
	}
}
