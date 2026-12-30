package web

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The older merge queue (docs/workflows.md, Merge queue), which V1 runs land through: /queue/releases shows each repository's trains, what stays out and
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
	a.mergesRoutes(mux)
	mux.HandleFunc("GET /queue/releases", a.page(a.mergeQueuePage))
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
		return h(workflow.QueueActor{Account: v.acct.ID, Username: v.acct.Username, SessionID: v.sessionID})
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
// the owner's only: what is left out stays as it is. Mode land goes with "landBinding", the setup that
// the page showed, and "password", which is checked here and goes no further.
func (a *app) saveQueueSettings(by workflow.QueueActor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflow.QueueSettingsChange
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		password := req.Password
		req.Password = ""
		by := by
		if password != "" && req.Mode != nil && *req.Mode == runner.QueueLand {
			if !a.confirmOwner(w, r, by, req.Repo, password) {
				return
			}
			by.Confirmed = true
		}
		queueAnswer(w, a.wf.SetQueue(r.Context(), by, req))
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

// --- the page ---

type queueBot struct{ Slug, ID string }

type queuePage struct {
	Deploy string // what holds up this server's next version
	Repos  []queueRepoView
	Bots   []queueBot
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
	Releases                                  []queueReleaseView
	Held                                      []queueHoldView      // single runs that have the branch
	Waiting                                   []queueReleaseChange // handed over, in no release yet
	Out                                       []queueChangeView
	Events                                    []queueEventView
	Status                                    workflow.ReleaseStatus
	StatusUnread                              string // why the page says neither on nor off
	CanConfirm                                bool
	Login                                     *secretbroker.ReleaseAppCheck // the last check of the release login; nil: never
	LoginAt                                   *time.Time
	UnwalledHosts                             map[string][]string // by release host, the other hosts whose runs' changes it may test
}

// On says trains are planned. Releasing says the queue also tests and pushes what is handed over: the
// server's gate alone says so, never the stored mode, which may be land with nothing bound or confirmed.
// Draining: releases are off, and one that was sent is still watched.
func (q queueRepoView) On() bool        { return q.InEffect != runner.QueueOff }
func (q queueRepoView) Releasing() bool { return q.Status.Gate == workflow.ReleasesLand }
func (q queueRepoView) Draining() bool  { return q.Status.Gate == workflow.ReleasesDraining }

// Unwalled says that the owner names the hosts whose runs' changes a release may test.
// Container releases run isolated inside V2 containers and never use unwalled_host_allowlist.
func (q queueRepoView) Unwalled() bool {
	return !q.Status.ContainerMode && slices.Contains(q.Status.Notices, workflow.NoticeNoWall)
}

type queueRuleDiffLine struct {
	Kind string // "same", "del", "add"
	Text string
}

func prettyReleaseRules(r *runner.ReleaseRules) string {
	if r == nil {
		return ""
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		return ""
	}
	return strings.TrimRight(buf.String(), "\n")
}

// ObservedRulesPretty returns the pretty-printed .intelligence/release.json that will be sealed.
func (q queueRepoView) ObservedRulesPretty() string {
	return prettyReleaseRules(q.Status.ObservedRules)
}

// RulesChanged reports whether the owner previously confirmed rules that differ from the rules now
// observed on the base branch.
func (q queueRepoView) RulesChanged() bool {
	if q.Status.ConfirmedRules == nil || q.Status.ObservedRules == nil {
		return false
	}
	return runner.TrainDigest(*q.Status.ConfirmedRules) != runner.TrainDigest(*q.Status.ObservedRules)
}

// RulesDiff returns a minimal line-by-line diff between ConfirmedRules and ObservedRules.
func (q queueRepoView) RulesDiff() []queueRuleDiffLine {
	if !q.RulesChanged() {
		return nil
	}
	oldLines := strings.Split(prettyReleaseRules(q.Status.ConfirmedRules), "\n")
	newLines := strings.Split(prettyReleaseRules(q.Status.ObservedRules), "\n")
	return diffRuleLines(oldLines, newLines)
}

func diffRuleLines(a, b []string) []queueRuleDiffLine {
	n, m := len(a), len(b)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	out := make([]queueRuleDiffLine, 0, max(n, m))
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			out = append(out, queueRuleDiffLine{Kind: "same", Text: a[i]})
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			out = append(out, queueRuleDiffLine{Kind: "del", Text: a[i]})
			i++
		default:
			out = append(out, queueRuleDiffLine{Kind: "add", Text: b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, queueRuleDiffLine{Kind: "del", Text: a[i]})
	}
	for ; j < m; j++ {
		out = append(out, queueRuleDiffLine{Kind: "add", Text: b[j]})
	}
	return out
}

func stripNotice(notices []string, target string) []string {
	if !slices.Contains(notices, target) {
		return notices
	}
	out := make([]string, 0, len(notices))
	for _, n := range notices {
		if n != target {
			out = append(out, n)
		}
	}
	return out
}

type queueHostRow struct{ Release, Runs string }

// HostRows is UnwalledHosts by release host, then an empty row to name one more in.
func (q queueRepoView) HostRows() []queueHostRow {
	var rows []queueHostRow
	for _, release := range slices.Sorted(maps.Keys(q.UnwalledHosts)) {
		rows = append(rows, queueHostRow{release, strings.Join(q.UnwalledHosts[release], ", ")})
	}
	return append(rows, queueHostRow{})
}

// Confirmed says that nothing is missing, the owner's confirmation neither: only a stop holds releases.
func (q queueRepoView) Confirmed() bool {
	return q.Status.Confirmed && len(q.Status.Needs) == 0
}

// LoginBypass says whether the release App can get past the branch's rules, as the last check found it.
func (q queueRepoView) LoginBypass() string {
	if q.Login == nil || q.Login.Branch == nil {
		return ""
	}
	return map[string]string{secretbroker.ReleaseBypassNever: "no", secretbroker.ReleaseBypassCan: "yes", secretbroker.ReleaseBypassUnknown: "not known"}[q.Login.Branch.Bypass]
}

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
	At           time.Time
}

