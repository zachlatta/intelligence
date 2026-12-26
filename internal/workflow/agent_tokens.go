package workflow

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/caller"
)

// Agent approval tokens (README, Agent approval tokens): an agent on an enrolled host asks Zach
// for a temporary token that lets it approve, deny or give input to workflow runs on its own,
// within a scope and until an expiry. Zach decides in a signed-in browser, and may change the
// scope, actions and lifetime. The requesting agent then claims the token with the claim secret
// only it holds; the token is minted then and shown that once. Only hashes are kept.

// AgentTokenPrefix starts every agent approval token, so it is recognisable and never mistaken
// for a host key.
const AgentTokenPrefix = "iapt_"

// Agent approval token scopes and actions.
const (
	AgentTokenScopeAll       = "all"
	AgentTokenScopeRepo      = "repo"
	AgentTokenScopeWorkflow  = "workflow"
	AgentTokenScopeWorkflows = "workflows" // a selection of workflows (AgentToken.WorkflowIDs)
	AgentTokenScopeRun       = "run"

	AgentTokenApprove = "approve" // approve a sign-off step
	AgentTokenDeny    = "deny"    // deny what a waiting run asked (an ask or a sign-off)
	AgentTokenInput   = "input"   // reply to an ask, or send a run more input
	// AgentTokenLaunch starts runs of the token's selected workflows (a workflow or workflows
	// scope only), within its approved repositories. Approving as asked grants it; the human may uncheck it.
	AgentTokenLaunch = "launch"
	// AgentTokenCreate makes a new workflow definition, which starts no run, has no automatic
	// trigger, is never the default and joins no launch grant. Approving as asked grants it.
	AgentTokenCreate = "create"
	// Proposal lifecycle actions (README, Agent approval tokens): all off unless granted.
	AgentTokenProposalApprove           = "proposal-approve"
	AgentTokenProposalReject            = "proposal-reject"
	AgentTokenProposalEdit              = "proposal-edit"
	AgentTokenProposalWithdraw          = "proposal-withdraw"
	AgentTokenProposalApprovePrivileged = "proposal-approve-privileged"
	// AgentTokenBotEdit edits any bot's configuration (model/model group, runtime, primary,
	// role, status, notify policy), files and routines (including the primary bot). Requires scope
	// all.
	AgentTokenBotEdit = "bot_edit"
	// AgentTokenBotDelete archives/deletes any bot. Requires scope all.
	AgentTokenBotDelete = "bot_delete"
	// AgentTokenBotUnarchive brings any archived bot back. Requires scope all; bot_delete does not
	// give it.
	AgentTokenBotUnarchive = "bot_unarchive"
)

// AgentTokenActions are the actions a token can carry, in display order.
var AgentTokenActions = []string{
	AgentTokenApprove, AgentTokenDeny, AgentTokenInput, AgentTokenLaunch, AgentTokenCreate,
	AgentTokenProposalApprove, AgentTokenProposalReject, AgentTokenProposalEdit, AgentTokenProposalWithdraw,
	AgentTokenProposalApprovePrivileged, AgentTokenProposalAutoApprove, AgentTokenProposalAutoApprovePrivileged,
	AgentTokenBotEdit, AgentTokenBotDelete, AgentTokenBotUnarchive,
	AgentTokenRoutineEdit, AgentTokenModelGroupEdit, AgentTokenPlanEdit,
}

// AgentTokenRunActions are the actions that decide on an existing run.
var AgentTokenRunActions = []string{AgentTokenApprove, AgentTokenDeny, AgentTokenInput}

// AgentTokenProposalActions are off by default unless granted on /agent-tokens and follow the token's workflow/repo scope.
var AgentTokenProposalActions = []string{
	AgentTokenProposalApprove, AgentTokenProposalReject, AgentTokenProposalEdit, AgentTokenProposalWithdraw,
	AgentTokenProposalApprovePrivileged, AgentTokenProposalAutoApprove, AgentTokenProposalAutoApprovePrivileged,
}

const (
	// AgentTokenRequestTTL is how long a request waits for Zach's decision.
	AgentTokenRequestTTL = 24 * time.Hour
	// MaxAgentTokenTTL is the longest lifetime a token can have.
	MaxAgentTokenTTL = 30 * 24 * time.Hour
	// MaxAgentTokenInputsPerRun is how many inputs agent tokens may send one run in an hour (all
	// tokens together), as MaxHostInputsPerRun bounds host keys.
	MaxAgentTokenInputsPerRun = 10
	maxAgentTokenReasonLen    = 2000
	maxAgentTokenScopeLen     = 500
	// MaxAgentTokenWorkflows bounds a workflows scope's selection.
	MaxAgentTokenWorkflows = 50
	// MaxAgentTokenLaunchRepos bounds the repositories a token may launch into.
	MaxAgentTokenLaunchRepos = 20
)

// ErrAgentTokenPending is a claim of a token Zach has not decided yet.
var ErrAgentTokenPending = errors.New("not decided yet: Zach has not approved or denied this agent approval token")

// ErrAgentTokenInvalid is a token that is unknown, not yet claimed, revoked or expired.
var ErrAgentTokenInvalid = errors.New("bad, expired or revoked agent approval token")

