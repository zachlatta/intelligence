package workflow

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostwatch"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// Dependency conditions.
const (
	DependencyOnSuccess   = "on_success"
	DependencyOnAnyFinish = "on_any_finish"
)

// dependencyAlertLockKey serializes SendDependencyAlerts across server instances.
const dependencyAlertLockKey = 0x7766646570616c74 // "wfdepalt"

type resolvedDep struct {
	Kind      string // "run" or "proposal"
	ID        string
	Condition string
}

// DependencyOutcome summarizes an upstream dependency for context injection into a dependent run.
type DependencyOutcome struct {
	ID           string
	ProposalID   string
	Kind         string
	WorkflowName string
	Title        string
	Status       string
	Condition    string
	State        string
	Host         string
	Repo         string
	Branch       string
	Summary      string
	Error        string
	SHAs         []string
	Overridden   bool
}

// NormalizeDependencyCondition reads a condition in any case; an empty one is DependencyOnSuccess.
func NormalizeDependencyCondition(cond string) (string, error) {
	c := strings.TrimSpace(strings.ToLower(cond))
	switch c {
	case "", DependencyOnSuccess:
		return DependencyOnSuccess, nil
	case DependencyOnAnyFinish:
		return DependencyOnAnyFinish, nil
	default:
		return "", bad("dependency condition %q: want %s or %s", cond, DependencyOnSuccess, DependencyOnAnyFinish)
	}
}

// resolveDependencies validates and resolves a list of run or proposal UUIDs in account.
func resolveDependencies(ctx context.Context, tx pgx.Tx, account int64, ids []string, condition string) ([]resolvedDep, error) {
	if len(ids) == 0 {
		if strings.TrimSpace(condition) != "" {
			if _, err := NormalizeDependencyCondition(condition); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	cond, err := NormalizeDependencyCondition(condition)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(ids))
	out := make([]resolvedDep, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if !uuidRe.MatchString(id) {
			return nil, bad("dependency %q must be a run or proposal UUID", id)
		}
		if seen[id] {
			continue
		}
		seen[id] = true

		var existsRun bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM workflow_runs WHERE id = $1 AND account_id = $2)", id, account).Scan(&existsRun); err != nil {
			return nil, err
		}
		if existsRun {
			out = append(out, resolvedDep{Kind: "run", ID: id, Condition: cond})
			continue
		}
		var op string
		err := tx.QueryRow(ctx, "SELECT operation FROM workflow_proposals WHERE id = $1 AND account_id = $2", id, account).Scan(&op)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, bad("dependency %s was not found in this account", id)
		}
		if err != nil {
			return nil, err
		}
		if op != "run" {
			return nil, bad("dependency proposal %s is a %s proposal, not a run proposal", id, op)
		}
		out = append(out, resolvedDep{Kind: "proposal", ID: id, Condition: cond})
	}
	return out, nil
}

// checkNoDependencyCycle verifies that adding edges (srcKind, srcID) -> targets does not introduce
// any cycle in account's unified proposal+run dependency graph. Caller must hold lockWorkflowAccount.
func checkNoDependencyCycle(ctx context.Context, tx pgx.Tx, account int64, srcKind, srcID string, targets []resolvedDep) error {
	if srcID == "" || len(targets) == 0 {
		return nil
	}
	// Map proposals that already started a run to their run node so proposal<->run links are unified.
	propToRun := map[string]string{}
	rows, err := tx.Query(ctx, "SELECT id::text, started_run_id::text FROM workflow_proposals WHERE account_id = $1 AND started_run_id IS NOT NULL", account)
	if err != nil {
		return err
	}
	for rows.Next() {
		var pid, rid string
		if err := rows.Scan(&pid, &rid); err != nil {
			rows.Close()
			return err
		}
		propToRun[pid] = rid
	}
	if err := rows.Err(); err != nil {
		return err
	}

	canon := func(kind, id string) string {
		if kind == "proposal" {
			if rid, ok := propToRun[id]; ok {
				return "run:" + rid
			}
			return "proposal:" + id
		}
		return "run:" + id
	}

	srcNode := canon(srcKind, srcID)

	adj := map[string][]string{}
	addEdge := func(from, to string) {
		adj[from] = append(adj[from], to)
	}

	// Load existing run dependencies.
	rRows, err := tx.Query(ctx, `SELECT run_id::text, coalesce(depends_on_run_id::text, ''), coalesce(depends_on_proposal_id::text, '')
		FROM workflow_run_dependencies WHERE account_id = $1`, account)
	if err != nil {
		return err
	}
	for rRows.Next() {
		var rid, depRun, depProp string
		if err := rRows.Scan(&rid, &depRun, &depProp); err != nil {
			rRows.Close()
			return err
		}
		from := canon("run", rid)
		if depRun != "" {
			addEdge(from, canon("run", depRun))
		} else if depProp != "" {
			addEdge(from, canon("proposal", depProp))
		}
	}
	if err := rRows.Err(); err != nil {
		return err
	}

	// Load existing proposal dependencies.
	pRows, err := tx.Query(ctx, `SELECT proposal_id::text, coalesce(depends_on_run_id::text, ''), coalesce(depends_on_proposal_id::text, '')
		FROM workflow_proposal_dependencies WHERE account_id = $1`, account)
	if err != nil {
		return err
	}
	for pRows.Next() {
		var pid, depRun, depProp string
		if err := pRows.Scan(&pid, &depRun, &depProp); err != nil {
			pRows.Close()
			return err
		}
		from := canon("proposal", pid)
		if depRun != "" {
			addEdge(from, canon("run", depRun))
		} else if depProp != "" {
			addEdge(from, canon("proposal", depProp))
		}
	}
	if err := pRows.Err(); err != nil {
		return err
	}

	// Check each proposed target: if srcNode is reachable from targetNode (or equals it), adding
	// srcNode -> targetNode would form a cycle.
	for _, t := range targets {
		tNode := canon(t.Kind, t.ID)
		if tNode == srcNode {
			return bad("dependency cycle detected: %s cannot depend on itself", srcID)
		}
		visited := map[string]bool{tNode: true}
		queue := []string{tNode}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, nxt := range adj[cur] {
				if nxt == srcNode {
					return bad("dependency cycle detected: adding dependency on %s creates a cycle", t.ID)
				}
				if !visited[nxt] {
					visited[nxt] = true
					queue = append(queue, nxt)
				}
			}
		}
	}
	return nil
}

