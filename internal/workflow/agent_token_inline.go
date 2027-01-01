package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// Inline review of an agent approval token request (README, Agent approval tokens): the owner
// decides a request in the MCP App card's framed panel, like the other mutations' inline panels,
// without the account password (the web layer checks the presigned link and that the decision is
// the panel's native form post). An inline decision is stricter than the /agent-tokens page's: it decides only the version of the
// request the panel showed, it may keep or narrow what was asked but never widen it, and it
// refuses a request with any permission this code does not know (fail closed), so a permission
// added later is never approved by a panel that cannot show it.

// Where a decision was made (agent_approval_tokens.decided_via).
const (
	AgentTokenDecidedInBrowser = "browser"
	AgentTokenDecidedInMCPCard = "mcp_card"
)

// ErrAgentTokenChanged is an inline decision on a version of the request that is no longer its
// present one: it was decided elsewhere, or changed, since the panel showed it.
var ErrAgentTokenChanged error = audit.Words("this agent token request changed since it was shown; review it again")

// ErrAgentTokenTooWide is an inline approval wider than what was asked: in scope, actions or lifetime.
var ErrAgentTokenTooWide error = audit.Words("inline review can only keep or narrow what was asked")

// ErrAgentTokenNarrowing is an inline approval whose narrowing contradicts itself, so granting either
// reading of it could grant more than the owner chose.
var ErrAgentTokenNarrowing error = audit.Words("the narrowing chosen contradicts itself")

// ErrAgentTokenUnfamiliar is an inline approval of a request holding a permission this code does
// not know, which the panel cannot show.
var ErrAgentTokenUnfamiliar error = audit.Words("this request has permissions the inline review cannot show")

// agentTokenKnownColumns is every column of agent_approval_tokens the inline review knows how to
// show. A column that is not here (a permission added later) blocks approval.
// TestAgentTokenKnownColumnsMatchTheSchema keeps this list
// equal to the table's, so whoever adds a column decides how the review shows it.
var agentTokenKnownColumns = map[string]bool{
	"id": true, "account_id": true, "status": true, "requested_host": true, "requested_agent_id": true,
	"reason": true, "requested_scope": true, "requested_scope_value": true, "requested_actions": true,
	"requested_ttl_seconds": true, "claim_hash": true, "created_at": true, "request_expires_at": true,
	"scope": true, "scope_value": true, "actions": true, "ttl_seconds": true, "decided_at": true,
	"decided_by": true, "asker_told_at": true, "advisor_woken_at": true, "advisor_wake_attempts": true, "requested_bot_turn_id": true, "decision_note": true, "expires_at": true, "claimed_at": true, "token_hash": true,
	"token_prefix": true, "revoked_at": true, "revoked_by": true, "revoke_reason": true,
	"last_used_at": true, "use_count": true, "decided_via": true,
	// a workflows scope's selection and launch's repositories (agent_token_grants.go)
	"requested_workflow_ids": true, "workflow_ids": true, "requested_launch_repos": true, "launch_repos": true,
	// a bot agent session's bot, shown as the requesting agent (bot:<slug>; bot_agent_sessions.go)
	"bot_id": true,
}

