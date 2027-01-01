package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/redact"
)

// Fixed actions (docs/workflows.md#fixed-actions). A bot asks, with its agent session, for one typed
// thing: one retry of a failed CI job. It is a run of a workflow the session may launch, on that workflow's
// host, but its one step is fixed: the host does it (hostclient.FixedActions), and no project finder,
// orchestrator, builder or reviewer starts.
//
//   - StartFixedAction checks the session, records the run and what it is to do, and queues the check.
//   - GrantFixedAction lets the host act: once for a run, ever, after checking the bot's authority again.
//   - fixedActionCommandUpdated records what came of it. When a grant was given and no answer came, only
//     reads follow.
//
// The same request is the same run, whichever bot asks and however often (workflow_fixed_actions_once).

const (
	fixedStartTTL  = 10 * time.Minute
	fixedFollowTTL = 20 * time.Minute
	// fixedFollowFor is how long what came of one is looked up before it is given up as unknown.
	fixedFollowFor = 6 * time.Hour
	// fixedLookAgain is the wait after a look that the host could not make.
	fixedLookAgain = time.Minute
	maxFixedReason = 2000
)

// FixedActionRequest is what a bot asks for: a kind, why, and the job to retry.
type FixedActionRequest struct {
	Kind   string             `json:"kind"`
	Reason string             `json:"reason"`
	CI     hostclient.CIRetry `json:"ci"`
}

// UnmarshalJSON takes no field it does not know. Of another kind it says so first, and not that the kind's own
// fields are unknown: there were more kinds once, and bots still ask for them.
func (q *FixedActionRequest) UnmarshalJSON(b []byte) error {
	type request FixedActionRequest // with no UnmarshalJSON
	var r request
	if err := json.Unmarshal(b, &r); err == nil && r.Kind != hostclient.FixedCIRetry {
		return FixedActionRequest(r).args("", "").Check()
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode((*request)(q))
}

func (q FixedActionRequest) args(run, phase string) hostclient.FixedActionArgs {
	return hostclient.FixedActionArgs{RunID: run, Kind: q.Kind, Phase: phase, CI: q.CI}
}

// check refuses a request that is not one of a fixed kind, or that holds a secret.
func (q FixedActionRequest) check() error {
	if err := q.args("", "").Check(); err != nil {
		return bad("%s", err)
	}
	if strings.TrimSpace(q.Reason) == "" || len(q.Reason) > maxFixedReason {
		return bad("a fixed action needs a reason of 1 to %d bytes", maxFixedReason)
	}
	raw, err := json.Marshal(q)
	if err != nil {
		return err
	}
	if strings.Contains(string(raw), `\u0000`) {
		return bad("a fixed action cannot hold a NUL character")
	}
	if err := agenttext.Validate(string(raw)); err != nil {
		return credentialRefusal(err)
	}
	if _, found, err := redact.JSON(raw); err != nil {
		return err
	} else if len(found) > 0 {
		return bad("the request holds what looks like a secret (%s): take it out", strings.Join(found, ", "))
	}
	return nil
}

// dedupeKey is what q acts on. claim is the name its run holds while it is live, title says it in words.
func (q FixedActionRequest) dedupeKey() string {
	return fmt.Sprintf("%s|%s|%d|%d|%d", q.Kind, strings.ToLower(q.CI.Repo), q.CI.Run, q.CI.Attempt, q.CI.Job)
}

func (q FixedActionRequest) claim() string {
	return fmt.Sprintf("https://github.com/%s/actions/runs/%d", strings.ToLower(q.CI.Repo), q.CI.Run)
}

func (q FixedActionRequest) title() string { return "Retry one failed CI job of " + q.CI.Repo }

// input is the run's input: the request in words.
func (q FixedActionRequest) input() string {
	return fmt.Sprintf("%s\n\nA fixed action: no agent works on this run.\n\n- Why: %s\n"+
		"- Commit: %s\n- GitHub Actions run: %d, attempt %d\n- Failed job: %d\n\nGitHub runs again that job and whatever depends on it, and nothing else.\n",
		q.title(), strings.TrimSpace(q.Reason), q.CI.Commit, q.CI.Run, q.CI.Attempt, q.CI.Job)
}

type FixedActionStarted struct {
	RunID    string `json:"runId"`
	Replayed bool   `json:"replayed"` // it was asked for before: this is that run
	Status   string `json:"status"`
}

// fixedActionAuthority says why bot session t may not do q through workflowID, if it may not. It is asked
// when the request comes and again when the host is about to act. Launching the workflow is not enough: the
// session has to reach the repository too.
func fixedActionAuthority(ctx context.Context, tx pgx.Tx, t AgentToken, workflowID string, q FixedActionRequest) error {
	var active bool
	err := tx.QueryRow(ctx, `SELECT status = 'active' AND deleted_at IS NULL FROM bots WHERE id = nullif($1, '')::uuid AND account_id = $2`, t.BotID, t.Account).Scan(&active)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return forbidden("a fixed action is for a bot, with its own agent session")
	case err != nil:
		return err
	case !active:
		return forbidden("this bot is paused or archived")
	case !t.HasAction(AgentTokenLaunch):
		return forbidden("this bot's agent session does not allow launch (it allows %s)", t.allows())
	case !slices.Contains(t.LaunchTargets(), workflowID):
		return forbidden("this bot's agent session cannot launch workflow %s", workflowID)
	}
	_, d, deleted, err := lockForStart(ctx, tx, t.Account, workflowID)
	if err != nil {
		return err
	}
	if deleted {
		return ErrNotFound
	}
	return fixedRepoAuthority(ctx, tx, t, d, "github.com/"+strings.ToLower(q.CI.Repo))
}

