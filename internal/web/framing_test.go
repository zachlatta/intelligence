package web

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"strings"
	"testing"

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
func TestPagesAreFramedOnlyByThisSite(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intelligence.example.com")
	sendReport(t, h, wfReport())
	seedBotPages(t, h)
	wf := createWorkflow(t, h, workflow.Starting)
	run := startRun(t, h, wf, "Ship the thing")
	proposal := proposalForQuestion(t, h)
	_, _, schedule := createSchedule(t, h, sameOriginFetch, `{"workflowId":"`+wf+`","name":"Watch","input":"Watch.","every":"1h"}`)
	topic := ownerPosts(t, h, "/api/comms/topics", `{"channel":"general","topic":"Feed","text":"Look"}`).Topic.ID
	sendSchedules(t, h, sampleSchedules)
	sendBatch(t, h, batch(true, "ep1", tentry(1, `{"type":"user_message","text":"go"}`)))

	framing := func(t *testing.T, header http.Header, csp, xfo string) {
		t.Helper()
		if got := header.Values("Content-Security-Policy"); len(got) != 1 || got[0] != csp {
			t.Errorf("Content-Security-Policy = %q, want %q", got, csp)
		}
		if got := header.Values("X-Frame-Options"); len(got) != 1 || got[0] != xfo {
			t.Errorf("X-Frame-Options = %q, want %q", got, xfo)
		}
	}
	const self, same = "frame-ancestors 'self'", "SAMEORIGIN"

	// An address of each page there is. A new page needs one here.
	pages := map[string]string{
		"/agent-tokens":                "/agent-tokens",
		"/settings":                    "/settings",
		"/queue":                       "/queue",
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
				csp, xfo = "frame-ancestors 'none'", "DENY"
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
}