func insertProposalDependenciesTx(ctx context.Context, tx pgx.Tx, account int64, proposalID string, deps []resolvedDep, at time.Time) error {
	for _, d := range deps {
		if d.Kind == "run" {
			if _, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_dependencies (account_id, proposal_id, depends_on_run_id, condition, created_at)
				VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, account, proposalID, d.ID, d.Condition, at); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, `INSERT INTO workflow_proposal_dependencies (account_id, proposal_id, depends_on_proposal_id, condition, created_at)
				VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, account, proposalID, d.ID, d.Condition, at); err != nil {
				return err
			}
		}
	}
	return nil
}

func insertRunDependenciesTx(ctx context.Context, tx pgx.Tx, account int64, runID string, deps []resolvedDep, at time.Time) error {
	for _, d := range deps {
		if d.Kind == "run" {
			if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_dependencies (account_id, run_id, depends_on_run_id, condition, created_at)
				VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, account, runID, d.ID, d.Condition, at); err != nil {
				return err
			}
		} else {
			var startedRun *string
			if err := tx.QueryRow(ctx, "SELECT started_run_id::text FROM workflow_proposals WHERE id = $1 AND account_id = $2", d.ID, account).Scan(&startedRun); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_dependencies (account_id, run_id, depends_on_run_id, depends_on_proposal_id, condition, created_at)
				VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`, account, runID, startedRun, d.ID, d.Condition, at); err != nil {
				return err
			}
		}
	}
	return nil
}

func loadProposalDependenciesTx(ctx context.Context, tx pgx.Tx, account int64, proposalID string) ([]resolvedDep, error) {
	rows, err := tx.Query(ctx, `SELECT coalesce(depends_on_run_id::text, ''), coalesce(depends_on_proposal_id::text, ''), condition
		FROM workflow_proposal_dependencies WHERE account_id = $1 AND proposal_id = $2 ORDER BY id`, account, proposalID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (resolvedDep, error) {
		var depRun, depProp, cond string
		if err := r.Scan(&depRun, &depProp, &cond); err != nil {
			return resolvedDep{}, err
		}
		if depRun != "" {
			return resolvedDep{Kind: "run", ID: depRun, Condition: cond}, nil
		}
		return resolvedDep{Kind: "proposal", ID: depProp, Condition: cond}, nil
	})
}

// StartRunWithDependencies starts a run of workflowID with optional upstream run/proposal dependencies.
func (e *Engine) StartRunWithDependencies(ctx context.Context, account int64, workflowID, input, host string, dependsOn []string, condition string) (string, error) {
	return e.StartRunWithRepoAndDependencies(ctx, account, workflowID, input, host, "", dependsOn, condition)
}

// StartRunWithRepoAndDependencies starts a run of workflowID with an optional explicit repository
// and optional upstream run/proposal dependencies.
func (e *Engine) StartRunWithRepoAndDependencies(ctx context.Context, account int64, workflowID, input, host, repo string, dependsOn []string, condition string) (string, error) {
	return e.StartRunWithSecrets(ctx, account, "", workflowID, input, host, repo, dependsOn, condition, nil)
}

// StartRunWithSecrets starts a run of workflowID with optional explicit repository, upstream
// dependencies, and launch-time encrypted secrets submitted from the browser.
func (e *Engine) StartRunWithSecrets(ctx context.Context, account int64, actorUsername, workflowID, input, host, repo string, dependsOn []string, condition string, secrets []LaunchSecretSubmission) (string, error) {
	var err error
	secrets, err = validateLaunchSecrets(secrets)
	if err != nil {
		return "", err
	}
	if len(secrets) > 0 && e.SecretBox == nil {
		return "", ErrSecretsNotConfigured
	}
	var launch *launchSecretsContext
	if len(secrets) > 0 {
		launch = &launchSecretsContext{Actor: actorUsername, Submissions: secrets}
	}
	if len(dependsOn) == 0 {
		return e.startRunWithRepo(ctx, account, workflowID, input, host, repo, launch)
	}
	ctx = e.checkSetupRepository(ctx, account, workflowID, input, repo)
	ctx, flushPushes := e.CollectPushes(ctx)
	var id string
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		deps, err := resolveDependencies(ctx, tx, account, dependsOn, condition)
		if err != nil {
			return err
		}
		id, err = e.startRunWithDepsAndSecretsTx(ctx, tx, account, workflowID, input, host, repo, time.Time{}, deps, launch)
		return err
	})
	if err == nil {
		e.sendFailureAlertsBestEffort(ctx)
		e.sendDependencyAlertsBestEffort(ctx)
		e.reconcileDependenciesBestEffort(ctx)
		flushPushes()
	}
	return id, err
}