// fixedRepoAuthority: a run that t launches of a workflow with d could work in repo.
func fixedRepoAuthority(ctx context.Context, tx pgx.Tx, t AgentToken, d Definition, repo string) error {
	rows, err := tx.Query(ctx, `SELECT r.host, r.directory, r.origin_url FROM host_repositories r JOIN host_keys k ON k.host = r.host
		WHERE k.account_id = $1 AND r.origin_url <> ''`, t.Account)
	if err != nil {
		return err
	}
	var onHost bool
	names := []string{repo} // repo, and where the account's hosts have it
	var here []string
	var host, dir, origin string
	if _, err := pgx.ForEachRow(rows, []any{&host, &dir, &origin}, func() error {
		if c, err := canonicalAgentTokenRepo(origin); err == nil && c == repo {
			names = append(names, dir)
			if host == d.Host {
				onHost, here = true, append(here, dir)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if !onHost {
		return forbidden("%s is not a repository that host %s, where this workflow runs, reports", repo, d.Host)
	}
	if len(t.LaunchRepos) > 0 && !slices.ContainsFunc(names, func(n string) bool { return slices.Contains(t.LaunchRepos, n) }) {
		return forbidden("this bot's agent session launches only in %s, not %s", strings.Join(t.LaunchRepos, ", "), repo)
	}
	reaches := d.Project.Mode == ProjectMatch
	switch d.Project.Mode {
	case ProjectFixed:
		reaches = slices.Contains(here, d.Project.Directory)
	case ProjectMap:
		reaches = slices.ContainsFunc(d.Project.Routes, func(r ProjectRoute) bool { return slices.Contains(here, r.Directory) })
	}
	if !reaches {
		return forbidden("this workflow does not work in %s", repo)
	}
	return nil
}

// StartFixedAction is a bot, in the turn ctx acts for, asking with its session t for q as a run of
// workflowID. The run and its record are there before the host is told anything. The same request answers
// the run it already has, unless that one ended with nothing sent.
func (e *Engine) StartFixedAction(ctx context.Context, t AgentToken, workflowID string, q FixedActionRequest, agentID string) (FixedActionStarted, error) {
	workflowID = strings.ToLower(strings.TrimSpace(workflowID))
	refuse := func(err error) (FixedActionStarted, error) {
		if errors.Is(err, ErrAgentTokenInvalid) {
			return FixedActionStarted{}, err
		}
		u := audit.GrantUse{Permission: AgentTokenLaunch, AgentID: agentID}
		if !errors.Is(err, ErrNotFound) {
			u.WorkflowID = uuidOnly(workflowID)
		}
		return FixedActionStarted{}, e.recordAgentTokenRefusal(ctx, t, u, err, "no such workflow in this account")
	}
	if !uuidRe.MatchString(workflowID) {
		return refuse(ErrNotFound)
	}
	if err := q.check(); err != nil {
		return refuse(err)
	}
	key := q.dedupeKey()
	request, err := json.Marshal(q)
	if err != nil {
		return refuse(err)
	}
	var out FixedActionStarted
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		// One account's requests are decided one at a time, so two callers cannot both start a run.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('workflow_fixed_actions:' || $1::bigint, 0))", t.Account); err != nil {
			return err
		}
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		if !agentTokenLive(cur, e.Now()) {
			return ErrAgentTokenInvalid
		}
		if err := fixedActionAuthority(ctx, tx, cur, workflowID, q); err != nil {
			return err
		}
		var had []byte
		err = tx.QueryRow(ctx, `SELECT a.run_id::text, a.request, r.status FROM workflow_fixed_actions a JOIN workflow_runs r ON r.id = a.run_id
			WHERE a.account_id = $1 AND a.dedupe_key = $2 AND a.holds`, cur.Account, key).Scan(&out.RunID, &had, &out.Status)
		if err == nil {
			out.Replayed = true
			var first FixedActionRequest
			if err := json.Unmarshal(had, &first); err != nil {
				return err
			}
			if first.CI.Commit != q.CI.Commit {
				return bad("run %s already retries that job, of commit %s: the commit named here is another", out.RunID, first.CI.Commit)
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if e.FixedActionsOff {
			return conflict("fixed actions are off now: launch an ordinary run of the workflow instead")
		}
		id, err := e.insertFixedActionTx(ctx, tx, cur, workflowID, q, key, request, agentID)
		out = FixedActionStarted{RunID: id, Status: Running}
		return err
	})
	if err != nil {
		return refuse(err)
	}
	return out, nil
}

// insertFixedActionTx makes the run, its record, its claim and the use of the session, then queues the
// host's check.
func (e *Engine) insertFixedActionTx(ctx context.Context, tx pgx.Tx, t AgentToken, workflowID string, q FixedActionRequest, key string, request []byte, agentID string) (string, error) {
	version, d, _, err := lockForStart(ctx, tx, t.Account, workflowID)
	if err != nil {
		return "", err
	}
	switch {
	case d.IsV2():
		return "", bad("a fixed action runs with a permanent host's own logins, and this workflow runs in containers: launch an ordinary run")
	case e.HostRuntimeOff:
		return "", bad("%s, and a CI retry needs a host's own GitHub login: nothing was started. Ask the owner to press Re-run failed jobs on that run's page on GitHub, or start a V2 workflow to fix what failed.", v1Off)
	case d.Host == "":
		return "", bad("this workflow does not say which host it runs on")
	}
	if err := ownsHost(ctx, tx, t.Account, d.Host); err != nil {
		return "", err
	}
	var slug string
	if err := tx.QueryRow(ctx, `SELECT slug FROM bots WHERE id = $1`, t.BotID).Scan(&slug); err != nil {
		return "", err
	}
	now := e.Now()
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, task_summary, input, status, created_at, updated_at, requested_at,
			fixed_action, agent_token_id, owner_bot_id, owner_bot_slug, host_named)
		VALUES ($1, $2, $3, $4, $5, $5, $6, $7, $8, $8, $8, $9, $10, $11, $12, false) RETURNING id::text`,
		t.Account, workflowID, version, d.Host, q.title(), q.input(), Running, now, q.Kind, t.ID, t.BotID, slug).Scan(&id); err != nil {
		return "", err
	}
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", id))
	if err != nil {
		return "", err
	}
	if err := e.event(ctx, tx, r, "started", nil, nil, r.Input); err != nil {
		return "", err
	}
	if err := e.claimFixedAction(ctx, tx, r, q); err != nil {
		return "", err
	}
	if err := usedTokenTx(ctx, tx, audit.GrantUse{At: now, Account: t.Account, TokenID: t.ID, Permission: AgentTokenLaunch, AgentID: agentID, RunID: id, WorkflowID: workflowID}); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_fixed_actions (run_id, account_id, kind, dedupe_key, request, reason, bot_id, bot_turn_id, agent_token_id, host, requested_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`, id, t.Account, q.Kind, key, request, strings.TrimSpace(q.Reason), t.BotID, botTurnOf(ctx), t.ID, d.Host, now); err != nil {
		return "", err
	}
	a, err := loadFixedAction(ctx, tx, "a.run_id = $1", id)
	if err != nil {
		return "", err
	}
	return id, e.queueFixedAction(ctx, tx, a, hostclient.FixedStart, false)
}

// claimFixedAction claims what q changes for run r. Another live run that holds it is working on it.
func (e *Engine) claimFixedAction(ctx context.Context, tx pgx.Tx, r run, q FixedActionRequest) error {
	_, err := e.claim(ctx, tx, r, q.claim())
	var ref *Refusal
	if errors.As(err, &ref) && ref.Conflict {
		return conflict("busy, and nothing was started: %s", strings.SplitN(ref.Msg, " Do not build", 2)[0])
	}
	return err
}

type fixedAction struct {
	Run, Host, Bot, State, Workflow string
	Account                         int64
	Request                         FixedActionRequest
	Command                         *string
	Receipt                         map[string]string
	GrantedAt, FollowUntil          *time.Time
}

func loadFixedAction(ctx context.Context, tx pgx.Tx, where string, args ...any) (fixedAction, error) {
	var a fixedAction
	var request, receipt []byte
	err := tx.QueryRow(ctx, `SELECT a.run_id::text, a.host, coalesce(a.bot_id::text, ''), a.state, r.workflow_id::text, a.account_id,
			a.request, a.command_id::text, a.receipt, a.granted_at, a.follow_until
		FROM workflow_fixed_actions a JOIN workflow_runs r ON r.id = a.run_id WHERE `+where+` FOR UPDATE OF a`, args...).
		Scan(&a.Run, &a.Host, &a.Bot, &a.State, &a.Workflow, &a.Account, &request, &a.Command, &receipt, &a.GrantedAt, &a.FollowUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNotFound
	}
	if err == nil {
		err = errors.Join(json.Unmarshal(request, &a.Request), json.Unmarshal(receipt, &a.Receipt))
	}
	return a, err
}

// queueFixedAction tells a's host to run phase.
func (e *Engine) queueFixedAction(ctx context.Context, tx pgx.Tx, a fixedAction, phase string, last bool) error {
	args := a.Request.args(a.Run, phase)
	args.Last = last
	ttl := fixedStartTTL
	if phase == hostclient.FixedFollow {
		if a.GrantedAt == nil {
			return errors.New("a fixed action is followed only once it was let act")
		}
		args.GrantedAt, ttl = *a.GrantedAt, fixedFollowTTL
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	c, err := fleet.EnqueueTx(ctx, tx, a.Host, hostclient.FixedActionKind, raw, ttl, e.Now())
	var refused *fleet.BadCommandError
	if errors.As(err, &refused) {
		return bad("%s", refused)
	}
	if err != nil {
		return err
	}
	looks := 0
	if phase == hostclient.FixedFollow {
		looks = 1
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_fixed_actions SET command_id = $2, next_look_at = NULL, looks = looks + $3 WHERE run_id = $1`, a.Run, c.ID, looks)
	return err
}

// FixedActionGrant answers a host that asks to act: Granted once for a run, ever.
type FixedActionGrant struct {
	Granted bool   `json:"granted"`
	Given   bool   `json:"given,omitempty"` // it was let act before: it may have acted
	Why     string `json:"why,omitempty"`
}

// GrantFixedAction lets host, running command for run, act on the provider. It checks what may have changed
// since the request: the switch, the run (it may be canceled), the bot, its session now and what that reaches.
func (e *Engine) GrantFixedAction(ctx context.Context, account int64, host, runID, command string) (FixedActionGrant, error) {
	if !uuidRe.MatchString(runID) || !uuidRe.MatchString(command) {
		return FixedActionGrant{}, ErrNotFound
	}
	var out FixedActionGrant
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.account_id = $2 FOR UPDATE OF r", runID, account))
		if err != nil {
			return err
		}
		a, err := loadFixedAction(ctx, tx, "a.run_id = $1 AND a.host = $2", runID, host)
		if err != nil {
			return err
		}
		if a.GrantedAt != nil {
			out = FixedActionGrant{Given: true, Why: "this run was let act before"}
			return nil
		}
		now := e.Now()
		var current bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM commands WHERE id = $1 AND host = $2 AND status IN ('sent', 'running') AND expires_at > $3)`,
			command, host, now).Scan(&current); err != nil {
			return err
		}
		no := func(format string, args ...any) error {
			out = FixedActionGrant{Why: fmt.Sprintf(format, args...)}
			return nil
		}
		switch {
		case a.State != "checking" || r.Status != Running:
			return no("the run is over (%s)", r.Status)
		case a.Command == nil || *a.Command != command || !current:
			return no("this command is not the run's any more")
		case e.FixedActionsOff:
			return no("fixed actions were turned off after this was asked for")
		}
		token, err := e.fixedActionStillAllowed(ctx, tx, a)
		var ref *Refusal
		if errors.As(err, &ref) {
			return no("%s", ref.Msg)
		}
		if errors.Is(err, ErrNotFound) {
			return no("its workflow was deleted")
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_fixed_actions SET state = 'granted', granted_at = $2, granted_token_id = $3, follow_until = $4 WHERE run_id = $1`,
			runID, now, token, now.Add(fixedFollowFor)); err != nil {
			return err
		}
		out.Granted = true
		return e.event(ctx, tx, r, "status", ptr(r.Step), nil, "Every check passed: "+a.Host+" was let act, once")
	})
	return out, err
}

// fixedActionStillAllowed checks the bot's authority as it is now, and returns the session it has.
func (e *Engine) fixedActionStillAllowed(ctx context.Context, tx pgx.Tx, a fixedAction) (string, error) {
	t, err := scanAgentToken(tx.QueryRow(ctx, `SELECT `+agentTokenColumns+` FROM agent_approval_tokens
		WHERE bot_id = nullif($1, '')::uuid AND account_id = $2 AND status = 'approved' AND revoked_at IS NULL AND claimed_at IS NOT NULL AND expires_at > $3
		ORDER BY decided_at DESC LIMIT 1 FOR SHARE`, a.Bot, a.Account, e.Now()))
	if errors.Is(err, ErrNotFound) {
		return "", forbidden("the bot's agent session has ended since it asked")
	}
	if err != nil {
		return "", err
	}
	return t.ID, fixedActionAuthority(ctx, tx, t, a.Workflow, a.Request)
}

// fixedActionCommandUpdated follows a finished command of a fixed action.
func (e *Engine) fixedActionCommandUpdated(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	var args hostclient.FixedActionArgs
	if err := json.Unmarshal(c.Args, &args); err != nil || !uuidRe.MatchString(args.RunID) {
		return nil
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	ctx, flushEnded := e.collectEndedRuns(ctx)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, c.Host); err != nil {
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", args.RunID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		a, err := loadFixedAction(ctx, tx, "a.run_id = $1 AND a.command_id = $2 AND a.state <> 'ended'", r.ID, c.ID)
		if errors.Is(err, ErrNotFound) {
			return nil // settled, or another command follows it now
		}
		if err != nil {
			return err
		}
		return e.settleFixedAction(ctx, tx, r, a, c, args, res.FixedAction)
	})
	if err == nil {
		flushEnded()
		e.reconcileDependenciesBestEffort(ctx)
		flushPushes()
	}
	return err
}

func (e *Engine) settleFixedAction(ctx context.Context, tx pgx.Tx, r run, a fixedAction, c fleet.Command, args hostclient.FixedActionArgs, found *hostclient.FixedActionResult) error {
	var res hostclient.FixedActionResult
	if found != nil {
		res = *found
	}
	if res.Summary == "" {
		res.Summary = c.Error
	}
	if a.Receipt == nil {
		a.Receipt = map[string]string{}
	}
	for k, v := range res.Receipt {
		a.Receipt[k] = v
	}
	if a.GrantedAt == nil { // it asked for nothing, or was told no: nothing was sent
		if res.Outcome != hostclient.FixedRefused {
			res.Summary = "Nothing was sent. " + res.Summary
		}
		res.Outcome = hostclient.FixedRefused
		return e.endFixedAction(ctx, tx, r, a, res)
	}
	now := e.Now()
	receipt, err := json.Marshal(a.Receipt)
	if err != nil {
		return err
	}
	if receipt, _, err = redact.JSON(receipt); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_fixed_actions SET receipt = $2, dispatched_at = CASE WHEN $3 THEN coalesce(dispatched_at, $4) ELSE dispatched_at END WHERE run_id = $1`,
		a.Run, receipt, res.Dispatched, now); err != nil {
		return err
	}
	settled := res.Outcome == hostclient.FixedSucceeded || res.Outcome == hostclient.FixedFailed || res.Outcome == hostclient.FixedUnknown
	if settled {
		return e.endFixedAction(ctx, tx, r, a, res)
	}
	// It was let act, and what came of it is not known: only look. A repeat of start found the provider
	// changed (refused), its host went away, or it is still at work.
	if args.Last {
		res.Outcome = hostclient.FixedUnknown
		return e.endFixedAction(ctx, tx, r, a, res)
	}
	if args.Phase == hostclient.FixedStart {
		if err := e.event(ctx, tx, r, "status", ptr(r.Step), nil, "Following it: "+cleanFixedSummary(res.Summary)); err != nil {
			return err
		}
	}
	if c.Status != hostclient.CommandSucceeded { // not at once: a host that cannot look would be asked without end
		_, err := tx.Exec(ctx, `UPDATE workflow_fixed_actions SET command_id = NULL, next_look_at = $2 WHERE run_id = $1`, a.Run, now.Add(fixedLookAgain))
		return err
	}
	return e.queueFixedAction(ctx, tx, a, hostclient.FixedFollow, a.pastFollow(now))
}

func (a fixedAction) pastFollow(now time.Time) bool {
	return a.FollowUntil == nil || !now.Before(*a.FollowUntil)
}

func cleanFixedSummary(s string) string {
	s = strings.TrimSpace(redact.All(strings.ReplaceAll(s, "\x00", "")))
	return truncate(s, 4000)
}

// endFixedAction ends a and its run: as succeeded when it did what was
// asked. The run's bot is woken by its end, as by any run's (bot_run_wakes).
func (e *Engine) endFixedAction(ctx context.Context, tx pgx.Tx, r run, a fixedAction, res hostclient.FixedActionResult) error {
	summary := cleanFixedSummary(res.Summary)
	if res.Outcome == hostclient.FixedUnknown {
		summary = "Unknown: look at the provider before anything else is done. " + summary
	}
	now := e.Now()
	if _, err := tx.Exec(ctx, `UPDATE workflow_fixed_actions SET state = 'ended', outcome = $2, summary = $3, ended_at = $4, holds = granted_at IS NOT NULL, next_look_at = NULL WHERE run_id = $1`,
		a.Run, res.Outcome, summary, now); err != nil {
		return err
	}
	switch r.Status { // no cancel comes here (cancelFixedAction): only a run ended from outside, whose record still says how
	case Succeeded, Failed, Canceled:
		return e.event(ctx, tx, r, "status", ptr(r.Step), nil, "What came of it: "+summary)
	}
	status, kind, failure := Failed, "fail", summary
	if res.Outcome == hostclient.FixedSucceeded {
		status, kind, failure = Succeeded, "done", ""
	}
	if err := e.event(ctx, tx, r, kind, ptr(r.Step), nil, summary); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, error = $3, updated_at = $4, finished_at = $4 WHERE id = $1`, r.ID, status, failure, now); err != nil {
		return err
	}
	noteEndedRun(ctx, r, status)
	return nil
}

// cancelFixedAction ends locked run r's fixed action with it, when r is one that has sent nothing: no host is
// let act on it any more, and its request is free. One that was let act is refused. A cancel would not stop what the
// provider does, and would give up the run's claim and its bot's word of the outcome while that goes on.
func (e *Engine) cancelFixedAction(ctx context.Context, tx pgx.Tx, r run) error {
	if r.FixedAction == "" {
		return nil
	}
	a, err := loadFixedAction(ctx, tx, "a.run_id = $1", r.ID)
	if err != nil {
		return err
	}
	if a.GrantedAt != nil {
		return conflict("run %s was let act already, and canceling it would not stop that: it only follows what came of it, ends by itself and then wakes its bot", r.ID)
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_fixed_actions SET state = 'ended', outcome = 'refused', summary = 'Nothing was sent. The run was canceled.', ended_at = $2, holds = false, next_look_at = NULL
		WHERE run_id = $1 AND state <> 'ended'`, r.ID, e.Now())
	return err
}

// ReconcileFixedActions settles fixed actions whose command ended unheard (the server restarted, or the
// host went away), and makes the looks that are due. It goes on when the shortcut is off.
func (e *Engine) ReconcileFixedActions(ctx context.Context) error {
	now := e.Now()
	rows, err := e.p.Query(ctx, `SELECT a.run_id::text, coalesce(a.command_id::text, ''), c.id IS NULL FROM workflow_fixed_actions a LEFT JOIN commands c ON c.id = a.command_id
		WHERE a.state <> 'ended' AND (a.command_id IS NULL AND a.next_look_at <= $1
			OR a.command_id IS NOT NULL AND (c.id IS NULL OR c.status IN ('succeeded', 'failed', 'expired') OR c.expires_at <= $1))
		ORDER BY a.requested_at LIMIT 100`, now)
	if err != nil {
		return err
	}
	type due struct {
		Run, Command string
		Gone         bool
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[due])
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range list {
		if err := e.reconcileFixedAction(ctx, d.Run, d.Command, d.Gone); err != nil {
			errs = append(errs, fmt.Errorf("fixed action %s: %w", d.Run, err))
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) reconcileFixedAction(ctx context.Context, runID, command string, gone bool) error {
	switch {
	case command == "":
		return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			a, err := loadFixedAction(ctx, tx, "a.run_id = $1 AND a.state = 'granted' AND a.command_id IS NULL AND a.next_look_at <= $2", runID, e.Now())
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			return e.queueFixedAction(ctx, tx, a, hostclient.FixedFollow, a.pastFollow(e.Now()))
		})
	case gone: // its host was removed, with its commands
		args, err := json.Marshal(hostclient.FixedActionArgs{RunID: runID, Last: true})
		if err != nil {
			return err
		}
		return e.fixedActionCommandUpdated(ctx, fleet.Command{ID: command, Args: args, Status: hostclient.CommandExpired, Error: "Its host was removed."}, hostclient.CommandResult{})
	}
	if err := e.reg.ExpireCommands(ctx, []string{command}, e.Now()); err != nil {
		return err
	}
	return e.CommandUpdated(ctx, command)
}

// notFixed refuses what only a run with an orchestrator can take.
func (r run) notFixed() error {
	if r.FixedAction == "" {
		return nil
	}
	return conflict("run %s is a fixed action (%s): no agent works on it, so it takes no moves, messages or retries. Cancel it, or launch an ordinary run", r.ID, r.FixedAction)
}
