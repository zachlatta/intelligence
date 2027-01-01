package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/scheduler"
)

// V2 workflow runs (README, V2 workflow runs). A workflow with runtime v2 runs each run in its own
// container, not on a host's Paseo daemon:
//
//   - Start: the run waits in its account's pool (scheduler.Enqueue), with the workflow's host as
//     its affinity when it names one. It has a repository URL when the project is fixed or the
//     caller named one, else none yet.
//   - Placement: the pool scheduler places it on a container host and calls LaunchContainer in the
//     placing transaction, which queues the container's run_container_create there, from the
//     newest published runtime image.
//   - Ready: when the host reports the container ready (the create command succeeded), the engine
//     starts the project finder (no repository yet) or the orchestrator in the container's own
//     Paseo daemon (hostclient.RunContainerArg). Sub-agents the orchestrator starts with `paseo run`
//     start in that daemon too, so every agent of the run is in its container.
//   - Project: the finder's choice restarts the run in a new container generation that clones the
//     chosen repository, where the orchestrator starts.
//   - Moves, asks and answers work as in V1, through the container's agent socket; each move that
//     changes step checkpoints the container, and the end of the run removes it.
//   - Waits: a running run whose gateway is down waits in waiting_gateway, one the gateway refused
//     for want of a login waits in waiting_quota (ReconcileContainerWaits), and the gateway itself
//     moves one over its token cap to waiting_budget.

// Wait states only V2 container runs enter (doc 04 §2.3 a).
const (
	WaitingBudget  = "waiting_budget"  // the gateway refused the run: over its token cap
	WaitingGateway = "waiting_gateway" // the gateway's heartbeat is stale: no model call can go out
	WaitingQuota   = "waiting_quota"   // the gateway has no subscription login that can serve the run now
)

// containerHome is where a V2 run's agents work when it has no repository.
const containerHome = runner.WorkDir + "/home"

// errContainerRuntimeOff refuses a V2 run while the server has the V2 runtime off.
const errContainerRuntimeOff = "this workflow runs on the V2 runtime (runtime v2), which this server has off (WORKFLOW_CONTAINER_RUNTIME)"

// enqueueAgentCmd queues an agent command of r on r's host: for a V2 run, in r's container's own
// Paseo daemon.
func (e *Engine) enqueueAgentCmd(ctx context.Context, tx pgx.Tx, r run, kind string, args json.RawMessage, ttl time.Duration) (fleet.Command, error) {
	if r.Runtime == RuntimeContainer {
		var err error
		if args, err = hostclient.WithRunContainer(args, r.ID); err != nil {
			return fleet.Command{}, err
		}
	}
	return fleet.EnqueueTx(ctx, tx, r.Host, kind, args, ttl, e.Now())
}

// containerKeepsRoom is why an answered V2 run goes on whatever its host's load.
const containerKeepsRoom = "its container kept its room"

// queuedContainer is a V2 run that was answered into its host's queue, as resumeWaiting once did when
// the host was full. That queue starts V1 runs only, and the pool scheduler runs with no host only.
const queuedContainer = `r.runtime = 'container' AND r.status = 'queued' AND r.resume_queued_at IS NOT NULL AND r.host <> ''`

