package web

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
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

// sitePages is what there is of each kind of page, with the addresses that name it.
type sitePages struct {
	pages                             map[string]string // by the route's pattern: a new page needs an address here
	workflow, run, proposal, schedule string
}

// seedSitePages makes something of every kind there is a page of.
func seedSitePages(t *testing.T, h http.Handler) sitePages {
	t.Helper()
	sendReport(t, h, wfReport())
	seedBotPages(t, h)
	wf := createWorkflow(t, h, workflow.Starting)
	run := startRun(t, h, wf, "Ship the thing")
	proposal := proposalForQuestion(t, h)
	_, _, schedule := createSchedule(t, h, sameOriginFetch, `{"workflowId":"`+wf+`","name":"Watch","input":"Watch.","every":"1h"}`)
	topic := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Feed","text":"Look"}`).Topic.ID
	sendSchedules(t, h, sampleSchedules)
	sendBatch(t, h, batch(true, "ep1", tentry(1, `{"type":"user_message","text":"go"}`)))

	pages := map[string]string{
		"/agent-tokens":                "/agent-tokens",
		"/settings":                    "/settings",
		"/queue":                       "/queue",
		"/queue/releases":              "/queue/releases",
		"/settings/pdw":                "/settings/pdw",
		"/proxy-secrets":               "/proxy-secrets",
		"/whats-new":                   "/whats-new",
		"/audit":                       "/audit",
		"/account":                     "/account",
		"/hosts":                       "/hosts",
		"/hosts/{host}/workspaces/new": "/hosts/host-1/workspaces/new",
		"/hosts/{host}/workspaces/{ws}/agents/new":   newAgentPath,
		"/hosts/{host}/agents/{agent}":               "/hosts/host-1/agents/" + agentA1,
		"/hosts/{host}/agents/{agent}/entries/{seq}": "/hosts/host-1/agents/" + agentA1 + "/entries/1",
		"/hosts/{host}/schedules/new":                "/hosts/host-1/schedules/new",
		"/hosts/{host}/schedules/{id}":               "/hosts/host-1/schedules/sch-nightly",
		"/schedules":                                 "/schedules",
		"/schedules/new":                             "/schedules/new",
		"/schedules/{id}":                            "/schedules/" + schedule,
		"/workflow-proposals":                        "/workflow-proposals",
		"/workflow-proposals/{id}":                   "/workflow-proposals/" + proposal,
		"/workflows":                                 "/workflows",
		"/workflows/email":                           "/workflows/email",
		"/workflows/voice-memos":                     "/workflows/voice-memos",
		"/workflows/{id}":                            "/workflows/" + wf,
		"/workflows/{id}/versions/{version}":         "/workflows/" + wf + "/versions/1",
		"/workflow-runs/{id}":                        "/workflow-runs/" + run,
		"/credentials":                               "/credentials",
		"/ssh-targets":                               "/ssh-targets",
		"/ended-runs/{day}":                          "/ended-runs/2026-12-25",
		"/usage":                                     "/usage",
		"/resources":                                 "/resources",
		"/bots":                                      "/bots",
		"/bots/{slug}":                               "/bots/chief",
		"/bots/{slug}/pages/{name}":                  "/bots/chief/pages/weekly-plan",
		"/bots/channels":                             "/bots/channels",
		"/bots/channels/{channel}":                   "/bots/channels/general",
		"/bots/{slug}/{channel}/{topic}":             "/bots/channels/general/" + topic,
		"/bots-next":                                 "/bots-next", // goes to /bots
		"/bots-next/{rest...}":                       "/bots-next/chief",
	}
	return sitePages{pages, wf, run, proposal, schedule}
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
	site := seedSitePages(t, h)
	pages, run, proposal, schedule := site.pages, site.run, site.proposal, site.schedule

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

// Every page works with the strict policy that PDW's review app brings: in Chromium nothing it does is stopped, and a
// script or handler put into it by someone does not run. Without the policy both do
// (testdata/strict_pages_browser.py). Skipped without uv or Chromium.
func TestStrictPagesBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	for name, origin := range map[string]string{"on": examplePDW, "off": ""} {
		if origin == "" && os.Getenv(StrictPagesEnv) != "" {
			continue // no app is without it then
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := dbtest.New(t)
			srv := httptest.NewUnstartedServer(nil)
			t.Cleanup(srv.Close)
			base := "http://" + srv.Listener.Addr().String()
			h := newServer(t, d, d.Owner, "test", func(c *Config) {
				c.PublicURL, c.PDWReviewOrigin, c.PDWAccount, c.EmbedSigningKey = base, origin, "someone", []byte("test-embed-signing-key-32-bytes!!")
				c.AssemblyAIKey = "throwaway"
			})
			site := seedSitePages(t, h)
			srv.Config.Handler = anon(h)
			srv.Start()
			paths := []string{"/gmail/callback", "/nothing-here", "/bots/nobody", "/whats-new/media/bots-one-tap-signoff.png", "/icon.svg",
				"/workflow-runs/" + site.run + "?embed=1", "/workflow-proposals/" + site.proposal + "?embed=1", "/bots?about=1",
				"/embed/workflow-proposals/" + site.proposal, "/embed/signoffs/" + site.run}
			for _, path := range site.pages {
				paths = append(paths, path)
			}
			if origin != "" {
				paths = append(paths, pdwSigninPath)
			}
			slices.Sort(paths)
			list, _ := json.Marshal(paths)
			_, out, err := runner.RunDriver(t.Context(), filepath.Join("testdata", "strict_pages_browser.py"), base, h.cookie.Name, h.cookie.Value, name, string(list))
			if err != nil {
				t.Fatal(err)
			}
			t.Log(out)
		})
	}
}