// AgentTokenRequest is an agent's ask: ScopeValue names the repository, workflow or run (empty
// for all), and TTL counts from Zach's approval, not from the request.
type AgentTokenRequest struct {
	Scope      string `json:"scope"`
	ScopeValue string `json:"scopeValue,omitempty"`
	// Workflows is a workflows scope's selection: workflow UUIDs of the account.
	Workflows []string `json:"workflows,omitempty"`
	Actions   []string `json:"actions"`
	// LaunchRepos are the only repositories launches may start in (with launch; empty: the
	// workflow's own project choice).
	LaunchRepos []string `json:"launchRepos,omitempty"`
	TTL         string   `json:"ttl"`
	Reason      string   `json:"reason,omitempty"`
}

// AgentTokenGrant is what Zach approves: each field left empty keeps what the agent asked for.
type AgentTokenGrant struct {
	Scope      string  `json:"scope,omitempty"`
	ScopeValue *string `json:"scopeValue,omitempty"`
	// Workflows, when set, is the selection granted (for a workflows scope): any subset of what
	// was asked, or other workflows of the account.
	Workflows []string `json:"workflows,omitempty"`
	Actions   []string `json:"actions,omitempty"`
	// LaunchRepos, when set, replaces the repositories asked for ([] allows the workflow's own
	// project choice).
	LaunchRepos *[]string `json:"launchRepos,omitempty"`
	TTL         string    `json:"ttl,omitempty"`
	Note        string    `json:"note,omitempty"`
}

// AgentToken is one request and, once approved, its token (never the token itself).
type AgentToken struct {
	ID                  string     `json:"id"`
	Account             int64      `json:"-"`
	Status              string     `json:"status"`
	RequestedHost       string     `json:"requestedHost"`
	RequestedAgentID    string     `json:"requestedAgentId,omitempty"`
	Reason              string     `json:"reason,omitempty"`
	RequestedScope      string     `json:"requestedScope"`
	RequestedScopeValue string     `json:"requestedScopeValue,omitempty"`
	RequestedActions    []string   `json:"requestedActions"`
	RequestedTTLSeconds int        `json:"requestedTtlSeconds"`
	CreatedAt           time.Time  `json:"createdAt"`
	RequestExpiresAt    time.Time  `json:"requestExpiresAt"`
	Scope               string     `json:"scope,omitempty"`
	ScopeValue          string     `json:"scopeValue,omitempty"`
	Actions             []string   `json:"actions,omitempty"`
	TTLSeconds          int        `json:"ttlSeconds,omitempty"`
	DecidedAt           *time.Time `json:"decidedAt,omitempty"`
	DecidedBy           string     `json:"decidedBy,omitempty"`
	ExpiresAt           *time.Time `json:"expiresAt,omitempty"`
	ClaimedAt           *time.Time `json:"claimedAt,omitempty"`
	TokenPrefix         string     `json:"tokenPrefix,omitempty"`
	RevokedAt           *time.Time `json:"revokedAt,omitempty"`
	// RequestedWorkflowIDs and WorkflowIDs are a workflows scope's selection, asked and granted.
	RequestedWorkflowIDs []string `json:"requestedWorkflows,omitempty"`
	WorkflowIDs          []string `json:"workflows,omitempty"`
	// RequestedLaunchRepos and LaunchRepos are the repositories launches may start in.
	RequestedLaunchRepos []string `json:"requestedLaunchRepos,omitempty"`
	LaunchRepos          []string `json:"launchRepos,omitempty"`
	// BotID is the bot whose agent session this is (README, Bots: Agent sessions): only its own
	// turns use it, and it is never claimed. Empty for a token an agent on a host claims.
	BotID string `json:"botId,omitempty"`
}

// HasAction reports whether the granted token carries action.
func (t AgentToken) HasAction(action string) bool { return slices.Contains(t.Actions, action) }

const agentTokenColumns = `id::text, account_id, status, requested_host, requested_agent_id, reason, requested_scope,
	requested_scope_value, requested_actions, requested_ttl_seconds, created_at, request_expires_at,
	coalesce(scope, ''), coalesce(scope_value, ''), coalesce(actions, '{}'), coalesce(ttl_seconds, 0), decided_at, decided_by,
	expires_at, claimed_at, token_prefix, revoked_at, requested_workflow_ids::text[], workflow_ids::text[],
	requested_launch_repos, launch_repos, coalesce(bot_id::text, '')`