// resumeQueuedContainers starts each queuedContainer with what was saved for it, in a transaction of
// its own. One that is locked is changing: the next pass sees what became of it.
func (e *Engine) resumeQueuedContainers(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT r.id::text FROM workflow_runs r WHERE `+queuedContainer+` ORDER BY r.resume_queued_at, r.id`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			r, err := scanRun(tx.QueryRow(ctx, runSelect+`WHERE r.id = $1 AND `+queuedContainer+` `+sweepLock, id))
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			rk, err := runQueueRankTx(ctx, tx, r.ID)
			if err != nil {
				return err
			}
			return e.dequeue(ctx, tx, r, "resume", containerKeepsRoom, containerKeepsRoom, rk.Reason)
		}); err != nil {
			failures = append(failures, fmt.Errorf("answered container run %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

// ownsDefinitionHost refuses a definition whose host is not account's. A V2 workflow may name
// none (or auto): its runs go to any container host of the pool.
func ownsDefinitionHost(ctx context.Context, tx pgx.Tx, account int64, d Definition) error {
	if d.IsV2() && (d.Host == "" || d.Host == HostAuto) {
		return nil
	}
	return ownsHost(ctx, tx, account, d.Host)
}

type withoutEnvironmentKey struct{}

// WithoutEnvironment has the V2 run started under ctx start without its repository's environment
// (README, Repository environments, A bad file on the base branch): the choice of whoever starts it,
// which nothing in Intelligence makes for them.
func WithoutEnvironment(ctx context.Context) context.Context {
	return context.WithValue(ctx, withoutEnvironmentKey{}, true)
}

func withoutEnvironmentFrom(ctx context.Context) bool {
	v, _ := ctx.Value(withoutEnvironmentKey{}).(bool)
	return v
}

const withoutEnvironmentText = "This run was started without its repository's environment (" + runner.EnvironmentFile +
	"), so that it can repair the file: none of its services runs, its setup and check did not run, and none of its values is set."

// withoutEnvironmentRule is what such a run's orchestrator is told.
const withoutEnvironmentRule = withoutEnvironmentText + " A commit that changes the file is checked, at a gate and at a land, in the setup it brings, apart from the run and only once that commit passed `intelligence environment try`: try it before you enter a gate. " +
	"To repair the file: commit it, run `intelligence environment try` in the checkout until it passes, then land that commit. Tell every worker."

// startContainerRunTx makes a V2 run of workflowID (definition d at version, with any per-run
// orchestrator override already applied) and puts it in its pool for the scheduler to place.
// chosen is the host the caller picked ("" for the workflow's, auto for any). A run with deps
// waits on them first: it is made waiting_dependency, with no host (so no host can mint its run
// credential) and its pool request held (scheduler.Hold) until releaseContainerRunTx.
func (e *Engine) startContainerRunTx(ctx context.Context, tx pgx.Tx, account int64, workflowID string, version int, d Definition,
	input, chosen, explicitRepo string, requestedAt time.Time, deps []resolvedDep, launch *launchSecretsContext) (string, error) {
	if !e.ContainerRuntime {
		return "", bad("%s", errContainerRuntimeOff)
	}
	affinity := d.Host
	if chosen != "" {
		affinity = chosen
	}
	if affinity == HostAuto {
		affinity = ""
	}
	if affinity != "" {
		if err := ownsHost(ctx, tx, account, affinity); err != nil {
			return "", err
		}
	}
	setup, err := isRepositorySetup(ctx, tx, account, workflowID)
	if err != nil {
		return "", err
	}
	if setup && explicitRepo == "" {
		explicitRepo = repositoryIn(input)
	}
	// The repository's one identity (v2repo.go): the URL the container clones, and repo_url,
	// what the secret broker authorizes the container's git credential against.
	repo, selected := "", false
	switch d.Project.Mode {
	case ProjectFixed:
		clone, ok := v2RepoURL(d.Project.Directory)
		if !ok {
			return "", bad("a V2 workflow's fixed project is its repository's https URL (https://github.com/<owner>/<repo>), not %s", d.Project.Directory)
		}
		repo, selected = clone, true
	case ProjectMatch:
		if explicitRepo != "" {
			clone, err := resolveV2Repo(ctx, tx, account, explicitRepo)
			if err != nil {
				return "", err
			}
			repo, selected = clone, true
		}
	case ProjectMap:
		if explicitRepo != "" {
			return "", bad("mapped project workflows do not accept an explicit repo")
		}
		if d.Project.TreeSource != nil && len(deps) > 0 {
			// Its outline is read and verified when it is released (releaseContainerRunTx), as
			// V1's is, so an outline that changed while it waited is refused then.
			break
		}
		route, err := resolveV2Route(d, input, verifiedTreeFrom(ctx))
		if err != nil {
			return "", err
		}
		repo, selected = route.Directory, true
	}
	if setup {
		if err := e.allowSetupRun(ctx, account, repo); err != nil {
			return "", err
		}
	}
	// A provider the deployment disables is refused now, as V1 refuses to start it: the run's
	// container could not call it.
	if err := checkWorkflowProviders(ctx, tx, d, !selected && d.Project.Mode != ProjectMap); err != nil {
		return "", bad("%v", err)
	}
	title := explicitTitleFrom(ctx)
	if title == "" {
		title = taskName(input)
	}
	summary := initialSummaryFrom(ctx)
	if summary != "" {
		cleaned, err := CleanOptionalRunSummary(summary)
		if err != nil {
			return "", err
		}
		summary = cleaned
	}
	ov := orchestratorOverrideFrom(ctx)
	waits := len(deps) > 0
	status := Queued
	if waits {
		status = WaitingDependency
	}
	answerExpected := apiActorFrom(ctx).KeyID == "" && (d.Trigger == TriggerEmail || d.Trigger == TriggerVoiceMemo)
	now := e.Now()
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, task_summary, input, status, queue_reason,
		created_at, updated_at, repo, requested_repo, project_selected, queued_at_creation, requested_at, answer_expected, priority, host_chosen,
		host_auto, runtime, repo_url, orchestrator_provider, orchestrator_model, orchestrator_thinking, orchestrator_model_group, without_environment)
		VALUES ($1, $2, $3, '', $4, $5, $6, $7, '', $8, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24) RETURNING id::text`,
		account, workflowID, version, title, summary, input, status, now, repo, explicitRepo, selected, !waits, requestedAt, answerExpected,
		d.EffectivePriority(), affinity != "" && affinity != d.Host, affinity == "", RuntimeContainer, repoURLColumn(repo),
		ov.Provider, ov.Model, ov.Thinking, ov.Group, withoutEnvironmentFrom(ctx)).Scan(&id); err != nil {
		return "", err
	}
	if waits {
		if err := insertRunDependenciesTx(ctx, tx, account, id, deps, now); err != nil {
			return "", err
		}
	}
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", id))
	if err != nil {
		return "", err
	}
	if err := e.event(ctx, tx, r, "started", nil, nil, input); err != nil {
		return "", err
	}
	if r.WithoutEnvironment {
		if err := e.event(ctx, tx, r, "without_environment", nil, nil, withoutEnvironmentText); err != nil {
			return "", err
		}
	}
	if err := e.applyStandingInputsTx(ctx, tx, r); err != nil {
		return "", err
	}
	if err := e.insertLaunchSecretsTx(ctx, tx, r, launch); err != nil {
		return "", err
	}
	if err := linkOriginTx(ctx, tx, r); err != nil {
		return "", err
	}
	place := scheduler.Enqueue
	if waits {
		place = scheduler.Hold
	}
	if err := poolRefusal(place(ctx, tx, id, d.containerRequest(affinity), now)); err != nil {
		return "", err
	}
	if waits {
		// Released (or blocked) by ReconcileDependencies, which its caller runs after the commit.
		ev, err := evaluateRunDependenciesTx(ctx, tx, id)
		if err != nil {
			return "", err
		}
		if len(ev.blocked) > 0 {
			return id, e.markRunDependencyBlockedTx(ctx, tx, r, formatBlockedDepsReason(ev.blocked))
		}
		if ev.allSatisfied {
			return id, nil
		}
		return id, e.event(ctx, tx, r, "waiting_dependency", nil, nil, formatWaitingDepsSummary(ev.waiting))
	}
	if selected {
		if err := e.recordProject(ctx, tx, r, repo); err != nil {
			return "", err
		}
	}
	return id, e.queuedInPool(ctx, tx, r, affinity)
}

