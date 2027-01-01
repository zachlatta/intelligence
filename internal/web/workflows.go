package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/settings"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Workflows. Writes go through the JSON API below; pages read what they show through the
// account's own role, like everything else. A host's agents move runs with the host's key
// (`intelligence workflow`, POST /api/workflow-runs/{id}/moves).

//go:embed workflows.html
var workflowsHTML string

var workflowsTmpl = template.Must(template.New("workflows").Funcs(localFuncs).Funcs(template.FuncMap{
	"activityView": func(r runRow, now time.Time) any {
		return struct {
			Run runRow
			Now time.Time
		}{r, now}
	},
	"join": strings.Join, "short": short, "runPrefix": runPrefix, "ago": ago, "markdown": markdown, "plural": plural, "emailSummary": emailSummary, "voiceMemoSummary": voiceMemoSummary,
	"memoryGiB": func(b int64) string { return fmt.Sprintf("%.1f", float64(b)/(1<<30)) },
	"json": func(v any) (template.JS, error) {
		b, err := json.Marshal(v)
		return template.JS(b), err //nolint:gosec // JSON from the server's own values, in a script
	},
	"add": func(a, b int) int { return a + b },
	// count is len that reads a value the page was not given (nil) as none.
	"count": func(v any) int {
		rv := reflect.ValueOf(v)
		if k := rv.Kind(); k == reflect.Slice || k == reflect.Array || k == reflect.Map {
			return rv.Len()
		}
		return 0
	},
	// stepsFinished and stepsPercent: how many of a run's steps are done or skipped, and what share
	"stepsFinished": stepsFinished,
	"stepsPercent": func(steps []stepView) int {
		if len(steps) == 0 {
			return 0
		}
		return stepsFinished(steps) * 100 / len(steps)
	},
	"kind": func(k string) string {
		return map[string]string{"step": "Step", "gate": "Gate", "signoff": "Sign-off"}[k]
	},
}).Parse(workflowsHTML + layoutHTML + modelGroupsHTML))

const maxWorkflow = 1 << 20

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWorkflow))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

// workflowError answers err from the engine: 404, 400 or 409 for what the caller can fix.
func workflowError(w http.ResponseWriter, err error) {
	var ref *workflow.Refusal
	var badCommand *fleet.BadCommandError
	switch {
	case errors.As(err, &badCommand):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, workflow.ErrNotFound):
		http.Error(w, "no such workflow or run in this account", http.StatusNotFound)
	case errors.Is(err, workflow.ErrSecretsNotConfigured):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	case errors.As(err, &ref) && ref.Forbidden:
		http.Error(w, ref.Msg, http.StatusForbidden)
	case errors.As(err, &ref) && ref.Conflict:
		http.Error(w, ref.Msg, http.StatusConflict)
	case errors.As(err, &ref):
		http.Error(w, ref.Msg, http.StatusBadRequest)
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

type workflowRequest struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Definition  json.RawMessage `json:"definition"`
	// VariantOf makes the workflow a model-only variant of that workflow; "" makes it none, and
	// leaving it out keeps what it is.
	VariantOf *string `json:"variantOf,omitempty"`
}

func (req workflowRequest) parse(w http.ResponseWriter) (workflow.Definition, bool) {
	d, err := workflow.Parse(req.Definition)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return d, false
	}
	return d, true
}

// createWorkflow: POST /api/workflows {"name", "description", "definition"}.
func (a *app) createWorkflow(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflowRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		d, ok := req.parse(w)
		if !ok {
			return
		}
		source := ""
		if req.VariantOf != nil {
			source = strings.TrimSpace(*req.VariantOf)
		}
		id, err := a.wf.CreateVariant(r.Context(), v.acct.ID, req.Name, req.Description, d, source)
		if err != nil {
			workflowError(w, err)
			return
		}
		if a.cfg.SeedWorkflows {
			a.wf.SeedRepositorySetupLogged(r.Context()) // an account's first workflow brings it
		}
		w.Header().Set("Location", "/workflows/"+id)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "version": 1})
	}
}

// updateWorkflow: PUT /api/workflows/{id}, the same body: a new version.
func (a *app) updateWorkflow(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workflowRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		d, ok := req.parse(w)
		if !ok {
			return
		}
		id := r.PathValue("id")
		if req.VariantOf != nil {
			trimmed := strings.TrimSpace(*req.VariantOf)
			req.VariantOf = &trimmed
		}
		version, err := a.wf.UpdateWorkflowVariant(r.Context(), v.acct.ID, id, req.Name, req.Description, d, req.VariantOf)
		if err != nil {
			workflowError(w, err)
			return
		}
		writeJSON(w, map[string]any{"id": id, "version": version})
	}
}

// setDefaultWorkflow: PUT /api/workflows/{id}/default {"default": true|false}.
func (a *app) setDefaultWorkflow(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Default *bool `json:"default"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Default == nil {
			http.Error(w, "default is required", http.StatusBadRequest)
			return
		}
		if err := a.wf.SetDefault(r.Context(), v.acct.ID, r.PathValue("id"), *req.Default); err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// deleteWorkflow: DELETE /api/workflows/{id}: 204; 409 while a run of it is still going. Its runs stay.
func (a *app) deleteWorkflow(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := a.wf.DeleteWorkflow(r.Context(), v.acct.ID, r.PathValue("id")); err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// startRun: POST /api/workflow-runs {"workflowId", "input", "summary", "host", "repo", "dependsOn", "dependencyCondition", "secrets",
// "acceptNoLogins", "withoutEnvironment"}: on host, one of the account's, or with none, on the host the workflow names. A
// burst devbox named as host answers 409 with a warning until acceptNoLogins says it was read.
// withoutEnvironment starts a V2 run without its repository's environment.
func (a *app) startRun(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var req struct {
			WorkflowID          string                            `json:"workflowId"`
			Input               string                            `json:"input"`
			Summary             string                            `json:"summary,omitempty"`
			Host                string                            `json:"host"`
			Repo                string                            `json:"repo,omitempty"`
			DependsOn           []string                          `json:"dependsOn,omitempty"`
			DependencyCondition string                            `json:"dependencyCondition,omitempty"`
			Secrets             []workflow.LaunchSecretSubmission `json:"secrets,omitempty"`
			AcceptNoLogins      bool                              `json:"acceptNoLogins,omitempty"`
			WithoutEnvironment  bool                              `json:"withoutEnvironment,omitempty"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		summary, err := workflow.CleanOptionalRunSummary(req.Summary)
		if err != nil {
			workflowError(w, err)
			return
		}
		ctx := workflow.WithInitialSummary(r.Context(), summary)
		if req.AcceptNoLogins {
			ctx = workflow.WithDevboxAccepted(ctx)
		}
		if req.WithoutEnvironment {
			ctx = workflow.WithoutEnvironment(ctx)
		}
		id, err := a.wf.StartRunWithSecrets(ctx, v.acct.ID, v.acct.Username, req.WorkflowID, req.Input, strings.TrimSpace(req.Host), strings.TrimSpace(req.Repo), req.DependsOn, strings.TrimSpace(req.DependencyCondition), req.Secrets)
		if err != nil {
			workflowError(w, err)
			return
		}
		w.Header().Set("Location", "/workflow-runs/"+id)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
	}
}

// startAnywayRun: POST /api/workflow-runs/{id}/start-anyway {}: human-only browser override to
// start a dependency-blocked run anyway.
func (a *app) startAnywayRun(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeJSON(w, r, &req) {
			return
		}
		if err := a.wf.StartAnywayFromBrowser(r.Context(), v.acct.ID, r.PathValue("id")); err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// addRunDependencies: POST /api/workflow-runs/{id}/dependencies {"dependsOn", "dependencyCondition"}:
// adds upstream dependencies to a run still waiting on dependencies (409 otherwise), rejecting cycles.
func (a *app) addRunDependencies(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			DependsOn           []string `json:"dependsOn"`
			DependencyCondition string   `json:"dependencyCondition,omitempty"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		if err := a.wf.AddRunDependencies(r.Context(), v.acct.ID, r.PathValue("id"), req.DependsOn, strings.TrimSpace(req.DependencyCondition)); err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// replyToRun: POST /api/workflow-runs/{id}/reply {"text", "approve"?, "askEventId"?, "hold"?}, or {"choice", "askEventId"}
// for one of the ask's choices: Zach's answer to the note the run waits on. hold goes with approve: "land after run <id> lands" or "land after run <id>'s watch ends".
func (a *app) replyToRun(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req replyToRunRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.Choice != "" {
			if req.Text != "" || req.Approve || req.Hold != "" {
				http.Error(w, "a choice is the whole reply: send only choice and askEventId", http.StatusBadRequest)
				return
			}
			if err := a.wf.ReplyChoiceFromBrowser(r.Context(), v.acct.ID, r.PathValue("id"), req.Choice, req.AskEventID); err != nil {
				workflowError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := a.wf.ReplyFromBrowserForAsk(workflow.WithSignoffHold(r.Context(), req.Hold), v.acct.ID, r.PathValue("id"), req.Text, req.Approve, req.AskEventID); err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// submitRunSecrets: POST /api/workflow-runs/{id}/secrets {"secrets": [{"id","value"}], "text", "approve"}:
// seals the values Zach gave for the ask the run waits on and resumes it with how to fetch them, never the values.
func (a *app) submitRunSecrets(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var req submitRunSecretsRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if err := a.wf.SubmitSecretsFromBrowser(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id"), req.Secrets, req.Text, req.Approve); err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// deleteRunSecret: POST /api/workflow-runs/{id}/secrets/{secret}/delete {}: wipes a stored secret early.
func (a *app) deleteRunSecret(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeJSON(w, r, &req) {
			return
		}
		if err := a.wf.DeleteSecret(r.Context(), v.acct.ID, v.acct.Username, r.PathValue("id"), r.PathValue("secret")); err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// fetchRunSecret: POST /api/workflow-runs/{id}/secrets/fetch {"name"}, from an agent with its host's
// key (`intelligence secret`): {"id", "name", "value"} of a secret stored for a run of that host and
// account. The fetch is recorded; the value is never logged.
func (a *app) fetchRunSecret(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	acct, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if !decodeWorkflowJSON(w, r, &req) {
		return
	}
	s, err := a.wf.FetchSecret(r.Context(), acct.ID, host, r.PathValue("id"), req.Name)
	switch {
	case errors.Is(err, workflow.ErrSecretsNotConfigured):
		workflowMessage(w, http.StatusServiceUnavailable, err.Error())
		return
	case errors.Is(err, workflow.ErrSecretUnreadable):
		workflowMessage(w, http.StatusInternalServerError, err.Error())
		return
	case err != nil:
		workflowResult(w, "", err)
		return
	}
	writeJSON(w, map[string]string{"id": s.ID, "name": s.Name, "value": s.Value})
}

// runInput: POST /api/workflow-runs/{id}/input {"text"}. From a signed-in browser (addRunInput),
// or from an agent with its host's key (`intelligence workflow input`, hostRunInput).
func (a *app) runInput(w http.ResponseWriter, r *http.Request) {
	if _, ok := bearerOf(r); ok {
		a.hostWrite(a.hostRunInput)(w, r)
		return
	}
	a.write(a.addRunInput)(w, r)
}

// hostRunInput sends a run of the key's account more input as an agent on host (its
// PASEO_AGENT_ID in workflow.AgentHeader), never as the human: the orchestrator, the run page
// and workflow_run_events.actor_host say so. {id} is a run id or a prefix of one. It answers
// {"message", "runId", "status"}.
func (a *app) hostRunInput(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var req struct {
			Text string `json:"text"`
		}
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		ref := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
		if !runPrefixRe.MatchString(ref) {
			workflowMessage(w, http.StatusNotFound, "no such run: want a workflow run id or a prefix of one")
			return
		}
		if len(req.Text) > workflow.MaxAPITextBytes {
			workflowMessage(w, http.StatusRequestEntityTooLarge, "text exceeds 1 MiB limit")
			return
		}
		id, err := a.resolveRunRef(r.Context(), acct.ID, ref)
		if errors.Is(err, errNoRunMatch) {
			workflowMessage(w, http.StatusNotFound, err.Error())
			return
		}
		if errors.Is(err, errAmbiguousRunRef) {
			workflowMessage(w, http.StatusBadRequest, err.Error())
			return
		}
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		ctx := workflow.WithHostActor(r.Context(), workflow.HostActor{Host: host, AgentID: r.Header.Get(workflow.AgentHeader)})
		storedAsSecret, err := a.wf.AddInput(ctx, acct.ID, id, req.Text)
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		status := ""
		_ = a.cfg.DB.QueryRow(r.Context(), "SELECT status FROM workflow_runs WHERE id = $1 AND account_id = $2", id, acct.ID).Scan(&status)
		msg := "Sent to run " + id + " (" + status + "): its orchestrator reads it as an agent's input on host " + host + ", not the human's."
		if status != workflow.Running && status != workflow.Stalled {
			msg = "Queued for run " + id + " (" + status + "): its orchestrator gets it when it starts or resumes, as an agent's input on host " + host + ", not the human's."
		}
		writeJSON(w, sentInput(storedAsSecret, map[string]any{"message": msg, "runId": id, "status": status}))
	}
}

func (a *app) addRunInput(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		if _, err := a.wf.AddInput(r.Context(), v.acct.ID, r.PathValue("id"), req.Text); err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// followUpRun: POST /api/workflow-runs/{id}/follow-up {"text", "provider", "model"}.
func (a *app) followUpRun(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text     string `json:"text"`
			Provider string `json:"provider"`
			Model    string `json:"model"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		id, err := a.wf.FollowUpRun(r.Context(), v.acct.ID, r.PathValue("id"), req.Text, req.Provider, req.Model)
		if err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, map[string]string{"id": id})
	}
}

