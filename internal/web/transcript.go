package web

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
)

//go:embed transcript.html
var transcriptHTML string

//go:embed blocks.html
var blocksHTML string

// pairOf carries two values into a nested template.
type pairOf struct{ A, B any }

var transcriptTmpl = template.Must(template.New("transcript").Funcs(localFuncs).Funcs(template.FuncMap{
	"ago":      ago,
	"plural":   plural,
	"shortID":  func(id string) string { return id[:min(7, len(id))] },
	"pair":     func(a, b any) pairOf { return pairOf{a, b} },
	"md":       markdown,
	"preview":  preview,
	"noteText": noteText,
	"iso":      func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"deref":    func(p *int) int { return *p },
	"dur":      dur,
	"size":     size,
	"plural64": func(n int64, word string) string { return plural(int(n), word) },
	"working":  working,
}).Parse(transcriptHTML + blocksHTML + resourcesHTML + layoutHTML))

var blocksTmpl = transcriptTmpl

// agentContext finds an agent on host, its workspace and the other agents in that workspace. It
// reads that workspace alone (fleet.Registry.AgentWorkspace), not the whole fleet.
func agentContext(r *http.Request, reg *fleet.Registry, host, agentID string) (*fleet.AgentView, *fleet.WorkspaceAgents, []fleet.AgentView, error) {
	agent, ws, siblings, err := reg.AgentWorkspace(r.Context(), host, agentID)
	if err != nil || agent == nil {
		return agent, ws, siblings, err
	}
	if agent.Container, err = reg.RunContainerAgent(r.Context(), host, agentID); err != nil {
		return nil, nil, nil, err
	}
	if agent.Container != nil {
		agent.Status = agent.Container.Status // its record says closed: the host's own Paseo has no such agent
	}
	return agent, ws, siblings, nil
}

// working: the agent is in a turn (or starting one), so it is doing work right now.
func working(status string) bool { return status == "running" || status == "initializing" }

// live: the agent is loaded in Paseo, so its transcript may still grow.
func live(a *fleet.AgentView) bool { return a.Status != "closed" }

type transcriptStats struct{ Entries, Turns, Tools int }