func scanAgentToken(row pgx.Row) (AgentToken, error) {
	var t AgentToken
	err := row.Scan(&t.ID, &t.Account, &t.Status, &t.RequestedHost, &t.RequestedAgentID, &t.Reason, &t.RequestedScope,
		&t.RequestedScopeValue, &t.RequestedActions, &t.RequestedTTLSeconds, &t.CreatedAt, &t.RequestExpiresAt,
		&t.Scope, &t.ScopeValue, &t.Actions, &t.TTLSeconds, &t.DecidedAt, &t.DecidedBy,
		&t.ExpiresAt, &t.ClaimedAt, &t.TokenPrefix, &t.RevokedAt, &t.RequestedWorkflowIDs, &t.WorkflowIDs,
		&t.RequestedLaunchRepos, &t.LaunchRepos, &t.BotID)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

func hashSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// RandomSecret puts 32 random bytes, in URL-safe base64, after prefix.
func RandomSecret(prefix string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// normalizeAgentTokenActions checks actions and returns them deduplicated, in display order.
func normalizeAgentTokenActions(actions []string) ([]string, error) {
	seen := map[string]bool{}
	for _, a := range actions {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "" {
			continue
		}
		if !slices.Contains(AgentTokenActions, a) {
			return nil, bad("unknown action %q: want one of %s", a, strings.Join(AgentTokenActions, ", "))
		}
		seen[a] = true
	}
	var out []string
	for _, a := range AgentTokenActions {
		if seen[a] {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil, bad("actions must name at least one of %s", strings.Join(AgentTokenActions, ", "))
	}
	return out, nil
}

// normalizeAgentTokenTTL is raw (a duration such as 1h, 90m or 7d) in whole seconds, at most 30 days.
func normalizeAgentTokenTTL(raw string, now time.Time) (int, error) {
	if strings.TrimSpace(raw) == "" {
		raw = "1h"
	}
	exp, err := ParseStandingExpiry(raw, now)
	if err != nil {
		return 0, bad("ttl: %s", strings.Replace(err.Error(), "expires", "ttl", 1))
	}
	secs := int(exp.Sub(now).Round(time.Second) / time.Second)
	if secs <= 0 {
		return 0, bad("ttl must be positive")
	}
	return secs, nil
}

// normalizeAgentTokenScope checks scope and its value for account: a workflow or run must be the
// account's; a repository is a directory, name or URL; all takes no value.
func normalizeAgentTokenScope(ctx context.Context, q pgx.Tx, account int64, scope, value string) (string, string, error) {
	scope = strings.ToLower(strings.TrimSpace(scope))
	value = strings.TrimSpace(value)
	switch scope {
	case AgentTokenScopeAll:
		return scope, "", nil
	case AgentTokenScopeRepo:
		if strings.ContainsAny(value, "\r\n\x00") || len(value) > maxAgentTokenScopeLen {
			return "", "", bad("the repository must be a single line of at most %d characters", maxAgentTokenScopeLen)
		}
		repo, err := canonicalAgentTokenRepo(value)
		if err != nil {
			return "", "", err
		}
		return scope, repo, nil
	case AgentTokenScopeWorkflow:
		value = strings.ToLower(value)
		if !uuidRe.MatchString(value) {
			return "", "", bad("a workflow scope needs the workflow's UUID")
		}
		var ok bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflows WHERE id = $1 AND account_id = $2 AND deleted_at IS NULL)`, value, account).Scan(&ok); err != nil {
			return "", "", err
		}
		if !ok {
			return "", "", bad("workflow %s not found", value)
		}
		return scope, value, nil
	case AgentTokenScopeRun:
		value = strings.ToLower(value)
		if !uuidRe.MatchString(value) {
			return "", "", bad("a run scope needs the run's full UUID")
		}
		var ok bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_runs WHERE id = $1 AND account_id = $2)`, value, account).Scan(&ok); err != nil {
			return "", "", err
		}
		if !ok {
			return "", "", bad("run %s not found", value)
		}
		return scope, value, nil
	case AgentTokenScopeBot, AgentTokenScopeModelGroup, AgentTokenScopeProvider:
		value, err := settingsScopeValue(ctx, q, account, scope, value)
		return scope, value, err
	case AgentTokenScopeWorkflows:
		return "", "", bad("a workflows scope names its workflows in workflows, not scopeValue")
	}
	return "", "", bad("scope must be all, repo, workflow, workflows, run, bot, model_group or provider")
}

// agentTokenShape is a request's or grant's normalized scope, selection, actions and launch
// repositories.
type agentTokenShape struct {
	scope, value string
	workflows    []string
	actions      []string
	launchRepos  []string
}

// managesBots reports whether action changes bots directly: such a token needs scope all, and no
// bot's own session has it.
func managesBots(action string) bool {
	return action == AgentTokenBotEdit || action == AgentTokenBotDelete || action == AgentTokenBotUnarchive
}

// normalizeAgentTokenShape checks a scope (with its value or workflow selection), actions and
// launch repositories together for account: every selected workflow is the account's and not
// deleted; launch needs explicit workflows (a workflow or workflows scope), and launch
// repositories need launch.
func normalizeAgentTokenShape(ctx context.Context, q pgx.Tx, account int64, scope, value string, workflows, actions, launchRepos []string) (agentTokenShape, error) {
	var out agentTokenShape
	var err error
	if out.actions, err = normalizeAgentTokenActions(actions); err != nil {
		return out, err
	}
	if strings.EqualFold(strings.TrimSpace(scope), AgentTokenScopeWorkflows) {
		out.scope = AgentTokenScopeWorkflows
		if out.workflows, err = normalizeAgentTokenWorkflows(ctx, q, account, workflows); err != nil {
			return out, err
		}
	} else {
		if len(workflows) > 0 {
			return out, bad("only a workflows scope takes a workflow selection")
		}
		if out.scope, out.value, err = normalizeAgentTokenScope(ctx, q, account, scope, value); err != nil {
			return out, err
		}
	}
	if err := checkSettingsShape(out.scope, out.actions); err != nil {
		return out, err
	}
	launch := slices.Contains(out.actions, AgentTokenLaunch)
	if launch && out.scope != AgentTokenScopeWorkflow && out.scope != AgentTokenScopeWorkflows {
		return out, bad("launch needs the exact workflows it may start: a workflow or workflows scope, not %s", out.scope)
	}
	if out.scope != AgentTokenScopeAll && slices.ContainsFunc(out.actions, managesBots) {
		return out, bad("bot_edit, bot_delete and bot_unarchive need scope all, not %s", out.scope)
	}
	if len(launchRepos) > 0 && !launch {
		return out, bad("launch repositories need the launch action")
	}
	if slices.Contains(out.actions, AgentTokenProposalApprovePrivileged) && !slices.Contains(out.actions, AgentTokenProposalApprove) {
		return out, bad("proposal-approve-privileged requires proposal-approve")
	}
	own := slices.Contains(out.actions, AgentTokenProposalAutoApprove)
	if slices.Contains(out.actions, AgentTokenProposalAutoApprovePrivileged) && !own {
		return out, bad("proposal-auto-approve-privileged requires proposal-auto-approve")
	}
	if own && (out.scope == AgentTokenScopeAll || out.scope == AgentTokenScopeRun) {
		return out, bad("proposal-auto-approve needs a repository or the exact workflows it is for: a repo, workflow or workflows scope, not %s", out.scope)
	}
	if len(launchRepos) > MaxAgentTokenLaunchRepos {
		return out, bad("at most %d launch repositories", MaxAgentTokenLaunchRepos)
	}
	out.launchRepos = []string{}
	for _, raw := range launchRepos {
		if strings.ContainsAny(raw, "\r\n\x00") || len(raw) > maxAgentTokenScopeLen {
			return out, bad("a launch repository must be a single line of at most %d characters", maxAgentTokenScopeLen)
		}
		repo, err := canonicalAgentTokenRepo(raw)
		if err != nil {
			return out, err
		}
		if !slices.Contains(out.launchRepos, repo) {
			out.launchRepos = append(out.launchRepos, repo)
		}
	}
	if out.workflows == nil {
		out.workflows = []string{}
	}
	return out, nil
}

// normalizeAgentTokenWorkflows is a workflows scope's selection, lower case and deduplicated in
// the order given: 1 to MaxAgentTokenWorkflows of account's workflows, none deleted. A refusal
// names the workflow.
func normalizeAgentTokenWorkflows(ctx context.Context, q pgx.Tx, account int64, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" || slices.Contains(out, id) {
			continue
		}
		if !uuidRe.MatchString(id) {
			return nil, bad("workflow %q is not a workflow's UUID", id)
		}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, bad("a workflows scope needs at least one workflow's UUID")
	}
	if len(out) > MaxAgentTokenWorkflows {
		return nil, bad("a workflows scope names at most %d workflows", MaxAgentTokenWorkflows)
	}
	rows, err := q.Query(ctx, `SELECT id::text, deleted_at IS NOT NULL FROM workflows WHERE account_id = $1 AND id = ANY($2::uuid[])`, account, out)
	if err != nil {
		return nil, err
	}
	deleted := map[string]bool{}
	for rows.Next() {
		var id string
		var del bool
		if err := rows.Scan(&id, &del); err != nil {
			rows.Close()
			return nil, err
		}
		deleted[id] = del
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range out {
		del, ok := deleted[id]
		switch {
		case !ok:
			return nil, bad("workflow %s not found", id)
		case del:
			return nil, bad("workflow %s is deleted: leave it out of the selection", id)
		}
	}
	return out, nil
}