// cancelRun: POST /api/workflow-runs/{id}/cancel with optional cancel fields.
func (a *app) cancelRun(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// This route used to ignore the body. Keep accepting older clients' extra fields.
		var fields workflow.CancelFields
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWorkflow))
		if !decodeOptionalJSON(w, dec, &fields) {
			return
		}
		if err := a.wf.Cancel(workflow.WithCancelFields(r.Context(), fields), v.acct.ID, r.PathValue("id")); err != nil {
			workflowError(w, err)
			return
		}
		a.kickQueue(r.Context()) // a run that ended may make room for a queued one
		w.WriteHeader(http.StatusNoContent)
	}
}

// startQueuedRun: POST /api/workflow-runs/{id}/start {}: a queued run, or a queued start retry,
// starts now, ahead of its queue, whatever its host's load.
func (a *app) startQueuedRun(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := a.wf.StartNow(r.Context(), v.acct.ID, r.PathValue("id")); err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// moveRunHost: POST /api/workflow-runs/{id}/host {"host", "acceptNoLogins"}: a queued run that has not started moves
// to another of the account's hosts, or to "auto" (wherever the queue finds room), in place: the
// same run and approval, its old queue place released in the same transaction. It answers
// {"message"}; a run that has started answers 409, and so does a burst devbox by name, with what it
// lacks, until acceptNoLogins says that was read.
func (a *app) moveRunHost(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Host           string `json:"host"`
			AcceptNoLogins bool   `json:"acceptNoLogins,omitempty"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		ctx := r.Context()
		if req.AcceptNoLogins {
			ctx = workflow.WithDevboxAccepted(ctx)
		}
		msg, err := a.wf.MoveRunHost(ctx, v.acct.ID, r.PathValue("id"), req.Host)
		if err != nil {
			workflowError(w, err)
			return
		}
		a.kickQueue(r.Context()) // the run may start on its new host now
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
	}
}

// startQueued starts the queued runs whose hosts have room. It is best effort: what it misses,
// the queue's own ticker picks up.
func (a *app) startQueued(ctx context.Context) {
	if err := a.wf.StartQueued(ctx); err != nil && ctx.Err() == nil {
		log.Printf("workflow queue: %v", err)
	}
}

// kickQueue asks for a queue pass (startQueued) after a change that may make room or start a
// run. With the server's workers running (queueKicks set), the pass runs in the background and
// the request answers now; kicks that come while one is pending are one pass, which sees all
// their changes. Without them (a synchronous test driver), the pass runs before kickQueue returns.
func (a *app) kickQueue(ctx context.Context) {
	if a.queueKicks == nil {
		a.startQueued(ctx)
		return
	}
	select {
	case a.queueKicks <- struct{}{}:
	default: // a pass is already pending
	}
}

// queueKickWait bounds one background queue pass. What a pass cut short misses, the next kick or
// the queue's ticker picks up.
const queueKickWait = time.Minute

// runQueueKicks runs pass, one at a time, for each kick (kickQueue), until ctx ends.
func (a *app) runQueueKicks(ctx context.Context, pass func(context.Context)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.queueKicks:
			qctx, cancel := context.WithTimeout(ctx, queueKickWait)
			pass(qctx)
			cancel()
		}
	}
}

// deferredWorkWait bounds work a request leaves for after its answer (workflow.Engine.Deferred).
const deferredWorkWait = 2 * time.Minute

// background runs work after the request that left it has answered, until the server stops or
// deferredWorkWait passes.
func (a *app) background(work func(context.Context)) {
	go func() {
		ctx, cancel := context.WithTimeout(a.cfg.Context, deferredWorkWait)
		defer cancel()
		work(ctx)
	}()
}

// moveRun: POST /api/workflow-runs/{id}/moves, from a host's agent with the host's key
// (`intelligence workflow`). It answers {"message"}: what the agent should read next; and for a V1 run's ask
// for its sign-off "handOver", the run whose commits the host now hands to the merge queue.
func (a *app) moveRun(w http.ResponseWriter, r *http.Request) {
	acct, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	var req struct {
		workflow.Move
		workflow.CancelFields
	}
	if !decodeWorkflowJSON(w, r, &req) {
		return
	}
	m := req.Move
	ctx := r.Context()
	if m.Move == "cancel" {
		ctx = workflow.WithCancelFields(ctx, req.CancelFields)
	} else if req.CancelFields != (workflow.CancelFields{}) {
		workflowMessage(w, http.StatusBadRequest, "cancel fields go with cancel")
		return
	}
	// A V2 run's HEAD, agents and commits past its base branch, which the host's agent socket adds
	// to its moves (the run's agents cannot): its gates and its delivery check rest on them.
	// AgentsAllHeader carries the complete live+archived inventory while AgentsHeader stays
	// visible-only for older servers; conflicting or contradictory headers are treated as missing.
	agents, hasAgents := runner.DecodeRunnerAgentHeaders(
		r.Header.Values(runner.AgentsHeader),
		r.Header.Values(runner.AgentsAllHeader),
	)
	rep := workflow.RunnerReport{Head: strings.TrimSpace(r.Header.Get(runner.HeadHeader)), Agents: agents, HasAgents: hasAgents,
		Review: runner.DecodeReviewProof(r.Header.Values(runner.ReviewHeader))}
	ahead, aerr := strconv.Atoi(strings.TrimSpace(r.Header.Get(runner.AheadHeader)))
	uncommitted, uerr := strconv.Atoi(strings.TrimSpace(r.Header.Get(runner.UncommittedHeader)))
	if aerr == nil && uerr == nil {
		rep.Ahead, rep.Uncommitted, rep.HasDelivery = ahead, uncommitted, true
	}
	rep.Committed, rep.Landed = runnerLanding(r)
	ctx = workflow.WithRunnerReport(ctx, rep)
	msg, err := a.wf.MoveRun(ctx, host, r.PathValue("id"), m)
	if err == nil && m.Move != "summarize" { // labeling a run must not start it or another queued run
		a.kickQueue(r.Context()) // a run that ended may make room for a queued one
	}
	if err == nil && a.wf.HandsOver(r.Context(), acct.ID, r.PathValue("id"), m) {
		writeJSON(w, map[string]string{"message": msg, "handOver": r.PathValue("id")}) // cli.CLI starts it
		return
	}
	workflowResult(w, msg, err)
}

func decodeWorkflowJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWorkflow))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		workflowMessage(w, http.StatusBadRequest, "bad request: "+err.Error())
		return false
	}
	return true
}

func workflowMessage(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

func workflowResult(w http.ResponseWriter, msg string, err error) {
	if err != nil {
		var ref *workflow.Refusal
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, workflow.ErrNotFound):
			code, msg = http.StatusNotFound, "no such run on this host"
		case errors.As(err, &ref) && ref.Forbidden:
			code, msg = http.StatusForbidden, ref.Msg
		case errors.As(err, &ref) && ref.Conflict:
			code, msg = http.StatusConflict, ref.Msg
		case errors.As(err, &ref):
			code, msg = http.StatusBadRequest, ref.Msg
		default:
			log.Printf("workflow host request: %v", err)
			msg = "Could not complete the workflow request. Please try again."
		}
		workflowMessage(w, code, msg)
		return
	}
	writeJSON(w, map[string]string{"message": msg})
}

// --- reads, through the account's role ---

type workflowRow struct {
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	Description      string              `json:"description"`
	Version          int                 `json:"version"`
	IsDefault        bool                `json:"isDefault"`
	Definition       workflow.Definition `json:"definition"`
	PendingProposals int                 `json:"pendingProposals"`
	VariantOf        string              `json:"variantOf"`     // the workflow this one is a model variant of, if any
	VariantOfName    string              `json:"variantOfName"` // and its name
	Variants         int                 `json:"variants"`      // how many live variants follow this one
}

func readWorkflows(ctx context.Context, p *pgxpool.Pool, id string) ([]workflowRow, error) {
	rows, err := p.Query(ctx, `SELECT w.id::text, w.name, w.description, w.version, w.is_default, v.definition,
		(SELECT count(*) FROM workflow_proposal_status p WHERE p.workflow_id=w.id AND p.effective_status='pending'
			AND NOT EXISTS (SELECT 1 FROM workflow_proposal_bot_waits d WHERE d.proposal_id=p.id)),
		coalesce(w.variant_of::text, ''), coalesce(src.name, ''),
		(SELECT count(*) FROM workflows c WHERE c.variant_of = w.id AND c.deleted_at IS NULL) FROM workflows w
		JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		LEFT JOIN workflows src ON src.id = w.variant_of
		WHERE w.deleted_at IS NULL AND ($1 = '' OR w.id::text = $1) ORDER BY w.is_default DESC, w.created_at, w.id`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (workflowRow, error) {
		var w workflowRow
		var def []byte
		err := row.Scan(&w.ID, &w.Name, &w.Description, &w.Version, &w.IsDefault, &def, &w.PendingProposals, &w.VariantOf, &w.VariantOfName, &w.Variants)
		if err == nil {
			err = json.Unmarshal(def, &w.Definition)
		}
		return w, err
	})
}

// runAnswerRow is a message a run sent to its requester, as the run page lists it.
type runAnswerRow struct {
	Channel   string
	MessageID string
	ThreadID  string
	SentAt    time.Time
	Checked   bool
}

type runRow struct {
	ActivityETAEstimated                                                 bool
	ActivityWaitingOn                                                    string
	FixedAction                                                          string // its kind, for a run that starts no agent (workflow.StartFixedAction)
	AssignedHost                                                         string // as shown: auto while any host may take it (workflow_run_assigned_hosts); Host is where it is
	WaitedRunID, WaitedRunTitle                                          string // the run that it waits on, if it is one (WaitsOn)
	ActivitySupersededBy                                                 string // workflow_run_activity: queued, held, waiting, stalled, ended or resumed; "" at work
	CurrentActivity                                                      string
	ActivityUpdatedAt, ActivityETA                                       *time.Time
	PausedAt                                                             *time.Time // workflow_runs.paused_at
	RequestedAt                                                          time.Time
	AnsweredAt                                                           *time.Time
	FirstUncheckedAt                                                     *time.Time
	AnswerExpected                                                       bool
	AnsweredVia, Resolution, SteeredTo, ResolutionReason                 string // workflow_run_answer_status
	SteerLive                                                            bool   // its steer chain ends in a live run, which may still answer
	Answers                                                              []runAnswerRow
	ID, Title, Input, Status, Host, Repo, Branch, Workflow, WorkflowID   string
	WorkspaceID, WorkspaceTitle, Orchestrator, ProjectAgent, Note, Error string
	QueueReason                                                          string
	Position                                                             int // in the line of AssignedHost (workflow_run_assigned_queue), 1 next; 0 not queued
	LiveQueuePriorityReason                                              string
	QueuePriorityReason                                                  string
	ScheduleQueuePriority                                                string
	EstimatedMemory                                                      int64
	ProjectSelected, QueuedAtCreation                                    bool
	Step, Version                                                        int
	WorkflowDeleted                                                      bool
	Steps                                                                []workflow.Step
	CreatedAt, UpdatedAt                                                 time.Time
	FinishedAt                                                           *time.Time
	StartRetries                                                         int
	StartRetryAt                                                         *time.Time
	ReconnectWaitDueAt                                                   *time.Time // workflow_runs.reconnect_wait_due_at
	HostOnline, DaemonConnected, RetryKeys                               bool
	HostAvailability                                                     string // host_status.availability: available, returning, away or offline
	RetriedFrom, RetriedTo                                               string
	APIKeyID, APIKeyName, TaskSummary                                    string
	ResumeQueuedAt                                                       *time.Time
	Woken                                                                bool // back in the queue for a notice (the run it waited on ended or landed), not an answer
	// AgentTokenID and AgentTokenAgent: the agent approval token an agent launched the run with,
	// and that agent's PASEO_AGENT_ID.
	AgentTokenID, AgentTokenAgent string
	// Bot owner and ask escalation state (workflow_runs.owner_bot_id, owner_bot_slug, ...).
	OwnerBotID, OwnerBotSlug, AskBlockedBy, EscalatedReason, RepoURL string
	EscalatedToOwner                                                 bool
	// Effective wait state from workflow_run_wait_status (updated with cfg.Now() on runPage).
	WaitNeedsOwner bool
	WaitTargetName string
	WaitHeld       bool // approved, and held for the run WaitTargetName names
}

func (r runRow) ResumeQueued() bool { return r.ResumeQueuedAt != nil }

// ResumedBy is what put a run back in its queue: "answered" or "woken".
func (r runRow) ResumedBy() string {
	if r.Woken {
		return "woken"
	}
	return "answered"
}

// EffectiveQueuePriorityReason is why this run goes (or went) first in its host's queue.
func (r runRow) EffectiveQueuePriorityReason() string {
	if r.LiveQueuePriorityReason != "" {
		return r.LiveQueuePriorityReason
	}
	if r.QueuePriorityReason != "" {
		return r.QueuePriorityReason
	}
	return workflow.PriorityReasonNormal
}

// WentFirst reports whether this run has (or had) priority ahead of normal age order.
func (r runRow) WentFirst() bool {
	return r.EffectiveQueuePriorityReason() != workflow.PriorityReasonNormal
}

// QueuePriorityLabel is the short label shown on the run page for why the run went first.
func (r runRow) QueuePriorityLabel() string {
	switch r.EffectiveQueuePriorityReason() {
	case workflow.PriorityReasonStartedByHand:
		return "Started by hand"
	case workflow.PriorityReasonImmediate:
		return "Immediate priority"
	case workflow.PriorityReasonApprovedSignoff:
		return "Sign-off approved"
	case workflow.PriorityReasonLanding:
		return "Landing"
	case workflow.PriorityReasonWatch:
		return "In watch"
	case workflow.PriorityReasonScheduled:
		return "Scheduled run"
	case workflow.PriorityReasonResumed:
		return "Already began"
	case workflow.PriorityReasonFairness:
		return "Fairness turn"
	default:
		return "Normal order"
	}
}

// QueuePriorityDetail explains why the run goes (or went) in that queue tier.
func (r runRow) QueuePriorityDetail() string {
	switch r.EffectiveQueuePriorityReason() {
	case workflow.PriorityReasonStartedByHand:
		return "started by hand ahead of the host queue"
	case workflow.PriorityReasonImmediate:
		return "immediate priority ahead of normal host queue capacity checks"
	case workflow.PriorityReasonApprovedSignoff:
		return "sign-off is approved; prioritized ahead of scheduled, resumed, and new runs while obeying capacity checks"
	case workflow.PriorityReasonLanding:
		return "landing step; prioritized ahead of scheduled, resumed, and new runs while obeying capacity checks"
	case workflow.PriorityReasonWatch:
		return "in watch; prioritized ahead of scheduled, resumed, and new runs while obeying capacity checks"
	case workflow.PriorityReasonScheduled:
		return "started by a schedule; prioritized ahead of resumed and new runs while obeying capacity checks"
	case workflow.PriorityReasonResumed:
		return "already began and returned to the queue; prioritized ahead of new runs while obeying capacity checks"
	case workflow.PriorityReasonFairness:
		return "promoted after a burst of scheduled runs so waiting runs do not starve"
	default:
		if r.ScheduleQueuePriority == "normal" {
			return "schedule is set to normal queue order (back in line by age)"
		}
		return "normal queue order (oldest first)"
	}
}

// runRowSelect reads runs as runRow (scanRunRow). OFFSET 0 keeps the views of a run's activity and
// answer inside their LATERAL joins, where they read the one run: joined plainly, Postgres works them
// out for every run ever and searches the result for each row listed.
const runRowSelect = `SELECT r.id::text, coalesce(nullif(r.task_summary, ''), r.title), r.input, r.status, r.host, r.repo, r.branch, w.name, r.workflow_id::text, r.workspace_id, r.workspace_title,
	r.orchestrator_id, r.project_agent_id, r.note, r.error, r.step, r.version, v.definition -> 'steps', r.created_at, r.updated_at, r.finished_at,
	w.deleted_at IS NOT NULL, r.start_retries, r.start_retry_at,
	COALESCE((SELECT online FROM host_status WHERE name=r.host),false),
	COALESCE((SELECT online AND connected FROM host_status WHERE name=r.host),false),
	COALESCE((SELECT 'start_retry_keys' = ANY (features) FROM hosts WHERE name=r.host),false), r.queue_reason, coalesce(q.position, 0), r.estimated_memory_bytes,
	r.project_selected, r.queued_at_creation, r.requested_at, r.answer_expected,
 st.answered_at, coalesce(st.answered_via::text, ''), coalesce(st.resolution, ''), coalesce(st.steered_to::text, ''), coalesce(st.reason, ''), coalesce(st.steer_live, false),
 (SELECT min(sent_at) FROM workflow_run_answers WHERE run_id=r.id AND NOT checked),
 (SELECT coalesce(jsonb_agg(jsonb_build_object('Channel',channel,'MessageID',message_id,'ThreadID',thread_id,'SentAt',sent_at,'Checked',checked) ORDER BY sent_at,id),'[]'::jsonb) FROM workflow_run_answers WHERE run_id=r.id), r.current_activity, r.activity_updated_at, activity.activity_eta, activity.activity_eta_estimated, activity.activity_waiting_on,
 coalesce(r.retried_from_run_id::text, ''),
 coalesce((SELECT r2.id::text FROM workflow_runs r2 WHERE r2.retried_from_run_id = r.id ORDER BY r2.created_at DESC LIMIT 1), ''),
 coalesce(r.api_key_id::text, ''),
 coalesce(ak.name, ''), r.task_summary,
 coalesce((SELECT availability FROM host_status WHERE name=r.host),'offline'),
 r.resume_queued_at, coalesce((SELECT e.kind = 'message' FROM workflow_run_events e WHERE e.id = r.resume_event_id), false), r.reconnect_wait_due_at,
 coalesce(r.agent_token_id::text, ''),
 coalesce((SELECT u.agent_id FROM audit u WHERE u.grant_id = r.agent_token_id AND u.run_id = r.id AND u.action = 'grant.use' AND u.permission = 'launch' AND u.result = 'done' ORDER BY u.id LIMIT 1), ''),
 coalesce(r.owner_bot_id::text, ''), r.owner_bot_slug, r.ask_blocked_by, r.escalated_to_owner, r.escalated_reason, coalesce(r.repo_url, ''),
 activity.needs_owner, activity.activity_waiting_on, EXISTS (SELECT 1 FROM signoff_changes h WHERE h.run_id = r.id AND h.hold_state = 'waiting'),
 coalesce(q.queue_priority_reason, ''), r.queue_priority_reason, coalesce(sched.queue_priority, ''), r.paused_at, activity.activity_superseded_by, coalesce(waited.id, ''), coalesce(waited.title, ''), r.fixed_action,
 (SELECT a.assigned_host FROM workflow_run_assigned_hosts a WHERE a.run_id = r.id)
	FROM workflow_runs r JOIN workflows w ON w.id = r.workflow_id JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
 CROSS JOIN LATERAL (SELECT * FROM workflow_run_activity a WHERE a.run_id = r.id OFFSET 0) activity
	LEFT JOIN workflow_run_assigned_queue q ON q.run_id = r.id
	LEFT JOIN LATERAL (SELECT * FROM workflow_run_answer_status s WHERE s.id = r.id OFFSET 0) st ON true
	LEFT JOIN credentials ak ON ak.id = r.api_key_id
	LEFT JOIN workflow_schedules sched ON sched.id = r.schedule_id ` + waitedRunJoin

// newestRunRows is runRowSelect for one page of the runs matching where (over r, workflow_runs, and w,
// its workflow), newest first; limit is its LIMIT (and OFFSET). It chooses the page's runs before it
// reads anything else about them: left to Postgres, whether every matching run's activity and answer
// are read first, only to be cut off, would hang on its statistics.
func newestRunRows(where, limit string) string {
	const newest = " ORDER BY r.created_at DESC, r.id DESC"
	return runRowSelect + "WHERE r.id = ANY(ARRAY(SELECT r.id FROM workflow_runs r JOIN workflows w ON w.id = r.workflow_id " +
		where + newest + " " + limit + "))" + newest
}

func scanRunRow(row pgx.CollectableRow) (runRow, error) {
	var r runRow
	var steps, answers []byte
	err := row.Scan(&r.ID, &r.Title, &r.Input, &r.Status, &r.Host, &r.Repo, &r.Branch, &r.Workflow, &r.WorkflowID, &r.WorkspaceID, &r.WorkspaceTitle,
		&r.Orchestrator, &r.ProjectAgent, &r.Note, &r.Error, &r.Step, &r.Version, &steps, &r.CreatedAt, &r.UpdatedAt, &r.FinishedAt, &r.WorkflowDeleted,
		&r.StartRetries, &r.StartRetryAt, &r.HostOnline, &r.DaemonConnected, &r.RetryKeys, &r.QueueReason, &r.Position, &r.EstimatedMemory, &r.ProjectSelected, &r.QueuedAtCreation, &r.RequestedAt, &r.AnswerExpected, &r.AnsweredAt, &r.AnsweredVia, &r.Resolution, &r.SteeredTo, &r.ResolutionReason, &r.SteerLive, &r.FirstUncheckedAt, &answers, &r.CurrentActivity, &r.ActivityUpdatedAt, &r.ActivityETA, &r.ActivityETAEstimated, &r.ActivityWaitingOn, &r.RetriedFrom, &r.RetriedTo, &r.APIKeyID, &r.APIKeyName, &r.TaskSummary, &r.HostAvailability, &r.ResumeQueuedAt, &r.Woken, &r.ReconnectWaitDueAt, &r.AgentTokenID, &r.AgentTokenAgent, &r.OwnerBotID, &r.OwnerBotSlug, &r.AskBlockedBy, &r.EscalatedToOwner, &r.EscalatedReason, &r.RepoURL, &r.WaitNeedsOwner, &r.WaitTargetName, &r.WaitHeld, &r.LiveQueuePriorityReason, &r.QueuePriorityReason, &r.ScheduleQueuePriority, &r.PausedAt, &r.ActivitySupersededBy, &r.WaitedRunID, &r.WaitedRunTitle, &r.FixedAction, &r.AssignedHost)
	if err == nil {
		if r.WaitHeld {
			r.WaitTargetName = r.WaitsOn().String()
		}
		r.CurrentActivity = workflow.CleanActivity(r.CurrentActivity)
		err = json.Unmarshal(steps, &r.Steps)
		if err == nil {
			err = json.Unmarshal(answers, &r.Answers)
		}
		for i := range r.Answers { // JSON keeps Postgres's fixed offset; show them in the zone of the run's other times
			r.Answers[i].SentAt = r.Answers[i].SentAt.Local()
		}
	}
	return r, err
}

// ActivityETAAt also honors the page clock (including an injected engine clock).
func (r runRow) ActivityETAAt(now time.Time) *time.Time {
	if r.ActivityWaitingOn != "" || (r.ActivityETAEstimated && r.ActivityETA != nil && !r.ActivityETA.After(now)) {
		return nil
	}
	return r.ActivityETA
}

func (r runRow) ActivityStale(now time.Time) bool {
	return r.ActivityUpdatedAt != nil && now.Sub(*r.ActivityUpdatedAt) > 30*time.Minute
}

// ActivityCurrent says whether r's activity is what it does now: r is at work, and said it lately.
func (r runRow) ActivityCurrent(now time.Time) bool {
	return r.ActivitySupersededBy == "" && !r.ActivityStale(now)
}

// ActivityLead goes before the activity of a run that is no longer at it: what the run does instead.
func (r runRow) ActivityLead() string {
	switch r.ActivitySupersededBy {
	case "":
		return ""
	case "ended":
		return "Last activity: "
	case "held":
		return "Held for another run now. Last report: "
	case "resumed":
		return "At work again. Last report: "
	}
	return strings.ToUpper(r.ActivitySupersededBy[:1]) + r.ActivitySupersededBy[1:] + " now. Last report: "
}

// Where reads as: what a run is doing now.
func (r runRow) Where() string {
	if r.Position > 0 {
		return r.InLine()
	}
	switch r.Status {
	case workflow.Queued:
		return r.InLine()
	case workflow.FindingProject:
		return "finding the project"
	case workflow.StartingOrchestrator:
		return "starting the orchestrator"
	case workflow.Running, workflow.Waiting, workflow.ParkedSignoff, workflow.Stalled:
		if r.Step < len(r.Steps) {
			return r.Steps[r.Step].Title
		}
	}
	return ""
}

// InLine says where a queued run is in its host's queue: "2nd in line for host-1",
// or "answered — first in queue for host-1" for an answered run back in the queue ("woken" for one
// that waited on another run). A run any host may take waits for auto.
func (r runRow) InLine() string {
	if r.ResumeQueued() {
		if r.Position == 1 {
			return r.ResumedBy() + " — first in queue for " + r.AssignedHost
		}
		if r.Position > 1 {
			return r.ResumedBy() + " — " + ordinal(r.Position) + " in line for " + r.AssignedHost
		}
		return r.ResumedBy() + " — queued for room on " + r.AssignedHost
	}
	if r.Position < 1 {
		return "queued for room on " + r.AssignedHost
	}
	return ordinal(r.Position) + " in line for " + r.AssignedHost
}

func ordinal(n int) string {
	suffix := "th"
	switch {
	case n%100 >= 11 && n%100 <= 13:
	case n%10 == 1:
		suffix = "st"
	case n%10 == 2:
		suffix = "nd"
	case n%10 == 3:
		suffix = "rd"
	}
	return fmt.Sprintf("%d%s", n, suffix)
}

// StatusLabel and StatusClass show a run's status as the pages' badges do.
func (r runRow) StatusLabel() string {
	if r.RetryStatus() != "" {
		if r.StartRetryAt != nil {
			return "retry queued"
		}
		return "retrying"
	}
	if r.PausedAt != nil {
		return "paused"
	}
	switch r.Status {
	case workflow.WaitingDependency:
		return "waiting on dependency"
	case workflow.DependencyBlocked:
		return "blocked on dependency"
	case workflow.FindingProject, workflow.StartingOrchestrator, workflow.Running:
		return "running"
	case workflow.Stalled:
		return "Stalled"
	case workflow.Waiting:
		if !r.WaitNeedsOwner && r.WaitTargetName != "" {
			return "waiting on " + r.WaitTargetName
		}
		return "needs you"
	case workflow.ParkedSignoff:
		if r.WaitHeld {
			return "waiting on " + r.WaitTargetName
		}
		if !r.WaitNeedsOwner && r.WaitTargetName != "" {
			return "waiting on " + r.WaitTargetName + "'s sign-off"
		}
		return "needs your sign-off"
	}
	return r.Status
}

// RetryStatus describes either the next queued retry or the delivery in progress.
func (r runRow) RetryStatus() string {
	if r.Error == "" || (r.Status != workflow.FindingProject && r.Status != workflow.StartingOrchestrator) {
		return ""
	}
	if r.StartRetryAt != nil {
		return fmt.Sprintf("Retry %d of %d queued", r.StartRetries+1, workflow.StartRetryLimit)
	}
	return fmt.Sprintf("Retry %d of %d sent", r.StartRetries, workflow.StartRetryLimit)
}

// RetryInQueue says r's start retry waits in its host's queue for room, so Start retry now can send
// it ahead of the queue.
func (r runRow) RetryInQueue() bool {
	return r.Position > 0 && r.StartRetryAt != nil && r.Status != workflow.Queued
}

// NothingRan says whether r has started no agent: no project finder and no orchestrator. A run
// that fails so did no work, and its page says so in plain words.
// A fixed action (workflow.StartFixedAction) works without one.
func (r runRow) NothingRan() bool {
	return r.Orchestrator == "" && r.ProjectAgent == "" && r.FixedAction == ""
}

// WaitsForReconnect says r's start retry waits up to workflow.ReconnectWaitLimit for its host to
// reconnect rather than workflow.RetryWaitLimit: the host is offline or its Paseo daemon is not
// connected, and r has started no agent.
func (r runRow) WaitsForReconnect() bool {
	return r.StartRetryAt != nil && r.NothingRan() && r.RetryKeys && !r.DaemonConnected
}

// ReconnectDeadline is when r fails if its host has not reconnected: ReconnectWaitLimit after its
// start retry was first due.
func (r runRow) ReconnectDeadline() time.Time {
	due := r.ReconnectWaitDueAt
	if due == nil {
		due = r.StartRetryAt
	}
	if due == nil {
		return time.Time{}
	}
	return due.Add(workflow.ReconnectWaitLimit)
}

func (r runRow) RetryDeadline() time.Time {
	if r.StartRetryAt == nil {
		return time.Time{}
	}
	return r.StartRetryAt.Add(workflow.RetryWaitLimit)
}

func (r runRow) StatusClass() string {
	if r.PausedAt != nil {
		return "st-queued"
	}
	switch r.Status {
	case workflow.FindingProject, workflow.StartingOrchestrator, workflow.Running:
		return "st-running"
	case workflow.Waiting, workflow.ParkedSignoff:
		return "st-needs"
	case workflow.Queued, workflow.WaitingDependency:
		return "st-queued"
	case workflow.Succeeded:
		return "st-done"
	case workflow.Failed, workflow.Stalled, workflow.DependencyBlocked:
		return "st-error"
	}
	return ""
}

func (r runRow) Live() bool {
	return r.FinishedAt == nil
}

type runEvent struct {
	ID              int64
	Kind            string
	Step, ToStep    *int
	Text            string
	At              time.Time
	InputStatus     string
	InputError      string
	APIKeyID        string
	APIKeyName      string
	MCPTokenID      string
	ActorHost       string // an agent on this host sent it with the host's key
	ActorAgentID    string
	ActorName       string // of a cancel with an agent approval token: its bot's name, else its agent's title
	StandingInputID string
	AgentTokenID    string // an agent sent it with Zach's agent approval token
}

// stepView is one step of a run as its page shows it.
type stepView struct {
	workflow.Step
	N      int    // 1-based
	State  string // pending, running, asking, done, skipped, sent-back
	Label  string
	Events []runEvent
	Visits []time.Duration // how long each time the orchestrator was handed it took, the current one so far
	Spent  time.Duration   // all of them
	OnIt   bool            // the run is on it now
}

// stepVisit is one time a run was on a step (workflow_run_step_visits); End is nil while it is on it.
type stepVisit struct {
	Step  int
	Start time.Time
	End   *time.Time
}

// SpentLabel is the time spent on the step, as its node shows it; "" for a step not yet reached.
func (s stepView) SpentLabel() string {
	if len(s.Visits) == 0 {
		return ""
	}
	if s.OnIt {
		return humanDuration(s.Spent) + " so far"
	}
	return humanDuration(s.Spent)
}

func (s stepView) SpentDetail() string {
	if len(s.Visits) < 2 {
		if s.OnIt {
			return "so far"
		}
		return "1 visit"
	}
	parts := make([]string, len(s.Visits))
	for i, d := range s.Visits {
		parts[i] = humanDuration(d)
	}
	if s.OnIt {
		parts[len(parts)-1] += " so far"
	}
	return fmt.Sprintf("%d visits: %s", len(s.Visits), strings.Join(parts, ", "))
}

func stepsFinished(steps []stepView) int {
	n := 0
	for _, s := range steps {
		if s.State == "done" || s.State == "skipped" {
			n++
		}
	}
	return n
}

func stepViews(r runRow, events []runEvent, visits []stepVisit, now time.Time) []stepView {
	out := make([]stepView, len(r.Steps))
	for i, s := range r.Steps {
		out[i] = stepView{Step: s, N: i + 1, State: "pending", Label: "waiting"}
	}
	for _, e := range events {
		if e.Step == nil || *e.Step >= len(out) {
			continue
		}
		v := &out[*e.Step]
		v.Events = append(v.Events, e)
		switch e.Kind {
		case "next", "done":
			v.State, v.Label = "done", "done"
		case "skip":
			v.State, v.Label = "skipped", "skipped"
		case "back":
			v.State, v.Label = "sent-back", "sent back"
		case "ask":
			v.State, v.Label = "asking", "asked you"
		case "reply":
			v.State, v.Label = "done", "replied"
		case "fail":
			v.State, v.Label = "failed", "failed"
		}
	}
	if (r.Status == workflow.Running || r.Status == workflow.Waiting || r.Status == workflow.ParkedSignoff || r.Status == workflow.Stalled) && r.Step >= 0 && r.Step < len(out) {
		v := &out[r.Step]
		v.State, v.Label = "running", "running"
		if r.PausedAt != nil {
			v.Label = "paused"
		}
		if r.Status == workflow.Stalled {
			v.State, v.Label = "stalled", "stalled"
		}
		if r.Status == workflow.Waiting || r.Status == workflow.ParkedSignoff {
			if !r.WaitNeedsOwner && r.WaitTargetName != "" {
				v.State, v.Label = "asking", "waiting on "+r.WaitTargetName
			} else {
				v.State, v.Label = "asking", "asking you"
			}
		}
	}
	for _, sv := range visits {
		if sv.Step < 0 || sv.Step >= len(out) {
			continue
		}
		v := &out[sv.Step]
		end := now
		if sv.End != nil {
			end = *sv.End
		} else {
			v.OnIt = true
		}
		d := max(0, end.Sub(sv.Start))
		v.Visits = append(v.Visits, d)
		v.Spent += d
	}
	return out
}

type agentRow struct {
	ID, Title, Provider, Model, Status, Parent string
	Depth                                      int
	Host                                       string // where it is: a V2 run's agents stay where each of its containers was
	Container                                  bool   // it is a V2 run's, in its container
	Limit                                      string // workflow_run_agents.transcript_limit
	Entries                                    int    // a V2 run's: how many entries of its transcript are stored
}

func (a agentRow) URL() string { return "/hosts/" + a.Host + "/agents/" + a.ID }

// runAgentsSQL reads a run's agent tree: $1 host, $2 roots, $3 live, $4 run, $5 finished_at.
//
// Its members are what recorded_agents holds for the run, read without scanning the view (every
// snapshot the host has): the host's live agents (all of them while the run is live; for a
// finished run the ones it remembers, or for a run from before snapshots the ones started before
// it ended), and the agents the run remembers that are no longer live, each from its newest
// snapshot in any run and closed, as recorded_agents shows them.
const runAgentsSQL = `WITH RECURSIVE members AS (
        SELECT a.id, a.title, a.provider, a.model, a.status, a.parent_id, a.created_at
        FROM agents a WHERE a.host=$1 AND ($3::boolean OR
            (NOT EXISTS (SELECT 1 FROM workflow_run_agents h WHERE h.run_id=$4)
                AND (a.created_at IS NULL OR a.created_at <= $5::timestamptz OR a.id=ANY($2))) OR EXISTS
            (SELECT 1 FROM workflow_run_agents h WHERE h.run_id=$4 AND h.host=a.host AND h.agent_id=a.id))
        UNION ALL
        SELECT s.id, s.title, s.provider, s.model, 'closed', s.parent_id, s.created_at
        FROM workflow_run_agents m
        CROSS JOIN LATERAL (SELECT h.agent FROM workflow_run_agents h WHERE h.host=m.host AND h.agent_id=m.agent_id
            ORDER BY h.captured_at DESC, h.run_id LIMIT 1) newest
        CROSS JOIN LATERAL jsonb_populate_record(NULL::agents, newest.agent) s
        WHERE m.run_id=$4 AND m.host=$1
            AND NOT EXISTS (SELECT 1 FROM agents live WHERE live.host=m.host AND live.id=m.agent_id)
    ), tree AS (
		SELECT a.id, a.title, a.provider, a.model, a.status, a.parent_id, 0 AS depth,
			ARRAY[lpad(array_position($2::text[], a.id)::text, 3, '0')] AS path
		FROM members a WHERE a.id = ANY($2)
		UNION ALL
		SELECT a.id, a.title, a.provider, a.model, a.status, a.parent_id, t.depth + 1,
			t.path || (coalesce(to_char(a.created_at AT TIME ZONE 'UTC', 'YYYYMMDDHH24MISSUS'), '') || a.id)
		FROM members a JOIN tree t ON a.parent_id = t.id WHERE t.depth < 6)
		SELECT id, title, provider, model, status, parent_id, depth FROM tree ORDER BY path`

// containerAgentsSQL reads the agents of all of V2 run $1's containers, by when they started.
const containerAgentsSQL = `SELECT h.agent_id, coalesce(h.agent ->> 'title', ''), coalesce(h.agent ->> 'provider', ''), coalesce(h.agent ->> 'model', ''),
		` + fleet.ContainerAgentStatus + `, coalesce(h.agent ->> 'parent_id', ''), h.host, h.transcript_limit, h.transcript_entries
	FROM workflow_run_agents h JOIN workflow_runs r ON r.id = h.run_id
	WHERE h.run_id = $1 AND h.container_id <> ''
	ORDER BY (h.agent ->> 'created_at')::timestamptz, h.agent_id`

// containerAgents are a V2 run's agents as a tree in order. An earlier container's stay, so there may be more
// than one orchestrator. The parents are the guest's word: an agent that they put in a circle is listed too.
func containerAgents(ctx context.Context, p *pgxpool.Pool, run string) ([]agentRow, error) {
	rows, err := p.Query(ctx, containerAgentsSQL, run)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentRow, error) {
		a := agentRow{Container: true}
		err := row.Scan(&a.ID, &a.Title, &a.Provider, &a.Model, &a.Status, &a.Parent, &a.Host, &a.Limit, &a.Entries)
		return a, err
	})
	if err != nil || len(list) == 0 {
		return nil, err
	}
	type key struct{ host, id string }
	known, children, done := map[key]bool{}, map[key][]agentRow{}, map[key]bool{}
	for _, a := range list {
		known[key{a.Host, a.ID}] = true
		children[key{a.Host, a.Parent}] = append(children[key{a.Host, a.Parent}], a)
	}
	out := make([]agentRow, 0, len(list))
	var add func(a agentRow, depth int)
	add = func(a agentRow, depth int) {
		k := key{a.Host, a.ID}
		if done[k] {
			return
		}
		done[k], a.Depth = true, min(depth, 6)
		out = append(out, a)
		for _, c := range children[k] {
			add(c, depth+1)
		}
	}
	for _, a := range list {
		if !known[key{a.Host, a.Parent}] {
			add(a, 0)
		}
	}
	for _, a := range list {
		add(a, 0)
	}
	return out, nil
}

// runAgents are the run's project finder and orchestrator on its host, and the orchestrator's
// sub-agents, theirs, and so on, as a tree in order; or, for a V2 run, its containers' (containerAgents).
func runAgents(ctx context.Context, p *pgxpool.Pool, r runRow) ([]agentRow, error) {
	if inside, err := containerAgents(ctx, p, r.ID); err != nil || len(inside) > 0 {
		return inside, err
	}
	roots := []string{}
	for _, id := range []string{r.ProjectAgent, r.Orchestrator} {
		if id != "" {
			roots = append(roots, id)
		}
	}
	if len(roots) == 0 {
		return nil, nil
	}
	// path orders the tree: each agent under its parent, siblings by when they started
	rows, err := p.Query(ctx, runAgentsSQL, r.Host, roots, r.Live(), r.ID, r.FinishedAt)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentRow, error) {
		a := agentRow{Host: r.Host}
		err := row.Scan(&a.ID, &a.Title, &a.Provider, &a.Model, &a.Status, &a.Parent, &a.Depth)
		return a, err
	})
}

func readHosts(ctx context.Context, p *pgxpool.Pool) ([]string, error) {
	rows, err := p.Query(ctx, `SELECT name FROM host_status
		WHERE NOT archived
		  AND coalesce(availability, 'offline') <> 'archived'
		  AND NOT (ephemeral AND coalesce(availability, 'offline') = 'provisioning')
		ORDER BY online DESC, name`)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if out == nil {
		out = []string{}
	}
	return out, err
}

// taskHost is a host the task composer offers to run a task on: a host of the account's that has
// reported. Unavailable ones (offline, or an intermittent host that is away or only just back) are
// listed but cannot be picked: a run there would wait for it. Status says which. Archived hosts
// and unready or deleted ephemeral devboxes are not listed.
type taskHost struct {
	Name   string
	Online bool
	Status string
	// Warning is what to know before picking it: a burst devbox has none of the account's logins.
	Warning string
}

func readTaskHosts(ctx context.Context, p *pgxpool.Pool) ([]taskHost, error) {
	rows, err := p.Query(ctx, `SELECT name, coalesce(available, false), coalesce(availability, 'offline'), ephemeral
		FROM host_status
		WHERE NOT archived
		  AND coalesce(availability, 'offline') <> 'archived'
		  AND NOT (ephemeral AND coalesce(availability, 'offline') = 'provisioning')
		ORDER BY available DESC, name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (taskHost, error) {
		var h taskHost
		var box bool
		err := row.Scan(&h.Name, &h.Online, &h.Status, &box)
		if box {
			h.Warning = workflow.DevboxNoLogins(h.Name)
		}
		return h, err
	})
}

