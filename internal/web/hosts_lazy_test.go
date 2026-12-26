package web

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	docsAgentsPath = "/hosts/host-1/workspaces/w-docs/agents"
	idlePath       = "/hosts/host-1/idle-workspaces"
)

// The page holds the agents of the workspaces that start open. A closed workspace is its summary, and
// the workspaces without agents are their count, until the reader opens them.
func TestHostsPageLeavesOutWhatIsFolded(t *testing.T) {
	t.Parallel()
	h := reported(t)
	page := okPage(t, h, "/hosts")
	for _, want := range []string{
		`>Fix the &lt;b&gt;login&lt;/b&gt; page</a>`, ">Audit</a>", // w-app starts open
		`<span class="name">Docs</span>`, `<span class="meta">1 idle</span>`, `href="/hosts/host-1/workspaces/w-docs/agents/new"`,
		`data-archive="workspace" data-host="host-1" data-id="w-docs" data-name="Docs" data-agents="1" data-running="0" data-dirty=""`,
		"1 workspace without agents", `<div id="tree">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page misses %q", want)
		}
	}
	for _, folded := range []string{"Write notes", "a2000000", "Quiet checkout", "w-idle"} {
		if strings.Contains(page, folded) {
			t.Errorf("the page holds %q, which is folded away", folded)
		}
	}
	// Rows laid out late would move a link to a host, or a reload, where the browser does not hold its place.
	if strings.Contains(page, "content-visibility") {
		t.Error("the page puts off laying out its rows")
	}
	if tag := detailsTag(page, "ws-host-1-w-docs"); !strings.Contains(tag, `data-lazy="agents" data-host="host-1" data-workspace="w-docs"`) {
		t.Errorf("a closed workspace does not say what to load: %q", tag)
	}
	if tag := detailsTag(page, "ws-host-1-w-app"); strings.Contains(tag, "data-lazy") {
		t.Errorf("an open workspace has its agents already: %q", tag)
	}
	if tag := detailsTag(page, "idle-host-1"); !strings.Contains(tag, `data-lazy="idle" data-host="host-1"`) {
		t.Errorf("the workspaces without agents do not say what to load: %q", tag)
	}
}

func TestAWorkspacesAgentsLoadOnTheirOwn(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	rep := sampleReport
	rep.Paseo.Agents = slices.Clone(sampleReport.Paseo.Agents)
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "a4000000-0000-4000-8000-000000000004", WorkspaceID: "w-docs",
		ParentID: "a2000000-0000-4000-8000-000000000002", Title: "Check <i>notes</i>", Status: "idle", CreatedAt: t0})
	sendReport(t, h, rep)
	needsExec(t, d, `INSERT INTO agent_minutes (host, agent_id, minute, mem_max)
		VALUES ('host-1', 'a2000000-0000-4000-8000-000000000002', date_trunc('minute', now()), 1610612736)`)
	rec := get(t, h, docsAgentsPath, nil)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET %s = %d %v", docsAgentsPath, rec.Code, rec.Header())
	}
	list := rec.Body.String()
	for _, want := range []string{`href="/hosts/host-1/agents/a2000000-0000-4000-8000-000000000002"`, ">Write notes</a>", "gpt-6.1-sol · 1.5 GB", `class="status st-idle"`,
		`data-archive="agent" data-host="host-1" data-id="a2000000-0000-4000-8000-000000000002" data-name="Write notes" data-running="0"`,
		`<li class="sub">`, "Check &lt;i&gt;notes&lt;/i&gt;"} {
		if !strings.Contains(list, want) {
			t.Errorf("the workspace's agents miss %q:\n%s", want, list)
		}
	}
	if strings.Count(list, "<li") != 2 || strings.Contains(list, "<html") || strings.Contains(list, "login") {
		t.Errorf("want this workspace's two agents alone:\n%s", list)
	}
}

func TestWorkspacesWithoutAgentsLoadOnTheirOwn(t *testing.T) {
	t.Parallel()
	h := reported(t)
	list := okPage(t, h, idlePath)
	for _, want := range []string{"Quiet checkout", `href="/hosts/host-1/workspaces/w-idle/agents/new"`,
		`data-archive="workspace" data-host="host-1" data-id="w-idle" data-name="Quiet checkout" data-agents="0" data-running="0" data-dirty=""`} {
		if !strings.Contains(list, want) {
			t.Errorf("the workspaces without agents miss %q:\n%s", want, list)
		}
	}
	if strings.Count(list, "<li") != 1 || strings.Contains(list, "Docs") {
		t.Errorf("want the one workspace without agents alone:\n%s", list)
	}
}

func TestFoldedListsAreTheAccountsOwn(t *testing.T) {
	t.Parallel()
	h := reported(t)
	ts := h.(*testServer)
	asBob := sessionFor(t, ts.store, extraAccountFor(t, ts, "bob"))
	for _, path := range []string{docsAgentsPath, idlePath} {
		if rec := call(t, h, http.MethodGet, path, "", nil, asBob); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "host-1") {
			t.Errorf("another account's GET %s = %d %s, want 404", path, rec.Code, rec.Body)
		}
		if rec := get(t, anon(h), path, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("signed out, GET %s = %d, want 401", path, rec.Code)
		}
	}
	for _, path := range []string{"/hosts/host-1/workspaces/w-nope/agents", "/hosts/nohost/workspaces/w-docs/agents", "/hosts/nohost/idle-workspaces"} {
		if rec := get(t, h, path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}

func TestHostsTreeScript(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/hosts_tree.test.ts", "")
}
