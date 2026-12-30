package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The launch and create grants of agent approval tokens (README, Agent approval tokens). Each is
// its own action, granted when the human approves a request asking for it (the review checks it
// as asked; the human may uncheck it). launch
// starts runs of exactly the workflows the token selects, through the normal run start (its
// validation, host and repository checks, capacity queue and sign-off steps), in the repositories
// the human approved, once per idempotency key. create makes one new workflow definition through
// the normal workflow validation, and nothing more: no run, no automatic trigger, never the
// default, and it joins no token's launch grant.

// AgentTokenLaunchRequest is what an agent launches: the run's input and, optionally, the repository it
// works in (a matched project's explicit choice, as on the Workflows page) and the runs of the
// account it starts after (as POST /api/workflow-runs takes them, see dependencies.go).
type AgentTokenLaunchRequest struct {
	Input               string   `json:"input"`
	Repo                string   `json:"repo,omitempty"`
	DependsOn           []string `json:"dependsOn,omitempty"`
	DependencyCondition string   `json:"dependencyCondition,omitempty"`
	// SeparateJob: a bot's turn launches though another turn of the bot is on the same request (oneJobTx).
	SeparateJob bool `json:"separateJob,omitempty"`
	// OwnerBot is the bot, by slug, that an agent gives the run to as it starts (handWithAgentToken). A bot's own run is its own.
	OwnerBot string `json:"ownerBot,omitempty"`
}

// requestHash is what an idempotency key stands for: the launch, what it waits for included, in
// whatever order that was named. With no dependencies it is as it was before there were any.
func (req AgentTokenLaunchRequest) requestHash(workflowID, repo, condition string) string {
	parts := []string{workflowID, req.Input, repo}
	if len(req.DependsOn) > 0 {
		deps := slices.Clone(req.DependsOn)
		slices.Sort(deps)
		parts = append(append(parts, condition), slices.Compact(deps)...)
	}
	if req.OwnerBot != "" {
		parts = append(parts, "owner "+req.OwnerBot)
	}
	return agentTokenRequestHash(parts...)
}

// AgentTokenCreateRequest is a new workflow an agent makes: its name, description and definition.
type AgentTokenCreateRequest struct {
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	Definition  Definition `json:"definition"`
}

// AgentTokenResult is what a launch or create made (RunID or WorkflowID), and whether it was made
// by an earlier request with the same idempotency key.
type AgentTokenResult struct {
	RunID      string `json:"runId,omitempty"`
	WorkflowID string `json:"workflowId"`
	Replayed   bool   `json:"replayed"`
	Note       string `json:"note,omitempty"` // what a bot that launched is told of its other work (oneJobTx)
}

// AgentTokenWorkflow is one workflow a token names, as agent_approval_token_workflows lists it.
type AgentTokenWorkflow struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Deleted    bool   `json:"deleted,omitempty"`
	Requested  bool   `json:"requested"`
	Granted    bool   `json:"granted"`
	Launchable bool   `json:"launchable,omitempty"`
	// Project says which repositories a launch of the workflow could work in (ProjectReach), and
	// AnyRepository whether that is any repository the agent names (a matched project).
	Project       string `json:"project"`
	AnyRepository bool   `json:"anyRepository,omitempty"`
}