// RequestAgentToken records an agent's request for a token, from host (agentID, when known). It
// returns the request and the claim secret the agent needs to claim the token once Zach approves;
// only the secret's hash is kept.
func (e *Engine) RequestAgentToken(ctx context.Context, account int64, host, agentID string, req AgentTokenRequest) (AgentToken, string, error) {
	now := e.Now().UTC()
	ttl, reason, err := checkAgentTokenAsk(req, now)
	if err != nil {
		return AgentToken{}, "", err
	}
	agentID = caller.Clean(agentID)
	secret, err := RandomSecret("iaptc_")
	if err != nil {
		return AgentToken{}, "", err
	}
	var out AgentToken
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		shape, err := normalizeAgentTokenShape(ctx, tx, account, req.Scope, req.ScopeValue, req.Workflows, req.Actions, req.LaunchRepos)
		if err != nil {
			return err
		}
		out, err = scanAgentToken(tx.QueryRow(ctx, `INSERT INTO agent_approval_tokens
			(account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value,
			 requested_actions, requested_ttl_seconds, claim_hash, created_at, request_expires_at,
			 requested_workflow_ids, requested_launch_repos)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::uuid[], $13)
			RETURNING `+agentTokenColumns,
			account, host, agentID, reason, shape.scope, shape.value, shape.actions, ttl, hashSecret(secret), now, now.Add(AgentTokenRequestTTL),
			shape.workflows, shape.launchRepos))
		if err != nil {
			return err
		}
		return auditAgentToken(ctx, tx, out, "agent_token.request", now, map[string]any{
			"scope": out.RequestedScope, "actions": out.RequestedActions, "ttl_seconds": out.RequestedTTLSeconds,
		})
	})
	if err != nil {
		return AgentToken{}, "", err
	}
	return out, secret, nil
}

// checkAgentTokenAsk is a request's lifetime in seconds and its reason, trimmed, or why it is refused.
func checkAgentTokenAsk(req AgentTokenRequest, now time.Time) (int, string, error) {
	ttl, err := normalizeAgentTokenTTL(req.TTL, now)
	if err != nil {
		return 0, "", err
	}
	reason := strings.TrimSpace(req.Reason)
	if len(reason) > maxAgentTokenReasonLen {
		return 0, "", bad("reason must be at most %d characters", maxAgentTokenReasonLen)
	}
	if err := agenttext.Validate(reason); err != nil {
		return 0, "", bad("%s", err)
	}
	if strings.ContainsRune(reason, 0) {
		return 0, "", bad("reason cannot contain a NUL character")
	}
	return ttl, reason, nil
}