// AddRunDependencies adds upstream dependencies to a run in waiting_dependency, rejecting cycles.
func (e *Engine) AddRunDependencies(ctx context.Context, account int64, runID string, dependsOn []string, condition string) error {
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	if len(dependsOn) == 0 {
		return bad("at least one dependency id is required")
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockWorkflowAccount(ctx, tx, account); err != nil {
			return err
		}
		var status string
		err := tx.QueryRow(ctx, "SELECT status FROM workflow_runs WHERE id = $1 AND account_id = $2 FOR UPDATE", runID, account).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		// Only a run still waiting on dependencies re-checks them; any other run has been released
		// (or is over), so a new edge could never hold it back.
		if status != WaitingDependency {
			return conflict("dependencies can only be added to a run waiting on dependencies (this one is %s)", strings.ReplaceAll(status, "_", " "))
		}
		deps, err := resolveDependencies(ctx, tx, account, dependsOn, condition)
		if err != nil {
			return err
		}
		if err := checkNoDependencyCycle(ctx, tx, account, "run", runID, deps); err != nil {
			return err
		}
		if err := insertRunDependenciesTx(ctx, tx, account, runID, deps, e.Now()); err != nil {
			return err
		}
		waits := make([]string, len(deps))
		for i, d := range deps {
			waits[i] = d.ID
		}
		if err := e.auditRun(ctx, tx, account, runID, "dependencies_added", map[string]any{"depends_on": waits, "condition": deps[0].Condition}); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(runID))
		return err
	})
	if err == nil {
		if rerr := e.ReconcileDependencies(ctx); rerr != nil && ctx.Err() == nil {
			log.Printf("workflow dependencies reconcile: %v", rerr)
		}
		flushPushes()
	}
	return err
}

type depEval struct {
	allSatisfied bool
	blocked      []depEvalRow
	waiting      []depEvalRow
}

type depEvalRow struct {
	ID           string
	Kind         string
	TargetStatus string
	TargetTitle  string
	TargetError  string
	Condition    string
	State        string
}

func evaluateRunDependenciesTx(ctx context.Context, tx pgx.Tx, runID string) (depEval, error) {
	rows, err := tx.Query(ctx, `SELECT coalesce(ds.resolved_run_id::text, ds.depends_on_proposal_id::text),
			ds.target_kind, ds.target_status, ds.target_title, coalesce(tr.error, ''), ds.condition, ds.state
		FROM workflow_run_dependency_status ds
		LEFT JOIN workflow_runs tr ON tr.id = ds.resolved_run_id
		WHERE ds.run_id = $1
		ORDER BY ds.id`, runID)
	if err != nil {
		return depEval{}, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (depEvalRow, error) {
		var d depEvalRow
		return d, r.Scan(&d.ID, &d.Kind, &d.TargetStatus, &d.TargetTitle, &d.TargetError, &d.Condition, &d.State)
	})
	if err != nil {
		return depEval{}, err
	}
	res := depEval{allSatisfied: true}
	for _, d := range list {
		switch d.State {
		case "satisfied", "overridden":
		case "blocked":
			res.allSatisfied = false
			res.blocked = append(res.blocked, d)
		default:
			res.allSatisfied = false
			res.waiting = append(res.waiting, d)
		}
	}
	return res, nil
}

func formatWaitingDepsSummary(rows []depEvalRow) string {
	parts := make([]string, 0, len(rows))
	for _, d := range rows {
		label := d.TargetTitle
		if label == "" {
			label = d.ID
		}
		if len(d.ID) >= 8 {
			parts = append(parts, fmt.Sprintf("%q (%s, %s)", label, d.ID[:8], d.TargetStatus))
		} else {
			parts = append(parts, fmt.Sprintf("%q (%s)", label, d.TargetStatus))
		}
	}
	return "Waiting on dependencies: " + strings.Join(parts, ", ")
}

func formatBlockedDepsReason(rows []depEvalRow) string {
	parts := make([]string, 0, len(rows))
	for _, d := range rows {
		label := d.TargetTitle
		if label == "" {
			label = d.ID
		}
		short := d.ID
		if len(short) > 8 {
			short = short[:8]
		}
		statusWord := d.TargetStatus
		if d.Kind == "proposal" {
			statusWord = "proposal " + d.TargetStatus
		}
		piece := fmt.Sprintf("%q (%s) %s", label, short, statusWord)
		if errMsg := strings.TrimSpace(d.TargetError); errMsg != "" {
			piece += ": " + clipRunes(plainFailureError(errMsg), 140)
		}
		parts = append(parts, piece)
	}
	return "Blocked on dependency: " + strings.Join(parts, "; ")
}

