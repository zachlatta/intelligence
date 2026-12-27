package web

import (
	"context"
	_ "embed"
	"errors"
	"html/template"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The merge queue (README, Merge queue): /queue shows each repository's trains, what stays out and
// why; its buttons call the /api/queue/ routes. A bot acts from its turn, with its agent session. A host
// hands over its V1 runs' signed commits, and the host that plans the trains reads them.

//go:embed merge_queue.html
var mergeQueueHTML string

//go:embed dist/merge_queue.js
var mergeQueueJS []byte

var (
	mergeQueueTmpl = template.Must(template.New("queue").Funcs(localFuncs).
			Funcs(template.FuncMap{"short": short, "plural": plural, "words": func(s []string) string { return strings.Join(s, ", ") }}).Parse(mergeQueueHTML + layoutHTML))
	mergeQueueScript = asset("merge_queue.js", "text/javascript; charset=utf-8", mergeQueueJS)
)

func (a *app) mergeQueueRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /queue", a.page(a.mergeQueuePage))
	mux.HandleFunc("GET /merge_queue.js", mergeQueueScript)
	mux.HandleFunc("POST /api/queue/items/{run_id}/remove", a.queueWrite(a.removeFromQueue))
	mux.HandleFunc("POST /api/queue/items/{run_id}/prioritize", a.queueWrite(a.putFirstInQueue))
	mux.HandleFunc("POST /api/queue/stop", a.queueWrite(a.stopQueue(true)))
	mux.HandleFunc("POST /api/queue/start", a.queueWrite(a.stopQueue(false)))
	mux.HandleFunc("POST /api/queue/settings", a.queueWrite(a.saveQueueSettings))
	mux.HandleFunc("POST /api/bot-turns/{id}/queue/{action}", a.hostWrite(a.botTurnBound(a.botQueueAction)))
	mux.HandleFunc("POST /api/bot-turns/{id}/queue/items/{run}/{action}", a.hostWrite(a.botTurnBound(a.botQueueAction)))
	mux.HandleFunc("POST /api/workflow-runs/{id}/change-bundle", a.hostWrite(a.startChangeBundle))
	mux.HandleFunc("POST /api/workflow-runs/{id}/change-bundle/{bundle}/complete", a.hostWrite(a.finishChangeBundle))
	mux.HandleFunc("POST /api/queue/plans/{command}/bundles/{bundle}", a.hostWrite(a.planBundle))
}

// queueWrite serves h to the account's owner, in a browser of this site.
func (a *app) queueWrite(h func(workflow.QueueActor) http.HandlerFunc) http.HandlerFunc {
	return a.browserWrite(func(v viewer) http.HandlerFunc {
		return h(workflow.QueueActor{Account: v.acct.ID, Username: v.acct.Username})
	})
}

// botQueueAction is POST /api/bot-turns/{id}/queue/{action} (stop, start) and
// /api/bot-turns/{id}/queue/items/{run}/{action} (remove, prioritize), with the owner's bodies: the
// turn's bot acts with its agent session (actAsBot). What it may do, the engine decides. The settings
// say what bots may do, so no turn has a route to them.
func (a *app) botQueueAction(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actions := map[string]func(workflow.QueueActor) http.HandlerFunc{"stop": a.stopQueue(true), "start": a.stopQueue(false)}
		if r.PathValue("run") != "" {
			actions = map[string]func(workflow.QueueActor) http.HandlerFunc{"remove": a.removeFromQueue, "prioritize": a.putFirstInQueue}
		}
		h := actions[r.PathValue("action")]
		if h == nil {
			workflowMessage(w, http.StatusNotFound, "unknown action: want stop or start, or remove or prioritize for a run's change")
			return
		}
		a.actAsBot(acct, host, "run", func(t workflow.AgentToken) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				if ref := strings.ToLower(r.PathValue("run")); ref != "" {
					if !runPrefixRe.MatchString(ref) {
						queueAnswer(w, workflow.ErrNotFound)
						return
					}
					id, err := a.resolveRunRef(r.Context(), t.Account, ref)
					if errors.Is(err, errAmbiguousRunRef) {
						workflowMessage(w, http.StatusBadRequest, err.Error())
						return
					}
					if err != nil {
						if errors.Is(err, errNoRunMatch) {
							err = workflow.ErrNotFound
						}
						queueAnswer(w, err)
						return
					}
					r.SetPathValue("run_id", id)
				}
				by, err := a.wf.QueueBot(r.Context(), t)
				if err != nil {
					queueAnswer(w, err)
					return
				}
				h(by)(w, r)
			}
		})(w, r)
	}
}

