package web

import (
	"context"
	_ "embed"
	"errors"
	"html/template"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// /queue (docs/workflows.md, Merging pushed branches): what runs pushed, by where it stands, the one switch, and the
// commits that got on a branch without the queue. The older queue, which V1 runs land through, has its page at
// /queue/releases.

//go:embed merges.html
var mergesHTML string

//go:embed dist/merges.js
var mergesJS []byte

var (
	mergesTmpl   = template.Must(template.New("merges").Funcs(localFuncs).Funcs(template.FuncMap{"short": short}).Parse(mergesHTML + layoutHTML))
	mergesScript = asset("merges.js", "text/javascript; charset=utf-8", mergesJS)
)

func (a *app) mergesRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /queue", a.page(a.mergesPage))
	mux.HandleFunc("GET /merges.js", mergesScript)
	mux.HandleFunc("POST /api/merges/switch", a.queueWrite(a.switchMerging))
	mux.HandleFunc("POST /api/merges/{id}/retry", a.queueWrite(a.retryMerge))
	mux.HandleFunc("POST /api/merges/{id}/remove", a.queueWrite(a.removeMerge))
}

type mergesPage struct {
	Deploy string       // what holds up this server's next version
	Off    *mergeSwitch // nil: merging is on
	Groups []mergeGroup
	Strays []mergeStray
	Unread []mergeUnread
	Empty  bool
}

type mergeSwitch struct {
	Why, By string
	At      time.Time
}

type mergeGroup struct {
	Name, Says, Level string
	Branches          []mergeRow
}

type mergeRow struct {
	ID                           int64
	Run, Title, Repo, Target     string
	State, Detail, Merged        string
	AgentRun, AgentReason        string
	Moves                        int // how often the target moved just as it was ready
	Pushed                       time.Time
	Started, MergedAt, LiveSince *time.Time
	Waited                       string // since the push, or how long it took
}

type mergeStray struct {
	Repo, Branch, SHA, Title string
	At                       time.Time
}

type mergeUnread struct{ Repo, Branch, Problem string }

// Project is the repository as people name it.
func project(repo string) string { return strings.TrimPrefix(repo, "github.com/") }

func (r mergeRow) Project() string    { return project(r.Repo) }
func (s mergeStray) Project() string  { return project(s.Repo) }
func (u mergeUnread) Project() string { return project(u.Repo) }

// CommitURL is the commit on GitHub, "" elsewhere.
func commitURL(repo, sha string) string {
	if !strings.HasPrefix(repo, "github.com/") || sha == "" {
		return ""
	}
	return "https://" + repo + "/commit/" + sha
}

func (r mergeRow) CommitURL() string   { return commitURL(r.Repo, r.Merged) }
func (s mergeStray) CommitURL() string { return commitURL(s.Repo, s.SHA) }

// waited is d in the largest two units that say something.
func waited(d time.Duration) string {
	d = max(d, 0)
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + " min"
	case d < 24*time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + " h " + strconv.Itoa(int(d%time.Hour/time.Minute)) + " min"
	}
	return strconv.Itoa(int(d/(24*time.Hour))) + " d " + strconv.Itoa(int(d%(24*time.Hour)/time.Hour)) + " h"
}

// liveShown is how many branches that are live the page lists.
const liveShown = 20

