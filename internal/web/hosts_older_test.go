package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const olderPath = "/hosts/host-1/older-workspaces"

// closedFleet is host-1 with n closed workspaces, ws-000 the one with the newest activity, and one
// each that is running, needs attention, and is a worktree with changes, all older than those.
func closedFleet(n int) hostclient.Report {
	rep := hostclient.Report{Name: "host-1", CollectedAt: t0, Version: "v", Paseo: hostclient.PaseoStatus{Connected: true}}
	add := func(id string, ago time.Duration, change func(*hostclient.Workspace, *hostclient.Agent)) {
		w := hostclient.Workspace{ID: id, Name: "Example " + id, Kind: "worktree", Status: "done", Directory: "/w/" + id, Project: "example/<b>repo</b>"}
		// made in the opposite order of their activity
		a := hostclient.Agent{ID: "agent-" + id, WorkspaceID: id, Title: "Agent of " + id, Status: "idle",
			CreatedAt: t0.Add(ago - 10000*time.Hour), UpdatedAt: t0.Add(-ago)}
		if change != nil {
			change(&w, &a)
		}
		rep.Paseo.Workspaces, rep.Paseo.Agents = append(rep.Paseo.Workspaces, w), append(rep.Paseo.Agents, a)
	}
	add("run", 9000*time.Hour, func(_ *hostclient.Workspace, a *hostclient.Agent) { a.Status = "running" })
	add("attention", 9000*time.Hour, func(_ *hostclient.Workspace, a *hostclient.Agent) { a.RequiresAttention = true })
	add("dirty", 9000*time.Hour, func(w *hostclient.Workspace, _ *hostclient.Agent) { w.Dirty = true })
	for i := range n {
		add(fmt.Sprintf("ws-%03d", (i*13)%n), time.Duration((i*13)%n)*time.Hour, nil) // n is not a multiple of 13
	}
	return rep
}

var wsRowID = regexp.MustCompile(`<details class="ws" id="ws-host-1-([^"]+)"`)

func rowIDs(html string) []string {
	var out []string
	for _, m := range wsRowID.FindAllStringSubmatch(html, -1) {
		out = append(out, m[1])
	}
	return out
}

func numbered(from, to int) []string {
	var out []string
	for i := from; i < to; i++ {
		out = append(out, fmt.Sprintf("ws-%03d", i))
	}
	return out
}

func TestHostsPageFoldsOlderClosedWorkspaces(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, closedFleet(20))
	page := okPage(t, h, "/hosts")
	if strings.Contains(page, "older closed") || len(rowIDs(page)) != 23 {
		t.Errorf("20 closed workspaces need no fold: %v", rowIDs(page))
	}
	sendReport(t, h, closedFleet(21))
	if page := okPage(t, h, "/hosts"); !strings.Contains(page, "1 older closed workspace<") {
		t.Error("the page does not count its one older closed workspace")
	}

	sendReport(t, h, closedFleet(250))
	page = okPage(t, h, "/hosts")
	rows := rowIDs(page)
	if len(rows) != 23 || !slices.Contains(rows[:2], "run") || !slices.Contains(rows[:2], "attention") {
		t.Fatalf("want the two open workspaces first, then the changed one and the 20 newest: %v", rows)
	}
	// The one with changes is as old as can be, and stays.
	if want := append(numbered(0, 20), "dirty"); !slices.Equal(rows[2:], want) {
		t.Errorf("closed workspaces = %v, want %v", rows[2:], want)
	}
	if tag := detailsTag(page, "older-host-1"); !strings.Contains(tag, `data-lazy="older" data-host="host-1"`) || strings.Contains(tag, " open") {
		t.Errorf("older workspaces' row = %q", tag)
	}
	if !strings.Contains(page, "230 older closed workspaces<") || strings.Contains(page, "Example ws-020") {
		t.Error("want the 230 others as a count alone")
	}
}