// repoOption is a repository a workflow can always use: a main checkout some of the account's
// hosts reported (their workspaces' project root).
type repoOption struct {
	Directory string   `json:"directory"`
	Project   string   `json:"project"`
	Hosts     []string `json:"hosts"`
}

func readRepos(ctx context.Context, p *pgxpool.Pool) ([]repoOption, error) {
	rows, err := p.Query(ctx, `SELECT directory, max(project), array_agg(DISTINCT host ORDER BY host) FROM host_repositories
		GROUP BY directory ORDER BY lower(max(project)), directory`)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (repoOption, error) {
		var r repoOption
		err := row.Scan(&r.Directory, &r.Project, &r.Hosts)
		return r, err
	})
	if out == nil {
		out = []repoOption{}
	}
	return out, err
}

var workflowIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func renderWorkflows(w http.ResponseWriter, name string, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := workflowsTmpl.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

type runStatusTab struct {
	Key, Label string
	Statuses   []string
	// Unanswered: the tab also lists runs that owed an answer and ended without one
	// (workflow_runs_ended_unanswered), as the Needs you section above it does.
	Unanswered bool
	Count      int
	Selected   bool
}

func runStatusTabs(selected string) []runStatusTab {
	tabs := []runStatusTab{
		{Key: "all", Label: "All"},
		{Key: "running", Label: "Running", Statuses: []string{workflow.FindingProject, workflow.StartingOrchestrator, workflow.Running}},
		{Key: "waiting_dependency", Label: "Waiting on dep", Statuses: []string{workflow.WaitingDependency}},
		{Key: "dependency_blocked", Label: "Blocked", Statuses: []string{workflow.DependencyBlocked}},
		{Key: "queued", Label: "Queued", Statuses: []string{workflow.Queued}},
		{Key: "waiting", Label: "Needs you", Statuses: []string{workflow.Waiting, workflow.ParkedSignoff}, Unanswered: true},
		{Key: "stalled", Label: "Stalled", Statuses: []string{workflow.Stalled}},
		{Key: "completed", Label: "Completed", Statuses: []string{workflow.Succeeded}},
		{Key: "failed", Label: "Failed", Statuses: []string{workflow.Failed}},
		{Key: "canceled", Label: "Canceled", Statuses: []string{workflow.Canceled}},
	}
	found := false
	for i := range tabs {
		tabs[i].Selected = tabs[i].Key == selected
		found = found || tabs[i].Selected
	}
	if !found {
		tabs[0].Selected = true
	}
	return tabs
}

// queueHead is the first run assigned to a host in its line (workflow_run_assigned_queue) and why it
// waits. The runs any host may take are one line, whichever hosts' queues they wait in.
type queueHead struct {
	Host, RunID, Title, Reason string // Host is auto, or the one the runs are assigned to
	Queued                     int    // runs assigned to Host in a queue, the head included
	ResumeQueued               bool   // an answered waiting run, back in the queue
	Position                   int    // over 1 when runs any host may take wait there before it
}

// Place is the head's place in its line, as ordinal says it.
func (h queueHead) Place() string { return ordinal(h.Position) }

// readQueueHeads reads each line's head, so the Workflows page can say what holds the queue.
func readQueueHeads(ctx context.Context, p *pgxpool.Pool) ([]queueHead, error) {
	rows, err := p.Query(ctx, `SELECT DISTINCT ON (q.assigned_host) q.assigned_host, q.run_id::text, q.title, q.queue_reason,
		(count(*) OVER (PARTITION BY q.assigned_host))::int, r.resume_queued_at IS NOT NULL, q.position
		FROM workflow_run_assigned_queue q JOIN workflow_runs r ON r.id = q.run_id
		ORDER BY q.assigned_host, q.position`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueHead, error) {
		var h queueHead
		err := row.Scan(&h.Host, &h.RunID, &h.Title, &h.Reason, &h.Queued, &h.ResumeQueued, &h.Position)
		return h, err
	})
}

