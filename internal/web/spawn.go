package web

import (
	_ "embed"
	"html/template"
	"net/http"
	"regexp"
	"strconv"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// commandProgressSQL is how the spawn pages follow their command, through the read-only SQL API
// ($ID is the command's id): its status and error, what it made, and whether the host has
// reported the agent yet (its transcript page has something to show).
const commandProgressSQL = `SELECT c.status, c.error, coalesce(c.result ->> 'workspaceId', '') AS workspace_id,
	coalesce(c.result ->> 'agentId', '') AS agent_id,
	EXISTS (SELECT 1 FROM agents a WHERE a.host = c.host AND a.id = c.result ->> 'agentId') AS reported
	FROM commands c WHERE c.id = '$ID'`

// spawnAgent is an agent the spawn forms start with.
type spawnAgent struct{ Provider, Model, Thinking, Mode string }

// newAgent is the fleet's default agent: Opus, medium thinking, no permission prompts, since
// nobody watches its terminal. Its model is the fallback when the host lists no newer Opus.
var newAgent = spawnAgent{"claude", "claude-opus-5-5", "medium", "bypassPermissions"}

// opusIDRe is a Claude Opus release's Paseo id with its major and minor version, such as
// claude-opus-5-6; variants ([1m]) and bare majors (claude-opus-5) do not match.
var opusIDRe = regexp.MustCompile(`^claude-opus-(\d+)-(\d+)$`)

// defaultAgent is newAgent on the newest Opus the host's Paseo lists for claude, so a new Opus
// release becomes the default once the host can run it, and a host that cannot keeps newAgent's.
func defaultAgent(b fleet.Host) spawnAgent {
	agent := newAgent
	best := [2]int{-1, -1}
	for _, p := range b.Report.Paseo.Providers {
		if p.Name != agent.Provider {
			continue
		}
		for _, m := range p.Models {
			sub := opusIDRe.FindStringSubmatch(m.ID)
			if sub == nil {
				continue
			}
			major, err1 := strconv.Atoi(sub[1])
			minor, err2 := strconv.Atoi(sub[2])
			if err1 != nil || err2 != nil {
				continue
			}
			if major > best[0] || (major == best[0] && minor > best[1]) {
				best, agent.Model = [2]int{major, minor}, m.ID
			}
		}
	}
	return agent
}

var thinkingLevels = []string{"low", "medium", "high", "xhigh", "max"}

//go:embed spawn.html
var spawnHTML string

//go:embed account.html
var accountHTML string

var spawnTmpl = template.Must(template.New("spawn").Funcs(localFuncs).Funcs(template.FuncMap{"short": short, "ago": ago}).
	Parse(spawnHTML + layoutHTML + accountHTML))

func render(w http.ResponseWriter, name string, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := spawnTmpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func hostNamed(reg *fleet.Registry, r *http.Request, name string) (fleet.Host, bool, error) {
	list, err := reg.ListWithoutEntryCounts(r.Context())
	for _, b := range list {
		if b.Report.Name == name {
			return b, true, err
		}
	}
	return fleet.Host{}, false, err
}

func availableProviders(b fleet.Host) []string {
	var out []string
	for _, p := range b.Report.Paseo.Providers {
		if p.Available {
			out = append(out, p.Name)
		}
	}
	return out
}

// providerCatalog is each provider the host can run, by name, with the models (and their thinking
// levels) and modes its daemon lists: what the forms offer as choices (providerPickers in
// spawn.html). A provider whose daemon has listed none yet gets free text.
func providerCatalog(b fleet.Host) map[string]hostclient.Provider {
	out := map[string]hostclient.Provider{}
	for _, p := range b.Report.Paseo.Providers {
		if p.Available {
			out[p.Name] = p
		}
	}
	return out
}

func spawnData(cfg Config, b fleet.Host) map[string]any {
	host := b.Report.Name
	return map[string]any{"Version": cfg.Version, "Host": host, "Providers": availableProviders(b), "Catalog": providerCatalog(b), "Agent": defaultAgent(b),
		"Thinking": thinkingLevels, "Commands": "/api/hosts/" + host + "/commands", "ProgressSQL": commandProgressSQL,
		"Dictation": dictationPath(cfg)}
}

func newAgentPage(cfg Config, reg *fleet.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, ok, err := hostNamed(reg, r, r.PathValue("host"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var ws *fleet.WorkspaceAgents
		for i := range b.Workspaces {
			if b.Workspaces[i].ID == r.PathValue("ws") && b.Workspaces[i].Listed {
				ws = &b.Workspaces[i]
			}
		}
		if !ok || ws == nil {
			http.NotFound(w, r)
			return
		}
		data := spawnData(cfg, b)
		data["Workspace"] = ws
		render(w, "agent", data)
	}
}

type repository struct{ Root, Project string }

// newWorkspacePage is the form that makes a workspace, a new worktree of one of the host's
// repositories by default, with an agent in it.
func newWorkspacePage(cfg Config, reg *fleet.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, ok, err := hostNamed(reg, r, r.PathValue("host"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		seen := map[string]bool{}
		var repos []repository
		for _, ws := range b.Workspaces { // most recently active first
			if ws.ProjectRoot != "" && !seen[ws.ProjectRoot] {
				seen[ws.ProjectRoot] = true
				repos = append(repos, repository{ws.ProjectRoot, ws.Project})
			}
		}
		data := spawnData(cfg, b)
		data["Repositories"] = repos
		render(w, "workspace", data)
	}
}