func (e *Engine) markRunDependencyBlockedTx(ctx context.Context, tx pgx.Tx, r run, reason string) error {
	now := e.Now()
	if err := e.event(ctx, tx, r, "dependency_blocked", nil, nil, reason); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, error = $3, updated_at = $4 WHERE id = $1`,
		r.ID, DependencyBlocked, reason, now); err != nil {
		return err
	}
	if err := e.recordDependencyAlertTx(ctx, tx, r, reason); err != nil {
		return err
	}
	if err := e.tellBotBlockedTx(ctx, tx, r, reason); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
	return err
}

// tellBotBlockedTx tells the bot that owns r, in the thread of the turn that launched it, that r is
// blocked and what it can do, so it need not watch the runs it lined up. A run is blocked only once,
// and this is in the transaction that blocks it, so the bot is told once. The runs lined up after r wait
// on and tell the bot nothing, so the text says what becomes of them too.
func (e *Engine) tellBotBlockedTx(ctx context.Context, tx pgx.Tx, r run, reason string) error {
	if e.BotProposals == nil {
		return nil // a server without bots
	}
	var botID, turnID string
	if err := tx.QueryRow(ctx, `SELECT coalesce(r.owner_bot_id::text, ''), coalesce((SELECT u.turn_id::text FROM audit u
			WHERE u.grant_id = r.agent_token_id AND u.run_id = r.id AND u.action = 'grant.use' AND u.permission = $2 AND u.result = 'done' ORDER BY u.id LIMIT 1), '')
		FROM workflow_runs r WHERE r.id = $1`, r.ID, AgentTokenLaunch).Scan(&botID, &turnID); err != nil {
		return err
	}
	if botID == "" {
		botID, _ = ownerBotFrom(ctx) // blocked as it is made, before its owner is written
	}
	if botID == "" {
		return nil
	}
	return e.BotProposals.TellAdviceTx(ctx, tx, r.Account, botID, turnID, botBlockedText(r, reason))
}

func botBlockedText(r run, reason string) string {
	return fmt.Sprintf("Your run %[1]s (“%[2]s”) is blocked: what it waited for did not succeed. It will not start by itself any more, "+
		"also not when the run before it is retried.\n\n%[3]s\n\n"+
		"Look at why. Then, if the work still makes sense, launch it anew with `intelligence bot runs launch`: with `--after` the run that does the failed work again, "+
		"or with no `--after` if it does not need that work. Cancel this one with `intelligence bot runs cancel --run %[1]s ("+CancelOptions+")`. "+
		"Runs lined up after it keep waiting until it is started or canceled; once it is canceled, those that need its success are blocked too, and you are told of each. "+
		"Only Zach can start it as it is, with Start anyway on its page. This message is from Intelligence, and it comes once.",
		r.ID, clipRunes(oneLine(runLabel(r)), 200), oneLine(reason))
}

// extractRequestedRepoPrefix extracts a leading "Repo: <path>" line from task input, if present.
func extractRequestedRepoPrefix(input string) string {
	for _, line := range strings.Split(input, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if len(trimmed) >= 5 && strings.EqualFold(trimmed[:5], "repo:") {
			return strings.TrimSpace(trimmed[5:])
		}
		return ""
	}
	return ""
}

// requestedRepoForRunTx returns the repository requested for a run and whether it was asked for
// explicitly (r.RequestedRepo, r.Repo or workflow_proposals.repo: a missing one fails the run), or
// only hinted at (a leading "Repo: <path>" line in input: a missing one leaves the choice to the project finder, as a run with no dependencies does), or "".
func requestedRepoForRunTx(ctx context.Context, tx pgx.Tx, r run) (repo string, explicit bool, err error) {
	if repo := strings.TrimSpace(r.RequestedRepo); repo != "" {
		return repo, true, nil
	}
	if repo := strings.TrimSpace(r.Repo); repo != "" {
		return repo, true, nil
	}
	var propRepo string
	err = tx.QueryRow(ctx, `SELECT coalesce(p.repo, '')
		FROM workflow_proposals p
		WHERE p.started_run_id = $1
		LIMIT 1`, r.ID).Scan(&propRepo)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", false, err
	}
	if repo := strings.TrimSpace(propRepo); repo != "" {
		return repo, true, nil
	}
	return extractRequestedRepoPrefix(r.Input), false, nil
}

// requestedRef is repo, from requestedRepoForRunTx, as the host it was named for knows it: r's own
// host when it was asked for outright (requested_repo follows r as it moves), or when someone named
// that host; the workflow's for a "Repo:" line of a run nobody named a host for, wherever it was placed.
func (r run) requestedRef(repo string, explicit bool) repoRef {
	if explicit || !r.HostAuto && !r.unpinned() {
		return repoRef{r.Host, repo}
	}
	return repoRef{r.Def.normalized().Host, repo}
}

// releaseDependentRunTx re-validates a dependent run at start time (after dependencies are satisfied
// or overridden by a human) and admits it into the normal resource queue or launches it immediately.
// Caller must hold lockQueue(ctx, tx, r.Host) and FOR UPDATE on r. For map-mode workflows with
// treeSource, caller must call prepareVerifiedTree outside the transaction and pass its ctx and err.
func (e *Engine) releaseDependentRunTx(ctx context.Context, tx pgx.Tx, r run, overridden bool, verifyErr error) error {
	if r.Runtime == RuntimeContainer {
		return e.releaseContainerRunTx(ctx, tx, r, overridden, verifyErr)
	}
	d := r.Def.normalized()
	failStart := func(reason string) error {
		now := e.Now()
		if err := e.event(ctx, tx, r, "error", nil, nil, reason); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, error = $3, queue_reason = '',
			start_check_wait_since = NULL, start_check_retry_at = NULL, start_check_ready_since = NULL,
			updated_at = $4, finished_at = $4 WHERE id = $1`, r.ID, Failed, reason, now); err != nil {
			return err
		}
		if err := e.recordFailureAlert(ctx, tx, r, reason); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
		return err
	}

	ctx = withCPUReads(ctx)
	// A run nobody named a host for goes to one with its repository before the checks below.
	r, err := e.placeReleased(ctx, tx, r)
	if err != nil {
		return err
	}
	// Any other run leaves a burst devbox it may not use before it can start there.
	left, hold, err := e.offDevbox(ctx, tx, r)
	if err != nil {
		return err
	}
	if left {
		if d.Project.Mode == ProjectMap && d.Project.TreeSource != nil {
			return nil // its routes are read on the new host first: the next pass releases it
		}
		if r, err = scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", r.ID)); err != nil {
			return err
		}
	}
	if err := ownsHost(ctx, tx, r.Account, r.Host); err != nil {
		return failStart(err.Error())
	}
	// notReported refuses a repository the host does not report (want, when given, ranks the
	// ones it does): at once, unless the host reports none at all, which is a host that is not
	// ready, not one without the repository, so the check waits and retries (startCheckWait).
	notReported := func(msg, want string) error {
		none, err := reportsNoRepositories(ctx, tx, r.Host)
		if err != nil {
			return err
		}
		if none {
			return e.startCheckWait(ctx, tx, r, msg+reportedReposHint(want, nil), failStart)
		}
		if want != "" {
			hint, err := ReportedReposHint(ctx, tx, r.Host, want)
			if err != nil {
				return err
			}
			msg += hint
		}
		return failStart("start-time validation failed: " + msg)
	}

	repo := r.Repo
	selected := r.ProjectSelected
	switch d.Project.Mode {
	case ProjectMatch:
		requestedRepo, explicit, err := requestedRepoForRunTx(ctx, tx, r)
		if err != nil {
			return err
		}
		if requestedRepo != "" {
			local, has, err := repoOn(ctx, tx, r.Account, r.Host, r.requestedRef(requestedRepo, explicit))
			if err != nil {
				return err
			}
			switch {
			case has:
				selected = true
				repo = local
			case explicit:
				return notReported(fmt.Sprintf("requested repository %s is not reported on host %s", requestedRepo, r.Host), requestedRepo)
			}
			// Only hinted at and not reported: the project finder chooses, as for a run with no dependencies.
		}
	case ProjectFixed:
		selected = true
		var has bool
		if repo, has, err = repoOn(ctx, tx, r.Account, r.Host, repoRef{d.Host, d.Project.Directory}); err != nil {
			return err
		}
		if !has {
			return notReported(fmt.Sprintf("repository %s is not reported on host %s", repo, r.Host), "")
		}
	case ProjectMap:
		var verifiedOutline, verifiedCommit string
		if d.Project.TreeSource != nil {
			if verifyErr != nil {
				var refusal *Refusal
				if errors.As(verifyErr, &refusal) && refusal.HostNotReady {
					return e.startCheckWait(ctx, tx, r, verifyErr.Error(), failStart)
				}
				return failStart("start-time validation failed: " + verifyErr.Error())
			}
			_, hasTreeRepo, err := repoOn(ctx, tx, r.Account, r.Host, repoRef{d.Host, d.Project.TreeSource.Directory})
			if err != nil {
				return err
			}
			if !hasTreeRepo {
				return notReported(fmt.Sprintf("treeSource repository %s is not reported on host %s", d.Project.TreeSource.Directory, r.Host), "")
			}
			vt := verifiedTreeFrom(ctx)
			if vt == nil || vt.host != r.Host || vt.dir != d.Project.TreeSource.Directory || vt.path != d.Project.TreeSource.Path {
				return failStart("start-time validation failed: verified Git outline is required for mapped workflow treeSource")
			}
			verifiedOutline = vt.content
			verifiedCommit = vt.commit
		}
		route, err := ResolveProjectRoute(d.Project.Routes, d.Project.TreeSource, r.Input, verifiedOutline, verifiedCommit)
		if err != nil {
			return failStart("start-time validation failed: " + err.Error())
		}
		local, has, err := repoOn(ctx, tx, r.Account, r.Host, repoRef{d.Host, route.Directory})
		if err != nil {
			return err
		}
		if !has {
			return notReported(fmt.Sprintf("mapped repository %s is not reported on host %s", route.Directory, r.Host), "")
		}
		selected = true
		repo = local
	}

	estimate, err := repositoryMemory(ctx, tx, r.Account, r.Host, r.WorkflowID, repo, selected)
	if err != nil {
		return err
	}

	why, err := catalogReason(ctx, tx, r.Host, r.Def.normalized().modelNeeds(r.Account, !selected))
	if err != nil {
		return err
	}
	if hold != "" {
		why = hold
	}
	rk, err := runQueueRankTx(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	var admitReason string
	switch {
	case why != "": // queued, saying why
	case r.Priority != PriorityImmediate:
		why, admitReason, r.yieldSetup, err = e.roomDecision(ctx, tx, r.Host, r.ID, r.WorkflowID, repo, estimate, rk.Tier)
	default:
		why, r.yieldSetup, err = e.roomImmediate(ctx, tx, r.Host, r.ID, r.WorkflowID, repo, estimate)
		if why == "" {
			admitReason = "immediate priority"
		}
	}
	if err != nil {
		return err
	}
	if why != "" {
		admitReason = ""
	} else if admitReason == "" {
		admitReason = "normal"
	}

	r.Repo = repo
	r.ProjectSelected = selected
	r.EstimatedMemory, r.EstimatedMemorySource = estimate.Bytes, estimate.Source

	now := e.Now()
	status := FindingProject
	if why != "" {
		status = Queued
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, error = '', queue_reason = $3,
		start_check_wait_since = NULL, start_check_retry_at = NULL, start_check_ready_since = NULL, repo = $4, project_selected = $5, estimated_memory_bytes = $6, updated_at = $7, admission_reason = $8,
		estimated_memory_source = $9, queue_priority_reason = $10 WHERE id = $1`,
		r.ID, status, why, repo, selected, estimate.Bytes, now, admitReason, estimate.Source, rk.Reason); err != nil {
		return err
	}
	r.Status = status
	if why == "" {
		e.logAdmissionStage(r.ID, r.Host, "dependencies_satisfied", admitReason)
		e.recordAdmitted(ctx, tx, r.ID)
	}

	if !overridden {
		if err := e.event(ctx, tx, r, "dependencies_satisfied", nil, nil, "All upstream dependencies are satisfied."); err != nil {
			return err
		}
	}
	if selected {
		if err := e.recordProject(ctx, tx, r, repo); err != nil {
			return err
		}
	}
	if why != "" {
		return e.event(ctx, tx, r, "queued", nil, nil, why)
	}
	return e.launch(ctx, tx, r)
}

// ReconcileDependencies checks waiting_dependency runs whose upstream dependencies have changed,
// releasing ready runs into admission and blocking runs whose required dependencies failed/canceled.
// Each run reconciles in its own transaction with standard lock order (lockQueue -> FOR UPDATE run).
func (e *Engine) ReconcileDependencies(ctx context.Context) error {
	// Backfill any depends_on_run_id where the proposal has started a run.
	_, _ = e.p.Exec(ctx, `UPDATE workflow_run_dependencies d
		SET depends_on_run_id = p.started_run_id
		FROM workflow_proposals p
		WHERE d.depends_on_proposal_id = p.id
		  AND d.depends_on_run_id IS NULL
		  AND p.started_run_id IS NOT NULL`)

	var errs []error
	for pass := 0; pass < 16; pass++ {
		rows, err := e.p.Query(ctx, `SELECT r.id::text, r.host, r.account_id, r.workflow_id::text, r.input,
				EXISTS (SELECT 1 FROM workflow_run_dependency_status ds WHERE ds.run_id = r.id AND ds.state = 'blocked')
			FROM workflow_runs r
			WHERE r.status = $1 AND (r.runtime = 'paseo' OR $3) -- a V2 run waits while the V2 runtime is off
			  AND (
				EXISTS (SELECT 1 FROM workflow_run_dependency_status ds WHERE ds.run_id = r.id AND ds.state = 'blocked')
				OR (NOT EXISTS (SELECT 1 FROM workflow_run_dependency_status ds WHERE ds.run_id = r.id AND ds.state NOT IN ('satisfied', 'overridden'))
					AND (r.start_check_retry_at IS NULL OR r.start_check_retry_at <= $2))
			  )
			ORDER BY r.created_at, r.id`, WaitingDependency, e.Now(), e.ContainerRuntime)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		type candidateRun struct {
			id, host, workflowID, input string
			account                     int64
			blocked                     bool
		}
		cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidateRun, error) {
			var c candidateRun
			return c, r.Scan(&c.id, &c.host, &c.account, &c.workflowID, &c.input, &c.blocked)
		})
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if len(cands) == 0 {
			break
		}
		progressed := false
		for _, c := range cands {
			// Fetch any map-mode treeSource Git outline outside the DB transaction so no locks are held.
			prepCtx := ctx
			var verifyErr error
			if !c.blocked {
				// A failed verification leaves ctx as it was; verifyErr refuses the release.
				var vt *verifiedTreeData
				vt, verifyErr = e.verifiedTree(ctx, c.account, c.workflowID, c.input, c.host)
				prepCtx = withVerifiedTree(ctx, vt)
			}
			if !c.blocked {
				if prepCtx, err = e.withReleaseRoom(prepCtx, c.id); err != nil {
					errs = append(errs, err)
					continue
				}
			}
			txCtx, flushPushes := e.CollectPushes(prepCtx)
			var changed bool
			err := pgx.BeginFunc(txCtx, e.p, func(tx pgx.Tx) error {
				if err := e.lockReleaseQueues(txCtx, tx, c.id, c.host); err != nil {
					return err
				}
				r, err := scanRun(tx.QueryRow(txCtx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", c.id))
				if errors.Is(err, ErrNotFound) || (err == nil && r.Status != WaitingDependency) {
					return nil
				}
				if err != nil {
					return err
				}
				ev, err := evaluateRunDependenciesTx(txCtx, tx, r.ID)
				if err != nil {
					return err
				}
				if len(ev.blocked) > 0 {
					changed = true
					return e.markRunDependencyBlockedTx(txCtx, tx, r, formatBlockedDepsReason(ev.blocked))
				}
				if ev.allSatisfied {
					changed = true
					return e.releaseDependentRunTx(txCtx, tx, r, false, verifyErr)
				}
				return nil
			})
			if err != nil {
				errs = append(errs, err)
			} else {
				flushPushes()
				if changed {
					progressed = true
				}
			}
		}
		if !progressed {
			break
		}
	}
	e.sendFailureAlertsBestEffort(ctx)
	e.sendDependencyAlertsBestEffort(ctx)
	return errors.Join(errs...)
}

// withReleaseRoom is withUsualRoom for waiting run id, which its release may move (placeReleased).
func (e *Engine) withReleaseRoom(ctx context.Context, id string) (context.Context, error) {
	return e.withUsualRoom(ctx, "WHERE r.id = $1", id, func(_ pgx.Tx, r run) (bool, error) {
		return r.placedOnRelease() && r.Runtime != RuntimeContainer, nil
	})
}

func (e *Engine) reconcileDependenciesBestEffort(ctx context.Context) {
	e.reconcileHoldsBestEffort(ctx) // what may end a dependency may end a sign-off's hold
	if err := e.ReconcileDependencies(ctx); err != nil && ctx.Err() == nil {
		log.Printf("workflow dependencies reconcile: %v", err)
	}
}

// StartAnywayFromBrowser overrides blocked dependencies on a dependency_blocked run and admits it.
// Human-only: API keys are refused.
func (e *Engine) StartAnywayFromBrowser(ctx context.Context, account int64, runID string) error {
	if apiActorFrom(ctx).KeyID != "" {
		return forbidden("starting a dependency-blocked run anyway requires an authenticated human browser session in Intelligence")
	}
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	// Fetch any map-mode treeSource Git outline outside the DB transaction so no locks are held.
	var verifyErr error
	{
		var workflowID, input, host, status string
		err := e.p.QueryRow(ctx, "SELECT workflow_id::text, input, host, status FROM workflow_runs WHERE id = $1 AND account_id = $2", runID, account).Scan(&workflowID, &input, &host, &status)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && status == DependencyBlocked {
			var vt *verifiedTreeData
			vt, verifyErr = e.verifiedTree(ctx, account, workflowID, input, host)
			ctx = withVerifiedTree(ctx, vt)
			if ctx, err = e.withReleaseRoom(ctx, runID); err != nil {
				return err
			}
		}
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var host string
		err := tx.QueryRow(ctx, "SELECT host FROM workflow_runs WHERE id = $1 AND account_id = $2", runID, account).Scan(&host)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := e.lockReleaseQueues(ctx, tx, runID, host); err != nil {
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.account_id = $2 FOR UPDATE OF r", runID, account))
		if err != nil {
			return err
		}
		if r.Status != DependencyBlocked {
			return conflict("this run is not blocked on a dependency (%s)", strings.ReplaceAll(r.Status, "_", " "))
		}
		now := e.Now()
		if _, err := tx.Exec(ctx, `UPDATE workflow_run_dependencies SET overridden_at = $2
			WHERE run_id = $1 AND overridden_at IS NULL`, r.ID, now); err != nil {
			return err
		}
		if err := e.event(ctx, tx, r, "dependency_overridden", nil, nil, "Zach chose to start anyway despite blocked dependency."); err != nil {
			return err
		}
		return e.releaseDependentRunTx(ctx, tx, r, true, verifyErr)
	})
	if err == nil {
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
	}
	return err
}

// --- Notifications for blocked dependencies ---

func dependencyBlockedPush(accountID int64, runID, label, reason string) pendingPush {
	title := "Workflow run blocked"
	if label != "" {
		title += ": " + label
	}
	return pendingPush{
		accountID: accountID,
		msg: webpush.Message{
			Title: clipRunes(title, 60),
			Body:  clipRunes(reason+" Open to start anyway or cancel.", 200),
			URL:   "/workflow-runs/" + runID,
			Tag:   "run-dep-blocked-" + runID,
		},
	}
}

func (e *Engine) recordDependencyAlertTx(ctx context.Context, tx pgx.Tx, r run, reason string) error {
	if e.Push != nil {
		var summary string
		_ = tx.QueryRow(ctx, "SELECT task_summary FROM workflow_runs WHERE id = $1", r.ID).Scan(&summary)
		p := dependencyBlockedPush(r.Account, r.ID, runPushLabel(summary, r.Title), reason)
		addPush(ctx, p)
	}
	_, err := tx.Exec(ctx, `INSERT INTO workflow_run_dependency_alerts
		(run_id, account_id, workflow_id, title, reason, opened_at, notify)
		SELECT r.id, r.account_id, r.workflow_id, r.title, $2, $3,
		       EXISTS (SELECT 1 FROM accounts a WHERE a.id = r.account_id AND a.username = $4::text AND $4::text <> '')
		FROM workflow_runs r
		WHERE r.id = $1
		ON CONFLICT (run_id) DO NOTHING`, r.ID, strings.TrimSpace(reason), e.Now(), e.NotifyAccount)
	return err
}

func (e *Engine) sendDependencyAlertsBestEffort(ctx context.Context) {
	if e.Notify == nil {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := e.SendDependencyAlerts(bounded); err != nil && ctx.Err() == nil {
		log.Printf("workflow dependency alerts: %v", err)
	}
}

type pendingDependencyAlert struct {
	runID    string
	title    string
	reason   string
	workflow string
}

// SendDependencyAlerts pushes pending phone notifications for dependency-blocked runs through Notify.
func (e *Engine) SendDependencyAlerts(ctx context.Context) error {
	if e.Notify == nil {
		return nil
	}
	now := e.Now()
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var got bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, int64(dependencyAlertLockKey)).Scan(&got); err != nil || !got {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT a.run_id::text, a.title, a.reason, w.name
			FROM workflow_run_dependency_alerts a
			JOIN workflows w ON w.id = a.workflow_id
			WHERE a.notify AND a.alert_sent_at IS NULL AND a.alert_attempts < $1
			ORDER BY a.opened_at, a.run_id`, maxFailureAlertAttempts)
		if err != nil {
			return err
		}
		alerts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pendingDependencyAlert, error) {
			var a pendingDependencyAlert
			err := r.Scan(&a.runID, &a.title, &a.reason, &a.workflow)
			return a, err
		})
		if err != nil {
			return err
		}
		for _, a := range alerts {
			title := "Workflow run blocked"
			if t := strings.TrimSpace(a.title); t != "" {
				title += ": " + t
			}
			body := fmt.Sprintf("%s: %s Open the run in Intelligence to start anyway or cancel.", a.workflow, a.reason)
			n := hostwatch.Notice{
				Title:    clipRunes(title, 60),
				Body:     clipRunes(body, 400),
				ThreadID: "intelligence-workflow-dependencies",
				Level:    "time-sensitive",
			}
			sendErr := e.Notify.Notify(ctx, n)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
				return ctx.Err()
			}
			errText, sent := "", any(now)
			if sendErr != nil {
				errText, sent = clipRunes(sendErr.Error(), 500), nil
			}
			text := n.Title + "\n" + n.Body
			if _, err := tx.Exec(ctx, `UPDATE workflow_run_dependency_alerts
				SET alert_text = $2, alert_sent_at = $3, alert_error = $4, alert_attempts = alert_attempts + 1
				WHERE run_id = $1`, a.runID, text, sent, errText); err != nil {
				return err
			}
			if sendErr != nil {
				log.Printf("workflow dependency alert %s: %v", a.runID, sendErr)
			}
		}
		return nil
	})
}