// poolRefusal is a pool scheduler's refusal as the engine answers it: 409 when no host of the pool
// could ever take the run, 400 for a bad request.
func poolRefusal(err error) error {
	switch {
	case errors.Is(err, scheduler.ErrNoEligibleHost):
		return conflict("%v", err)
	case errors.Is(err, scheduler.ErrBadRequest):
		return bad("%v", err)
	}
	return err
}

// queuedInPool records that V2 run r waits in its pool, for affinity or any container host.
func (e *Engine) queuedInPool(ctx context.Context, tx pgx.Tx, r run, affinity string) error {
	where := "any container host of pool " + scheduler.DefaultPool
	if affinity != "" {
		where = affinity
	}
	return e.event(ctx, tx, r, "queued", nil, nil, "Waits for "+where+" to run its container (V2)")
}

// releaseContainerRunTx puts V2 run r, whose dependencies are satisfied (or which Zach started
// anyway), in its pool with the request held for it when it was made. Its repository was chosen
// then; it gets no host until the pool scheduler places it. While the server has the V2 runtime
// off it is refused, and the run keeps waiting. The caller holds r's row.
func (e *Engine) releaseContainerRunTx(ctx context.Context, tx pgx.Tx, r run, overridden bool, verifyErr error) error {
	now := e.Now()
	fail := func(reason string) error {
		if err := e.event(ctx, tx, r, "error", nil, nil, reason); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, error = $3, queue_reason = '', updated_at = $4, finished_at = $4
			WHERE id = $1`, r.ID, Failed, reason, now); err != nil {
			return err
		}
		if err := e.recordFailureAlert(ctx, tx, r, reason); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
		return err
	}
	if !e.ContainerRuntime {
		return bad("%s", errContainerRuntimeOff) // it waits: nothing would launch its container
	}
	d := r.Def.normalized()
	if err := checkWorkflowProviders(ctx, tx, d, !r.ProjectSelected && d.Project.Mode != ProjectMap); err != nil {
		return fail("start-time validation failed: " + err.Error())
	}
	if d.Project.Mode == ProjectMap && !r.ProjectSelected {
		// A map with a Git outline: routed now, by the outline verified on a host for this release.
		if verifyErr != nil {
			var refusal *Refusal
			if errors.As(verifyErr, &refusal) && refusal.HostNotReady {
				return e.startCheckWait(ctx, tx, r, verifyErr.Error(), fail)
			}
			return fail("start-time validation failed: " + verifyErr.Error())
		}
		route, err := resolveV2Route(d, r.Input, verifiedTreeFrom(ctx))
		if err != nil {
			return fail("start-time validation failed: " + err.Error())
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET repo = $2, repo_url = $3, project_selected = true WHERE id = $1`,
			r.ID, route.Directory, repoURLColumn(route.Directory)); err != nil {
			return err
		}
		r.Repo, r.ProjectSelected = route.Directory, true
	}
	if err := scheduler.EnqueueHeld(ctx, tx, r.ID, now); err != nil {
		if errors.Is(err, scheduler.ErrNoEligibleHost) || errors.Is(err, scheduler.ErrNotHeld) || errors.Is(err, scheduler.ErrBadRequest) {
			return fail("start-time validation failed: " + err.Error())
		}
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET error = '', start_check_wait_since = NULL, start_check_retry_at = NULL,
		start_check_ready_since = NULL WHERE id = $1`, r.ID); err != nil {
		return err
	}
	if !overridden {
		if err := e.event(ctx, tx, r, "dependencies_satisfied", nil, nil, "All upstream dependencies are satisfied."); err != nil {
			return err
		}
	}
	if r.ProjectSelected {
		if err := e.recordProject(ctx, tx, r, r.Repo); err != nil {
			return err
		}
	}
	var affinity string
	if err := tx.QueryRow(ctx, `SELECT affinity FROM run_placements WHERE run_id = $1`, r.ID).Scan(&affinity); err != nil {
		return err
	}
	return e.queuedInPool(ctx, tx, r, affinity)
}

// ContainerQueueFailure records a failure the scheduler has just written while
// holding the queued run's row. There is no placed container to archive. The
// scheduler handles cleanup on a previously lost host in the same transaction.
func (e *Engine) ContainerQueueFailure(ctx context.Context, tx pgx.Tx, id, reason string) (func(), error) {
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", id))
	if err != nil {
		return nil, err
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	ctx, flushEnded := e.collectEndedRuns(ctx)
	if err := e.event(ctx, tx, r, "error", nil, nil, reason); err != nil {
		return nil, err
	}
	if err := e.recordFailureAlert(ctx, tx, r, reason); err != nil {
		return nil, err
	}
	noteEndedRun(ctx, r, Failed)
	return func() {
		flushEnded()
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
	}, nil
}

// LaunchContainer starts a placed V2 run's container on its host (the pool scheduler's Launch, in
// its placing transaction). An error rolls the placement back: the run waits for the next pass.
func (e *Engine) LaunchContainer(ctx context.Context, tx pgx.Tx, p scheduler.Placement) error {
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", p.RunID))
	if err != nil {
		return err
	}
	if r.Runtime != RuntimeContainer {
		return fmt.Errorf("run %s is not a V2 run", r.ID)
	}
	r.Host = p.Host
	if p.LostHost != "" {
		if err := e.event(ctx, tx, r, "error", nil, nil, fmt.Sprintf("%s was lost: the run goes on from its last checkpoint on %s", p.LostHost, p.Host)); err != nil {
			return err
		}
	}
	after, err := pendingRemoval(ctx, tx, r)
	if err != nil {
		return err
	}
	return e.createContainerAfter(ctx, tx, r, p.CPUs, p.Mem, after)
}

// pendingRemoval is the removal of the run's failed container still to be done on its host
// (requeueForServices): the next container starts after it, for a removal takes any container of
// the run asked for before it.
func pendingRemoval(ctx context.Context, tx pgx.Tx, r run) (*string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM commands WHERE kind = $1 AND host = $2 AND args->>'runId' = $3 AND NOT args ? 'containerId'
		AND status IN ('queued', 'sent', 'running') ORDER BY created_at DESC LIMIT 1`, hostclient.RunContainerRemoveKind, r.Host, r.ID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// createContainer queues r's container on r.Host at the run's next generation, from the newest
// published runtime image, with r's repository (none before its finder chose one). The run
// starts: its pending command is the create, which CommandUpdated follows.
func (e *Engine) createContainer(ctx context.Context, tx pgx.Tx, r run, cpus float64, mem int64) error {
	return e.createContainerAfter(ctx, tx, r, cpus, mem, nil)
}

func (e *Engine) createContainerAfter(ctx context.Context, tx pgx.Tx, r run, cpus float64, mem int64, afterCommand *string) error {
	var image string
	err := tx.QueryRow(ctx, `SELECT ref FROM images WHERE kind = 'runtime' ORDER BY published_at DESC, id LIMIT 1`).Scan(&image)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("no runtime image is published yet (intelligence runtime-image publish)")
	}
	if err != nil {
		return err
	}
	// One more than any generation the run has asked for or reported: the run credential refuses a
	// container of an older one.
	var gen int
	if err := tx.QueryRow(ctx, `SELECT GREATEST(
		coalesce((SELECT max((args->>'generation')::int) FROM commands WHERE kind = $2 AND args->>'runId' = $1::text), -1),
		coalesce((SELECT generation FROM run_containers WHERE run_id = $1::uuid), -1)) + 1`, r.ID, hostclient.RunContainerCreateKind).Scan(&gen); err != nil {
		return err
	}
	_, branch := runNames(r.ID, r.Name, r.Title)
	if r.Branch != "" {
		branch = r.Branch
	}
	disabled, err := fleet.DisabledProviders(ctx, tx)
	if err != nil {
		return err
	}
	var providers []string
	for _, p := range r.Def.containerProviders() {
		if fleet.CheckProvider(disabled, p) == nil {
			providers = append(providers, p)
		}
	}
	models, err := fleet.ContainerClaudeModels(ctx, tx, r.Account, r.Host, e.Version, e.Now())
	if err != nil {
		return fmt.Errorf("the permanent hosts' claude models: %w", err)
	}
	args, err := json.Marshal(hostclient.RunContainerCreateArgs{RunID: r.ID, Generation: gen, Image: image, Repo: r.Repo, Branch: branch,
		CPUs: cpus, MemoryMB: int(mem >> 20), Providers: providers, Routes: r.Def.containerRoutes(), AfterCommand: afterCommand, ClaudeModels: models})
	if err != nil {
		return err
	}
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerCreateKind, args, commandTTL, e.Now())
	if err != nil {
		return err
	}
	stored := ""
	if r.Repo != "" {
		stored = branch
	}
	now := e.Now()
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, host = $3, branch = $4, pending_command = $5, launch_command = $5,
		launched_at = coalesce(launched_at, $6), error = '', updated_at = $6 WHERE id = $1`, r.ID, StartingOrchestrator, r.Host, stored, c.ID, now); err != nil {
		return err
	}
	what := "the run's container"
	if r.Repo == "" {
		what = "the run's container (no repository yet: its project finder works there)"
	}
	if err := e.event(ctx, tx, r, "container", nil, nil, fmt.Sprintf("Starting %s on %s (generation %d)", what, r.Host, gen)); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
	return err
}

// containerProviders are the providers a V2 run's gateway token may call: the orchestrator's, the
// finder's, and those the orchestrator may start sub-agents with.
func (d Definition) containerProviders() []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range append([]string{d.Orchestrator.Provider, d.Project.Provider}, Providers()...) {
		if p = strings.TrimSpace(p); p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// containerStartRetryLimit is how many times a V2 run's container start is retried on a transient
// failure before the run fails.
const containerStartRetryLimit = 1

// transientContainerStartFailure reports whether a failed or expired run_container_create command
// failed for a transient cause that removing the failed container and creating the next generation
// with freshly minted credentials can recover from, along with a short plain reason for the run's
// event.
func transientContainerStartFailure(c fleet.Command, repo string) (string, bool) {
	if c.Status == hostclient.CommandExpired {
		return "timed out", true
	}
	// The repository's own environment failed the start: it would again, whatever its output says.
	if runner.IsEnvironmentFailure(c.Error) {
		return "", false
	}
	// Before the deny-list: the exact match admits nothing else, and the checkout's name in it (a
	// repository called quota-timeout, say) must not read as another cause.
	if canonicalRepo(repo) != "" && isInterruptedRefListing(c.Error, repo) {
		return "GitHub ref listing interrupted", true
	}
	errLower := strings.ToLower(strings.TrimSpace(c.Error))
	if errLower == "" {
		return "", false
	}
	for _, perm := range []string{
		"manifest unknown",
		"no such image",
		"unknown image",
		"image not found",
		"pull access denied",
		"repository not found",
		"does not exist",
		"quota",
		"token cap",
		"budget",
		"not granted",
	} {
		if strings.Contains(errLower, perm) {
			return "", false
		}
	}
	for _, s := range []string{
		"deadline exceeded",
		"timed out",
		"timeout",
		"was not ready within",
		"expired before the host could start it",
	} {
		if strings.Contains(errLower, s) {
			return "deadline exceeded", true
		}
	}
	for _, s := range []string{
		"disconnected",
		"stream closed",
		"connection reset",
		"broken pipe",
		"unexpected eof",
		"context canceled",
	} {
		if strings.Contains(errLower, s) {
			return "host disconnected", true
		}
	}
	if canonicalRepo(repo) != "" && isGitCloneOrFetchAuthError(errLower) {
		return "git authentication failed", true
	}
	return "", false
}

// interruptedRefListingRE is the whole error of a run container whose git clone reached the
// repository, then had its ref listing request (protocol v2's ls-refs) answered 404. The checkout
// directory's name is captured.
var interruptedRefListingRE = regexp.MustCompile(`\Athe run container failed: git clone: exit status 128: ` +
	`(?:Cloning into '[\w./-]*/([\w.-]+)\.clone'\.\.\.\n)?` +
	`error: RPC failed; HTTP 404 curl 22 The requested URL returned error: 404\n` +
	`fatal: expected flush after ref listing\z`)

// isInterruptedRefListing reports whether msg is exactly that error for a clone of repo. A 404
// alone usually means the repository is missing or not allowed, so anything more, less or
// different (another git command or status, a remote's message, a failed cleanup) is not it.
func isInterruptedRefListing(msg, repo string) bool {
	m := interruptedRefListingRE.FindStringSubmatch(msg)
	if m == nil {
		return false
	}
	_, name, err := runner.CloneURL(repo)
	return err == nil && (m[1] == "" || m[1] == name)
}

func isGitCloneOrFetchAuthError(errLower string) bool {
	isGit := strings.Contains(errLower, "git clone") ||
		strings.Contains(errLower, "git fetch") ||
		strings.Contains(errLower, "git operations")
	if !isGit {
		return false
	}
	for _, s := range []string{
		"invalid username or token",
		"invalid username or password",
		"password authentication is not supported",
		"authentication failed",
		"could not read username",
		"terminal prompts disabled",
		"http basic: access denied",
		"returned error: 401",
		"401 unauthorized",
	} {
		if strings.Contains(errLower, s) {
			return true
		}
	}
	return false
}

// bookedSize is the CPUs and memory the pool scheduler booked for V2 run r, which every new
// container of the run gets again; what its workflow asks for if its placement is gone.
func bookedSize(ctx context.Context, tx pgx.Tx, r run) (cpus float64, mem int64, err error) {
	err = tx.QueryRow(ctx, `SELECT req_cpus, req_mem FROM run_placements WHERE run_id = $1`, r.ID).Scan(&cpus, &mem)
	if errors.Is(err, pgx.ErrNoRows) {
		req := r.Def.containerRequest("")
		return req.CPUs, req.Mem, nil
	}
	return cpus, mem, err
}

// retryContainerCreate removes the failed container and enqueues one next-generation create with
// freshly minted credentials, counting it in start_retries without raising a failure alert.
func (e *Engine) retryContainerCreate(ctx context.Context, tx pgx.Tx, r run, reason string, at time.Time) error {
	cpus, mem, err := bookedSize(ctx, tx, r)
	if err != nil {
		return err
	}
	if err := e.event(ctx, tx, r, "start_retry", nil, nil, fmt.Sprintf("Retry %d of %d now, in a new container. The container start failed (%s).", r.StartRetries+1, containerStartRetryLimit, reason)); err != nil {
		return err
	}
	removeArgs, err := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: r.ID, Collect: false})
	if err != nil {
		return err
	}
	removeCmd, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerRemoveKind, removeArgs, replyTTL, at)
	if err != nil {
		return err
	}
	if err := e.createContainerAfter(ctx, tx, r, cpus, mem, &removeCmd.ID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET start_retries = start_retries + 1 WHERE id = $1`, r.ID)
	return err
}

