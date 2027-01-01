package web

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// pageRoutes are the patterns that mux serves through app.page, read from this package's source: the ones
// whose handler calls it, or uses a variable that was made with it. missed counts the calls no route uses.
func pageRoutes(t *testing.T) (routes []string, missed int) {
	t.Helper()
	fset := token.NewFileSet()
	entries, err := sourceFiles.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	isPage := func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "page" {
			return false
		}
		x, ok := sel.X.(*ast.Ident)
		return ok && x.Name == "a"
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		calls, used := 0, map[token.Pos]bool{}
		made := map[string]token.Pos{} // a variable made with page, and the call
		ast.Inspect(file, func(n ast.Node) bool {
			if isPage(n) {
				calls++
			}
			if as, ok := n.(*ast.AssignStmt); ok && len(as.Lhs) == 1 && len(as.Rhs) == 1 && isPage(as.Rhs[0]) {
				if v, ok := as.Lhs[0].(*ast.Ident); ok {
					made[v.Name] = as.Rhs[0].Pos()
				}
			}
			return true
		})
		ast.Inspect(file, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok || len(c.Args) != 2 {
				return true
			}
			if sel, ok := c.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle" {
				return true
			}
			page := false
			ast.Inspect(c.Args[1], func(n ast.Node) bool {
				if isPage(n) {
					page, used[n.Pos()] = true, true
				}
				if v, ok := n.(*ast.Ident); ok && made[v.Name] != token.NoPos {
					page, used[made[v.Name]] = true, true
				}
				return true
			})
			if !page {
				return true
			}
			patterns := evalRoutePattern(c.Args[0], constantsOnly)
			if len(patterns) == 0 {
				t.Errorf("%s: a page's pattern that this test cannot read", fset.Position(c.Pos()))
			}
			routes = append(routes, patterns...)
			return true
		})
		missed += calls - len(used)
	}
	return routes, missed
}

// The pictures a page may ask for, word for word: testPagePolicies takes what it wants from strictPolicy itself.
func TestStrictPolicyShowsPicturesOfTheFileSharesAlone(t *testing.T) {
	t.Parallel()
	if off := strictPolicy(Config{}); off != "" {
		t.Errorf("without PDW's review app the policy is %q, want none", off)
	}
	const want = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
		"img-src 'self' data: blob: https://files.hackclub.com https://files.zachlatta.com; " +
		"media-src 'self' blob:; font-src 'self'; manifest-src 'self'; worker-src 'self'; connect-src 'self' https://pdw.example.com; " +
		"frame-src 'self'; form-action 'self'; base-uri 'none'; object-src 'none'; frame-ancestors 'self'"
	if got := strictPolicy(Config{PDWReviewOrigin: "https://pdw.example.com"}); got != want {
		t.Errorf("strict policy\n got %s\nwant %s", got, want)
	}
}

// Every signed-in page, and the sign-in page, may be framed by this site's own pages alone, and Settings by
// none. The panels under /embed/ are made to be framed by other apps, and say so.
//
// While PDW's review app is on, each of them also has the strict policy, and so does every other answer but
// the few with a policy of their own.
func TestPagesAreFramedOnlyByThisSite(t *testing.T) {
	t.Parallel()
	for name, origin := range map[string]string{"PDW review off": "", "PDW review on": "https://pdw.example.com"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testPagePolicies(t, origin)
		})
	}
}