// --- Dependency context injection ---

var commitSHARe = regexp.MustCompile(`\b[0-9a-f]{7,40}\b`)

func extractCommitSHAs(texts ...string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range texts {
		for _, m := range commitSHARe.FindAllString(t, -1) {
			// Skip pure-digit tokens (e.g. timestamps or numbers) and UUID segments.
			hasAlpha := false
			for i := 0; i < len(m); i++ {
				if m[i] >= 'a' && m[i] <= 'f' {
					hasAlpha = true
					break
				}
			}
			if !hasAlpha || len(m) == 8 || len(m) == 12 {
				// 8- and 12-character tokens may be UUID segments: keep them only when they mix
				// digits and letters, as an abbreviated SHA usually does.
				hasDigit := false
				for i := 0; i < len(m); i++ {
					if m[i] >= '0' && m[i] <= '9' {
						hasDigit = true
						break
					}
				}
				if !hasAlpha || !hasDigit {
					continue
				}
			}
			if !seen[m] {
				seen[m] = true
				out = append(out, m)
				if len(out) >= 10 {
					return out
				}
			}
		}
	}
	return out
}

func loadDependencyOutcomes(ctx context.Context, tx pgx.Tx, runID string) ([]DependencyOutcome, error) {
	rows, err := tx.Query(ctx, `SELECT
			coalesce(ds.resolved_run_id::text, ''),
			coalesce(ds.depends_on_proposal_id::text, ''),
			ds.target_kind,
			ds.target_workflow_name,
			ds.target_title,
			ds.target_status,
			ds.condition,
			ds.state,
			coalesce((SELECT a.assigned_host FROM workflow_run_assigned_hosts a WHERE a.run_id = ds.resolved_run_id), ds.target_host),
			ds.target_repo,
			coalesce(tr.branch, ''),
			coalesce(tr.error, ''),
			ds.overridden_at IS NOT NULL,
			coalesce((SELECT e.text FROM workflow_run_events e WHERE e.run_id = ds.resolved_run_id AND e.kind IN ('done', 'fail', 'cancel') ORDER BY e.id DESC LIMIT 1), '')
		FROM workflow_run_dependency_status ds
		LEFT JOIN workflow_runs tr ON tr.id = ds.resolved_run_id
		WHERE ds.run_id = $1
		ORDER BY ds.id`, runID)
	if err != nil {
		return nil, err
	}
	outcomes, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (DependencyOutcome, error) {
		var o DependencyOutcome
		err := r.Scan(&o.ID, &o.ProposalID, &o.Kind, &o.WorkflowName, &o.Title, &o.Status, &o.Condition, &o.State, &o.Host, &o.Repo, &o.Branch, &o.Error, &o.Overridden, &o.Summary)
		return o, err
	})
	if err != nil {
		return nil, err
	}
	for i := range outcomes {
		if outcomes[i].ID == "" {
			continue
		}
		var stepTexts []string
		if outcomes[i].Summary != "" {
			stepTexts = append(stepTexts, outcomes[i].Summary)
		}
		eRows, err := tx.Query(ctx, `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'next' AND text <> '' ORDER BY id DESC LIMIT 10`, outcomes[i].ID)
		if err == nil {
			if texts, cerr := pgx.CollectRows(eRows, pgx.RowTo[string]); cerr == nil {
				stepTexts = append(stepTexts, texts...)
			}
		}
		outcomes[i].SHAs = extractCommitSHAs(stepTexts...)
	}
	return outcomes, nil
}