// containerStartFailed starts the error of a V2 run whose container did not start.
const containerStartFailed = "could not start the run's container: "

// EnvironmentFailedStart reports whether a V2 run's error is that its repository's environment failed
// its start.
func EnvironmentFailedStart(runError string) bool {
	why, ok := strings.CutPrefix(runError, containerStartFailed)
	return ok && runner.IsEnvironmentFailure(why)
}

// noServiceRoom is why a start's host had no room for the run's services, if that is what msg is:
// the host's own error starts with it, and anything a container or its programs said comes later in one.
func noServiceRoom(msg string) (string, bool) {
	return strings.CutPrefix(msg, runner.NoServiceRoom)
}

// requeueForServices sends a run whose host has no room for its services back to its pool, which
// places it where there is room for both (scheduler.BookServices booked them), and removes what its
// start left. Nothing of the run has run yet. A pool that could never take both fails the run.
func (e *Engine) requeueForServices(ctx context.Context, tx pgx.Tx, r run, why string, at time.Time) error {
	if err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error { return scheduler.Requeue(ctx, sp, r.ID, at) }); err != nil {
		if !errors.Is(err, scheduler.ErrNoEligibleHost) {
			return err
		}
		msg := "could not start the run's container: no host has room for it with its services: " + err.Error()
		if err := e.event(ctx, tx, r, "error", nil, nil, msg); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, error = $3, pending_command = NULL, updated_at = $4, finished_at = $4
			WHERE id = $1`, r.ID, Failed, msg, at); err != nil {
			return err
		}
		if err := e.recordFailureAlert(ctx, tx, r, msg); err != nil {
			return err
		}
		noteEndedRun(ctx, r, Failed)
		return e.archiveRun(ctx, tx, r)
	}
	args, err := json.Marshal(hostclient.RunContainerRemoveArgs{RunID: r.ID})
	if err != nil {
		return err
	}
	if _, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerRemoveKind, args, replyTTL, at); err != nil {
		return err
	}
	return e.event(ctx, tx, r, "container", nil, nil, fmt.Sprintf("%s has no room for the run's services (%s): the run goes back to its pool to wait for a host with room for both", r.Host, why))
}

// containerCommandUpdated follows a V2 run's command that finished: its container is ready (or
// not), its finder started, or its orchestrator started. Late answers for an ended run, a run
// back in the queue, or a run now placed on another host are ignored after clearing any stale
// pending_command pointer so a lost host can never restart a terminal or moved run.
func (e *Engine) containerCommandUpdated(ctx context.Context, tx pgx.Tx, r run, c fleet.Command, res hostclient.CommandResult) error {
	at := e.Now()
	if r.Status == Succeeded || r.Status == Failed || r.Status == Canceled || r.Status == Queued || r.Host != c.Host {
		_, err := tx.Exec(ctx, `UPDATE workflow_runs SET pending_command = NULL WHERE id = $1 AND pending_command = $2`, r.ID, c.ID)
		return err
	}
	if c.Status != hostclient.CommandSucceeded {
		if c.Kind == hostclient.RunContainerCreateKind {
			if why, ok := noServiceRoom(c.Error); ok {
				return e.requeueForServices(ctx, tx, r, why, at)
			}
		}
		if c.Kind == hostclient.RunContainerCreateKind && r.StartRetries < containerStartRetryLimit {
			if reason, ok := transientContainerStartFailure(c, r.Repo); ok {
				return e.retryContainerCreate(ctx, tx, r, reason, at)
			}
		}
		what := "could not start the orchestrator in the run's container"
		switch c.Kind {
		case hostclient.RunContainerCreateKind:
			what = "could not start the run's container"
		case hostclient.CreateAgentKind:
			what = "could not start the project finder in the run's container"
		}
		msg := what + ": " + c.Error
		if err := e.event(ctx, tx, r, "error", nil, nil, msg); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, error = $3, pending_command = NULL, updated_at = $4, finished_at = $4
			WHERE id = $1`, r.ID, Failed, msg, at); err != nil {
			return err
		}
		if err := e.recordFailureAlert(ctx, tx, r, msg); err != nil {
			return err
		}
		noteEndedRun(ctx, r, Failed)
		return e.archiveRun(ctx, tx, r)
	}
	switch c.Kind {
	case hostclient.RunContainerCreateKind:
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET pending_command = NULL, updated_at = $2 WHERE id = $1", r.ID, at); err != nil {
			return err
		}
		// What the run's work merges into, read before any agent was there. Later containers do not change it.
		if c := res.RunContainer; c != nil && c.Create != nil && runner.ValidBranch(c.Create.Base) && r.Repo != "" {
			// While a gateway that is not of this yet still answers, the run lands with the land service, to its end.
			if err := tx.QueryRow(ctx, `UPDATE workflow_runs SET merge_target = CASE WHEN merge_target = '' AND orchestrator_id = ''
					AND coalesce((SELECT bool_and(takes_pushes) FROM gateway_heartbeats WHERE last_seen_at > $3), false) THEN $2 ELSE merge_target END
				WHERE id = $1 RETURNING merge_target`, r.ID, c.Create.Base, at.Add(-3*time.Minute)).Scan(&r.MergeTarget); err != nil {
				return err
			}
		}
		// The project finder when the run has no repository yet; else (or after the finder chose
		// one, or when the run was placed again) the orchestrator.
		return e.startInContainer(ctx, tx, r)
	case hostclient.CreateAgentKind:
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET project_agent_id = $2, pending_command = NULL, error = '', updated_at = $3 WHERE id = $1`,
			r.ID, res.AgentID, at); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
		return err
	}
	if err := e.event(ctx, tx, r, "workspace", nil, nil, res.AgentID); err != nil {
		return err
	}
	// A run placed again after its host was lost goes on from the step it was on.
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, step = greatest(step, 0), workspace_id = $3, orchestrator_id = $4,
		pending_command = NULL, error = '', updated_at = $5 WHERE id = $1`, r.ID, Running, res.WorkspaceID, res.AgentID, at); err != nil {
		return err
	}
	r.Status, r.WorkspaceID, r.Orchestrator = Running, res.WorkspaceID, res.AgentID
	if r.Step < 0 {
		r.Step = 0
	}
	return e.deliverQueuedInputs(ctx, tx, r, nil)
}