func queueAnswer(w http.ResponseWriter, err error) {
	if errors.Is(err, workflow.ErrNotFound) {
		workflowMessage(w, http.StatusNotFound, "no such change or repository in a merge queue")
		return
	}
	if errors.Is(err, workflow.ErrAgentTokenInvalid) {
		workflowMessage(w, http.StatusUnauthorized, err.Error())
		return
	}
	workflowResult(w, "Done.", err)
}

// removeFromQueue is POST /api/queue/items/{run_id}/remove {"why", "undo"?}: the run's change leaves the
// queue, or with undo comes back.
func (a *app) removeFromQueue(by workflow.QueueActor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req removeFromQueueRequest
		if decodeWorkflowJSON(w, r, &req) {
			queueAnswer(w, a.wf.RemoveFromQueue(r.Context(), by, r.PathValue("run_id"), req.Undo, req.Why))
		}
	}
}

// putFirstInQueue is POST /api/queue/items/{run_id}/prioritize {}.
func (a *app) putFirstInQueue(by workflow.QueueActor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if decodeWorkflowJSON(w, r, &struct{}{}) {
			queueAnswer(w, a.wf.PutFirst(r.Context(), by, r.PathValue("run_id")))
		}
	}
}

// stopQueue is POST /api/queue/stop and /start {"repo", "why"?}.
func (a *app) stopQueue(stop bool) func(workflow.QueueActor) http.HandlerFunc {
	return func(by workflow.QueueActor) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var req stopQueueRequest
			if decodeWorkflowJSON(w, r, &req) {
				queueAnswer(w, a.wf.StopQueue(r.Context(), by, req.Repo, stop, req.Why))
			}
		}
	}
}

// saveQueueSettings is POST /api/queue/settings {"repo", "mode"?, "stopBotSlugs"?, "reorderBotSlugs"?},
// the owner's only: what is left out stays as it is.
func (a *app) saveQueueSettings(by workflow.QueueActor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflow.QueueSettingsChange
		if decodeWorkflowJSON(w, r, &req) {
			queueAnswer(w, a.wf.SetQueue(r.Context(), by, req))
		}
	}
}

func bundleAnswer(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Cache-Control", "no-store")
	if errors.Is(err, workflow.ErrNoBundleStore) {
		workflowMessage(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err != nil {
		workflowResult(w, "", err)
		return
	}
	writeJSON(w, v)
}

// startChangeBundle is POST /api/workflow-runs/{id}/change-bundle {"head", "base", "bytes", "sha256"}
// with the key of the host the run is on: 200 {"id", "url", "expiresAt"}, a URL to PUT that one object
// to within five minutes; no url when it is there already. 403 for a run on another host.
func (a *app) startChangeBundle(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflow.ChangeBundleRequest
		if decodeWorkflowJSON(w, r, &req) {
			up, err := a.wf.StartChangeBundle(r.Context(), acct.ID, host, r.PathValue("id"), req)
			bundleAnswer(w, up, err)
		}
	}
}

// finishChangeBundle is POST /api/workflow-runs/{id}/change-bundle/{bundle}/complete {}: it is uploaded.
func (a *app) finishChangeBundle(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if decodeWorkflowJSON(w, r, &struct{}{}) {
			err := a.wf.FinishChangeBundle(r.Context(), acct.ID, host, r.PathValue("id"), r.PathValue("bundle"))
			bundleAnswer(w, map[string]string{"message": "The merge queue has this change's commits."}, err)
		}
	}
}

// planBundle is POST /api/queue/plans/{command}/bundles/{bundle} {} with the key of the host that plan
// was asked of: 200 {"url"}, to GET one bundle the plan names within five minutes. 404 for any other.
func (a *app) planBundle(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if decodeWorkflowJSON(w, r, &struct{}{}) {
			url, err := a.wf.PlanBundleURL(r.Context(), acct.ID, host, r.PathValue("command"), r.PathValue("bundle"))
			bundleAnswer(w, map[string]string{"url": url}, err)
		}
	}
}

// Only fixture muxes mount these handlers, behind hostWrite.
func (a *app) claimTrain(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var claim hostclient.TrainClaim
		if decodeWorkflowJSON(w, r, &claim) {
			grant, err := a.wf.ClaimTrain(r.Context(), acct.ID, host, r.PathValue("command"), claim)
			bundleAnswer(w, grant, err)
		}
	}
}