// ProjectReach says in words which repositories a run of a workflow with project (its current
// definition's project JSON), host and runtime could work in, and whether that is any repository
// the agent launching it names: a fixed project's one directory, a mapped project's route
// directories, or, for a matched project, any repository the host reports (or, for V2, any the
// agent names), or the one its finder picks.
func ProjectReach(project []byte, host, runtime string) (string, bool) {
	var p Project
	if len(project) == 0 || json.Unmarshal(project, &p) != nil {
		return "unknown project", false
	}
	switch p.Mode {
	case ProjectFixed:
		return "fixed: " + p.Directory, false
	case ProjectMap:
		var dirs []string
		for _, r := range p.Routes {
			d := r.Directory
			if r.Slug != "" {
				d += " (" + r.Slug + ")"
			}
			if !slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
		return "routes: " + strings.Join(dirs, ", "), false
	case ProjectMatch:
		if (Definition{Runtime: runtime}).IsV2() || host == "" {
			return "match: any repository the agent names (or the one its finder picks)", true
		}
		return "match: any repository host " + host + " reports that the agent names (or the one its finder picks)", true
	}
	return "project mode " + p.Mode, false
}

// LaunchTargets are the workflows t may launch: its workflow or its selection, when it carries
// launch; none otherwise.
func (t AgentToken) LaunchTargets() []string {
	if !t.HasAction(AgentTokenLaunch) {
		return nil
	}
	switch t.Scope {
	case AgentTokenScopeWorkflow:
		return []string{strings.ToLower(t.ScopeValue)}
	case AgentTokenScopeWorkflows:
		return t.WorkflowIDs
	}
	return nil
}

// AgentTokenWorkflows lists the workflows token id of account names, with their names, in the
// order agent_approval_token_workflows gives (granted first, then by name).
func (e *Engine) AgentTokenWorkflows(ctx context.Context, account int64, id string) ([]AgentTokenWorkflow, error) {
	if !uuidRe.MatchString(id) {
		return nil, ErrNotFound
	}
	rows, err := e.p.Query(ctx, `SELECT `+AgentTokenWorkflowColumns+`
		FROM agent_approval_token_workflows WHERE token_id = $1 AND account_id = $2
		ORDER BY granted DESC, lower(workflow_name), workflow_id`, id, account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (AgentTokenWorkflow, error) {
		return ScanAgentTokenWorkflow(row)
	})
}

// AgentTokenWorkflowColumns are the agent_approval_token_workflows columns
// ScanAgentTokenWorkflow reads, after any the caller selects first.
const AgentTokenWorkflowColumns = `workflow_id::text, workflow_name, workflow_deleted, requested, granted, launchable, project, workflow_host, workflow_runtime`

// ScanAgentTokenWorkflow reads AgentTokenWorkflowColumns (after dest, the caller's own columns)
// into a workflow with its project reach.
func ScanAgentTokenWorkflow(row pgx.Row, dest ...any) (AgentTokenWorkflow, error) {
	var w AgentTokenWorkflow
	var project []byte
	var host, runtime string
	if err := row.Scan(append(dest, &w.ID, &w.Name, &w.Deleted, &w.Requested, &w.Granted, &w.Launchable, &project, &host, &runtime)...); err != nil {
		return w, err
	}
	w.Project, w.AnyRepository = ProjectReach(project, host, runtime)
	return w, nil
}

func agentTokenRequestHash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// agentTokenReplay is the result an earlier allowed use of token with action and idem made, if
// any; a key reused for a different request (hash) is refused.
func agentTokenReplay(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, tokenID, action, idem, hash string) (AgentTokenResult, bool, error) {
	if idem == "" {
		return AgentTokenResult{}, false, nil
	}
	var run, wf *string
	var have string
	err := q.QueryRow(ctx, `SELECT run_id::text, workflow_id::text, request_hash FROM agent_approval_token_uses
		WHERE token_id = $1 AND action = $2 AND idempotency_key = $3 AND allowed`, tokenID, action, idem).Scan(&run, &wf, &have)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentTokenResult{}, false, nil
	}
	if err != nil {
		return AgentTokenResult{}, false, err
	}
	if have != hash {
		return AgentTokenResult{}, false, conflict("idempotency key %q was already used for a different %s with this token", idem, action)
	}
	out := AgentTokenResult{Replayed: true}
	if run != nil {
		out.RunID = *run
	}
	if wf != nil {
		out.WorkflowID = *wf
	}
	return out, true, nil
}

func isIdempotencyRace(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "agent_approval_token_uses_idempotency"
}

// OnlyKnownRuns reports whether the bot turn ctx acts for (WithBotTurn) may name only the runs that
// KnownRuns gives: one in a container, which has no way to read the account's runs. A turn on its host
// reads them all with the host's key (README, Bots: Reading runs).
func (e *Engine) OnlyKnownRuns(ctx context.Context) (bool, error) {
	turn := botTurnOf(ctx)
	if turn == nil {
		return false, nil
	}
	var only bool
	err := e.p.QueryRow(ctx, `SELECT runtime = 'container' FROM bot_turns WHERE id = $1`, turn).Scan(&only)
	return only, err
}

// KnownRuns are the runs of t's account whose id starts with prefix that a bot with session t knows
// of: those it owns and those the session covers.
func (e *Engine) KnownRuns(ctx context.Context, t AgentToken, prefix string) ([]string, error) {
	rows, err := e.p.Query(ctx, `SELECT id::text, workflow_id::text, coalesce(repo, ''), coalesce(repo_url, ''), coalesce(owner_bot_id::text, '')
		FROM workflow_runs WHERE account_id = $1 AND starts_with(id::text, $2)`, t.Account, prefix)
	if err != nil {
		return nil, err
	}
	var known []string
	var id, workflowID, repo, repoURL, owner string
	_, err = pgx.ForEachRow(rows, []any{&id, &workflowID, &repo, &repoURL, &owner}, func() error {
		if t.BotID != "" && owner == t.BotID || agentTokenScopeMatches(t, id, workflowID, repo, repoURL) {
			known = append(known, id)
		}
		return nil
	})
	return known, err
}