func testPagePolicies(t *testing.T, pdw string) {
	h, _ := dbServerWithPublicURL(t, "https://intelligence.example.com", func(c *Config) { c.PDWReviewOrigin, c.PDWAccount = pdw, "someone" })
	strict := strictPolicy(Config{PDWReviewOrigin: pdw})
	policy := func(who string) string {
		if strict == "" {
			return "frame-ancestors " + who
		}
		return strings.Replace(strict, "frame-ancestors 'self'", "frame-ancestors "+who, 1)
	}
	site := webtest.SeedSitePages(t, h)
	pages, run, proposal, schedule := site.Pages, site.Run, site.Proposal, site.Schedule

	framing := func(t *testing.T, header http.Header, csp, xfo string) {
		t.Helper()
		if got := header.Values("Content-Security-Policy"); len(got) != 1 || got[0] != csp {
			t.Errorf("Content-Security-Policy = %q, want %q", got, csp)
		}
		if got := header.Values("X-Frame-Options"); len(got) != 1 || got[0] != xfo {
			t.Errorf("X-Frame-Options = %q, want %q", got, xfo)
		}
	}
	const same = "SAMEORIGIN"
	self := policy("'self'")

	routes, missed := pageRoutes(t)
	if missed != 0 || len(routes) != len(pages) {
		t.Errorf("%d routes and %d addresses of pages, and %d calls of app.page that no route was seen to use", len(routes), len(pages), missed)
	}
	for _, route := range routes {
		pattern, ok := strings.CutPrefix(route, "GET ")
		path := pages[pattern]
		if !ok || path == "" {
			t.Errorf("%s has no address in this test", route)
			continue
		}
		t.Run(pattern, func(t *testing.T) {
			csp, xfo := self, same
			if pattern == "/settings" {
				csp, xfo = policy("'none'"), "DENY"
			}
			want := http.StatusOK
			if strings.HasPrefix(pattern, "/bots-next") || pattern == "/credentials" {
				want = http.StatusFound
			}
			in := get(t, h, path, nil)
			if in.Code != want {
				t.Errorf("signed in, %s = %d, want %d", path, in.Code, want)
			}
			framing(t, in.Header(), csp, xfo)
			out := get(t, anon(h), path, nil)
			if out.Code != http.StatusSeeOther {
				t.Errorf("signed out, %s = %d, want a redirect to sign in", path, out.Code)
			}
			framing(t, out.Header(), self, same)
		})
	}
	for name, path := range map[string]string{
		"sign-in":          "/login",
		"static Bots page": "/bots-shell",
		"embedded run":     "/workflow-runs/" + run + "?embed=1",
		"embedded request": "/workflow-proposals/" + proposal + "?embed=1",
	} {
		t.Run(name, func(t *testing.T) {
			rec := get(t, h, path, nil)
			if rec.Code != http.StatusOK {
				t.Errorf("%s = %d", path, rec.Code)
			}
			framing(t, rec.Header(), self, same)
		})
	}
	for _, path := range []string{"/embed/workflow-proposals/" + proposal, "/embed/workflow-schedules/" + schedule, "/embed/agent-tokens/" + proposal, "/embed/signoffs/" + run} {
		rec := get(t, anon(h), path, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("%s = %d", path, rec.Code)
		}
		if got := rec.Header().Get("X-Frame-Options"); got != "" {
			t.Errorf("%s: X-Frame-Options = %q, want none", path, got)
		}
		if got := rec.Header().Get("Content-Security-Policy"); strings.Contains(got, "frame-ancestors") {
			t.Errorf("%s: Content-Security-Policy = %q, want no limit on who frames it", path, got)
		}
	}
	// Everything else of this origin: files, data, errors, an unknown address, the page of Google's sign-in.
	for path, code := range map[string]int{
		"/sw.js": 200, "/bots_next.js": 200, "/ui.css": 200, "/icon.svg": 200, "/manifest.webmanifest": 200, "/whats-new/media/nothing.png": 404, "/nothing-here": 404,
		"/api/hosts": 200, "/api/sql": 403, "/gmail/callback": 200, "/": 302, "/embed/embed.js": 200, "/bots/nobody": 404, "/healthz": 200,
	} {
		rec := get(t, h, path, nil)
		if rec.Code != code && path != "/healthz" && path != "/api/sql" {
			t.Errorf("%s = %d, want %d", path, rec.Code, code)
		}
		want := strict
		if path == "/bots/nobody" {
			want = self
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != want {
			t.Errorf("%s: Content-Security-Policy = %q, want %q", path, got, want)
		}
		if pdw != "" && rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s may be read as a script whatever it is", path)
		}
	}
	// The policies of their own: the review panels, which run only this origin's files, and the frames of MCP
	// Apps, whose scripts are inline and run in an opaque origin, with no storage and nowhere to send to.
	for _, path := range []string{"/embed/workflow-proposals/" + proposal, "/embed/signoffs/" + run} {
		if got := get(t, anon(h), path, nil).Header().Get("Content-Security-Policy"); !strings.HasPrefix(got, "default-src 'none'; script-src 'self'; ") {
			t.Errorf("%s: Content-Security-Policy = %q", path, got)
		}
	}
	frames := []string{"/api/bots/mcp/resource?server=intelligence&uri=ui://intelligence/review"}
	if pdw != "" {
		frames = append(frames, "/api/bots/mcp/resource?server=pdw&uri=ui://pdw/mutation-review")
	}
	for _, path := range frames {
		if got := get(t, h, path, nil).Header().Get("Content-Security-Policy"); !strings.HasPrefix(got, "sandbox allow-scripts allow-forms; default-src 'none'; ") || !strings.Contains(got, "connect-src 'none'") {
			t.Errorf("%s: Content-Security-Policy = %q", path, got)
		}
	}
}