func (a *app) releaseBundle(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if decodeWorkflowJSON(w, r, &struct{}{}) {
			url, err := a.wf.ReleaseBundleURL(r.Context(), acct.ID, host, r.PathValue("command"), r.PathValue("bundle"))
			bundleAnswer(w, map[string]string{"url": url}, err)
		}
	}
}

// --- the page ---

type queueBot struct{ Slug, ID string }

type queuePage struct {
	Repos []queueRepoView
	Bots  []queueBot
}

type queueRepoView struct {
	Repo, Mode, FileMode, FileError, InEffect string
	Stopped                                   bool
	StoppedReason, StoppedBy                  string
	StoppedAt                                 *time.Time
	StopBots, ReorderBots                     []string
	PlannedAt                                 *time.Time
	PlanError                                 string
	Planning                                  bool
	Trains                                    []queueTrainView
	Out                                       []queueChangeView
	Events                                    []queueEventView
}

// Shadow says trains are planned and nothing is landed.
func (q queueRepoView) Shadow() bool { return q.InEffect != runner.QueueOff }

func (q queueRepoView) BotNames(list []string) string { return strings.Join(list, ", ") }

type queueTrainView struct {
	ID, Name, Base, Tip, SoloWhy, Host string
	PlannedAt                          *time.Time
	Changes                            []queueChangeView
	Steps                              []queueStepView
}

type queueStepView struct {
	Kind, Detail string
	OK           bool
}

type queueChangeView struct {
	RunID, Title, Bot, Runtime, Sha, State, Why, AloneWhy string
	ReviewWhy, RemovedBy, PrioritizedBy                   string
	Files                                                 []string
	SignedAt                                              *time.Time
	Train, Place                                          *int
	Commits                                               int // 0: in no train
	SecondReview                                          bool
	Migrations                                            []runner.MigrationMove
}

// StateWord is why a change is not in a train, in a word or two.
func (c queueChangeView) StateWord() string {
	return map[string]string{"ready": "Next plan", "later": "Later train", "unsigned": "No sign-off", "held": "Held", "taken_out": "Taken out", "no_bundle": "No commits",
		"edited": "Edited", "conflict": "Conflict", "changed": "Not as signed", "schema": "Migration", "on_main": "On main", "train": "Planned"}[c.State]
}

// Level is the badge's colour: red for what its owner must do something about.
func (c queueChangeView) Level() string {
	switch c.State {
	case "conflict", "edited", "changed", "schema":
		return "red"
	case "no_bundle", "taken_out":
		return "orange"
	}
	return ""
}

type queueEventView struct {
	At                       time.Time
	Kind, Actor, RunID, Text string
}

func (e queueEventView) Words() string {
	return map[string]string{"settings": "changed the settings", "stopped": "stopped the queue", "started": "started the queue", "taken_out": "took a change out",
		"put_back": "put a change back", "put_first": "put a change first", "planned": "New plan", "dropped": "Plans dropped"}[e.Kind]
}

var queueStepWords = map[string]string{"fetch": "Main", "commits": "Commits", "assemble": "Put together", "migrations": "Migrations", "take_back": "Taking back"}

func readMergeQueue(ctx context.Context, p *pgxpool.Pool) (queuePage, error) {
	var page queuePage
	rows, err := p.Query(ctx, "SELECT slug, id::text FROM bots WHERE deleted_at IS NULL ORDER BY slug")
	if err != nil {
		return page, err
	}
	page.Bots, err = pgx.CollectRows(rows, pgx.RowToStructByPos[queueBot])
	if err != nil {
		return page, err
	}
	rows, err = p.Query(ctx, `SELECT repo, mode, file_mode, file_error, stopped, stopped_reason, stopped_by, stopped_at,
			stop_bot_ids, reorder_bot_ids, planned_at, plan_error,
			EXISTS (SELECT 1 FROM repo_merge_trains t WHERE t.account_id = s.account_id AND t.repo = s.repo AND t.state = 'assembling')
		FROM repo_queue_settings s WHERE file_mode <> 'none' ORDER BY repo LIMIT 50`)
	if err != nil {
		return page, err
	}
	page.Repos, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueRepoView, error) {
		var q queueRepoView
		err := row.Scan(&q.Repo, &q.Mode, &q.FileMode, &q.FileError, &q.Stopped, &q.StoppedReason, &q.StoppedBy, &q.StoppedAt, &q.StopBots, &q.ReorderBots, &q.PlannedAt, &q.PlanError, &q.Planning)
		names := func(ids []string) []string {
			var slugs []string
			for _, b := range page.Bots {
				if slices.Contains(ids, b.ID) {
					slugs = append(slugs, b.Slug)
				}
			}
			return slugs
		}
		q.StopBots, q.ReorderBots = names(q.StopBots), names(q.ReorderBots)
		file := q.FileMode
		if file == "" { // not read yet: a repository gets here only by handing over a change, which its file turned on
			file = runner.QueueShadow
		}
		q.InEffect = runner.LowerQueueMode(q.Mode, file)
		return q, err
	})
	if err != nil {
		return page, err
	}
	for i := range page.Repos {
		if err := page.Repos[i].read(ctx, p); err != nil {
			return page, err
		}
	}
	return page, err
}