// LaunchWithAgentToken is an agent (agentID) using token t to start a run of workflowID with req,
// once per idempotency key idem (required): a retry with the same key and request returns the
// first run. It checks under the token's row lock that the token is live, carries launch and
// selects the workflow, and that the run's repository is one the human approved; the run starts
// as a run started on the Workflows page does, or waits first for the runs req.DependsOn names (full
// ids). Those give the launch no more than it has without them: the checks are the same, now, and
// one that could never start since such a run already failed is refused. Every attempt is recorded in
// agent_approval_token_uses, never with the token.
func (e *Engine) LaunchWithAgentToken(ctx context.Context, t AgentToken, workflowID string, req AgentTokenLaunchRequest, idem, agentID string) (AgentTokenResult, error) {
	workflowID = strings.ToLower(strings.TrimSpace(workflowID))
	idem, ierr := CleanIdempotencyKey(idem)
	refuse := func(err error) (AgentTokenResult, error) {
		var wfRef any
		if uuidRe.MatchString(workflowID) {
			var ok bool
			if qerr := e.p.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflows WHERE id = $1 AND account_id = $2)`, workflowID, t.Account).Scan(&ok); qerr == nil && ok {
				wfRef = workflowID
			}
		}
		return AgentTokenResult{}, e.recordAgentTokenRefusal(ctx, t, AgentTokenLaunch, agentID, nil, wfRef, idem, err, "no such workflow in this account")
	}
	agentID, err := e.tokenCaller(ctx, agentID)
	if err != nil {
		return refuse(err)
	}
	if ierr != nil {
		return refuse(ierr)
	}
	if idem == "" {
		return refuse(bad("a launch needs an Idempotency-Key header, so a retry never starts a second run"))
	}
	if !t.HasAction(AgentTokenLaunch) {
		return refuse(forbidden("this agent approval token does not allow launch (it allows %s)", strings.Join(t.Actions, ", ")))
	}
	if !uuidRe.MatchString(workflowID) {
		return refuse(ErrNotFound)
	}
	if !slices.Contains(t.LaunchTargets(), workflowID) {
		return refuse(forbidden("this agent approval token cannot launch workflow %s: it launches only %s", workflowID, strings.Join(t.LaunchTargets(), ", ")))
	}
	input := req.Input
	switch {
	case strings.TrimSpace(input) == "":
		return refuse(bad("a run needs input: what should be done"))
	case len(input) > MaxAPITextBytes:
		return refuse(bad("input exceeds 1 MiB limit"))
	case strings.ContainsRune(input, 0):
		return refuse(bad("input cannot contain a NUL character"))
	}
	repo := strings.TrimSpace(req.Repo)
	if strings.ContainsAny(repo, "\r\n\x00") || len(repo) > maxAgentTokenScopeLen {
		return refuse(bad("repo must be a single line of at most %d characters", maxAgentTokenScopeLen))
	}
	if repo != "" && len(t.LaunchRepos) > 0 {
		if c, err := canonicalAgentTokenRepo(repo); err != nil || !slices.Contains(t.LaunchRepos, c) {
			return refuse(forbidden("this agent approval token launches only in %s, not %s", strings.Join(t.LaunchRepos, ", "), repo))
		}
	}
	condition, err := NormalizeDependencyCondition(req.DependencyCondition)
	if err != nil {
		return refuse(err)
	}
	if len(req.DependsOn) == 0 && strings.TrimSpace(req.DependencyCondition) != "" {
		return refuse(bad("dependencyCondition goes with dependsOn: name the runs to wait for"))
	}
	hash := req.requestHash(workflowID, repo, condition)
	if out, ok, err := agentTokenReplay(ctx, e.p, t.ID, AgentTokenLaunch, idem, hash); err != nil || ok {
		if err != nil {
			return refuse(err)
		}
		return out, nil
	}
	if len(req.DependsOn) == 0 { // a dependent run's project is checked when it is released
		if ctx, err = e.prepareVerifiedTree(ctx, t.Account, workflowID, input, ""); err != nil {
			return refuse(err)
		}
	}
	ctx = e.checkSetupRepository(ctx, t.Account, workflowID, input, repo)
	ctx, flushPushes := e.CollectPushes(ctx)
	var out AgentTokenResult
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		if !agentTokenLive(cur, e.Now()) {
			return ErrAgentTokenInvalid
		}
		ctx = withLaunchRepos(ctx, cur.LaunchRepos)
		if !slices.Contains(cur.LaunchTargets(), workflowID) {
			return forbidden("this agent approval token cannot launch workflow %s", workflowID)
		}
		if prev, ok, err := agentTokenReplay(ctx, tx, cur.ID, AgentTokenLaunch, idem, hash); err != nil || ok {
			out = prev
			return err
		}
		if len(req.DependsOn) > 0 { // before the workflow's row, as every save of a workflow locks them
			if err := lockWorkflowAccount(ctx, tx, cur.Account); err != nil {
				return err
			}
		}
		var live bool
		err = tx.QueryRow(ctx, `SELECT deleted_at IS NULL FROM workflows WHERE id = $1 AND account_id = $2 FOR SHARE`, workflowID, cur.Account).Scan(&live)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		ownerBotID, ownerBotSlug, err := resolveBotOwnerTx(ctx, tx, cur.Account, cur.BotID, agentID, cur.RequestedAgentID)
		if err != nil {
			return err
		}
		if req.OwnerBot != "" {
			if ownerBotID != "" || ownerBotSlug != "" {
				return bad("the bot %s starts this run, so it is its own: leave ownerBot out", ownerBotSlug)
			}
			if ownerBotID, ownerBotSlug, err = liveBot(ctx, tx, cur.Account, req.OwnerBot); err != nil {
				return err
			}
		}
		note, err := oneJobTx(ctx, tx, cur.Account, req.SeparateJob, e.Now())
		if err != nil {
			return err
		}
		deps, err := resolveDependencies(ctx, tx, cur.Account, req.DependsOn, condition)
		if err != nil {
			return err
		}
		runID, err := e.startRunWithDepsAndSecretsTx(withAgentLaunch(withOwnerBot(ctx, ownerBotID, ownerBotSlug), cur.ID, input), tx, cur.Account, workflowID, input, "", repo, time.Time{}, deps, nil)
		if err != nil {
			return err
		}
		if len(deps) > 0 {
			ev, err := evaluateRunDependenciesTx(ctx, tx, runID)
			if err != nil {
				return err
			}
			for _, d := range ev.waiting {
				if d.TargetStatus == DependencyBlocked { // it ends only when someone starts or cancels it
					return conflict("no run was started: run %s (%q) is itself blocked on what it waits for, and will not start by itself, so neither would this one. "+
						"Launch it after the run that replaces it, or without it", d.ID, oneLine(d.TargetTitle))
				}
			}
			if len(ev.blocked) > 0 {
				return conflict("no run was started: it would wait for the success of a run that is already over. %s. "+
					"Launch it with --after-condition on_any_finish if it should run all the same, or after another run", strings.TrimRight(oneLine(formatBlockedDepsReason(ev.blocked)), "."))
			}
		}
		have, waits, err := runRepoTx(ctx, tx, runID)
		if err != nil {
			return err
		}
		if err := cur.checkLaunchRepo(have, waits); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, cur.ID, e.Now()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO agent_approval_token_uses (token_id, account_id, run_id, workflow_id, action, agent_id, at, allowed, idempotency_key, request_hash, bot_turn_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8, $9, $10)`, cur.ID, cur.Account, runID, workflowID, AgentTokenLaunch, agentID, e.Now(), idem, hash, botTurnOf(ctx)); err != nil {
			return err
		}
		state, err := workflowState(ctx, tx, cur.Account, workflowID)
		if err != nil {
			return err
		}
		snap, _ := json.Marshal(state)
		if err := RecordDirectWriteTx(ctx, tx, e.Now(), DirectWrite{Account: cur.Account, TokenID: cur.ID, TokenBotID: cur.BotID, AgentID: agentID, Grant: AgentTokenLaunch,
			Operation: "run", Summary: input, Input: input, Repo: repo, WorkflowID: workflowID, RunID: runID, Before: snap, Proposed: snap, After: snap,
			OwnerBotID: ownerBotID, OwnerBotSlug: ownerBotSlug}); err != nil {
			return err
		}
		out = AgentTokenResult{RunID: runID, WorkflowID: workflowID, Note: note}
		return nil
	})
	if isIdempotencyRace(err) {
		prev, ok, rerr := agentTokenReplay(ctx, e.p, t.ID, AgentTokenLaunch, idem, hash)
		if rerr == nil && ok {
			return prev, nil
		}
	}
	if err != nil {
		if errors.Is(err, ErrAgentTokenInvalid) {
			return AgentTokenResult{}, err
		}
		return refuse(err)
	}
	if !out.Replayed {
		e.sendFailureAlertsBestEffort(ctx)
		if len(req.DependsOn) > 0 {
			e.reconcileDependenciesBestEffort(ctx) // what it waits for may be over by now
		}
		flushPushes()
	}
	return out, nil
}