func TestOlderWorkspacesLoadAPageAtATime(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, closedFleet(250)) // ws-020 to ws-249 are older
	for _, c := range []struct {
		query    string
		from, to int
		more     string
	}{
		{"", 20, 120, "Show 100 more"},
		{"?offset=100", 120, 220, "Show 30 more"},
		{"?offset=200", 220, 250, ""},
		{"?offset=230", 250, 250, ""},
		{"?offset=9999", 250, 250, ""},
		{"?limit=150", 20, 170, "Show 80 more"},
		{"?limit=9223372036854775807&offset=1", 21, 250, ""},
		{"?through=ws-030", 20, 120, "Show 100 more"},
		{"?through=ws-119", 20, 120, "Show 100 more"},
		{"?through=ws-120", 20, 220, "Show 30 more"},
		{"?through=ws-249", 20, 250, ""},
		{"?through=nope", 20, 120, "Show 100 more"},
		{"?offset=-4&limit=-1", 20, 120, "Show 100 more"},
		{"?offset=x&limit=y", 20, 120, "Show 100 more"},
	} {
		list := okPage(t, h, olderPath+c.query)
		if got := rowIDs(list); !slices.Equal(got, numbered(c.from, c.to)) {
			t.Errorf("%s: got %v, want ws-%03d up to ws-%03d", c.query, got, c.from, c.to)
		}
		if c.more == "" && strings.Contains(list, "data-more") || c.more != "" && !strings.Contains(list, ">"+c.more+"</button>") {
			t.Errorf("%s: want the button %q", c.query, c.more)
		}
	}
	list := okPage(t, h, olderPath)
	for _, want := range []string{`id="ws-host-1-ws-020" data-lazy="agents" data-host="host-1" data-workspace="ws-020"`,
		`data-archive="workspace" data-host="host-1" data-id="ws-020" data-name="Example ws-020" data-agents="1" data-running="0" data-dirty=""`,
		`href="/hosts/host-1/workspaces/ws-020/agents/new"`, "example/&lt;b&gt;repo&lt;/b&gt;", `<span class="meta">1 idle</span>`} {
		if !strings.Contains(list, want) {
			t.Errorf("an older workspace's row misses %q", want)
		}
	}
	for _, not := range []string{"Agent of", "<html", " open", "<b>repo", "id=\"ws-host-1-run\"", "id=\"ws-host-1-dirty\""} {
		if strings.Contains(list, not) {
			t.Errorf("the older workspaces hold %q", not)
		}
	}
}

func TestOlderWorkspacesAreTheAccountsOwn(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rep := closedFleet(30)
	awkward := `a/b %2F#?é&"<x>`
	for i := range rep.Paseo.Workspaces {
		if rep.Paseo.Workspaces[i].ID == "ws-025" { // an older one
			rep.Paseo.Workspaces[i].ID, rep.Paseo.Agents[i].WorkspaceID = awkward, awkward
		}
	}
	sendReport(t, h, rep)
	ts := h.(*testServer)
	asBob := sessionFor(t, ts.store, extraAccountFor(t, ts, "bob"))
	if rec := call(t, h, http.MethodGet, olderPath, "", nil, asBob); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "ws-") {
		t.Errorf("another account's GET = %d %s, want 404", rec.Code, rec.Body)
	}
	if rec := get(t, anon(h), olderPath, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("signed out, GET = %d, want 401", rec.Code)
	}
	if rec := get(t, h, "/hosts/nohost/older-workspaces", nil); rec.Code != http.StatusNotFound {
		t.Errorf("no such host: %d, want 404", rec.Code)
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		if rec := call(t, h, method, olderPath, "", sameOriginFetch); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s = %d, want 405", method, rec.Code)
		}
	}
	list := okPage(t, h, olderPath+"?through="+url.QueryEscape(awkward))
	if !strings.Contains(list, `data-workspace="a/b %2F#?é&amp;&#34;&lt;x&gt;"`) || strings.Contains(list, "<x>") {
		t.Errorf("an awkward id is not escaped:\n%s", list)
	}
	if agents := okPage(t, h, "/hosts/host-1/workspaces/"+url.PathEscape(awkward)+"/agents"); strings.Count(agents, "<li") != 1 {
		t.Errorf("an awkward id's agents = %s", agents)
	}
}

// The page and the older workspaces take as many queries for many workspaces as for few.
func TestHostsQueriesDoNotGrowWithWorkspaces(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sent := &sentQueries{}
	pool := tracedPool(t, d, sent)
	v := viewer{pool: pool, reg: fleet.New(pool)}
	count := func(page http.HandlerFunc) int {
		sent.sent = nil
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.SetPathValue("host", "host-1")
		rec := httptest.NewRecorder()
		page(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ws-020") && !strings.Contains(rec.Body.String(), "older closed") {
			t.Fatal(pageProblem(rec))
		}
		return len(sent.sent)
	}
	cfg := Config{Now: func() time.Time { return t0 }}
	pages := map[string]http.HandlerFunc{"/hosts": homePage(cfg, v), olderPath: olderWorkspacesList(v.reg)}
	few := map[string]int{}
	sendReport(t, h, closedFleet(22))
	for path, page := range pages {
		few[path] = count(page)
	}
	sendReport(t, h, closedFleet(250))
	for path, page := range pages {
		if many := count(page); many != few[path] || many == 0 {
			t.Errorf("%s: %d queries for few workspaces, %d for many", path, few[path], many)
		}
	}
}