// queueReleaseView is a release: a train the land service tests, pushes and watches.
type queueReleaseView struct {
	ID, Phase, Why, Host, Base, Tip, SoloWhy string
	StartedAt                                time.Time
	EndedAt                                  *time.Time
	Changes                                  []queueReleaseChange
	Steps                                    []queueStepView
	Stuck                                    bool // sent, or perhaps sent, and its permission to push is long over
	Unwatched                                bool // it is on the branch, and nobody saw its deployment pass the watch
	queueStop
}

type queueReleaseChange struct{ RunID, Title, Status, Detail string }

// Out is why a change is not in its release any more ("" while it is).
func (c queueReleaseChange) Out() string {
	switch c.Status {
	case "landing", "landed", "sent", "":
		return ""
	}
	return c.Detail
}

// at is the phase to show: a check goes on for the phase it was asked in.
func (r queueReleaseView) at() string {
	if was := strings.TrimSuffix(r.Why, " on release worker"); r.Phase == "checking" && queuePhases[was].word != "" {
		return was
	}
	if r.Cleared != "" {
		return "cleared " + r.Phase
	}
	if r.Unwatched {
		return "unwatched"
	}
	return r.Phase
}

type queuePhase struct {
	word, level, says string
	stage             int // of queueStages, the one it is in
}

var queueStages = []string{"Put together", "Test", "Send", "Deploy", "Watch"}

