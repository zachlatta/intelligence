package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// Live reads for the check before a bot asks the owner (README, Bots: Check before asking). Each says whether the
// owner is needed for one thing, as of now, by the rules that decide it. They read, and grant nothing.

// Outcomes of a live read (bot_ask_checks.outcome).
const (
	LiveAsk        = "ask"        // the owner is needed for it
	LiveDone       = "done"       // it is so already, or a grant covers it
	LivePending    = "pending"    // the owner is asked already
	LiveRefused    = "refused"    // they said no, and nothing since
	LiveBot        = "bot"        // a bot decides it
	LiveOver       = "over"       // it ended without them
	LiveUnreadable = "unreadable" // it could not be read, or not told apart
)

type LiveState struct {
	Outcome, State, Revision, Scope, Source string
}

// lacks lists what a grant of want lacks in t, a live token. The rules are those that its use is held to.
func (t AgentToken) lacks(want agentTokenShape, run AgentToken) []string {
	var missing []string
	var actions []string
	for _, a := range want.actions {
		if !t.HasAction(a) {
			actions = append(actions, a)
		}
	}
	if len(actions) > 0 {
		missing = append(missing, "actions "+strings.Join(actions, ", "))
	}
	switch want.scope {
	case AgentTokenScopeAll:
		if t.Scope != AgentTokenScopeAll {
			missing = append(missing, "scope all")
		}
	case AgentTokenScopeWorkflow, AgentTokenScopeWorkflows:
		wanted := want.workflows
		if want.scope == AgentTokenScopeWorkflow {
			wanted = []string{want.value}
		}
		for _, id := range wanted {
			if !agentTokenScopeMatches(t, "", id, "", "") {
				missing = append(missing, "workflow "+id)
			}
		}
	case AgentTokenScopeRepo:
		if !agentTokenScopeMatches(t, "", "", want.value, "") {
			missing = append(missing, "repository "+want.value)
		}
	case AgentTokenScopeRun:
		if !agentTokenScopeMatches(t, want.value, run.ScopeValue, run.RequestedScopeValue, "") {
			missing = append(missing, "run "+want.value)
		}
	}
	if slices.Contains(want.actions, AgentTokenLaunch) && len(t.LaunchRepos) > 0 {
		if len(want.launchRepos) == 0 {
			missing = append(missing, "launches in a repository other than "+strings.Join(t.LaunchRepos, ", "))
		}
		for _, r := range want.launchRepos {
			if !slices.Contains(t.LaunchRepos, r) {
				missing = append(missing, "launches in "+r)
			}
		}
	}
	return missing
}

// reopened is what a check says of what the owner said no to in earlier, at at, once they wrote again: whether their
// words bear on it is the bot's to read, and never guessed here.
func reopened(earlier string, at time.Time) string {
	return ". The owner turned this down before, in " + earlier + " at " + at.UTC().Format(time.RFC3339) +
		", and has written since: ask only if their new words bear on it, and name that refusal when you do"
}

// denied is the newest request of list, a bot's from newest to oldest, in which the owner denied what want asks for;
// nil when they granted it after that.
func denied(list []AgentToken, want agentTokenShape, run AgentToken) *AgentToken {
	for i := range list {
		t := &list[i]
		if t.Status == "approved" && len(t.lacks(want, run)) == 0 {
			return nil
		}
		asked := AgentToken{Scope: t.RequestedScope, ScopeValue: t.RequestedScopeValue, Actions: t.RequestedActions, WorkflowIDs: t.RequestedWorkflowIDs, LaunchRepos: t.RequestedLaunchRepos}
		if t.Status == "denied" && strings.HasPrefix(t.DecidedBy, "account:") && t.DecidedAt != nil && len(asked.lacks(want, run)) == 0 {
			return t
		}
	}
	return nil
}