// lockAgentToken locks the token no more strongly than lockQueue allows: its use waits for a queue.
func (e *Engine) lockAgentToken(ctx context.Context, tx pgx.Tx, account int64, id string) (AgentToken, error) {
	if !uuidRe.MatchString(id) {
		return AgentToken{}, ErrNotFound
	}
	return scanAgentToken(tx.QueryRow(ctx, `SELECT `+agentTokenColumns+` FROM agent_approval_tokens
		WHERE id = $1 AND account_id = $2 FOR NO KEY UPDATE`, id, account))
}

// ApproveAgentToken approves a pending request, as asked or as grant changes it. The token's
// lifetime starts now.
func (e *Engine) ApproveAgentToken(ctx context.Context, account int64, id, by string, grant AgentTokenGrant) (AgentToken, error) {
	return e.decideAgentToken(ctx, account, id, by, "approve", grant, nil)
}

func pendingAgentToken(t AgentToken, now time.Time) error {
	switch {
	case t.Status == "approved":
		return conflict("this agent approval token is already approved")
	case t.Status == "denied":
		return conflict("this agent approval token request was denied")
	case !t.RequestExpiresAt.After(now):
		return conflict("this agent approval token request expired before it was decided; the agent can ask again")
	}
	return nil
}

// DenyAgentToken denies a pending request.
func (e *Engine) DenyAgentToken(ctx context.Context, account int64, id, by, note string) error {
	_, err := e.decideAgentToken(ctx, account, id, by, "deny", AgentTokenGrant{Note: note}, nil)
	return err
}

// RevokeAgentToken ends an approved token now (claimed or not). A pending request is denied instead.
func (e *Engine) RevokeAgentToken(ctx context.Context, account int64, id, by, reason string) error {
	return e.revokeAgentToken(ctx, account, id, by, reason, "")
}

// RevokeLiveAgentToken is RevokeAgentToken for a grant that can still be used: an expired one is refused.
func (e *Engine) RevokeLiveAgentToken(ctx context.Context, account int64, id, by, version string) error {
	if version == "" {
		return ErrAgentTokenChanged
	}
	return e.revokeAgentToken(ctx, account, id, by, "", version)
}

func (e *Engine) revokeAgentToken(ctx context.Context, account int64, id, by, reason, version string) error {
	now := e.Now().UTC()
	reason = strings.TrimSpace(reason)
	if len(reason) > maxAgentTokenReasonLen {
		return bad("reason must be at most %d characters", maxAgentTokenReasonLen)
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		t, err := e.lockAgentToken(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if t.Status != "approved" {
			return conflict("only an approved agent approval token can be revoked (this one is %s)", t.Status)
		}
		if t.RevokedAt != nil {
			return conflict("this agent approval token is already revoked")
		}
		if version != "" {
			if AgentTokenVersion(t) != version {
				return ErrAgentTokenChanged
			}
			now = e.Now().UTC() // it may have expired while this waited for the row
			if t.ExpiresAt != nil && !t.ExpiresAt.After(now) {
				return conflict("this agent approval token has expired")
			}
		}
		if _, err = tx.Exec(ctx, `UPDATE agent_approval_tokens SET revoked_at = $3, revoked_by = $4, revoke_reason = $5
			WHERE id = $1 AND account_id = $2`, t.ID, account, now, by, reason); err != nil {
			return err
		}
		if err := auditAgentToken(ctx, tx, t, "agent_token.revoke", now, map[string]any{"scope": t.Scope}); err != nil {
			return err
		}
		if t.BotID != "" {
			return e.refreshBotWaitingRunsTx(ctx, tx, account, t.BotID)
		}
		return nil
	})
}

// ClaimAgentToken hands the requesting host's agent its token, once: with the claim secret, after
// Zach approved, before it expired. ErrAgentTokenPending while he has not decided.
func (e *Engine) ClaimAgentToken(ctx context.Context, account int64, host, id, secret string) (AgentToken, string, error) {
	now := e.Now().UTC()
	var out AgentToken
	var token string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		t, err := e.lockAgentToken(ctx, tx, account, id)
		if err != nil {
			return err
		}
		var claimHash string
		if err := tx.QueryRow(ctx, `SELECT claim_hash FROM agent_approval_tokens WHERE id = $1`, t.ID).Scan(&claimHash); err != nil {
			return err
		}
		if t.BotID != "" {
			return forbidden("this is a bot's agent session: only the bot's own turns use it, and no one claims it")
		}
		if t.RequestedHost != host || subtle.ConstantTimeCompare([]byte(claimHash), []byte(hashSecret(strings.TrimSpace(secret)))) != 1 {
			return forbidden("only the agent that asked for this token can claim it, with its claim secret")
		}
		switch {
		case t.Status == "denied":
			return forbidden("Zach denied this agent approval token")
		case t.Status == "pending" && !t.RequestExpiresAt.After(now):
			return conflict("this agent approval token request expired before Zach decided; ask again")
		case t.Status == "pending":
			return ErrAgentTokenPending
		case t.ClaimedAt != nil:
			return conflict("this agent approval token was already claimed; it is shown only once")
		case t.RevokedAt != nil:
			return conflict("this agent approval token was revoked")
		case t.ExpiresAt != nil && !t.ExpiresAt.After(now):
			return conflict("this agent approval token expired before it was claimed")
		}
		if token, err = RandomSecret(AgentTokenPrefix); err != nil {
			return err
		}
		out, err = scanAgentToken(tx.QueryRow(ctx, `UPDATE agent_approval_tokens SET claimed_at = $2, token_hash = $3, token_prefix = $4
			WHERE id = $1 RETURNING `+agentTokenColumns, t.ID, now, hashSecret(token), token[:len(AgentTokenPrefix)+6]))
		if err != nil {
			return err
		}
		return auditAgentToken(ctx, tx, out, "agent_token.claim", now, map[string]any{"token_prefix": out.TokenPrefix, "scope": out.Scope})
	})
	if err != nil {
		return AgentToken{}, "", err
	}
	return out, token, nil
}