var queuePhases = map[string]queuePhase{
	"assembling": {"Putting together", "blue", "The changes are put on the base branch, one after the other.", 0},
	"testing":    {"Testing", "blue", "The full checks run on the exact commit that would land.", 1},
	"checking":   {"Testing", "blue", "The full checks run on the exact commit that would land.", 1},
	"triage":     {"Finding what failed", "orange", "A check failed. It runs again on each change, to find the one that fails it.", 1},
	"ready":      {"Ready to send", "blue", "Every check passed. It is sent once nothing holds it.", 2},
	"reserved":   {"Sending", "blue", "It has its place, and everything is checked once more before the push.", 2},
	"pushing":    {"Sending", "blue", "The push is allowed, and the branch is being looked at for it.", 2},
	"uncertain":  {"Not known if it landed", "orange", "The push gave no clear answer. It is not sent again: the branch decides.", 2},
	"deploying":  {"Deploying", "blue", "It is on the base branch. The deployment's checks have not all passed yet.", 3},
	"watching":   {"Watching the deployment", "blue", "It is on the base branch and deployed. Its checks must keep passing for a while.", 4},
	"stopped":    {"Stopped", "red", "Something went wrong after it was sent. A person has to look; nothing else lands until then.", -1},
	"blocked":    {"Failed", "red", "It ended and will not land.", -1},
	"restarted":  {"Started over", "", "It ended. Its changes went back in line for a new release.", -1},
	"closed":     {"Landed", "green", "It is on the base branch, and its deployment passed the watch.", len(queueStages)},
	// Not a phase of its own: closed by hand, its deployment not seen (Engine.ResolveStuckTrain).
	"unwatched": {"Landed, not checked", "orange", "It is on the base branch, but nobody watched its deployment. Check the deployment yourself.", 3},
	// Nor are these: it stopped after it was sent, and the owner cleared it (Engine.clearStopped).
	"cleared closed":  {"Landed, then stopped", "orange", "The base branch had it when you cleared it, but it did not pass its watch. Check the deployment yourself.", -1},
	"cleared blocked": {"Stopped, not on the branch", "orange", "It was sent, and the base branch did not have it when you cleared it. It did not pass its watch.", -1},
}

func (r queueReleaseView) Word() string  { return queuePhases[r.at()].word }
func (r queueReleaseView) Level() string { return queuePhases[r.at()].level }
func (r queueReleaseView) Says() string  { return queuePhases[r.at()].says }

// CanStop says a stop still means something for it.
func (r queueReleaseView) CanStop() bool { return r.EndedAt == nil && r.Phase != "stopped" }