// pageReadsAtOnce is how many of a page's reads run side by side. It leaves one of the page pool's
// connections (db.PagePool) for other requests of the account.
const pageReadsAtOnce = 3

// sideBySide runs reads, at most limit at once, starting them in order. The first to fail, or ctx's
// end, stops the rest, and its error is returned once all that started have returned. A read's panic
// goes on in the caller, where the server recovers it, rather than ending the process.
func sideBySide(ctx context.Context, limit int, reads ...func(context.Context) error) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var wg sync.WaitGroup
	var panicked atomic.Pointer[any]
	slots := make(chan struct{}, limit)
	for _, read := range reads {
		slots <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			defer func() {
				if p := recover(); p != nil {
					log.Printf("a page's read panicked: %v\n%s", p, debug.Stack())
					panicked.CompareAndSwap(nil, &p)
					stop(errors.New("a read panicked"))
				}
			}()
			if err := read(ctx); err != nil {
				stop(err)
			}
		})
	}
	wg.Wait()
	if p := panicked.Load(); p != nil {
		panic(*p)
	}
	return context.Cause(ctx)
}

// longWait is a run that had begun and has waited long to go on (workflow.LongQueueWait).
type longWait struct {
	RunID, Title, Host, Reason, Bot string // Bot is the live bot that owns it, "" for none
	Since                           time.Time
	Told                            bool // Bot was told of this wait
}