// AgentTokenByToken is the claimed, unrevoked, unexpired token raw names, or ErrAgentTokenInvalid.
func (e *Engine) AgentTokenByToken(ctx context.Context, raw string) (AgentToken, error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, AgentTokenPrefix) {
		return AgentToken{}, ErrAgentTokenInvalid
	}
	t, err := scanAgentToken(e.p.QueryRow(ctx, `SELECT `+agentTokenColumns+` FROM agent_approval_tokens WHERE token_hash = $1`, hashSecret(raw)))
	if errors.Is(err, ErrNotFound) {
		return AgentToken{}, ErrAgentTokenInvalid
	}
	if err != nil {
		return AgentToken{}, err
	}
	if !agentTokenLive(t, e.Now()) {
		return t, ErrAgentTokenInvalid
	}
	return t, nil
}

func agentTokenLive(t AgentToken, now time.Time) bool {
	return t.Status == "approved" && t.ClaimedAt != nil && t.RevokedAt == nil && t.ExpiresAt != nil && t.ExpiresAt.After(now)
}

// RevokeOwnAgentToken is an agent ending the token it holds (raw) before it expires.
func (e *Engine) RevokeOwnAgentToken(ctx context.Context, raw, agentID string) (AgentToken, error) {
	t, err := e.AgentTokenByToken(ctx, raw)
	if err != nil {
		return t, err
	}
	by := "agent"
	if a := caller.Clean(agentID); a != "" { // named or not, an agent may always end its token
		by = "agent:" + a
	}
	return t, e.RevokeAgentToken(ctx, t.Account, t.ID, by, "revoked by the agent holding it")
}

// canonicalAgentTokenRepo is the one repository raw names, as a repo scope keeps and compares it:
// a checkout's absolute path (cleaned), or host/owner/name in lower case without .git for a
// remote in any URL form (https://, ssh://, scp-like host:owner/name with or without a user,
// host/owner/name). A bare name,
// owner/name without its host, or a relative path could name repositories of different owners
// or hosts, so it is refused.
func canonicalAgentTokenRepo(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	ambiguous := func() error {
		return bad("repository %q is ambiguous: name exactly one, as the absolute path of its checkout (/srv/app; intelligence agent-token request --repo . resolves this checkout) or as host/owner/name (github.com/alpha/widget; --repo origin resolves this checkout's remote)", raw)
	}
	if raw == "" {
		return "", bad("a repo scope needs the repository: the absolute path of its checkout, or host/owner/name such as github.com/alpha/widget")
	}
	if strings.HasPrefix(raw, "/") {
		return path.Clean(raw), nil
	}
	var host, rest string
	switch {
	case strings.Contains(raw, "://"):
		u, err := url.Parse(raw)
		if err != nil {
			return "", ambiguous()
		}
		switch u.Scheme {
		case "file":
			if !strings.HasPrefix(u.Path, "/") {
				return "", ambiguous()
			}
			return path.Clean(u.Path), nil
		case "https", "http", "ssh", "git":
			host, rest = u.Hostname(), u.Path
		default:
			return "", ambiguous()
		}
	case strings.Contains(raw, ":") && !strings.Contains(raw[:strings.Index(raw, ":")], "/"):
		// scp-like: [user@]host:owner/name.git
		h, p, _ := strings.Cut(raw, ":")
		if at := strings.LastIndex(h, "@"); at >= 0 {
			h = h[at+1:]
		}
		host, rest = h, p
	default:
		h, p, ok := strings.Cut(raw, "/")
		if !ok || !strings.Contains(h, ".") {
			return "", ambiguous()
		}
		host, rest = h, p
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) != 2 {
		return "", ambiguous()
	}
	host = strings.ToLower(host)
	owner := strings.ToLower(parts[0])
	name := strings.TrimSuffix(strings.ToLower(parts[1]), ".git")
	if !agentTokenHostRe.MatchString(host) || !strings.Contains(host, ".") || !agentTokenRepoPartRe.MatchString(owner) ||
		!agentTokenRepoPartRe.MatchString(name) || name == "." || name == ".." || owner == "." || owner == ".." {
		return "", ambiguous()
	}
	return host + "/" + owner + "/" + name, nil
}

var (
	agentTokenHostRe     = regexp.MustCompile(`^[a-z0-9.-]+$`)
	agentTokenRepoPartRe = regexp.MustCompile(`^[a-z0-9._-]{1,100}$`)
)

// runAgentTokenRepo is the one repository a run works in, as canonicalAgentTokenRepo writes it: a
// V2 GitHub run's repo_url when it has one, else its selected repo (a V1 run's checkout directory,
// or the clone URL of a V2 run on another forge or a file mirror; v2repo.go). The repository it
// asked for (requested_repo) never stands in: it is a request, not what the run works on. "" when
// the run has selected none yet.
func runAgentTokenRepo(repo, repoURL string) string {
	raw := strings.TrimSpace(repoURL)
	if raw == "" {
		raw = strings.TrimSpace(repo)
	}
	if raw == "" {
		return ""
	}
	r, err := canonicalAgentTokenRepo(raw)
	if err != nil {
		return ""
	}
	return r
}