// ownerSpokeSinceTx reports whether the owner wrote to bot, or in a topic, after at.
func ownerSpokeSinceTx(ctx context.Context, tx pgx.Tx, account int64, bot string, at time.Time) (bool, error) {
	var spoke bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_messages WHERE bot_id = $2::uuid AND role = 'user' AND origin_class = 'owner' AND copy_of_message_id IS NULL AND created_at > $3)
		OR EXISTS (SELECT 1 FROM comms_messages WHERE account_id = $1 AND sender_type = 'owner' AND created_at > $3)`, account, bot, at).Scan(&spoke)
	return spoke, err
}

// ReadBotAccess is where bot's agent session stands beside what req asks for: the live one's actions, scope,
// repositories and end, a request that waits, and one that the owner denied. A renewal is something new once less than
// half of the time asked for is left.
func ReadBotAccess(ctx context.Context, tx pgx.Tx, account int64, bot string, req AgentTokenRequest, now time.Time) (LiveState, error) {
	out := LiveState{Outcome: LiveAsk, Source: "agent_approval_tokens"}
	ttl, _, err := checkAgentTokenAsk(req, now)
	if err != nil {
		return out, err
	}
	want, err := normalizeAgentTokenShape(ctx, tx, account, req.Scope, req.ScopeValue, req.Workflows, req.Actions, req.LaunchRepos)
	if err != nil {
		return out, err
	}
	out.Scope = strings.Join(want.actions, ", ") + " on " + strings.TrimSpace(want.scope+" "+want.value+strings.Join(want.workflows, ", "))
	if len(want.launchRepos) > 0 {
		out.Scope += ", launches in " + strings.Join(want.launchRepos, ", ")
	}
	var run AgentToken // of a run: its workflow and repository
	if want.scope == AgentTokenScopeRun {
		if err := tx.QueryRow(ctx, `SELECT workflow_id::text, coalesce(nullif(repo_url, ''), repo, '') FROM workflow_runs WHERE id = $1 AND account_id = $2`, want.value, account).
			Scan(&run.ScopeValue, &run.RequestedScopeValue); err != nil {
			return out, err
		}
	}
	rows, err := tx.Query(ctx, `SELECT `+agentTokenColumns+` FROM agent_approval_tokens WHERE bot_id = $1 AND account_id = $2 ORDER BY created_at DESC, id DESC LIMIT 20`, bot, account)
	if err != nil {
		return out, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (AgentToken, error) { return scanAgentToken(r) })
	if err != nil {
		return out, err
	}
	var revision []string
	var live, waits *AgentToken
	for i := range list {
		t := &list[i]
		switch AgentTokenEffectiveStatus(*t, now) {
		case "active":
			live = t
			revision = append(revision, "active "+t.ID)
		case "pending":
			waits = t
			revision = append(revision, "pending "+t.ID)
		}
	}
	if len(list) > 0 {
		revision = append(revision, "newest "+list[0].ID+" "+AgentTokenEffectiveStatus(list[0], now))
	}
	out.Revision = strings.Join(revision, ", ")
	if live != nil {
		missing := live.lacks(want, run)
		if left := live.ExpiresAt.Sub(now); left < time.Duration(ttl)*time.Second/2 {
			missing = append(missing, "time (it ends at "+live.ExpiresAt.UTC().Format(time.RFC3339)+")")
		}
		if len(missing) == 0 {
			out.Outcome = LiveDone
			out.State = "session " + live.ID + " is live until " + live.ExpiresAt.UTC().Format(time.RFC3339) + " and allows all of it: go on with it"
			return out, nil
		}
		out.State = "session " + live.ID + " is live and lacks only: " + strings.Join(missing, "; ") + ". A new session takes its place, so ask for what it has and this, and say that only this is new"
	}
	if waits != nil {
		out.Outcome = LivePending
		out.State = "request " + waits.ID + " waits for the owner: its decision comes to you by itself"
		return out, nil
	}
	switch {
	case live != nil:
	case len(list) == 0:
		out.State = "this bot never had a session"
	default:
		out.State = "no live session: the newest, " + list[0].ID + ", is " + AgentTokenEffectiveStatus(list[0], now)
	}
	if no := denied(list, want, run); no != nil {
		spoke, err := ownerSpokeSinceTx(ctx, tx, account, bot, *no.DecidedAt)
		if err != nil {
			return out, err
		}
		if !spoke {
			out.Outcome = LiveRefused
			out.State = "the owner denied this in request " + no.ID + " and has said nothing to you since: respect it, and go on without"
			return out, nil
		}
		out.State += reopened("request "+no.ID, *no.DecidedAt)
	}
	return out, nil
}

// grantCoversRunTx is the live session of bot that lets it launch workflow in repo itself, or "". It is only this
// check's: what a grant covers when a proposal is filed or approved is the proposal's own to decide.
func grantCoversRunTx(ctx context.Context, tx pgx.Tx, account int64, bot, workflow, repo string, now time.Time) (string, error) {
	if bot == "" {
		return "", nil
	}
	t, err := scanAgentToken(tx.QueryRow(ctx, liveBotSessionSQL, bot, account, now))
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !t.HasAction(AgentTokenLaunch) || t.Scope != AgentTokenScopeWorkflow && t.Scope != AgentTokenScopeWorkflows || !agentTokenScopeMatches(t, "", workflow, "", "") {
		return "", nil
	}
	if len(t.LaunchRepos) > 0 {
		have, err := canonicalAgentTokenRepo(repo)
		if err != nil || !slices.Contains(t.LaunchRepos, have) {
			return "", nil // not known to be one of them: the owner's
		}
	}
	return t.ID, nil
}

// launchIt says how a bot whose session covers a run starts it, after the runs it waits for, if any.
func launchIt(session string, deps []resolvedDep) string {
	how := "intelligence bot runs launch"
	for _, d := range deps {
		how += " --after " + d.ID
	}
	if len(deps) > 0 && deps[0].Condition != DependencyOnSuccess {
		how += " --after-condition " + deps[0].Condition
	}
	return "your live session " + session + " covers this run: launch it yourself (`" + how + "`), without asking"
}

// proposalDepsTx is what proposal id waits for, as dependsNow has it.
func proposalDepsTx(ctx context.Context, tx pgx.Tx, id string) ([]resolvedDep, error) {
	rows, err := tx.Query(ctx, `SELECT CASE WHEN depends_on_run_id IS NULL THEN 'proposal' ELSE 'run' END, coalesce(depends_on_run_id, depends_on_proposal_id)::text, condition
		FROM workflow_proposal_dependencies WHERE proposal_id = $1 AND coalesce(depends_on_run_id, depends_on_proposal_id) IS NOT NULL ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	deps, err := pgx.CollectRows(rows, pgx.RowToStructByPos[resolvedDep])
	if err != nil {
		return nil, err
	}
	return dependsNow(ctx, tx, deps)
}