// Stages is how far it is: done, now or to come. A release that went wrong has none: its steps say more.
func (r queueReleaseView) Stages() []struct{ Name, State string } {
	now := queuePhases[r.at()].stage
	if now < 0 {
		return nil
	}
	out := make([]struct{ Name, State string }, len(queueStages))
	for i, name := range queueStages {
		out[i].Name, out[i].State = name, "done"
		if i == now && r.EndedAt == nil {
			out[i].State = "now"
		} else if i >= now {
			out[i].State = "to come"
		}
	}
	return out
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

var queueStepWords = map[string]string{"fetch": "Main", "commits": "Commits", "assemble": "Put together", "migrations": "Migrations", "take_back": "Taking back",
	"preflight": "Quick checks", "suite": "Full suite", "docker": "Image build", "compatibility": "Old version on the new schema", "triage": "Finding what failed",
	"no_verdict": "No verdict", "time_limit": "Out of time", "push": "Sent", "stopped": "Stopped", "cleared": "Cleared by the owner"}

type queueReadOptions struct {
	containerReleases bool
	legacy            map[string]bool
}

func readMergeQueue(ctx context.Context, p *pgxpool.Pool, now time.Time) (queuePage, error) {
	return readMergeQueueWith(ctx, p, now, queueReadOptions{})
}

func readMergeQueueWith(ctx context.Context, p *pgxpool.Pool, now time.Time, opts queueReadOptions) (queuePage, error) {
	var page queuePage
	rows, err := p.Query(ctx, "SELECT slug, id::text FROM bots WHERE deleted_at IS NULL ORDER BY slug")
	if err != nil {
		return page, err
	}
	page.Bots, err = pgx.CollectRows(rows, pgx.RowToStructByPos[queueBot])
	if err != nil {
		return page, err
	}
	// A repository with a release that is not over shows whatever its file says now and however many
	// others there are, for it may hold the lane; so does one that a release left stopped.
	rows, err = p.Query(ctx, `SELECT repo, mode, file_mode, file_error, stopped, stopped_reason, stopped_by, stopped_at,
			stop_bot_ids, reorder_bot_ids, planned_at, plan_error, land_check, land_checked_at, unwalled_host_allowlist,
			s.land_rules, s.observed_release_rules, coalesce(s.observed_release_rules_sha, ''), coalesce(s.observed_release_rules_error, ''),
			o.observed_at IS NULL, coalesce(o.observed_at < now() - $1::interval, false),
			coalesce(o.effective_mode,''), coalesce(o.confirmed,false), coalesce(o.can_confirm,false), coalesce(o.confirm_token,''),
			o.requirements_json, o.notices_json, coalesce(o.login_check_matches,false), coalesce(o.login_check_fresh,false),
			EXISTS (SELECT 1 FROM repo_merge_trains t WHERE t.account_id = s.account_id AND t.repo = s.repo AND t.state = 'assembling')
		FROM repo_queue_settings s
		LEFT JOIN merge_queue_release_status o ON o.account_id=s.account_id AND o.repository=s.repo
		WHERE (s.account_id, repo) IN (SELECT account_id, repo FROM repo_queue_settings WHERE file_mode <> 'none' ORDER BY repo LIMIT 50)
			OR EXISTS (SELECT 1 FROM repo_merge_trains t WHERE t.account_id = s.account_id AND t.repo = s.repo
				AND (t.state = 'releasing' OR s.stopped AND t.release_phase IS NOT NULL))
		ORDER BY repo`, workflow.ReleaseStatusStaleAfter)
	if err != nil {
		return page, err
	}
	page.Repos, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueRepoView, error) {
		var q queueRepoView
		var missing, stale bool
		var landRulesRaw, observedRulesRaw []byte
		var obsSHA, obsErr string
		err := row.Scan(&q.Repo, &q.Mode, &q.FileMode, &q.FileError, &q.Stopped, &q.StoppedReason, &q.StoppedBy, &q.StoppedAt, &q.StopBots, &q.ReorderBots, &q.PlannedAt, &q.PlanError, &q.Login, &q.LoginAt, &q.UnwalledHosts,
			&landRulesRaw, &observedRulesRaw, &obsSHA, &obsErr,
			&missing, &stale, &q.Status.Gate, &q.Status.Confirmed, &q.CanConfirm, &q.Status.Binding, &q.Status.Needs, &q.Status.Notices,
			&q.Status.LoginCheckMatches, &q.Status.LoginCheckFresh, &q.Planning)
		isLegacy := opts.legacy[q.Repo]
		if !isLegacy {
			// Only non-legacy repos use DB-sealed .intelligence/release.json rules. Legacy RELEASE_*
			// repos may also have observed_release_rules written by takePlan; leave them strictly
			// governed by legacy release status so NoticeNoWall, unwalled_host_allowlist, and
			// legacy CanConfirm are never affected.
			isUnwalledStatus := !opts.containerReleases && slices.Contains(q.Status.Notices, workflow.NoticeNoWall)
			if !isUnwalledStatus {
				q.Status.ObservedRulesSHA = obsSHA
				q.Status.ObservedRulesError = obsErr
				if len(landRulesRaw) > 0 {
					if rules, perr := runner.ParseReleaseRules(landRulesRaw); perr == nil {
						q.Status.ConfirmedRules = &rules
					}
				}
				if len(observedRulesRaw) > 0 && q.Status.ObservedRulesError == "" {
					if rules, perr := runner.ParseReleaseRules(observedRulesRaw); perr == nil {
						q.Status.ObservedRules = &rules
					}
				}
				if opts.containerReleases || q.Status.ConfirmedRules != nil || q.Status.ObservedRules != nil || q.Status.ObservedRulesError != "" {
					q.Status.ContainerMode = true
				}
			}
		}
		if missing {
			q.StatusUnread = "Release status has not been refreshed yet."
		} else if stale {
			q.StatusUnread = "Release status is out of date."
		}
		if q.StatusUnread != "" {
			q.Status, q.CanConfirm = workflow.ReleaseStatus{}, false
		}
		if q.Status.ContainerMode {
			q.Status.Notices = stripNotice(q.Status.Notices, workflow.NoticeNoWall)
		}
		if !q.Status.LoginCheckMatches {
			q.Login, q.LoginAt = nil, nil
		}
		q.Status.ExpireLoginCheck(now, q.LoginAt)
		q.CanConfirm = q.CanConfirm && q.Status.LoginCheckFresh && (!q.Status.ContainerMode || q.Status.ObservedRulesError == "")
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
		q := &page.Repos[i]
		if err := q.read(ctx, p, now); err != nil {
			return page, err
		}
	}
	return page, nil
}