// agentTokenScopeMatches reports whether t's scope covers runID of workflowID, whose selected
// checkout is repo and V2 repository URL repoURL: a repo scope matches only that one repository,
// exactly (runAgentTokenRepo).
func agentTokenScopeMatches(t AgentToken, runID, workflowID, repo, repoURL string) bool {
	switch t.Scope {
	case AgentTokenScopeAll:
		return true
	case AgentTokenScopeWorkflow:
		return strings.EqualFold(t.ScopeValue, workflowID)
	case AgentTokenScopeWorkflows:
		return slices.Contains(t.WorkflowIDs, strings.ToLower(workflowID))
	case AgentTokenScopeRun:
		return strings.EqualFold(t.ScopeValue, runID)
	case AgentTokenScopeRepo:
		want, err := canonicalAgentTokenRepo(t.ScopeValue)
		have := runAgentTokenRepo(repo, repoURL)
		return err == nil && have != "" && want == have
	}
	return false
}

// AgentTokenScopeLabel says in words what scope (and value) covers.
func AgentTokenScopeLabel(scope, value string) string {
	switch scope {
	case AgentTokenScopeAll:
		return "Every run"
	case AgentTokenScopeRepo:
		return "Repository " + value
	case AgentTokenScopeWorkflow:
		return "Workflow " + shortRef(value)
	case AgentTokenScopeWorkflows:
		return "Selected workflows"
	case AgentTokenScopeRun:
		return "Run " + shortRef(value)
	case AgentTokenScopeBot:
		return "Routines of bot " + shortRef(value)
	case AgentTokenScopeModelGroup:
		return "Model group " + shortRef(value)
	case AgentTokenScopeProvider:
		return "Plan of " + value
	}
	return scope
}

func agentTokenWho(a agentTokenActor) string {
	if a.AgentID != "" {
		return fmt.Sprintf("Agent %s, with Zach's agent approval token %s,", a.AgentID, shortRef(a.TokenID))
	}
	return fmt.Sprintf("An agent with Zach's agent approval token %s", shortRef(a.TokenID))
}

// ActWithAgentToken is an agent (agentID) using token t on account's run runID: approve its
// sign-off, deny what it asked, reply to its ask, or send it more input. It checks, under the
// token's row lock, that the token is still live, carries the action and covers the run; every
// attempt, allowed or refused, is recorded in agent_approval_token_uses. An ask that is Zach's alone
// (ownerOnlyAsk) takes no approval, denial or reply from a token: each would end the ask before Zach
// saw it. storedAsSecret says the text looked like a secret and was stored as one, not sent as text.
func (e *Engine) ActWithAgentToken(ctx context.Context, t AgentToken, runID, action, text, agentID string) (storedAsSecret bool, _ error) {
	refuse := func(err error) error {
		var runRef, wfRef any
		if uuidRe.MatchString(runID) {
			var wf string
			if qerr := e.p.QueryRow(ctx, `SELECT workflow_id::text FROM workflow_runs WHERE id = $1 AND account_id = $2`, runID, t.Account).Scan(&wf); qerr == nil {
				runRef, wfRef = runID, wf
			}
		}
		return e.recordAgentTokenRefusal(ctx, t, action, agentID, runRef, wfRef, "", err, "no such run in this account")
	}
	agentID, err := e.tokenCaller(ctx, agentID)
	if err != nil {
		return false, refuse(err)
	}
	if action == AgentTokenEscalate {
		return false, e.escalateWithAgentToken(ctx, t, runID, text, agentID)
	}
	if action == AgentTokenCancel {
		return false, e.cancelWithAgentToken(ctx, t, runID, text, agentID)
	}
	if action == AgentTokenRaiseCap {
		return false, e.raiseCapWithAgentToken(ctx, t, runID, text, agentID)
	}
	if action == AgentTokenHand {
		return false, e.handWithAgentToken(ctx, t, runID, text, agentID)
	}
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		if !agentTokenLive(cur, e.Now()) {
			return ErrAgentTokenInvalid
		}
		need := action
		if action == "reply" {
			need = AgentTokenInput
		}
		if !slices.Contains(AgentTokenRunActions, need) {
			return bad("unknown action %q: want approve, deny, reply or input", action)
		}
		if !cur.HasAction(need) {
			return forbidden("this agent approval token does not allow %s (it allows %s)", need, strings.Join(cur.Actions, ", "))
		}
		r, err := e.lockQueueAndRun(ctx, tx, cur.Account, runID)
		if err != nil {
			return err
		}
		if err := r.checkAgentInput(agentID); err != nil {
			return err
		}
		var repoURL string
		if err := tx.QueryRow(ctx, `SELECT coalesce(repo_url, '') FROM workflow_runs WHERE id = $1`, r.ID).Scan(&repoURL); err != nil {
			return err
		}
		if !agentTokenScopeMatches(cur, r.ID, r.WorkflowID, r.Repo, repoURL) {
			if cur.Scope == AgentTokenScopeRepo && runAgentTokenRepo(r.Repo, repoURL) == "" {
				return forbidden("this run has not selected its repository yet, so no repository scope covers it (%s)", AgentTokenScopeLabel(cur.Scope, cur.ScopeValue))
			}
			return forbidden("this run is outside the agent approval token's scope (%s; the run works in %s)", AgentTokenScopeLabel(cur.Scope, cur.ScopeValue), orNone(runAgentTokenRepo(r.Repo, repoURL)))
		}
		if action == AgentTokenApprove {
			if err := tokenAgentNotInRun(ctx, tx, cur, r); err != nil {
				return err
			}
		}
		actx := withAgentTokenActor(ctx, agentTokenActor{TokenID: cur.ID, AgentID: agentID, Deny: action == AgentTokenDeny})
		switch action {
		case AgentTokenApprove, AgentTokenDeny, "reply":
			if err := onlyZachAnswers(ctx, tx, r); err != nil {
				return err
			}
			err := e.replyTxRecording(actx, tx, cur.Account, r.ID, text, "", false, action == AgentTokenApprove)
			if err != nil {
				return err
			}
			storedAsSecret = e.sealsReply(text)
		case AgentTokenInput:
			if err := agenttext.Validate(text); err != nil {
				return bad("%s", err)
			}
			if strings.TrimSpace(text) == "" {
				return bad("additional input needs text")
			}
			if strings.ContainsRune(text, 0) {
				return bad("additional input cannot contain a NUL character")
			}
			if stepRequiresHumanSignoff(r) && !cur.HasAction(AgentTokenApprove) {
				return forbidden("input is refused during a human sign-off unless the token also allows approve")
			}
			var sent int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events
				WHERE run_id = $1 AND kind = 'input' AND agent_token_id IS NOT NULL AND at > $2`,
				r.ID, e.Now().Add(-HostInputWindow)).Scan(&sent); err != nil {
				return err
			}
			if sent >= MaxAgentTokenInputsPerRun {
				return conflict("rate limit reached: agent tokens already sent %d inputs to this run in the last %s", sent, HostInputWindow)
			}
			if storedAsSecret, err = e.addInputLocked(actx, tx, cur.Account, r, text); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, cur.ID, e.Now()); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO agent_approval_token_uses (token_id, account_id, run_id, workflow_id, action, agent_id, at, allowed, bot_turn_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8)`, cur.ID, cur.Account, r.ID, r.WorkflowID, action, agentID, e.Now(), botTurnOf(ctx))
		return err
	})
	if err != nil {
		return false, refuse(err)
	}
	return storedAsSecret, nil
}