// For is how long it has waited, as ago says it.
func (w longWait) For(now time.Time) string { return strings.TrimSuffix(ago(now, w.Since), " ago") }

// readLongWaits reads the runs waiting long at now, the longest first.
func readLongWaits(ctx context.Context, p *pgxpool.Pool, now time.Time) ([]longWait, error) {
	rows, err := p.Query(ctx, `SELECT w.run_id::text, coalesce(nullif(r.task_summary, ''), r.title), w.host, r.queue_reason, coalesce(b.name, ''),
			w.waiting_since, coalesce(w.told_at >= w.waiting_since, false)
		FROM workflow_run_queue_waits w JOIN workflow_runs r ON r.id = w.run_id
		LEFT JOIN bots b ON b.id = r.owner_bot_id AND b.deleted_at IS NULL
		WHERE w.began AND w.waiting_since <= $1 ORDER BY w.waiting_since, w.run_id`, now.Add(-workflow.LongQueueWait))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[longWait])
}

// workflowsPage: GET /workflows: a new task, the account's workflows and their runs.
func workflowsPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, query := r.Context(), r.URL.Query()
		tabs := runStatusTabs(query.Get("status"))
		var selected runStatusTab
		for _, tab := range tabs {
			if tab.Selected {
				selected = tab
			}
		}
		type statusCount struct {
			Status string
			Count  int
		}
		var (
			wfs                             []workflowRow
			byStatus                        []statusCount
			unanswered                      unansweredRuns
			waitingRuns                     []waitingRun
			list                            runsPage
			activeRuns                      []runRow
			hosts                           []string
			taskHosts                       []taskHost
			heads                           []queueHead
			longWaits                       []longWait
			pendingStanding, activeStanding []standingInputView
		)
		readList := func(ctx context.Context, only []string, statuses ...string) (err error) {
			list, err = readRunsPage(ctx, v.pool, query.Get("q"), query.Get("page"), only, statuses...)
			return err
		}
		// Every read is as the account's SQL role, including its RLS. The longest come first, so that
		// none of them is left to run alone at the end.
		reads := []func(context.Context) error{
			// Attention banners must not depend on the list's filter, search or pagination.
			// Runs that wait on their bot, or on the agent that started them, are excluded from Needs you and
			// from the Needs you tab count and list.
			func(ctx context.Context) (err error) {
				waitingRuns, err = readWaitingRuns(ctx, v.pool, cfg.Now())
				return err
			},
			func(ctx context.Context) (err error) { activeRuns, err = readActiveRuns(ctx, v.pool); return err },
			// Runs that owed an answer and ended without one: failed or canceled, so counted apart from
			// the waiting statuses the Needs you tab also counts.
			func(ctx context.Context) (err error) { unanswered, err = readUnansweredRuns(ctx, v.pool); return err },
			func(ctx context.Context) (err error) { heads, err = readQueueHeads(ctx, v.pool); return err },
			func(ctx context.Context) (err error) {
				longWaits, err = readLongWaits(ctx, v.pool, cfg.Now())
				return err
			},
			func(ctx context.Context) error {
				rows, err := v.pool.Query(ctx, "SELECT status, count(*) FROM workflow_runs GROUP BY status")
				if err != nil {
					return err
				}
				byStatus, err = pgx.CollectRows(rows, pgx.RowToStructByPos[statusCount])
				return err
			},
			func(ctx context.Context) (err error) { wfs, err = readWorkflows(ctx, v.pool, ""); return err },
			func(ctx context.Context) (err error) { hosts, err = readHosts(ctx, v.pool); return err },
			func(ctx context.Context) (err error) { taskHosts, err = readTaskHosts(ctx, v.pool); return err },
			func(ctx context.Context) (err error) {
				pendingStanding, activeStanding, err = readStandingInputs(ctx, v.pool)
				return err
			},
		}
		if !selected.Unanswered {
			reads = slices.Insert(reads, 0, func(ctx context.Context) error { return readList(ctx, nil, selected.Statuses...) })
		}
		err := sideBySide(ctx, pageReadsAtOnce, reads...)
		if err == nil && selected.Unanswered {
			// The Needs you tab lists the very runs its count is of, so it waits for them.
			needsYou := append([]string{}, unanswered.IDs...) // not nil, which would list every run
			for _, run := range waitingRuns {
				needsYou = append(needsYou, run.ID)
			}
			err = readList(ctx, needsYou)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		list.Status = selected.Key
		for i := range tabs {
			if tabs[i].Unanswered {
				tabs[i].Count = len(waitingRuns) + len(unanswered.IDs)
			} else {
				for _, c := range byStatus {
					if tabs[i].Key == "all" || slices.Contains(tabs[i].Statuses, c.Status) {
						tabs[i].Count += c.Count
					}
				}
			}
			if tabs[i].Selected {
				selected = tabs[i]
			}
		}
		var tasks []workflowRow
		for _, wf := range wfs {
			if wf.Definition.Trigger == workflow.TriggerTask {
				tasks = append(tasks, wf)
			}
		}
		renderWorkflows(w, "list", map[string]any{"Version": cfg.Version, "Now": cfg.Now(), "Workflows": wfs,
			"List": list, "Waiting": waitingRuns, "Unanswered": unanswered.Listed, "UnansweredCount": len(unanswered.IDs), "BulkPrefilled": bulkPrefilled(waitingRuns), "BulkReplyable": bulkReplyable(waitingRuns), "RunTabs": tabs, "RunFilter": selected, "Hosts": hosts, "TaskHosts": taskHosts, "Tasks": tasks, "Starting": workflow.Starting, "Dictation": dictationPath(cfg),
			"QueueHeads": heads, "LongWaits": longWaits, "Active": activeRuns, "StepCounts": stepCounts(activeRuns), "ActiveLimit": activeRunsLimit, "SecretsConfigured": cfg.SecretBox != nil,
			"PendingStandingInputs": pendingStanding, "ActiveStandingInputs": activeStanding})
	}
}

