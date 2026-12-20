package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Inline review of an agent approval token request (README, Agent approval tokens): the owner
// decides a request in the MCP App card's framed panel, after confirming the account password
// there (the web layer checks it; the presigned link the chat holds only shows the request). An
// inline decision is stricter than the /agent-tokens page's: it decides only the version of the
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
var ErrAgentTokenChanged = errors.New("this agent token request changed since it was shown; review it again")

// ErrAgentTokenTooWide is an inline approval wider than what was asked: in scope, actions or lifetime.
var ErrAgentTokenTooWide = errors.New("inline review can only keep or narrow what was asked")

// ErrAgentTokenUnfamiliar is an inline approval of a request holding a permission this code does
// not know, which the panel cannot show.
var ErrAgentTokenUnfamiliar = errors.New("this request has permissions the inline review cannot show")

// agentTokenKnownColumns is every column of agent_approval_tokens the inline review knows how to
// show. A column that is not here (a permission added later) makes it refuse to decide unless the
// column holds only its empty default; TestAgentTokenKnownColumnsMatchTheSchema keeps this list
// equal to the table's, so whoever adds a column decides how the review shows it.
var agentTokenKnownColumns = map[string]bool{
	"id": true, "account_id": true, "status": true, "requested_host": true, "requested_agent_id": true,
	"reason": true, "requested_scope": true, "requested_scope_value": true, "requested_actions": true,
	"requested_ttl_seconds": true, "claim_hash": true, "created_at": true, "request_expires_at": true,
	"scope": true, "scope_value": true, "actions": true, "ttl_seconds": true, "decided_at": true,
	"decided_by": true, "decision_note": true, "expires_at": true, "claimed_at": true, "token_hash": true,
	"token_prefix": true, "revoked_at": true, "revoked_by": true, "revoke_reason": true,
	"last_used_at": true, "use_count": true, "decided_via": true,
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

// emptyJSONValue reports whether v, decoded from JSON, is an empty default: null, false, 0, "",
// [] or {}.
func emptyJSONValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case float64:
		return x == 0
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

// unfamiliarAgentTokenColumns is the sorted names of row's columns the review does not know that
// hold anything but an empty default.
func unfamiliarAgentTokenColumns(row map[string]any) []string {
	var out []string
	for k, v := range row {
		if !agentTokenKnownColumns[k] && !emptyJSONValue(v) {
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
		return s == AgentTokenScopeAll || s == AgentTokenScopeRepo || s == AgentTokenScopeWorkflow || s == AgentTokenScopeRun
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
// faithfully: unknown columns that are set, or an unknown scope or action. Empty when it can.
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
	_, _ = fmt.Fprintf(h, "%q|%q|%q|%q|%q|%q|%q|%q|%d|%d", t.ID, t.Status, t.RequestedHost, t.RequestedAgentID, t.Reason,
		t.RequestedScope, t.RequestedScopeValue, strings.Join(t.RequestedActions, ","), t.RequestedTTLSeconds,
		t.RequestExpiresAt.UnixMicro())
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// agentTokenScopeWithin reports whether granting scope (value) stays within the scope asked for
// (reqScope, reqValue): the same, or narrower. A run scope is narrower than a workflow scope only
// for a run of that workflow (runWorkflow), and than a repo scope only for a run that works in
// that repository (runRepo, canonical, "" when it has selected none).
func agentTokenScopeWithin(reqScope, reqValue, scope, value, runWorkflow, runRepo string) bool {
	switch reqScope {
	case AgentTokenScopeAll:
		return scope == AgentTokenScopeAll || scope == AgentTokenScopeRepo || scope == AgentTokenScopeWorkflow || scope == AgentTokenScopeRun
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
		case AgentTokenScopeRun:
			return runWorkflow != "" && strings.EqualFold(runWorkflow, reqValue)
		}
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
// AgentTokenVersion the panel showed. Scope, ScopeValue, Actions and TTL left empty keep what was
// asked; set, they may only narrow it.
type AgentTokenInlineDecision struct {
	Version    string
	Scope      string
	ScopeValue string
	Actions    []string
	TTL        string
	Note       string
}

// DecideAgentTokenInline approves or denies (action) account's pending request id from the inline
// panel, by (the account, whose password the caller has checked). It refuses a request that is
// not the version shown (ErrAgentTokenChanged), not pending, holding a permission this code does
// not know, or a grant wider than what was asked.
func (e *Engine) DecideAgentTokenInline(ctx context.Context, account int64, id, by, action string, d AgentTokenInlineDecision) (AgentToken, error) {
	if action != "approve" && action != "deny" {
		return AgentToken{}, bad("unknown decision %q: want approve or deny", action)
	}
	now := e.Now().UTC()
	note := strings.TrimSpace(d.Note)
	if len(note) > maxAgentTokenReasonLen {
		return AgentToken{}, bad("note must be at most %d characters", maxAgentTokenReasonLen)
	}
	var out AgentToken
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		t, err := e.lockAgentToken(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if strings.TrimSpace(d.Version) == "" || d.Version != AgentTokenVersion(t) {
			return ErrAgentTokenChanged
		}
		if err := pendingAgentToken(t, now); err != nil {
			return err
		}
		if action == "deny" {
			out, err = scanAgentToken(tx.QueryRow(ctx, `UPDATE agent_approval_tokens SET status = 'denied', decided_at = $3,
				decided_by = $4, decision_note = $5, decided_via = $6
				WHERE id = $1 AND account_id = $2 RETURNING `+agentTokenColumns,
				t.ID, account, now, by, note, AgentTokenDecidedInMCPCard))
			return err
		}
		unknown, err := agentTokenUnfamiliarTx(ctx, tx, t)
		if err != nil {
			return err
		}
		if len(unknown) > 0 {
			return fmt.Errorf("%w (%s): decide it in Intelligence", ErrAgentTokenUnfamiliar, strings.Join(unknown, ", "))
		}
		scope, value := t.RequestedScope, t.RequestedScopeValue
		if s := strings.ToLower(strings.TrimSpace(d.Scope)); s != "" {
			scope, value = s, d.ScopeValue
		}
		if scope, value, err = normalizeAgentTokenScope(ctx, tx, account, scope, value); err != nil {
			return err
		}
		var runWorkflow, runRepo string
		if scope == AgentTokenScopeRun {
			var repo, repoURL string
			if err := tx.QueryRow(ctx, `SELECT workflow_id::text, coalesce(repo, ''), coalesce(repo_url, '') FROM workflow_runs
				WHERE id = $1 AND account_id = $2`, value, account).Scan(&runWorkflow, &repo, &repoURL); err != nil {
				return err
			}
			runRepo = runAgentTokenRepo(repo, repoURL)
		}
		if !agentTokenScopeWithin(t.RequestedScope, t.RequestedScopeValue, scope, value, runWorkflow, runRepo) {
			return fmt.Errorf("%w: the scope asked for is %s, not %s", ErrAgentTokenTooWide,
				AgentTokenScopeLabel(t.RequestedScope, t.RequestedScopeValue), AgentTokenScopeLabel(scope, value))
		}
		actions := t.RequestedActions
		if len(d.Actions) > 0 {
			if actions, err = normalizeAgentTokenActions(d.Actions); err != nil {
				return err
			}
		}
		if !agentTokenActionsWithin(t.RequestedActions, actions) {
			return fmt.Errorf("%w: the actions asked for are %s, not %s", ErrAgentTokenTooWide,
				strings.Join(t.RequestedActions, ", "), strings.Join(actions, ", "))
		}
		ttl := t.RequestedTTLSeconds
		if strings.TrimSpace(d.TTL) != "" {
			if ttl, err = normalizeAgentTokenTTL(d.TTL, now); err != nil {
				return err
			}
		}
		if ttl > t.RequestedTTLSeconds {
			return fmt.Errorf("%w: the lifetime asked for is %s, not %s", ErrAgentTokenTooWide,
				time.Duration(t.RequestedTTLSeconds)*time.Second, time.Duration(ttl)*time.Second)
		}
		out, err = approveAgentTokenTx(ctx, tx, account, t.ID, scope, value, actions, ttl, now, by, note, AgentTokenDecidedInMCPCard)
		return err
	})
	return out, err
}

func approveAgentTokenTx(ctx context.Context, tx pgx.Tx, account int64, id, scope, value string, actions []string, ttl int, now time.Time, by, note, via string) (AgentToken, error) {
	return scanAgentToken(tx.QueryRow(ctx, `UPDATE agent_approval_tokens
		SET status = 'approved', scope = $3, scope_value = $4, actions = $5, ttl_seconds = $6,
		    decided_at = $7, decided_by = $8, decision_note = $9, decided_via = $10,
		    expires_at = $7::timestamptz + ($6::int * interval '1 second')
		WHERE id = $1 AND account_id = $2 RETURNING `+agentTokenColumns,
		id, account, scope, value, actions, ttl, now, by, note, via))
}

// RecordAgentTokenInlineAttempt records one decision tried in the inline panel (README, Agent
// approval tokens): outcome approved, denied, bad_password, locked or refused, with why.
func (e *Engine) RecordAgentTokenInlineAttempt(ctx context.Context, account int64, id, action, outcome, detail string) error {
	if len(detail) > 500 {
		detail = detail[:500]
	}
	_, err := e.p.Exec(ctx, `INSERT INTO agent_token_inline_attempts (token_id, account_id, action, outcome, detail, at)
		SELECT id, account_id, $3, $4, $5, $6 FROM agent_approval_tokens WHERE id = $1 AND account_id = $2`,
		id, account, action, outcome, detail, e.Now())
	return err
}

// AgentTokenInlinePasswordFailures is how many wrong passwords the account's inline panels took
// since since: the panel stops taking passwords past MaxAgentTokenInlinePasswordFailures.
func (e *Engine) AgentTokenInlinePasswordFailures(ctx context.Context, account int64, since time.Time) (int, error) {
	var n int
	err := e.p.QueryRow(ctx, `SELECT count(*) FROM agent_token_inline_attempts
		WHERE account_id = $1 AND outcome = 'bad_password' AND at > $2`, account, since).Scan(&n)
	return n, err
}

// Wrong passwords the inline panels of one account take in AgentTokenInlineFailureWindow before
// they refuse every decision (the /agent-tokens page still works).
const (
	MaxAgentTokenInlinePasswordFailures = 5
	AgentTokenInlineFailureWindow       = 15 * time.Minute
)