func (q *queueRepoView) read(ctx context.Context, p *pgxpool.Pool) error {
	rows, err := p.Query(ctx, `SELECT id::text, position, base_sha, tip_sha, solo_why, host, planned_at FROM repo_merge_trains WHERE repo = $1 AND state = 'planned' ORDER BY position`, q.Repo)
	if err != nil {
		return err
	}
	q.Trains, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueTrainView, error) {
		var t queueTrainView
		var n int
		err := row.Scan(&t.ID, &n, &t.Base, &t.Tip, &t.SoloWhy, &t.Host, &t.PlannedAt)
		t.Name = map[int]string{1: "Current train", 2: "Next train"}[n]
		return t, err
	})
	if err != nil {
		return err
	}
	rows, err = p.Query(ctx, `SELECT run_id::text, title, owner_bot_slug, runtime, sha, signed_at, state, why, files, alone_why, removed_by, CASE WHEN priority_rank IS NULL THEN '' ELSE prioritized_by END,
			train, place, coalesce(commits, 0), needs_second_review, review_why, migrations
		FROM repo_merge_queue WHERE repo = $1 ORDER BY train NULLS LAST, place, priority_rank NULLS LAST, signed_at NULLS LAST, run_id LIMIT 300`, q.Repo)
	if err != nil {
		return err
	}
	changes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueChangeView, error) {
		var c queueChangeView
		return c, row.Scan(&c.RunID, &c.Title, &c.Bot, &c.Runtime, &c.Sha, &c.SignedAt, &c.State, &c.Why, &c.Files, &c.AloneWhy, &c.RemovedBy, &c.PrioritizedBy,
			&c.Train, &c.Place, &c.Commits, &c.SecondReview, &c.ReviewWhy, &c.Migrations)
	})
	if err != nil {
		return err
	}
	for _, c := range changes {
		if c.State == "train" && c.Train != nil && *c.Train <= len(q.Trains) {
			t := &q.Trains[*c.Train-1]
			t.Changes = append(t.Changes, c)
			continue
		}
		q.Out = append(q.Out, c)
	}
	for i := range q.Trains {
		rows, err := p.Query(ctx, `SELECT kind, detail, ok FROM repo_merge_train_steps WHERE train_id = $1 ORDER BY id`, q.Trains[i].ID)
		if err != nil {
			return err
		}
		if q.Trains[i].Steps, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueStepView, error) {
			var s queueStepView
			err := row.Scan(&s.Kind, &s.Detail, &s.OK)
			if w := queueStepWords[s.Kind]; w != "" {
				s.Kind = w
			}
			return s, err
		}); err != nil {
			return err
		}
	}
	rows, err = p.Query(ctx, `SELECT at, kind, actor, coalesce(run_id::text, ''), CASE WHEN kind = 'settings' THEN '' ELSE text END FROM repo_queue_events WHERE repo = $1 ORDER BY id DESC LIMIT 15`, q.Repo)
	if err != nil {
		return err
	}
	q.Events, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueEventView, error) {
		var e queueEventView
		return e, row.Scan(&e.At, &e.Kind, &e.Actor, &e.RunID, &e.Text)
	})
	return err
}

func (a *app) mergeQueuePage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		page, err := readMergeQueue(r.Context(), v.pool)
		if err != nil {
			log.Printf("merge queue page: %v", err)
			http.Error(w, "could not read the merge queue", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := mergeQueueTmpl.ExecuteTemplate(w, "queue", page); err != nil {
			log.Printf("merge queue page: %v", err)
		}
	}
}