// workflowPage: GET /workflows/{id}: the editor.
func workflowPage(cfg Config, a *app, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !workflowIDRe.MatchString(id) {
			http.NotFound(w, r)
			return
		}
		wfs, err := readWorkflows(r.Context(), v.pool, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if len(wfs) == 0 {
			http.NotFound(w, r)
			return
		}
		hosts, err := readHosts(r.Context(), v.pool)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		repos, err := readRepos(r.Context(), v.pool)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		mb, err := readMailbox(r.Context(), v.pool)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		emails, err := readEmails(r.Context(), v.pool, "", 300)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		all, err := readWorkflows(r.Context(), v.pool, "")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		others := []workflowRow{} // the other workflows email starts: the preview says which email they would take
		for _, o := range all {
			if o.ID != id && o.Definition.Trigger == workflow.TriggerEmail && o.Definition.Email != nil {
				others = append(others, o)
			}
		}
		voiceStatus, err := readVoiceMemoStatus(r.Context(), cfg, v)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		disabled, err := fleet.DisabledProviders(r.Context(), v.pool)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		providers := []string{}
		for _, provider := range workflow.Providers() {
			enabled := true
			for _, name := range disabled {
				if name == provider {
					enabled = false
				}
			}
			if enabled {
				providers = append(providers, provider)
			}
		}
		apiKeys, err := readWorkflowAPIKeys(r.Context(), v.pool, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		groups, err := readModelGroups(r.Context(), v.pool)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		renderWorkflows(w, "editor", map[string]any{"ModelGroups": groups, "Version": cfg.Version, "Workflow": wfs[0], "Hosts": hosts, "Repos": repos,
			"VoiceStatus": voiceStatus, "EmailOn": a.mail != nil, "Mailbox": mb.Address, "Emails": previews(emails), "Others": others,
			"Dictation": dictationPath(cfg), "Providers": providers, "APIKeys": apiKeys, "SecretsConfigured": cfg.SecretBox != nil,
			"ResourceDefaults": workflow.DefaultContainerResources()})
	}
}

// readRunPageEvents are run runID's events after event afterID (0 for all), oldest first, as its
// page shows them: a model suggestion reads as its saved choice (its full text stays in SQL), and
// an input carries how far its delivery got.
func readRunPageEvents(ctx context.Context, p *pgxpool.Pool, runID string, afterID int64) ([]runEvent, error) {
	rows, err := p.Query(ctx, `SELECT e.id,e.kind,e.step,e.to_step,e.text,e.at,s.snapshot->'selected',s.token,coalesce(s.role,''),
            CASE WHEN i.delivered THEN 'delivered'
                 WHEN i.pending AND i.command_id IS NULL THEN 'queued'
                 WHEN i.pending THEN 'pending'
                 WHEN i.event_id IS NOT NULL THEN 'failed' ELSE '' END, COALESCE(c.error, ''),
            COALESCE(e.api_key_id::text, ''), COALESCE(ek.name, ''), COALESCE(e.mcp_token_id::text, ''),
            COALESCE(e.actor_host, ''), COALESCE(e.actor_agent_id, ''),
            CASE WHEN e.kind = 'cancel' AND e.agent_token_id IS NOT NULL THEN COALESCE(
                NULLIF((SELECT b.name FROM agent_approval_tokens at JOIN bots b ON b.id = at.bot_id WHERE at.id = e.agent_token_id), ''),
                (SELECT a.title FROM agents a WHERE a.id = e.actor_agent_id ORDER BY a.updated_at DESC LIMIT 1),
                '') ELSE '' END,
            COALESCE(e.standing_input_id::text, ''),
            COALESCE(e.agent_token_id::text, '')
            FROM workflow_run_events e
            LEFT JOIN workflow_model_suggestions s ON s.id=e.suggestion_id
            LEFT JOIN workflow_run_inputs i ON i.event_id=e.id AND i.run_id=e.run_id AND e.kind='input'
            LEFT JOIN commands c ON c.id=i.command_id
            LEFT JOIN credentials ek ON ek.id=e.api_key_id
            WHERE e.run_id=$1 AND e.id>$2 ORDER BY e.id`, runID, afterID)
	if err != nil {
		return nil, err
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (runEvent, error) {
		var e runEvent
		var selected []byte
		var token *string
		var role string
		err := row.Scan(&e.ID, &e.Kind, &e.Step, &e.ToStep, &e.Text, &e.At, &selected, &token, &role, &e.InputStatus, &e.InputError, &e.APIKeyID, &e.APIKeyName, &e.MCPTokenID, &e.ActorHost, &e.ActorAgentID, &e.ActorName, &e.StandingInputID, &e.AgentTokenID)
		if err == nil && e.Kind == "model_suggestion" {
			e.Text = modelSuggestionLine(selected, token, role)
		}
		return e, err
	})
	if err != nil {
		return nil, err
	}
	return events, nameWaitedRuns(ctx, p, runID, events)
}

// runPage: GET /workflow-runs/{id}: a run's steps, agents and what happened, and the note it waits on.
func runPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !workflowIDRe.MatchString(id) {
			http.NotFound(w, r)
			return
		}
		ctx := r.Context()
		rows, err := v.pool.Query(ctx, runRowSelect+"WHERE r.id = $1", id)
		defer func() { // each failure below answers 500 with err
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("run page %s: %v", id, err)
			}
		}()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		runs, err := pgx.CollectRows(rows, scanRunRow)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if len(runs) == 0 {
			http.NotFound(w, r)
			return
		}
		run := runs[0]
		events, err := readRunPageEvents(ctx, v.pool, id, 0)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		rows, err = v.pool.Query(ctx, "SELECT step, started_at, ended_at FROM workflow_run_step_visits WHERE run_id = $1 ORDER BY step, visit", id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		visits, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (stepVisit, error) {
			var s stepVisit
			err := row.Scan(&s.Step, &s.Start, &s.End)
			return s, err
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var archiveStatus, archiveError string
		err = v.pool.QueryRow(ctx, `SELECT COALESCE(c.status, ''), COALESCE(c.error, '')
            FROM workflow_runs r LEFT JOIN commands c ON c.id = r.archive_command WHERE r.id = $1`, id).Scan(&archiveStatus, &archiveError)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		agents, err := runAgents(ctx, v.pool, run)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if run.QueuedAtCreation {
			for i := range events {
				if events[i].Kind == "started" {
					events[i].Kind = "submitted"
				}
			}
		}
		var before []runEvent // what happened before the steps: the start and the project
		for _, e := range events {
			if e.Step == nil && e.Kind != "cancel" && e.Kind != "summarize" {
				before = append(before, e)
			}
		}
		emails, err := readEmails(ctx, v.pool, id, 100)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		voiceMemos, err := readVoiceMemos(ctx, v.pool, id)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		startedBy, err := readRunSchedule(ctx, v.pool, id)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		secrets, err := readRunSecrets(ctx, v.pool, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// An open ask ahead (ask --for-step), read from the events as the engine does: the latest
		// one no reply has followed. A run not waiting on an ask shows it, with the step it is for.
		askAhead, askAheadNote := "", ""
		if workflow.AheadAnswerable(run.Status) {
			for _, e := range events {
				switch {
				case e.Kind == "ask" && e.ToStep != nil && *e.ToStep >= 0 && *e.ToStep < len(run.Steps):
					askAhead, askAheadNote = run.Steps[*e.ToStep].Title, e.Text
				case e.Kind == "reply":
					askAhead, askAheadNote = "", ""
				}
			}
		}
		var pendingSecrets []runSecretView
		if run.Status == workflow.Waiting || askAhead != "" {
			for _, s := range secrets {
				if s.Pending {
					pendingSecrets = append(pendingSecrets, s)
				}
			}
		}
		dependencies, dependents, err := readRunDependencies(ctx, v.pool, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var askPrefill *prefillView
		if run.Status == workflow.Waiting || run.Status == workflow.ParkedSignoff {
			if askPrefill, err = readActivePrefill(ctx, v.pool, "ask", id); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		var devboxTeardownAt *time.Time
		var devboxTeardownIn string
		if run.Status == workflow.Waiting || run.Status == workflow.ParkedSignoff || askAhead != "" {
			if devboxTeardownAt, err = readDevboxTeardown(ctx, v.pool, run.Host); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if devboxTeardownAt != nil {
				devboxTeardownIn = formatTeardownIn(devboxTeardownAt.Sub(cfg.Now()))
			}
		}
		var followUpModels []followUpModelOption
		if (run.Status == workflow.Succeeded || run.Status == workflow.Failed || run.Status == workflow.Canceled) && !run.WorkflowDeleted {
			if followUpModels, err = readFollowUpModels(ctx, v.pool, run.Host); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		modelOverride := ""
		for _, e := range events {
			if e.Kind == "model_override" {
				modelOverride = e.Line()
			}
		}
		activeStanding, err := readRunStandingInputs(ctx, v.pool, run.WorkflowID, run.Repo)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// A V2 (container) run's page has the Access panel (workflows_run/access.ts): the
		// approvals it waits on and its SSH grants, read through /api/sql and changed through the
		// owner's existing routes. A V1 run, and an embedded page, have none.
		var v2, without bool
		if err = v.pool.QueryRow(ctx, `SELECT runtime = 'container', without_environment FROM workflow_runs WHERE id = $1::uuid`, id).Scan(&v2, &without); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		verdicts, err := readGateVerdicts(ctx, v.pool, id, run.Steps)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		note, err := transcriptNote(ctx, v.pool, run, agents)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		environment, err := readRunEnvironment(ctx, v.pool, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		checkout, err := readRunCheckout(ctx, v.pool, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		tries, err := readEnvironmentTries(ctx, v.pool, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		signoffEnvironment, err := readSignoffEnvironment(ctx, v.pool, id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		liveChecks, err := readLiveChecks(ctx, v.pool, id, cfg.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var waitTarget workflow.RunWaitTarget
		if run.Status == workflow.Waiting || run.Status == workflow.ParkedSignoff {
			waitTarget, err = workflow.EvaluateRunWaitTarget(ctx, v.pool, run.ID, cfg.Now())
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			run.WaitNeedsOwner = waitTarget.NeedsOwner
			if waitTarget.HeldFor == "" {
				run.WaitTargetName = waitTarget.WaitingOn
			}
		} else {
			waitTarget = workflow.RunWaitTarget{WaitingOn: "Zach", NeedsOwner: true}
		}
		slices.Reverse(emails) // oldest first, as a thread reads
		renderWorkflows(w, "run", map[string]any{"RunV2": v2, "GateVerdicts": verdicts, "Environment": environment, "Checkout": checkout, "EnvironmentTries": tries, "SignoffEnvironment": signoffEnvironment, "WithoutEnvironment": without,
			"EnvironmentFailed": v2 && workflow.EnvironmentFailedStart(run.Error), "Version": cfg.Version, "Now": cfg.Now(), "Run": run, "WaitTarget": waitTarget, "Steps": stepViews(run, events, visits, cfg.Now()),
			"Agents": agents, "TranscriptNote": note, "TranscriptURL": orchestratorURL(run, agents), "Before": before, "Events": events, "Emails": emails, "VoiceMemos": voiceMemos, "StartedBySchedule": startedBy, "ArchiveStatus": archiveStatus, "ArchiveError": archiveError, "Dictation": dictationPath(cfg),
			"PendingSecrets": pendingSecrets, "Secrets": secrets, "SecretsConfigured": cfg.SecretBox != nil, "AskAhead": askAhead, "AskAheadNote": askAheadNote,
			"DevboxTeardownAt": devboxTeardownAt, "DevboxTeardownIn": devboxTeardownIn,
			"Dependencies": dependencies, "Dependents": dependents, "AskPrefill": askPrefill, "FollowUpModels": followUpModels, "ModelOverride": modelOverride, "ActiveStandingInputs": activeStanding, "LiveChecks": liveChecks, "Embed": embedded(w, r)})
	}
}

type followUpModelOption struct {
	Value string
	Label string
}

func readFollowUpModels(ctx context.Context, p *pgxpool.Pool, host string) ([]followUpModelOption, error) {
	rows, err := p.Query(ctx, `SELECT DISTINCT ON (p.provider, p.id) p.provider, p.id, coalesce(nullif(p.label, ''), p.id)
		FROM provider_models p
		WHERE p.host = $1
		  AND NOT EXISTS (`+settings.ProvidersOffSQL+` AND key = p.provider)
		ORDER BY p.provider, p.id, p.position`, host)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (followUpModelOption, error) {
		var provider, id, label string
		if err := row.Scan(&provider, &id, &label); err != nil {
			return followUpModelOption{}, err
		}
		return followUpModelOption{
			Value: provider + "/" + id,
			Label: provider + " · " + label + " (" + id + ")",
		}, nil
	})
}

// runSecretView is a run's secret as its page shows it: never its value or ciphertext.
type runSecretView struct {
	ID, Name, Purpose, Username, Status, Source, StoredBy, PurgeReason string
	Multiline                                                          bool
	Pending                                                            bool // asked on the ask the run waits on, not yet given
	StoredAt, ExpiresAt, PurgedAt, LastFetched                         *time.Time
	Fetches                                                            int
}

func readRunSecrets(ctx context.Context, p *pgxpool.Pool, runID string) ([]runSecretView, error) {
	rows, err := p.Query(ctx, `SELECT s.id::text, s.name, s.note, s.username, s.status, CASE WHEN s.ask_event_id IS NULL THEN 'launch' ELSE 'ask' END, s.created_by, s.purge_reason, s.multiline,
		s.status = 'pending' AND s.ask_event_id = (SELECT coalesce(max(id), 0) FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'),
		s.stored_at, s.expires_at, s.purged_at, f.last, coalesce(f.n, 0)
		FROM run_secrets s
		LEFT JOIN LATERAL (SELECT count(*)::int AS n, max(at) AS last FROM audit WHERE run_id = $1 AND action = 'run.secret_fetched' AND object_id = s.id::text) f ON true
		WHERE s.run_id = $1
		ORDER BY s.ask_event_id NULLS FIRST, s.position, s.id`, runID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (runSecretView, error) {
		var s runSecretView
		err := row.Scan(&s.ID, &s.Name, &s.Purpose, &s.Username, &s.Status, &s.Source, &s.StoredBy, &s.PurgeReason, &s.Multiline,
			&s.Pending, &s.StoredAt, &s.ExpiresAt, &s.PurgedAt, &s.LastFetched, &s.Fetches)
		if s.Purpose == workflow.InputCredentialSecretPurpose {
			s.Source = "input" // not one attached at launch
		}
		return s, err
	})
}

// modelSuggestionLine uses the saved choice, including labels that may have changed since.
func modelSuggestionLine(selected []byte, token *string, role string) string {
	if token == nil {
		return "Model suggestion recorded"
	}
	var choice struct {
		Model      string `json:"model"`
		Label      string `json:"model_label"`
		Thinking   string `json:"thinking"`
		Login      string `json:"login"`
		LoginLabel string `json:"login_label"`
	}
	if json.Unmarshal(selected, &choice) != nil || choice.Model == "" {
		return "No eligible model for {{" + *token + "}}"
	}
	if choice.Label == "" {
		choice.Label = choice.Model
	}
	if choice.LoginLabel == "" {
		choice.LoginLabel = choice.Login
	}
	if choice.Thinking != "" {
		choice.Label += " (" + strings.ToUpper(choice.Thinking[:1]) + choice.Thinking[1:] + ")"
	}
	if role != "" {
		who := strings.ReplaceAll(role, "_", " ")
		return fmt.Sprintf("%s%s: %s on %s, from {{%s}}", strings.ToUpper(who[:1]), who[1:], choice.Label, choice.LoginLabel, *token)
	}
	return fmt.Sprintf("Suggested %s on %s for {{%s}}", choice.Label, choice.LoginLabel, *token)
}

var runID = regexp.MustCompile(`\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)

// linkRuns makes the run ids in an event line (a steer's, or a message from a run that steered)
// links to their runs.
func linkRuns(text string) string {
	return runID.ReplaceAllString(text, "[$0](/workflow-runs/$0)")
}

// agentTokenActor names the agent that used an agent approval token, and the token.
func (e runEvent) agentTokenActor() string {
	who := "An agent"
	if e.ActorAgentID != "" {
		who = "Agent `" + e.ActorAgentID + "`"
	}
	return who + " with agent approval token [" + short(e.AgentTokenID) + "](/agent-tokens#token-" + e.AgentTokenID + ")"
}

// CancelWho is the human-readable name of the bot or agent that canceled the run.
func (e runEvent) CancelWho() string {
	if e.ActorName != "" {
		return e.ActorName
	}
	return "an agent"
}

// CancelTooltip holds the raw agent and token IDs for the tooltip on the cancel actor name.
func (e runEvent) CancelTooltip() string {
	var parts []string
	if e.ActorAgentID != "" {
		parts = append(parts, e.ActorAgentID)
	}
	if e.AgentTokenID != "" {
		parts = append(parts, "token "+short(e.AgentTokenID))
	}
	return strings.Join(parts, " · ")
}

func (e runEvent) Line() string {
	switch e.Kind {
	case "status":
		line, suffix, found := strings.Cut(e.Text, " · ")
		line = workflow.CleanActivity(line)
		if found {
			line += " · " + suffix
		}
		return "Activity: " + line
	case "model_suggestion":
		return e.Text
	case "started":
		return "Started"
	case "summarize":
		return "Task summary: " + e.Text
	case "submitted": // the start of a run that was queued
		return "Submitted"
	case "queued":
		return "Queued: " + e.Text
	case "dequeued":
		return "Started: " + e.Text
	case "without_environment":
		return e.Text
	case "project":
		if e.Text == "none" {
			return "Project: none (the home directory)"
		}
		return "Project: " + e.Text
	case "workspace":
		return "The orchestrator started (" + e.Text + ")"
	case "next":
		return "Done: " + orDash(e.Text)
	case "done":
		return "Finished: " + linkRuns(orDash(e.Text))
	case "skip":
		return "Skipped: " + orDash(e.Text)
	case "back":
		return "Sent back: " + orDash(e.Text)
	case "ask":
		if e.ToStep != nil {
			// An ask ahead (ask --for-step): asked now for a later step's need; the run went on.
			return fmt.Sprintf("Asked Zach ahead, for step %d", *e.ToStep+1)
		}
		return "Asked Zach"
	case "reply":
		if e.AgentTokenID != "" {
			return e.agentTokenActor() + " replied: " + e.Text
		}
		if e.APIKeyName != "" {
			return "API key " + e.APIKeyName + " replied: " + e.Text
		}
		return "Zach replied: " + e.Text
	case "signoff_approved":
		if e.AgentTokenID != "" {
			return e.agentTokenActor() + " approved sign-off on Zach's behalf: " + e.Text
		}
		return "Zach explicitly approved sign-off: " + e.Text
	case "denied":
		return e.agentTokenActor() + " denied on Zach's behalf: " + e.Text
	case "signoff_review":
		return "Sign-off policy: " + e.Text
	case "signoff_required":
		return "Sign-off needs Zach: " + e.Text
	case "land_check":
		return "Land check: " + e.Text
	case "signoff_auto":
		return "Sign-off approved automatically: " + e.Text
	case "input":
		if e.APIKeyName != "" {
			return "API key " + e.APIKeyName + " sent input: " + e.Text
		}
		return e.Kind + " " + e.Text
	case "message":
		return linkRuns(e.Text)
	case "fail":
		return "Failed: " + e.Text
	case "cancel":
		if e.APIKeyName != "" {
			return "Canceled by API key " + e.APIKeyName
		}
		if e.Text != "" {
			return e.Text
		}
		return "Canceled"
	case "live_check":
		return "Live check. " + e.Text
	case "landed_by", "nothing_to_land":
		return linkRuns(e.Text)
	case "claim":
		return "Claimed " + e.Text
	case "model_override":
		return "Model override: " + linkRuns(e.Text)
	case "steer", "steer_unanswered", "email_continuation_requested", "email_continued", "email_cold_start", "orchestrator_lost", "retried", "retry_of":
		return linkRuns(e.Text)
	case "answer_dismissed":
		return "Dismissed from Needs you. " + e.Text
	case "schedule_ended", "error", "devbox_save", "approval_ended", "start_check_retry", "stalled", "continuation", "resume", "interrupted", "login_recovery", "worktree_base_fallback", "agents_stopped", "secret_stored", "secret_fetched", "secret_deleted", "secret_expired", "secrets_dismissed":
		return e.Text
	case "start_retry":
		return "Start failed; retry queued: " + e.Text
	case "start_retry_sent":
		return "Retry sent: " + e.Text
	case "devbox_return":
		return "Back to its own host: " + e.Text
	case "moved":
		// "moved from host-a to host-b: why", "set to host auto: …", "kept on host-a, …"
		return "Host " + e.Text
	}
	return e.Kind + " " + e.Text
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

func (a *app) recordRunAnswer(w http.ResponseWriter, r *http.Request) {
	_, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	var answer workflow.Answer
	if !decodeWorkflowJSON(w, r, &answer) {
		return
	}
	workflowResult(w, "Answer recorded", a.wf.RecordAnswer(r.Context(), host, r.PathValue("id"), answer))
}

// recordRunAnswerResolution: POST /api/workflow-runs/{id}/answer-resolution {"kind":"steered","steeredTo","reason","at"}
// or {"kind":"not_needed","reason"}, from the run's host: how a run settled its answer without a send of its own.
func (a *app) recordRunAnswerResolution(w http.ResponseWriter, r *http.Request) {
	_, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	var res workflow.AnswerResolution
	if !decodeWorkflowJSON(w, r, &res) {
		return
	}
	workflowResult(w, "Answer resolution recorded", a.wf.RecordAnswerResolution(r.Context(), host, r.PathValue("id"), res))
}

// dismissRunAnswer: POST /api/workflow-runs/{id}/answer-dismissal {"reason"}: records that an ended
// run that owed an answer needs none (a not_needed resolution with the reason), so it leaves Needs you.
func (a *app) dismissRunAnswer(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Reason string `json:"reason"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		if err := a.wf.DismissAnswer(r.Context(), v.acct.ID, r.PathValue("id"), req.Reason); err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (r runRow) AnswerTiming() string {
	if r.AnsweredAt != nil {
		s := fmt.Sprintf("Asked → answered: %.1f min", r.AnsweredAt.Sub(r.RequestedAt).Minutes())
		if r.AnsweredVia != "" && r.AnsweredVia != r.ID {
			s += " (via run " + runPrefix(r.AnsweredVia) + ")"
		}
		return s
	}
	switch r.Resolution {
	case "not_needed":
		return "No answer needed: " + r.ResolutionReason
	case "legacy":
		return "Before answer recording"
	case "steered":
		if r.SteerLive {
			return "Steered to run " + runPrefix(r.SteeredTo) + "; awaiting its answer"
		}
	}
	if r.FirstUncheckedAt != nil {
		return "Only unchecked sends"
	}
	if r.Status == workflow.Canceled {
		return "Canceled"
	}
	if !r.AnswerExpected {
		return "No answer expected"
	}
	if r.MissingAnswer() {
		return "No answer recorded"
	}
	return "Awaiting checked answer"
}

func (r runRow) MissingAnswer() bool {
	return r.AnswerExpected && r.AnsweredAt == nil && r.Resolution != "not_needed" && r.Resolution != "legacy" && !r.SteerLive && (r.Status == workflow.Succeeded || r.Status == workflow.Failed)
}

func (r runRow) UncheckedTiming() string {
	if r.FirstUncheckedAt == nil {
		return ""
	}
	return fmt.Sprintf("Unchecked send at %.1f min", r.FirstUncheckedAt.Sub(r.RequestedAt).Minutes())
}

func (a *app) resumeRun(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeJSON(w, r, &req) {
			return
		}
		if err := a.wf.Resume(r.Context(), v.acct.ID, r.PathValue("id")); err != nil {
			workflowError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// retryRun: POST /api/workflow-runs/{id}/retry {"withoutEnvironment"}: starts a new run of the failed
// run's workflow (on its latest version) with the same input; a V2 one without its repository's
// environment when asked. A plain retry never is, whatever the failed run was.
func (a *app) retryRun(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			WithoutEnvironment bool `json:"withoutEnvironment,omitempty"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		ctx := r.Context()
		if req.WithoutEnvironment {
			ctx = workflow.WithoutEnvironment(ctx)
		}
		id, err := a.wf.RetryRun(ctx, v.acct.ID, r.PathValue("id"))
		if err != nil {
			workflowError(w, err)
			return
		}
		w.Header().Set("Location", "/workflow-runs/"+id)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
	}
}

// runPrefix is a run id cut to its first 8 characters, as runs are named in notes and search.
func runPrefix(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