func formatDependencyContext(outcomes []DependencyOutcome) string {
	if len(outcomes) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Upstream dependencies (context from runs/proposals this run waited on):\n")
	for _, o := range outcomes {
		id := o.ID
		if id == "" {
			id = o.ProposalID
		}
		b.WriteString("\n- ")
		if o.Kind == "proposal" && o.ID == "" {
			fmt.Fprintf(&b, "Proposal %s", id)
		} else {
			fmt.Fprintf(&b, "Run %s", id)
		}
		if o.WorkflowName != "" {
			fmt.Fprintf(&b, " (“%s”)", o.WorkflowName)
		}
		if o.Title != "" {
			fmt.Fprintf(&b, ": %s", o.Title)
		}
		fmt.Fprintf(&b, "\n  Status: %s (condition: %s", o.Status, o.Condition)
		if o.Overridden {
			b.WriteString(", overridden by human — started anyway")
		}
		b.WriteString(")\n")
		if o.Host != "" || o.Repo != "" {
			fmt.Fprintf(&b, "  Host: %s", o.Host)
			if o.Repo != "" {
				fmt.Fprintf(&b, " · Repo: %s", o.Repo)
			}
			if o.Branch != "" {
				fmt.Fprintf(&b, " · Branch: %s", o.Branch)
			}
			b.WriteString("\n")
		}
		if s := strings.TrimSpace(o.Summary); s != "" {
			fmt.Fprintf(&b, "  Outcome summary: %s\n", s)
		}
		if e := strings.TrimSpace(o.Error); e != "" && e != strings.TrimSpace(o.Summary) {
			fmt.Fprintf(&b, "  Error: %s\n", e)
		}
		if len(o.SHAs) > 0 {
			fmt.Fprintf(&b, "  Referenced commits: %s\n", strings.Join(o.SHAs, ", "))
		}
	}
	return strings.TrimSpace(b.String())
}