func readMerges(ctx context.Context, p *pgxpool.Pool, now time.Time) (mergesPage, error) {
	var page mergesPage
	var off mergeSwitch
	err := p.QueryRow(ctx, `SELECT why, by_name, at FROM merge_switch WHERE stopped`).Scan(&off.Why, &off.By, &off.At)
	if err == nil {
		page.Off = &off
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return page, err
	}
	rows, err := p.Query(ctx, `(SELECT id, run_id::text, title, repo, target, state, detail, moves, merged_sha, coalesce(agent_run_id::text, ''), agent_reason, pushed_at, started_at, merged_at, live_at
			FROM merge_branches m WHERE m.state IN ('waiting', 'merging', 'agent', 'stuck')
				OR m.state = 'merged' AND NOT EXISTS (SELECT 1 FROM merge_branches c WHERE c.carried_by = m.id) ORDER BY id LIMIT 500)
		UNION ALL (SELECT id, run_id::text, title, repo, target, state, detail, moves, merged_sha, coalesce(agent_run_id::text, ''), agent_reason, pushed_at, started_at, merged_at, live_at
			FROM merge_branches m WHERE m.state = 'live' AND NOT EXISTS (SELECT 1 FROM merge_branches c WHERE c.carried_by = m.id) ORDER BY live_at DESC, id DESC LIMIT $1)`, liveShown)
	if err != nil {
		return page, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (mergeRow, error) {
		var r mergeRow
		return r, row.Scan(&r.ID, &r.Run, &r.Title, &r.Repo, &r.Target, &r.State, &r.Detail, &r.Moves, &r.Merged, &r.AgentRun, &r.AgentReason, &r.Pushed, &r.Started, &r.MergedAt, &r.LiveSince)
	})
	if err != nil {
		return page, err
	}
	groups := []mergeGroup{
		{Name: "Stuck", Says: "These need somebody. Nothing else waits for them.", Level: "red"},
		{Name: "Merging", Says: "One at a time for each project.", Level: "blue"},
		{Name: "With an agent", Says: "An agent is putting these together.", Level: "blue"},
		{Name: "Waiting", Says: "The oldest goes first."},
		{Name: "Merged, going live", Says: "On the branch. The deploy is being looked at."},
		{Name: "Live", Says: "The newest " + strconv.Itoa(liveShown) + ".", Level: "green"},
	}
	at := map[string]int{"stuck": 0, "merging": 1, "agent": 2, "waiting": 3, "merged": 4, "live": 5}
	for _, r := range all {
		end := now
		if r.LiveSince != nil {
			end = *r.LiveSince
		}
		r.Waited = waited(end.Sub(r.Pushed))
		g := &groups[at[r.State]]
		g.Branches = append(g.Branches, r)
	}
	for _, g := range groups {
		if len(g.Branches) > 0 {
			page.Groups = append(page.Groups, g)
		}
	}
	page.Empty = len(page.Groups) == 0
	if rows, err = p.Query(ctx, `SELECT repo, branch, sha, title, coalesce(committed_at, seen_at) FROM merge_strays WHERE seen_at > $1 ORDER BY seen_at DESC, committed_at DESC LIMIT 50`, now.Add(-30*24*time.Hour)); err != nil {
		return page, err
	}
	if page.Strays, err = pgx.CollectRows(rows, pgx.RowToStructByPos[mergeStray]); err != nil {
		return page, err
	}
	if rows, err = p.Query(ctx, `SELECT repo, branch, problem FROM merge_targets WHERE problem <> '' ORDER BY repo, branch`); err != nil {
		return page, err
	}
	page.Unread, err = pgx.CollectRows(rows, pgx.RowToStructByPos[mergeUnread])
	return page, err
}

func (a *app) mergesPage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		page, err := readMerges(r.Context(), v.pool, a.cfg.Now())
		if err != nil {
			log.Printf("merging page: %v", err)
			http.Error(w, "could not read what is being merged", http.StatusInternalServerError)
			return
		}
		if page.Deploy, err = db.DeployWait(r.Context(), a.cfg.DB, a.started); err != nil {
			log.Printf("merging page: %v", err)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := mergesTmpl.ExecuteTemplate(w, "merges", page); err != nil {
			log.Printf("merging page: %v", err)
		}
	}
}

func mergeAnswer(w http.ResponseWriter, err error) {
	if errors.Is(err, workflow.ErrNotFound) {
		workflowMessage(w, http.StatusNotFound, "no such branch")
		return
	}
	workflowResult(w, "Done.", err)
}

// switchMerging is POST /api/merges/switch {"on", "why"?}.
func (a *app) switchMerging(by workflow.QueueActor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req switchMergingRequest
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		if req.On == nil {
			workflowMessage(w, http.StatusBadRequest, "on is required: true or false")
			return
		}
		mergeAnswer(w, a.wf.SwitchMerging(r.Context(), by, *req.On, req.Why))
	}
}

func mergeID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		mergeAnswer(w, workflow.ErrNotFound)
		return 0, false
	}
	return id, true
}

// retryMerge is POST /api/merges/{id}/retry {}: a stuck branch goes back in line.
func (a *app) retryMerge(by workflow.QueueActor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if id, ok := mergeID(w, r); ok && decodeWorkflowJSON(w, r, &struct{}{}) {
			mergeAnswer(w, a.wf.RetryMerge(r.Context(), by, id))
		}
	}
}

// removeMerge is POST /api/merges/{id}/remove {"why"?}: a waiting or stuck branch is not merged any more.
func (a *app) removeMerge(by workflow.QueueActor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req removeMergeRequest
		if id, ok := mergeID(w, r); ok && decodeWorkflowJSON(w, r, &req) {
			mergeAnswer(w, a.wf.RemoveMerge(r.Context(), by, id, req.Why))
		}
	}
}