// tokenAgentNotInRun refuses an approval of r's sign-off with token t when the agent that asked for t (as stored
// with it, not as the request says), or one that started that agent, however far up, works in r: it is r's
// orchestrator or project finder, an agent r's host reported at one of its steps, or one captured with r that
// was made after r was. An older one captured with r was only in the same workspace, as r's launcher may be: a
// V1 run records those at its steps too (recordWorkers), to keep them from reviewing it, which does not make
// them r's own. A bot's session has no agent stored, so a bot that owns r approves it.
func tokenAgentNotInRun(ctx context.Context, tx pgx.Tx, t AgentToken, r run) error {
	p, err := partyTx(ctx, tx, t.Account, t.RequestedHost, t.RequestedAgentID)
	if err != nil {
		return err
	}
	var own bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_runs r WHERE r.id = $1 AND (
		lower(r.orchestrator_id) = ANY($2::text[]) OR lower(r.project_agent_id) = ANY($2::text[])
		OR EXISTS (SELECT 1 FROM workflow_run_step_agents s WHERE s.run_id = r.id AND lower(s.agent_id) = ANY($2::text[])
			AND NOT (r.runtime = $3 AND EXISTS (SELECT 1 FROM workflow_run_agents b WHERE b.run_id = r.id AND b.agent_id = s.agent_id
				AND (b.agent->>'created_at')::timestamptz < r.created_at)))
		OR EXISTS (SELECT 1 FROM workflow_run_agents a WHERE a.run_id = r.id AND lower(a.agent_id) = ANY($2::text[])
			AND (a.agent->>'created_at')::timestamptz >= r.created_at)))`, r.ID, p.agents, RuntimePaseo).Scan(&own); err != nil {
		return err
	}
	if own {
		return forbidden("an agent approval token cannot approve the sign-off of a run its own agent works in: another agent's token, the bot that owns the run or Zach approves it")
	}
	return nil
}

// recordAgentTokenRefusal records that t was refused for action (on runRef and wfRef, when they
// are the account's), and returns err. notFound says why for ErrNotFound.
func (e *Engine) recordAgentTokenRefusal(ctx context.Context, t AgentToken, action, agentID string, runRef, wfRef any, idem string, err error, notFound string) error {
	why := err.Error()
	if errors.Is(err, ErrNotFound) {
		why = notFound
	}
	if len(why) > 500 {
		why = why[:500]
	}
	if _, lerr := e.p.Exec(ctx, `INSERT INTO agent_approval_token_uses (token_id, account_id, run_id, workflow_id, action, agent_id, at, allowed, refusal, idempotency_key, bot_turn_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, false, $8, $9, $10)`, t.ID, t.Account, runRef, wfRef, action, agentID, e.Now(), why, idem, botTurnOf(ctx)); lerr != nil {
		return errors.Join(err, lerr)
	}
	return err
}

// tokenCaller is the name to record for a token's use, or why the use is refused before it does anything
// (caller.ForUse). A bot's session has its turn here, and its name from the server
// (BotSessionAgentID), not from the caller.
func (e *Engine) tokenCaller(ctx context.Context, agentID string) (string, error) {
	if botTurnOf(ctx) != nil {
		return agentID, nil
	}
	name, err := caller.ForUse(ctx, agentID, e.Now())
	if err != nil {
		return "", bad("%s", err)
	}
	return name, nil
}