// containerWorkDir is where a V2 run's orchestrator works: its checkout, or its home without one.
func containerWorkDir(repo string) string {
	if repo == "" {
		return containerHome
	}
	_, name, err := runner.CloneURL(repo)
	if err != nil {
		return containerHome
	}
	return path.Join(runner.WorkDir, name)
}

// containerProject is a V2 finder's choice: the run restarts in a new container generation that
// clones repo, where the orchestrator starts; none starts it in the finder's container's home.
func (e *Engine) containerProject(ctx context.Context, tx pgx.Tx, r run, choice string) (string, error) {
	repo := strings.TrimSpace(choice)
	if repo == "none" {
		repo = ""
	} else if clone, ok := v2RepoURL(repo); ok {
		repo = clone
	} else {
		return "", bad("%q is not a repository's https URL (https://github.com/<owner>/<repo>), or none.", repo)
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET repo = $2, repo_url = $3, project_selected = true, updated_at = $4 WHERE id = $1`,
		r.ID, repo, repoURLColumn(repo), e.Now()); err != nil {
		return "", err
	}
	r.Repo, r.ProjectSelected = repo, true
	if err := e.recordProject(ctx, tx, r, repo); err != nil {
		return "", err
	}
	if repo == "" {
		if err := e.archiveFinder(ctx, tx, r); err != nil {
			return "", err
		}
		if err := e.startInContainer(ctx, tx, r); err != nil {
			return "", err
		}
		return "Project selected: none. The orchestrator starts in this container. Stop now: end your turn.", nil
	}
	// The finder's container goes with the new generation that replaces it.
	cpus, mem, err := bookedSize(ctx, tx, r)
	if err != nil {
		return "", err
	}
	if err := e.createContainer(ctx, tx, r, cpus, mem); err != nil {
		return "", err
	}
	return "Project selected. The run's container restarts with " + repo + " checked out, and its orchestrator starts there. Stop now: end your turn.", nil
}

// containerRepos lists one URL per repository with the account's reported visibility.
// Only unanimous private reports qualify a repository for private results.
func containerRepos(ctx context.Context, tx pgx.Tx, account int64) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT r.origin_url, r.visibility FROM host_repositories r JOIN host_keys k ON k.host = r.host
		WHERE k.account_id = $1 AND r.origin_url <> ''`, account)
	if err != nil {
		return nil, err
	}
	visibility := make(map[string]string)
	var origin, reported string
	_, err = pgx.ForEachRow(rows, []any{&origin, &reported}, func() error {
		u := httpsOrigin(origin)
		if u == "" {
			return nil
		}
		switch {
		case reported == "public" || visibility[u] == "public":
			visibility[u] = "public"
		case reported == "private" && visibility[u] != "unknown":
			visibility[u] = "private"
		default:
			visibility[u] = "unknown"
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := slices.Sorted(maps.Keys(visibility))
	for i, u := range out {
		out[i] = visibility[u] + " " + u
	}
	return out, nil
}

// githubSSH is a GitHub remote over ssh, scp-like (user@host:owner/repo) or as an ssh:// URL.
var githubSSH = regexp.MustCompile(`^(?:ssh://)?[^@/:]+@github[.]com[:/](.+)$`)

// httpsOrigin is a git remote as the https URL a container clones ("" if it has none): GitHub's
// scp-like ssh form becomes https, and a trailing .git goes.
func httpsOrigin(remote string) string {
	clone, ok := v2RepoURL(remote)
	if !ok || !strings.HasPrefix(clone, "https://") {
		return ""
	}
	if github := canonicalRepo(clone); github != "" {
		return "https://" + github
	}
	return clone
}

// containerWaitEligible are the V2 runs whose wait states the watchdog keeps.
const containerWaitEligible = `r.runtime='container' AND r.status IN ('running','waiting_gateway','waiting_quota') AND r.pending_command IS NULL`

// gatewayNoLogin is the error the gateway records for a request no subscription login could serve.
const gatewayNoLogin = "intelligence_no_login"

// containerWaitFor is the status a V2 run in status should have, given its liveness state and
// whether the gateway's last answer to it in ten minutes refused it for want of a login. A gateway
// that is down comes first: no model call can go out at all.
func containerWaitFor(status, state string, noLogin bool) string {
	switch {
	case status != Running && status != WaitingGateway && status != WaitingQuota:
		return status
	case state == "gateway_down":
		return WaitingGateway
	case noLogin:
		return WaitingQuota
	}
	return Running
}

// ReconcileContainerWaits moves up to 200 V2 runs into waiting_gateway or waiting_quota and back to
// running, each in its own transaction, as their gateway and quota change. The container stays.
func (e *Engine) ReconcileContainerWaits(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT r.id::text FROM workflow_runs r WHERE `+containerWaitEligible+` ORDER BY r.id LIMIT 200`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			r, err := scanRun(tx.QueryRow(ctx, runSelect+`WHERE r.id=$1 AND `+containerWaitEligible+` FOR UPDATE OF r SKIP LOCKED`, id))
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			now := e.Now()
			var state string
			var noLogin bool
			if err := tx.QueryRow(ctx, `SELECT l.state, coalesce((SELECT q.error_type = $3 FROM gateway_requests q
				WHERE q.run_id = $1 AND q.started_at > $2 - interval '10 minutes' ORDER BY q.started_at DESC, q.id DESC LIMIT 1), false)
				FROM run_liveness_at($1, $2) l`, r.ID, now, gatewayNoLogin).Scan(&state, &noLogin); err != nil {
				return err
			}
			return e.setContainerWait(ctx, tx, r, containerWaitFor(r.Status, state, noLogin))
		}); err != nil {
			failures = append(failures, fmt.Errorf("container run %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

// setContainerWait moves V2 run r to status (running or a wait state), saying why in an event.
func (e *Engine) setContainerWait(ctx context.Context, tx pgx.Tx, r run, status string) error {
	if status == r.Status {
		return nil
	}
	text := map[string]string{
		WaitingGateway: "Waiting for the Agent API gateway: it is down, so no model call can go out. The run goes on when it is back.",
		WaitingQuota:   "Waiting for model quota: the gateway has no subscription login that can serve this run right now. The run goes on when one can.",
		Running:        "Running again",
	}[status]
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, updated_at = $3 WHERE id = $1`, r.ID, status, e.Now()); err != nil {
		return err
	}
	kind := status
	if status == Running {
		kind = "resumed"
	}
	if err := e.event(ctx, tx, r, kind, nil, nil, text); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
	return err
}

// recordContainerTranscripts keeps, in run_agent_transcripts, the agents' session files a V2 run's
// host copied out of its container with a checkpoint or the container's removal (runner
// CopyTranscripts). UpdateCommand records them atomically when the result arrives; calling this
// again from CommandUpdated is idempotent and reconciles any command recorded without it.
func (e *Engine) recordContainerTranscripts(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	if res.RunContainer == nil {
		return nil
	}
	if c.Status != hostclient.CommandSucceeded && !(c.Status == hostclient.CommandFailed && c.Kind == hostclient.RunContainerRemoveKind) {
		return nil
	}
	if c.Kind != hostclient.RunContainerCheckpointKind && c.Kind != hostclient.RunContainerRemoveKind {
		return nil
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		return fleet.RecordContainerTranscriptsTx(ctx, tx, c, res, e.Now())
	})
}