// dependsNow is deps in one order, each once, with the run in place of a proposal that has started one.
func dependsNow(ctx context.Context, tx pgx.Tx, deps []resolvedDep) ([]resolvedDep, error) {
	var out []resolvedDep
	for _, d := range deps {
		if d.Kind == "proposal" {
			var run string
			if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT started_run_id::text FROM workflow_proposals WHERE id = $1), '')`, d.ID).Scan(&run); err != nil {
				return nil, err
			}
			if run != "" {
				d.Kind, d.ID = "run", run
			}
		}
		if d.ID = strings.ToLower(d.ID); !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b resolvedDep) int { return strings.Compare(a.Kind+a.ID+a.Condition, b.Kind+b.ID+b.Condition) })
	return out, nil
}

// launchable reports whether a launch can wait for deps: it waits for runs of one condition, and for no proposal.
func launchable(deps []resolvedDep) bool {
	return !slices.ContainsFunc(deps, func(d resolvedDep) bool { return d.Kind != "run" || d.Condition != deps[0].Condition })
}

// ReadProposal is where proposal id stands, at its revision, for bot, which would ask the owner about it.
func ReadProposal(ctx context.Context, tx pgx.Tx, account int64, bot, id string, now time.Time) (LiveState, error) {
	out := LiveState{Outcome: LiveAsk, Source: "workflow_proposal_status, workflow_proposal_routes, workflow_proposal_bot_waits, workflow_proposal_dependencies, agent_approval_tokens"}
	var status, op, wf, repo, need string
	var rev int
	var byBot, special bool
	err := tx.QueryRow(ctx, `SELECT p.effective_status, p.revision, p.operation, coalesce(p.workflow_id::text, ''), coalesce(p.repo, ''),
			coalesce((SELECT r.owner_need FROM workflow_proposal_routes r WHERE r.proposal_id = p.id ORDER BY r.revision DESC LIMIT 1), ''),
			EXISTS (SELECT 1 FROM workflow_proposal_bot_waits w WHERE w.proposal_id = p.id),
			coalesce(p.host, '') <> '' OR coalesce(jsonb_array_length(CASE jsonb_typeof(p.secret_slots) WHEN 'array' THEN p.secret_slots END), 0) > 0
		FROM workflow_proposal_status p WHERE p.id = $1 AND p.account_id = $2`, id, account).Scan(&status, &rev, &op, &wf, &repo, &need, &byBot, &special)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	out.Revision, out.Scope = fmt.Sprintf("%d %s", rev, status), strings.TrimSpace(op+" "+wf+" "+repo)
	out.State = fmt.Sprintf("the proposal is %s, at revision %d", status, rev)
	switch status {
	case "pending":
	case "applied", "undone":
		out.Outcome = LiveDone
		return out, nil
	case "rejected":
		out.Outcome = LiveRefused
		return out, nil
	default:
		out.Outcome = LiveOver
		return out, nil
	}
	if byBot {
		out.Outcome = LiveBot
		out.State += ": a bot decides it, not the owner"
		return out, nil
	}
	var deps []resolvedDep
	if op == "run" && need == "" && !special {
		if deps, err = proposalDepsTx(ctx, tx, id); err != nil {
			return out, err
		}
	}
	if op == "run" && need == "" && !special && launchable(deps) {
		session, err := grantCoversRunTx(ctx, tx, account, bot, wf, repo, now)
		if err != nil {
			return out, err
		}
		if session != "" {
			out.Outcome = LiveDone
			out.State += ". But " + launchIt(session, deps) + ", and withdraw the proposal"
			return out, nil
		}
	}
	out.State += ": it waits for the owner on its own card (`--request " + id + "`)"
	return out, nil
}

// ReadPermission is where request id for an agent approval token stands, with what was granted of it.
func ReadPermission(ctx context.Context, tx pgx.Tx, account int64, id string, now time.Time) (LiveState, error) {
	out := LiveState{Outcome: LiveAsk, Source: "agent_approval_tokens"}
	t, err := scanAgentToken(tx.QueryRow(ctx, `SELECT `+agentTokenColumns+` FROM agent_approval_tokens WHERE id = $1 AND account_id = $2`, id, account))
	if err != nil {
		return out, err
	}
	status := AgentTokenEffectiveStatus(t, now)
	out.Revision, out.Scope = status, strings.Join(t.RequestedActions, ", ")+" on "+AgentTokenScopeLabel(t.RequestedScope, t.RequestedScopeValue)
	out.State = "the request is " + status
	switch status {
	case "pending":
		out.State += ": it waits for the owner on its own card (`--request " + id + "`)"
	case "approved", "active":
		out.Outcome = LiveDone
		out.State = "the owner approved it"
		if t.DecidedAt != nil {
			out.State += " at " + t.DecidedAt.UTC().Format(time.RFC3339)
		}
		var less []string
		for _, a := range t.RequestedActions {
			if !t.HasAction(a) {
				less = append(less, a)
			}
		}
		if len(less) > 0 {
			out.State += ", without " + strings.Join(less, ", ")
		}
		if t.Scope != t.RequestedScope || t.ScopeValue != t.RequestedScopeValue || !slices.Equal(t.WorkflowIDs, t.RequestedWorkflowIDs) || !slices.Equal(t.LaunchRepos, t.RequestedLaunchRepos) {
			out.State += ", for " + AgentTokenScopeLabel(t.Scope, t.ScopeValue) + " and not as asked"
		}
	case "denied":
		out.Outcome = LiveOver
		if strings.HasPrefix(t.DecidedBy, "account:") {
			out.Outcome = LiveRefused
		}
	default: // expired, revoked or never decided: what is still needed is a new request
		out.Outcome = LiveOver
		out.State += ": if you still need it, ask for a new one"
	}
	return out, nil
}

// ReadRunAsk is what run id waits for, at its newest ask, and who may act on it. An answer in a chat is none.
func ReadRunAsk(ctx context.Context, tx pgx.Tx, account int64, id string, now time.Time) (LiveState, error) {
	out := LiveState{Outcome: LiveAsk, Source: "workflow_runs, workflow_run_events, workflow_run_waits"}
	var status, ended string
	var ask int64
	var step int
	var signoff, escalated bool
	err := tx.QueryRow(ctx, `SELECT r.status, r.step, a.id, coalesce((SELECT e.kind FROM workflow_run_events e WHERE e.run_id = r.id AND e.id > a.id AND e.kind IN ('signoff_approved', 'denied', 'reply') ORDER BY e.id DESC LIMIT 1), ''),
			r.status = 'parked_signoff' OR coalesce((v.definition->'steps'->r.step)->>'kind', '') = 'signoff' OR coalesce(((v.definition->'steps'->r.step)->>'requireHumanSignoff')::boolean, false),
			r.escalated_to_owner
		FROM workflow_runs r LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
		CROSS JOIN LATERAL (SELECT coalesce(max(e.id), 0) AS id FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask') a
		WHERE r.id = $1 AND r.account_id = $2`, id, account).Scan(&status, &step, &ask, &ended, &signoff, &escalated)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	what := "question"
	if signoff {
		what = "sign-off"
	}
	out.Revision, out.Scope = fmt.Sprintf("ask %d %s %s", ask, status, ended), fmt.Sprintf("%s at step %d", what, step+1)
	switch {
	case ended == "denied":
		out.Outcome, out.State = LiveRefused, "its "+what+" was denied"
		return out, nil
	case ended != "":
		out.Outcome, out.State = LiveDone, "its "+what+" was "+map[string]string{"signoff_approved": "approved", "reply": "answered"}[ended]
		return out, nil
	case status != string(Waiting) && status != string(ParkedSignoff):
		out.Outcome, out.State = LiveOver, "the run is "+status+", and waits for no one"
		return out, nil
	}
	who, err := EvaluateRunWaitTarget(ctx, tx, id, now)
	if errors.Is(err, pgx.ErrNoRows) { // a run that no rule places waits for its owner
		who, err = RunWaitTarget{NeedsOwner: true}, nil
	}
	if err != nil {
		return out, err
	}
	switch {
	case who.HeldFor != "" && !who.NeedsOwner:
		out.Outcome, out.State = LiveDone, "its sign-off was approved, and waits for run "+who.HeldFor
	case !who.NeedsOwner:
		out.Outcome = LiveBot
		out.State = "its " + what + " waits for " + who.WaitingOn + ", not the owner: answer it, or hand it over with `intelligence bot runs escalate`"
	case signoff:
		out.State = "its sign-off waits for the owner, who alone gives it, on its own card (`--request " + id + "`): a yes in a chat is none"
	default:
		out.State = "its question waits for the owner on its own page, /workflow-runs/" + id + ": link that page. A yes in a chat does not answer it"
	}
	if escalated && who.NeedsOwner {
		out.State += ". It was handed to them already"
	}
	out.Revision += " owner:" + strconv.FormatBool(who.NeedsOwner)
	return out, nil
}

// ReadQueueMode is the merge queue mode of repo that its owner chose, beside mode. Whether the queue is stopped, or its
// last release failed, is another matter, and said apart.
func ReadQueueMode(ctx context.Context, tx pgx.Tx, account int64, repo, mode string) (LiveState, error) {
	out := LiveState{Outcome: LiveAsk, Source: "repo_queue_settings", Scope: repo + " to " + mode}
	if !slices.Contains([]string{runner.QueueOff, runner.QueueShadow, runner.QueueLand}, mode) {
		return out, bad("a queue's mode is off, shadow or land, not %q", mode)
	}
	canonical, err := canonicalAgentTokenRepo(repo)
	if err != nil {
		return out, err
	}
	var has, file, by, why string
	var at time.Time
	var stopped bool
	err = tx.QueryRow(ctx, `SELECT mode, file_mode, updated_by, updated_at, stopped, stopped_reason FROM repo_queue_settings WHERE account_id = $1 AND repo = $2`, account, canonical).
		Scan(&has, &file, &by, &at, &stopped, &why)
	if errors.Is(err, pgx.ErrNoRows) {
		out.Outcome, out.State = LiveUnreadable, "no merge queue of "+canonical+" is on record: name the repository as host/owner/name"
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Revision = has + " " + file
	out.State = fmt.Sprintf("the queue of %s is set to %s (its file: %s), last changed %s", canonical, has, file, at.UTC().Format(time.RFC3339))
	if by != "" {
		out.State += " by " + by
	}
	if stopped {
		out.State += ". Apart from that it is stopped now: " + clipReason(why)
	}
	if has == mode {
		out.Outcome = LiveDone
	}
	return out, nil
}

func clipReason(s string) string {
	if r := []rune(strings.Join(strings.Fields(s), " ")); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return strings.Join(strings.Fields(s), " ")
}