// AgentTokenKnownColumns lists agentTokenKnownColumns, sorted (for the schema test).
func AgentTokenKnownColumns() []string {
	out := make([]string, 0, len(agentTokenKnownColumns))
	for c := range agentTokenKnownColumns {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// unfamiliarAgentTokenColumns returns the sorted names of all unknown columns.
func unfamiliarAgentTokenColumns(row map[string]any) []string {
	var out []string
	for k := range row {
		if !agentTokenKnownColumns[k] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// unfamiliarAgentTokenValues is what in t's request or grant this code does not know: a scope or
// an action outside the known ones.
func unfamiliarAgentTokenValues(t AgentToken) []string {
	known := func(s string) bool {
		return s == AgentTokenScopeAll || s == AgentTokenScopeRepo || s == AgentTokenScopeWorkflow || s == AgentTokenScopeWorkflows || s == AgentTokenScopeRun || IsSettingsScope(s)
	}
	var out []string
	if !known(t.RequestedScope) {
		out = append(out, "scope "+t.RequestedScope)
	}
	if t.Scope != "" && !known(t.Scope) {
		out = append(out, "scope "+t.Scope)
	}
	for _, a := range append(slices.Clone(t.RequestedActions), t.Actions...) {
		if !slices.Contains(AgentTokenActions, a) && !slices.Contains(out, "action "+a) {
			out = append(out, "action "+a)
		}
	}
	return out
}

// AgentTokenUnfamiliar is what about request id (account's) the inline review cannot show
// faithfully: unknown columns, or an unknown scope or action. Empty when it can.
func (e *Engine) AgentTokenUnfamiliar(ctx context.Context, account int64, id string) ([]string, error) {
	var out []string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		t, err := e.lockAgentTokenShare(ctx, tx, account, id)
		if err != nil {
			return err
		}
		out, err = agentTokenUnfamiliarTx(ctx, tx, t)
		return err
	})
	return out, err
}

func agentTokenUnfamiliarTx(ctx context.Context, tx pgx.Tx, t AgentToken) ([]string, error) {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT to_jsonb(t) FROM agent_approval_tokens t WHERE t.id = $1`, t.ID).Scan(&raw); err != nil {
		return nil, err
	}
	var row map[string]any
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, err
	}
	return append(unfamiliarAgentTokenColumns(row), unfamiliarAgentTokenValues(t)...), nil
}

func (e *Engine) lockAgentTokenShare(ctx context.Context, tx pgx.Tx, account int64, id string) (AgentToken, error) {
	if !uuidRe.MatchString(id) {
		return AgentToken{}, ErrNotFound
	}
	return scanAgentToken(tx.QueryRow(ctx, `SELECT `+agentTokenColumns+` FROM agent_approval_tokens
		WHERE id = $1 AND account_id = $2 FOR SHARE`, id, account))
}

// AgentTokenByID reads without locking, for showing; decisions lock the row again.
func (e *Engine) AgentTokenByID(ctx context.Context, account int64, id string) (AgentToken, error) {
	if !uuidRe.MatchString(id) {
		return AgentToken{}, ErrNotFound
	}
	return scanAgentToken(e.p.QueryRow(ctx, `SELECT `+agentTokenColumns+` FROM agent_approval_tokens
		WHERE id = $1 AND account_id = $2`, id, account))
}

// AgentTokenVersion fingerprints what the owner reads of a request and its state, so an inline
// decision applies only to the request as it was shown.
func AgentTokenVersion(t AgentToken) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%q|%q|%q|%q|%q|%q|%q|%q|%d|%d|%q|%q", t.ID, t.Status, t.RequestedHost, t.RequestedAgentID, t.Reason,
		t.RequestedScope, t.RequestedScopeValue, t.RequestedActions, t.RequestedTTLSeconds,
		t.RequestExpiresAt.UnixMicro(), t.RequestedWorkflowIDs, t.RequestedLaunchRepos)
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// agentTokenScopeWithin reports whether granting scope (value, or the selection workflows) stays
// within the scope asked for (reqScope, reqValue or reqWorkflows): the same, or narrower. A run
// scope is narrower than a workflow scope (or selection) only for a run of that workflow
// (runWorkflow), and than a repo scope only for a run that works in that repository (runRepo,
// canonical, "" when it has selected none). A selection is narrowed by keeping a subset of it, or
// one of its workflows as a workflow scope.
func agentTokenScopeWithin(reqScope, reqValue string, reqWorkflows []string, scope, value string, workflows []string, runWorkflow, runRepo string) bool {
	inSelection := func(ids []string) bool {
		if len(ids) == 0 {
			return false
		}
		for _, id := range ids {
			if !slices.Contains(reqWorkflows, strings.ToLower(id)) {
				return false
			}
		}
		return true
	}
	switch reqScope {
	case AgentTokenScopeAll:
		return scope == AgentTokenScopeAll || scope == AgentTokenScopeRepo || scope == AgentTokenScopeWorkflow || scope == AgentTokenScopeWorkflows || scope == AgentTokenScopeRun || IsSettingsScope(scope)
	case AgentTokenScopeWorkflows:
		switch scope {
		case AgentTokenScopeWorkflows:
			return inSelection(workflows)
		case AgentTokenScopeWorkflow:
			return inSelection([]string{value})
		case AgentTokenScopeRun:
			return runWorkflow != "" && inSelection([]string{runWorkflow})
		}
	case AgentTokenScopeRepo:
		want, err := canonicalAgentTokenRepo(reqValue)
		if err != nil {
			return false
		}
		switch scope {
		case AgentTokenScopeRepo:
			have, err := canonicalAgentTokenRepo(value)
			return err == nil && have == want
		case AgentTokenScopeRun:
			return runRepo != "" && runRepo == want
		}
	case AgentTokenScopeWorkflow:
		switch scope {
		case AgentTokenScopeWorkflow:
			return strings.EqualFold(value, reqValue)
		case AgentTokenScopeWorkflows:
			return len(workflows) == 1 && strings.EqualFold(workflows[0], reqValue)
		case AgentTokenScopeRun:
			return runWorkflow != "" && strings.EqualFold(runWorkflow, reqValue)
		}
	case AgentTokenScopeBot, AgentTokenScopeModelGroup, AgentTokenScopeProvider:
		return scope == reqScope && strings.EqualFold(value, reqValue)
	case AgentTokenScopeRun:
		return scope == AgentTokenScopeRun && strings.EqualFold(value, reqValue)
	}
	return false
}

// agentTokenActionsWithin reports whether grant is a non-empty subset of the actions asked for.
func agentTokenActionsWithin(asked, grant []string) bool {
	if len(grant) == 0 {
		return false
	}
	for _, a := range grant {
		if !slices.Contains(asked, a) {
			return false
		}
	}
	return true
}

// AgentTokenInlineDecision is the owner's decision in the inline panel. Version is the request's
// AgentTokenVersion the panel showed. Scope, ScopeValue, Workflows, TTL and LaunchRepos left
// empty (nil) keep what was asked; set, they may only narrow it. Actions left empty keeps only the
// run decisions asked for (launch and create are granted only when Actions names them), unless
// ActionsChosen says the owner chose them, when empty is refused. Workflows applies to a
// selection only.
type AgentTokenInlineDecision struct {
	Version       string
	Scope         string
	ScopeValue    string
	Workflows     []string
	Actions       []string
	ActionsChosen bool
	LaunchRepos   *[]string
	TTL           string
	Note          string
	Via           string // AgentTokenDecidedInMCPCard when empty
}

// agentTokenStrayTarget reports whether d names a target that its kind of scope would not use: none
// chosen ("as asked"), every run, or the selection.
func agentTokenStrayTarget(d AgentTokenInlineDecision) bool {
	scope := strings.ToLower(strings.TrimSpace(d.Scope))
	return strings.TrimSpace(d.ScopeValue) != "" && (scope == "" || scope == AgentTokenScopeAll || scope == AgentTokenScopeWorkflows)
}

// agentTokenUncheckedWorkflow reports whether d narrows a selection (asked) to one workflow, or to a
// run of it (workflow either way), that the list d was sent with leaves out. Workflows is nil when no
// list was shown.
func agentTokenUncheckedWorkflow(asked string, d AgentTokenInlineDecision, workflow string) bool {
	return asked == AgentTokenScopeWorkflows && d.Workflows != nil && workflow != "" &&
		!slices.ContainsFunc(d.Workflows, func(id string) bool { return strings.EqualFold(strings.TrimSpace(id), workflow) })
}

// agentTokenLaunchReposWithin reports whether granting launch repositories grant keeps or narrows
// asked: with asked empty (launches anywhere a workflow's project allows), any restriction
// narrows; otherwise grant must be a non-empty subset of asked.
func agentTokenLaunchReposWithin(asked, grant []string) bool {
	if len(asked) == 0 {
		return true
	}
	if len(grant) == 0 {
		return false
	}
	for _, r := range grant {
		if !slices.Contains(asked, r) {
			return false
		}
	}
	return true
}

// DecideAgentTokenInline approves or denies (action) account's pending request id from the inline
// panel, by (the account, whose presigned link the caller has checked). It refuses a request that is
// not the version shown (ErrAgentTokenChanged), not pending, holding a permission this code does
// not know, a grant wider than what was asked, or one whose narrowing contradicts itself
// (ErrAgentTokenNarrowing).
func (e *Engine) DecideAgentTokenInline(ctx context.Context, account int64, id, by, action string, d AgentTokenInlineDecision) (AgentToken, error) {
	grant := AgentTokenGrant{Scope: strings.ToLower(strings.TrimSpace(d.Scope)), Workflows: d.Workflows, Actions: d.Actions, LaunchRepos: d.LaunchRepos, TTL: d.TTL, Note: d.Note}
	if strings.TrimSpace(d.ScopeValue) != "" {
		grant.ScopeValue = &d.ScopeValue
	}
	return e.decideAgentToken(ctx, account, id, by, action, grant, &d)
}

// decideAgentToken holds one lock for the page and both kinds of panel. The authenticated
// session or MCP caller travels in ctx into the same audit write as the grant. Only the
// signed-in management page can replace the requested scope with a different grant.
func (e *Engine) decideAgentToken(ctx context.Context, account int64, id, by, action string, grant AgentTokenGrant, panel *AgentTokenInlineDecision) (AgentToken, error) {
	if action != "approve" && action != "deny" {
		return AgentToken{}, bad("unknown decision %q: want approve or deny", action)
	}
	via := AgentTokenDecidedInBrowser
	if panel != nil && panel.Via == "" {
		via = AgentTokenDecidedInMCPCard
	}
	note := strings.TrimSpace(grant.Note)
	if len(note) > maxAgentTokenReasonLen {
		return AgentToken{}, bad("note must be at most %d characters", maxAgentTokenReasonLen)
	}
	var out AgentToken
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockSessionsBeside(ctx, tx, account, id); err != nil {
			return err
		}
		t, err := e.lockAgentToken(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if panel != nil && (panel.Version == "" || panel.Version != AgentTokenVersion(t)) {
			return ErrAgentTokenChanged
		}
		now := e.Now().UTC()
		if err := pendingAgentToken(t, now); err != nil {
			return err
		}
		if action == "deny" {
			out, err = scanAgentToken(tx.QueryRow(ctx, `UPDATE agent_approval_tokens SET status = 'denied', decided_at = $3,
				decided_by = $4, decision_note = $5, decided_via = $6
				WHERE id = $1 AND account_id = $2 RETURNING `+agentTokenColumns,
				t.ID, account, now, by, note, via))
			if err != nil {
				return err
			}
			summary := map[string]any{"scope": t.RequestedScope}
			if panel != nil {
				summary["via"] = via
			}
			return auditAgentToken(ctx, tx, out, "agent_token.deny", now, summary)
		}
		unknown, err := agentTokenUnfamiliarTx(ctx, tx, t)
		if err != nil {
			return err
		}
		if len(unknown) > 0 {
			return fmt.Errorf("%w (%s): decide it in Intelligence", ErrAgentTokenUnfamiliar, strings.Join(unknown, ", "))
		}
		if panel != nil && agentTokenStrayTarget(*panel) {
			return fmt.Errorf("%w: a target is named, but no kind of scope for it", ErrAgentTokenNarrowing)
		}
		scope, value, workflows := t.RequestedScope, t.RequestedScopeValue, t.RequestedWorkflowIDs
		if grant.Scope != "" && !strings.EqualFold(grant.Scope, scope) {
			scope, value, workflows = grant.Scope, "", nil
		}
		if grant.ScopeValue != nil {
			value = *grant.ScopeValue
		}
		if grant.Workflows != nil && (panel == nil || scope == AgentTokenScopeWorkflows) {
			workflows = grant.Workflows
		}
		actions := slices.Clone(t.RequestedActions)
		if len(grant.Actions) > 0 {
			actions = grant.Actions
		} else if panel != nil && panel.ActionsChosen {
			return bad("check at least one action to approve, or deny the request")
		}
		repos := t.RequestedLaunchRepos
		if grant.LaunchRepos != nil {
			repos = *grant.LaunchRepos
		}
		if !slices.Contains(actions, AgentTokenLaunch) && (panel != nil || grant.LaunchRepos == nil) {
			repos = nil
		}
		shape, err := normalizeAgentTokenShape(ctx, tx, account, scope, value, workflows, actions, repos)
		if err != nil {
			return err
		}
		if panel != nil {
			scope, value, workflows, actions = shape.scope, shape.value, shape.workflows, shape.actions
			var runWorkflow, runRepo string
			if scope == AgentTokenScopeRun {
				var repo, repoURL string
				if err := tx.QueryRow(ctx, `SELECT workflow_id::text, coalesce(repo, ''), coalesce(repo_url, '') FROM workflow_runs
				WHERE id = $1 AND account_id = $2`, value, account).Scan(&runWorkflow, &repo, &repoURL); err != nil {
					return err
				}
				runRepo = runAgentTokenRepo(repo, repoURL)
			}
			if !agentTokenScopeWithin(t.RequestedScope, t.RequestedScopeValue, t.RequestedWorkflowIDs, scope, value, workflows, runWorkflow, runRepo) {
				return fmt.Errorf("%w: the scope asked for is %s, not %s", ErrAgentTokenTooWide,
					AgentTokenScopeLabel(t.RequestedScope, t.RequestedScopeValue), AgentTokenScopeLabel(scope, value))
			}
			granted := runWorkflow
			if scope == AgentTokenScopeWorkflow {
				granted = value
			}
			if agentTokenUncheckedWorkflow(t.RequestedScope, *panel, granted) {
				return fmt.Errorf("%w: workflow %s is not checked", ErrAgentTokenNarrowing, granted)
			}
			if slices.Contains(actions, AgentTokenLaunch) && !agentTokenLaunchReposWithin(t.RequestedLaunchRepos, shape.launchRepos) {
				return fmt.Errorf("%w: the launch repositories asked for are %s, not %s", ErrAgentTokenTooWide,
					orNone(strings.Join(t.RequestedLaunchRepos, ", ")), orNone(strings.Join(shape.launchRepos, ", ")))
			}
			if !agentTokenActionsWithin(t.RequestedActions, actions) {
				return fmt.Errorf("%w: the actions asked for are %s, not %s", ErrAgentTokenTooWide,
					strings.Join(t.RequestedActions, ", "), strings.Join(actions, ", "))
			}
		}
		ttl := t.RequestedTTLSeconds
		if strings.TrimSpace(grant.TTL) != "" {
			if ttl, err = normalizeAgentTokenTTL(grant.TTL, now); err != nil {
				return err
			}
		}
		if panel != nil && ttl > t.RequestedTTLSeconds {
			return fmt.Errorf("%w: the lifetime asked for is %s, not %s", ErrAgentTokenTooWide,
				time.Duration(t.RequestedTTLSeconds)*time.Second, time.Duration(ttl)*time.Second)
		}
		out, err = approveAgentTokenTx(ctx, tx, account, t.ID, shape, ttl, now, by, note, via)
		if err != nil {
			return err
		}
		summary := map[string]any{"scope": out.Scope, "actions": out.Actions, "ttl_seconds": out.TTLSeconds}
		if panel != nil {
			summary["via"] = via
		}
		return auditAgentToken(ctx, tx, out, "agent_token.approve", now, summary)
	})
	if err == nil {
		e.afterCommit(ctx, e.TellAskersBestEffort)
	}
	return out, err
}

func approveAgentTokenTx(ctx context.Context, tx pgx.Tx, account int64, id string, shape agentTokenShape, ttl int, now time.Time, by, note, via string) (AgentToken, error) {
	t, err := scanAgentToken(tx.QueryRow(ctx, `UPDATE agent_approval_tokens
		SET status = 'approved', scope = $3, scope_value = $4, actions = $5, ttl_seconds = $6,
		    decided_at = $7, decided_by = $8, decision_note = $9, decided_via = $10,
		    expires_at = $7::timestamptz + ($6::int * interval '1 second'),
		    workflow_ids = $11::uuid[], launch_repos = $12
		WHERE id = $1 AND account_id = $2 RETURNING `+agentTokenColumns,
		id, account, shape.scope, shape.value, shape.actions, ttl, now, by, note, via, shape.workflows, shape.launchRepos))
	if err != nil || t.BotID == "" {
		return t, err
	}
	return startBotAgentSessionTx(ctx, tx, t, now)
}

// RecordAgentTokenInlineAttempt records one decision tried in the inline panel (README, Agent
// approval tokens): outcome approved, denied or refused, with why (bad_password and locked are
// from before the panel stopped asking for the password).
func (e *Engine) RecordAgentTokenInlineAttempt(ctx context.Context, account int64, id, action, outcome string, detail audit.Words) error {
	var theirs bool
	if err := e.p.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_approval_tokens WHERE id = $1 AND account_id = $2)`, id, account).Scan(&theirs); err != nil || !theirs {
		return err
	}
	return audit.RecordTry(ctx, e.p, audit.CardTry{At: e.Now(), Account: account, TokenID: id, Decision: action, Outcome: outcome, Detail: detail})
}