func (q *queueRepoView) read(ctx context.Context, p *pgxpool.Pool, now time.Time) error {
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
		if q.Trains[i].Steps, err = readQueueSteps(ctx, p, q.Trains[i].ID); err != nil {
			return err
		}
	}
	if err := q.readReleases(ctx, p, now); err != nil {
		return err
	}
	held, err := workflow.HeldLands(ctx, p, q.Repo, now)
	if err != nil {
		return err
	}
	for _, h := range held {
		q.Held = append(q.Held, queueHoldView{HeldLand: h})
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

func readQueueSteps(ctx context.Context, p *pgxpool.Pool, train string) ([]queueStepView, error) {
	rows, err := p.Query(ctx, `SELECT kind, detail, ok, at FROM repo_merge_train_steps WHERE train_id = $1 ORDER BY id LIMIT 200`, train)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueStepView, error) {
		var s queueStepView
		err := row.Scan(&s.Kind, &s.Detail, &s.OK, &s.At)
		if w := queueStepWords[s.Kind]; w != "" {
			s.Kind = w
		}
		return s, err
	})
}

// readReleases reads the releases that are not over and the last three that are, and the changes that
// wait for one. A change that left its release still shows with it, and says why.
func (q *queueRepoView) readReleases(ctx context.Context, p *pgxpool.Pool, now time.Time) error {
	// Stuck: a minute after the push's permission and its command ended, as Engine.ResolveStuckTrain has it.
	const columns = `id::text, release_phase, why, host, base_sha, tip_sha, solo_why, created_at, ended_at,
			release_phase IN ('pushing', 'uncertain', 'deploying') AND coalesce(greatest(release_until,
				(SELECT c.expires_at FROM commands c WHERE c.id = repo_merge_trains.command_id)) <= now() - interval '1 minute', false),
			release_phase = 'closed' AND EXISTS (SELECT 1 FROM repo_land_requests l
				WHERE l.train_id = repo_merge_trains.id AND l.status = 'failed' AND l.landed_sha <> ''), ` + queueStopColumns
	rows, err := p.Query(ctx, `(SELECT `+columns+`
			FROM repo_merge_trains WHERE repo = $1 AND state = 'releasing' ORDER BY created_at, id)
		UNION ALL (SELECT `+columns+`
			FROM repo_merge_trains WHERE repo = $1 AND release_phase IS NOT NULL AND ended_at IS NOT NULL ORDER BY ended_at DESC, id LIMIT 3)`, q.Repo)
	if err != nil {
		return err
	}
	q.Releases, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueReleaseView, error) {
		var r queueReleaseView
		r.now = now
		return r, row.Scan(&r.ID, &r.Phase, &r.Why, &r.Host, &r.Base, &r.Tip, &r.SoloWhy, &r.StartedAt, &r.EndedAt, &r.Stuck, &r.Unwatched,
			&r.Lease, &r.StoppedAt, &r.SendOver, &r.Read, &r.Cleared)
	})
	if err != nil {
		return err
	}
	const title = `coalesce(nullif(btrim(r.task_summary), ''), r.title)`
	for i := range q.Releases {
		rel := &q.Releases[i]
		rows, err := p.Query(ctx, `SELECT r.id::text, `+title+`, CASE WHEN l.status = 'failed' AND (l.landed_sha <> '' OR l.lease_id IS NOT NULL) THEN 'sent' ELSE coalesce(l.status, '') END,
				CASE WHEN l.detail = $2 THEN '' ELSE coalesce(l.detail, '') END
			FROM (SELECT run_id, min(place) AS place FROM (
				SELECT run_id, place FROM repo_merge_train_items WHERE train_id = $1
				UNION ALL SELECT run_id, 1000 FROM repo_land_requests WHERE train_id = $1) x GROUP BY run_id) c
			JOIN workflow_runs r ON r.id = c.run_id
			LEFT JOIN LATERAL (SELECT status, detail, landed_sha, lease_id FROM repo_land_requests l WHERE l.run_id = c.run_id AND l.train_id = $1 ORDER BY l.id DESC LIMIT 1) l ON true
			ORDER BY c.place, r.id`, rel.ID, rel.Why)
		if err != nil {
			return err
		}
		if rel.Changes, err = pgx.CollectRows(rows, pgx.RowToStructByPos[queueReleaseChange]); err != nil {
			return err
		}
		if rel.Steps, err = readQueueSteps(ctx, p, rel.ID); err != nil {
			return err
		}
	}
	rows, err = p.Query(ctx, `SELECT r.id::text, `+title+`, l.status, l.detail FROM repo_land_requests l JOIN workflow_runs r ON r.id = l.run_id
		WHERE l.repo = $1 AND l.handover IS NOT NULL AND l.status = 'landing' AND l.train_id IS NULL ORDER BY l.id LIMIT 100`, q.Repo)
	if err != nil {
		return err
	}
	q.Waiting, err = pgx.CollectRows(rows, pgx.RowToStructByPos[queueReleaseChange])
	return err
}