// transcriptPage shows one agent's transcript as turns of messages, thinking and tool calls.
func transcriptPage(cfg Config, reg *fleet.Registry, w http.ResponseWriter, r *http.Request) {
	host, agentID := r.PathValue("host"), r.PathValue("agent")
	agent, ws, siblings, err := agentContext(r, reg, host, agentID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if agent == nil || ws == nil {
		http.NotFound(w, r)
		return
	}
	tr, earlier, err := reg.TranscriptTail(r.Context(), host, agentID, 0, transcriptPageEntries)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var stats transcriptStats
	if err == nil {
		var cerr error
		if stats.Entries, stats.Turns, stats.Tools, cerr = reg.TranscriptCounts(r.Context(), host, agentID); cerr != nil {
			http.Error(w, cerr.Error(), http.StatusInternalServerError)
			return
		}
	}
	base := "/hosts/" + host + "/agents/" + agentID
	blocks := buildBlocks(tr.Entries)
	res, rerr := agentUse(r, cfg, reg, host, agentID, live(agent))
	if rerr != nil {
		http.Error(w, rerr.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = transcriptTmpl.Execute(w, map[string]any{
		"Host": host, "Agent": agent, "Workspace": ws, "Siblings": siblings, "Transcript": tr, "Synced": err == nil,
		"Now": cfg.Now(), "Base": base, "Stats": stats, "Live": err == nil && live(agent), "Blocks": blocks,
		"BlocksData": blocksData{Base: base, Blocks: blocks, Now: cfg.Now(), Earlier: earlier}, "Resources": res,
		"Panels": panelsFor(host, ws),
		"Chat": map[string]string{"Commands": "/api/hosts/" + host + "/commands", "PendingSQL": pendingMessagesSQL(host, agentID),
			"QueueTTL": queuedMessageTTL, "Dictation": dictationPath(cfg)},
	})
}

// panels is what the agent page's side panels read: the workspace's agents (left) and, for a git
// workspace, its diff (right). The page re-reads both through the SQL API.
type panels struct {
	AgentsSQL    string
	HasDiff      bool
	DiffSQL      string // the whole diff
	DiffStampSQL string // only when it was read, to see whether to fetch it again
}

func panelsFor(host string, ws *fleet.WorkspaceAgents) panels {
	h, id := sqlString(host), sqlString(ws.ID)
	return panels{
		// running first, then newest, with each sub-agent right under its parent (as on Hosts)
		AgentsSQL: `WITH RECURSIVE a AS (
			SELECT id, title, status, requires_attention, parent_id, provider, created_at,
			       row_number() OVER (ORDER BY (status IN ('running', 'initializing')) DESC, created_at DESC, id) AS n
			FROM recorded_agents WHERE host = ` + h + ` AND workspace_id = ` + id + `),
		tree AS (
			SELECT a.*, ARRAY[a.n] AS path FROM a
			WHERE coalesce(a.parent_id, '') = '' OR NOT EXISTS (SELECT 1 FROM a p WHERE p.id = a.parent_id)
			UNION ALL
			SELECT a.*, tree.path || a.n FROM a JOIN tree ON a.parent_id = tree.id WHERE cardinality(tree.path) < 8)
		SELECT id, title, status, requires_attention, parent_id, provider, created_at FROM tree ORDER BY path`,
		HasDiff: ws.Branch != "",
		DiffSQL: `SELECT error, too_large, file_count, additions, deletions, files, collected_at FROM workspace_diffs WHERE host = ` +
			h + ` AND workspace_id = ` + id,
		DiffStampSQL: `SELECT collected_at FROM workspace_diffs WHERE host = ` + h + ` AND workspace_id = ` + id,
	}
}

// transcriptPageEntries is how many of its latest entries an agent's page renders, and how many
// more each press of its "Show earlier" button loads: rendering every entry of a long transcript
// (thousands, megabytes of tool output) held the page's first byte for seconds.
const transcriptPageEntries = 200

// transcriptBlocks sends the blocks from seq `from` on, for a live page to replace its tail with,
// or, given `before`, the transcriptPageEntries entries before that seq, for the page to put above
// its first block (with a button for the next page when there are more).
func transcriptBlocks(cfg Config, reg *fleet.Registry, w http.ResponseWriter, r *http.Request) {
	host, agentID := r.PathValue("host"), r.PathValue("agent")
	from, _ := strconv.Atoi(r.URL.Query().Get("from"))
	before, _ := strconv.Atoi(r.URL.Query().Get("before"))
	agent, _, _, err := agentContext(r, reg, host, agentID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var tr fleet.Transcript
	earlier := 0
	if before > 0 {
		tr, earlier, err = reg.TranscriptTail(r.Context(), host, agentID, before, transcriptPageEntries)
	} else {
		tr, err = reg.Transcript(r.Context(), host, agentID, from)
	}
	if agent == nil || errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Epoch", tr.Epoch)
	w.Header().Set("X-Agent-Status", agent.Status)
	_ = blocksTmpl.ExecuteTemplate(w, "blocks", blocksData{Base: "/hosts/" + host + "/agents/" + agentID,
		Blocks: buildBlocks(tr.Entries), Now: cfg.Now(), Earlier: earlier})
}

var entryTmpl = template.Must(template.New("entry").Funcs(template.FuncMap{"short": short}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Entry {{.Seq}} · Intelligence</title>
{{template "css"}}
<style>pre { white-space: pre-wrap; overflow-wrap: anywhere; margin: 0; padding: .9rem 1rem; font-size: 12.5px; line-height: 1.5; }
.card-head .mono { font-size: 12.5px; }
details.card > summary { cursor: pointer; list-style: none; }
details.card > summary::-webkit-details-marker { display: none; }
details.card:not([open]) > .card-head { border-bottom: 0; }
details.card > summary .fold-hint::after { content: "Expand"; }
details.card[open] > summary .fold-hint::after { content: "Collapse"; }</style></head>
<body>{{template "top" "/hosts"}}
<main class="container page">
<div class="crumbs"><a href="{{.Back}}">← Back to the transcript</a></div>
<div class="page-head"><h1>{{.Kind}}{{if .Tool}} · {{.Tool}}{{end}}</h1><span class="badge">seq {{.Seq}}</span></div>
{{range .Texts}}<section class="card"><div class="card-head"><h2>{{.Name}}</h2></div><pre>{{.Text}}</pre></section>{{end}}
<details class="card"{{if not .Texts}} open{{end}}><summary class="card-head"><h2>Raw JSON item</h2><span class="meta fold-hint" style="margin-left:auto"></span></summary><pre>{{.Item}}</pre></details>
</main>
<footer title="{{.Version}}">version {{short .Version}}</footer></body></html>` + layoutHTML))

// transcriptEntry shows one entry whole: its long texts as text, then its item as JSON.
func transcriptEntry(cfg Config, reg *fleet.Registry, w http.ResponseWriter, r *http.Request) {
	host, agentID := r.PathValue("host"), r.PathValue("agent")
	seq, err := strconv.Atoi(r.PathValue("seq"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	e, err := reg.TranscriptEntry(r.Context(), host, agentID, seq)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	type named struct{ Name, Text string }
	var texts []named
	var it struct {
		Text   string `json:"text"`
		Detail map[string]any
	}
	_ = json.Unmarshal(e.Item, &it)
	if it.Text != "" {
		texts = append(texts, named{"Text", it.Text})
	}
	for _, k := range []string{"command", "output", "content", "unifiedDiff", "result", "log"} {
		if s, ok := it.Detail[k].(string); ok && s != "" {
			texts = append(texts, named{k, s})
		}
	}
	var item bytes.Buffer
	if json.Indent(&item, e.Item, "", "  ") != nil {
		item.Write(e.Item)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = entryTmpl.Execute(w, map[string]any{"Back": "/hosts/" + host + "/agents/" + agentID + "#seq-" + strconv.Itoa(seq),
		"Kind": e.Kind, "Tool": e.Tool, "Seq": seq, "Texts": texts, "Item": item.String(), "Version": cfg.Version})
}

// preview is the first line of a text, at most 160 characters.
func preview(s string) string {
	s = strings.TrimSpace(strings.TrimLeft(s, "#*_> "))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if r := []rune(s); len(r) > 160 {
		s = string(r[:160]) + "…"
	}
	return s
}

// noteText is a short line for an entry that is not a message, thinking or a tool call.
func noteText(e entryView) string {
	switch e.Kind {
	case "compaction":
		return "Context compacted"
	case "error":
		return "Error: " + e.Text
	case "turn_failed":
		return "Turn failed"
	case "turn_canceled":
		return "Turn canceled"
	case "todo":
		return "Updated the to-do list"
	}
	if e.Text != "" {
		return strings.ReplaceAll(e.Kind, "_", " ") + ": " + e.Text
	}
	return strings.ReplaceAll(e.Kind, "_", " ")
}