// CreateWithAgentToken is an agent (agentID) using token t to make a new workflow from req, once
// per idempotency key idem when one is given. It goes through the normal workflow validation and
// host checks and does nothing more: no run starts, what no grant pre-approves (beyondPreapproval: an
// automatic trigger, secrets, writing to PDW) is refused as it is in a proposal, the workflow is never the
// default and joins no launch grant.
func (e *Engine) CreateWithAgentToken(ctx context.Context, t AgentToken, req AgentTokenCreateRequest, idem, agentID string) (AgentTokenResult, error) {
	idem, ierr := CleanIdempotencyKey(idem)
	refuse := func(err error) (AgentTokenResult, error) {
		return AgentTokenResult{}, e.recordAgentTokenRefusal(ctx, t, AgentTokenCreate, agentID, nil, nil, idem, err, "not found")
	}
	agentID, err := e.tokenCaller(ctx, agentID)
	if err != nil {
		return refuse(err)
	}
	if ierr != nil {
		return refuse(ierr)
	}
	if !t.HasAction(AgentTokenCreate) {
		return refuse(forbidden("this agent approval token does not allow create (it allows %s)", strings.Join(t.Actions, ", ")))
	}
	d := req.Definition
	switch {
	case d.Trigger == TriggerEmail || d.Trigger == TriggerVoiceMemo || d.Email != nil || d.VoiceMemo != nil:
		return refuse(forbidden("a workflow an agent creates cannot have an automatic trigger (%s): use task or manual, and propose the trigger for Zach to approve", d.Trigger))
	case d.APITrigger:
		return refuse(forbidden("a workflow an agent creates cannot allow triggering via API: propose that for Zach to approve"))
	}
	if why := beyondPreapproval(nil, &WorkflowState{Definition: d}); why != "" {
		return refuse(forbidden("a token does not make this workflow: %s, which only the owner approves: propose it (intelligence workflow propose)", why))
	}
	canon, _ := json.Marshal(req)
	hash := agentTokenRequestHash(string(canon))
	if out, ok, err := agentTokenReplay(ctx, e.p, t.ID, AgentTokenCreate, idem, hash); err != nil || ok {
		if err != nil {
			return refuse(err)
		}
		return out, nil
	}
	var out AgentTokenResult
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		if !agentTokenLive(cur, e.Now()) {
			return ErrAgentTokenInvalid
		}
		if !cur.HasAction(AgentTokenCreate) {
			return forbidden("this agent approval token does not allow create")
		}
		if prev, ok, err := agentTokenReplay(ctx, tx, cur.ID, AgentTokenCreate, idem, hash); err != nil || ok {
			out = prev
			return err
		}
		if err := lockWorkflowAccount(ctx, tx, cur.Account); err != nil {
			return err
		}
		id, made, err := e.applyWorkflowState(ctx, tx, cur.Account, "", nil, &WorkflowState{Name: req.Name, Description: req.Description, Definition: d})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflows SET created_by_agent_token_id = $2 WHERE id = $1`, id, cur.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, cur.ID, e.Now()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO agent_approval_token_uses (token_id, account_id, workflow_id, action, agent_id, at, allowed, idempotency_key, request_hash)
			VALUES ($1, $2, $3, $4, $5, $6, true, $7, $8)`, cur.ID, cur.Account, id, AgentTokenCreate, agentID, e.Now(), idem, hash); err != nil {
			return err
		}
		snap, _ := json.Marshal(made)
		if err := RecordDirectWriteTx(ctx, tx, e.Now(), DirectWrite{Account: cur.Account, TokenID: cur.ID, AgentID: agentID, Grant: AgentTokenCreate,
			Operation: "create", Summary: "Make the workflow " + made.Name, WorkflowID: id, Proposed: snap, After: snap}); err != nil {
			return err
		}
		out = AgentTokenResult{WorkflowID: id}
		return nil
	})
	if isIdempotencyRace(err) {
		prev, ok, rerr := agentTokenReplay(ctx, e.p, t.ID, AgentTokenCreate, idem, hash)
		if rerr == nil && ok {
			return prev, nil
		}
	}
	if err != nil {
		if errors.Is(err, ErrAgentTokenInvalid) {
			return AgentTokenResult{}, err
		}
		return refuse(err)
	}
	return out, nil
}