func (a *app) mergeQueuePage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var legacy map[string]bool
		for k := range a.releases {
			if k.account == v.acct.ID {
				if legacy == nil {
					legacy = map[string]bool{}
				}
				legacy[k.repo] = true
			}
		}
		page, err := readMergeQueueWith(r.Context(), v.pool, a.cfg.Now(), queueReadOptions{
			containerReleases: a.wf.ContainerReleases,
			legacy:            legacy,
		})
		if err != nil {
			log.Printf("merge queue page: %v", err)
			http.Error(w, "could not read the merge queue", http.StatusInternalServerError)
			return
		}
		if page.Deploy, err = db.DeployWait(r.Context(), a.cfg.DB, a.started); err != nil {
			log.Printf("merge queue page: %v", err)
		}
		for i := range page.Repos {
			for j := range page.Repos[i].Held {
				// Only for a control that nothing else keeps from the page: GitHub answers few questions.
				if h := &page.Repos[i].Held[j]; h.waitsFor(page.Repos[i]) == "" {
					ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
					h.Tip = a.wf.HeldTip(ctx, h.HeldLand)
					cancel()
				}
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := renderMergeQueue(w, page); err != nil {
			log.Printf("merge queue page: %v", err)
		}
	}
}

func renderMergeQueue(w io.Writer, page queuePage) error {
	return mergeQueueTmpl.ExecuteTemplate(w, "queue", page)
}
