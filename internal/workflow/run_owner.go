package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// BotOwnerWaitTimeout is how long a bot-owned run may wait on its bot before falling back to
// Zach's Needs you list so no run can be lost by hiding it.
const BotOwnerWaitTimeout = 12 * time.Hour

// AgentTokenEscalate is the run action a bot or agent uses to explicitly escalate a waiting ask
// or sign-off to Zach.
const AgentTokenEscalate = "escalate"

// OwnerOnlyBlockedBy reports whether a --blocked-by reason requires the account owner (Zach)
// rather than a bot owner.
func OwnerOnlyBlockedBy(by string) bool {
	switch strings.ToLower(strings.TrimSpace(by)) {
	case "credential", "money", "destructive", "security":
		return true
	}
	return false
}

type ownerBotContext struct {
	ID   string
	Slug string
}

type ownerBotKey struct{}

func withOwnerBot(ctx context.Context, botID, botSlug string) context.Context {
	if botID == "" && botSlug == "" {
		return ctx
	}
	return context.WithValue(ctx, ownerBotKey{}, ownerBotContext{ID: botID, Slug: botSlug})
}

func ownerBotFrom(ctx context.Context) (string, string) {
	if v, ok := ctx.Value(ownerBotKey{}).(ownerBotContext); ok {
		return v.ID, v.Slug
	}
	return "", ""
}

// resolveBotOwnerTx resolves the owning bot (id and slug) for a run or run proposal from an
// explicit bot ID (e.g. a bot agent session's bot_id) or actor references such as "bot:<slug>"
// or a Paseo agent ID recorded on a bot turn. Returns ("", "", nil) when no bot matches.
func resolveBotOwnerTx(ctx context.Context, tx pgx.Tx, account int64, explicitBotID string, refs ...string) (string, string, error) {
	if uuidRe.MatchString(explicitBotID) {
		var id, slug string
		err := tx.QueryRow(ctx, `SELECT id::text, slug FROM bots WHERE id = $1 AND account_id = $2`, explicitBotID, account).Scan(&id, &slug)
		if err == nil {
			return id, slug, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", "", err
		}
	}
	for _, raw := range refs {
		ref := strings.TrimSpace(raw)
		if ref == "" {
			continue
		}
		if slug, ok := strings.CutPrefix(strings.ToLower(ref), "bot:"); ok && slug != "" {
			var id, foundSlug string
			err := tx.QueryRow(ctx, `SELECT id::text, slug FROM bots WHERE account_id = $1 AND slug = $2 AND deleted_at IS NULL`, account, slug).Scan(&id, &foundSlug)
			if err == nil {
				return id, foundSlug, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return "", "", err
			}
			continue
		}
		var id, slug string
		err := tx.QueryRow(ctx, `SELECT b.id::text, b.slug FROM bot_turns bt JOIN bots b ON b.id = bt.bot_id
			WHERE bt.account_id = $1 AND bt.agent_id = $2 ORDER BY bt.created_at DESC LIMIT 1`, account, ref).Scan(&id, &slug)
		if err == nil {
			return id, slug, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", "", err
		}
	}
	return "", "", nil
}

// RunWaitQuerier is the subset of pgx.Tx and pgxpool.Pool needed by EvaluateRunWaitTarget.
type RunWaitQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// RunWaitParams holds the run fields needed to decide whether a waiting run belongs to its bot
// owner or to Zach (via escalation or safety fallback).
type RunWaitParams struct {
	AccountID        int64 // 0 when querying through an account's RLS reader pool
	RunID            string
	WorkflowID       string
	Repo             string
	RepoURL          string
	IsSignoff        bool
	OwnerBotID       string
	OwnerBotSlug     string
	AskBlockedBy     string
	EscalatedToOwner bool
	HasPendingSecret bool
	WaitedSince      time.Time // latest ask timestamp (or updated_at); zero if not yet waiting
}

// RunWaitTarget is the resolved waiting-on state for a run on an ask or sign-off.
type RunWaitTarget struct {
	// WaitingOn is "Zach" or the owning bot's display name.
	WaitingOn string
	// NeedsOwner is true when the run belongs in Zach's Needs you list, counts, and notifications.
	NeedsOwner bool
	// BotName is the owning bot's display name (or slug fallback), empty for Zach-owned runs.
	BotName string
	// FallbackNotice is non-empty when a bot-owned run fell back to Zach because the bot has not
	// answered (waited > 12h, bot deleted, bot paused, or no active session that can answer it).
	FallbackNotice string
}

// EvaluateRunWaitTarget determines who a waiting run is waiting on at time now:
//   - Zach-owned runs always wait on "Zach" (NeedsOwner = true).
//   - Bot-owned runs wait on the bot's display name (NeedsOwner = false), EXCEPT:
//   - asks with --blocked-by credential/money/destructive/security, pending secrets, or explicit
//     escalation go to Zach;
//   - safety fallbacks: if the bot is deleted, paused, has no active session that can answer this
//     run, or the run has waited more than 12 hours, it falls back to Zach with a FallbackNotice
//     saying which bot has not answered.
func EvaluateRunWaitTarget(ctx context.Context, q RunWaitQuerier, p RunWaitParams, now time.Time) (RunWaitTarget, error) {
	if p.OwnerBotID == "" && p.OwnerBotSlug == "" {
		return RunWaitTarget{WaitingOn: "Zach", NeedsOwner: true}, nil
	}

	botLabel := p.OwnerBotSlug
	var botExists, botDeleted bool
	var botStatus string
	if uuidRe.MatchString(p.OwnerBotID) {
		var name, slug string
		var err error
		if p.AccountID != 0 {
			err = q.QueryRow(ctx, `SELECT name, slug, status, deleted_at IS NOT NULL FROM bots WHERE id = $1 AND account_id = $2`,
				p.OwnerBotID, p.AccountID).Scan(&name, &slug, &botStatus, &botDeleted)
		} else {
			err = q.QueryRow(ctx, `SELECT name, slug, status, deleted_at IS NOT NULL FROM bots WHERE id = $1`,
				p.OwnerBotID).Scan(&name, &slug, &botStatus, &botDeleted)
		}
		if err == nil {
			botExists = true
			if strings.TrimSpace(name) != "" {
				botLabel = strings.TrimSpace(name)
			} else if slug != "" {
				botLabel = slug
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return RunWaitTarget{}, err
		}
	}
	if botLabel == "" {
		botLabel = "bot"
	}

	if p.EscalatedToOwner || OwnerOnlyBlockedBy(p.AskBlockedBy) || p.HasPendingSecret {
		return RunWaitTarget{WaitingOn: "Zach", NeedsOwner: true, BotName: botLabel}, nil
	}

	if !botExists || botDeleted || botStatus == "archived" {
		return RunWaitTarget{
			WaitingOn:      "Zach",
			NeedsOwner:     true,
			BotName:        botLabel,
			FallbackNotice: botLabel + " has not answered (bot is deleted)",
		}, nil
	}
	if botStatus == "paused" {
		return RunWaitTarget{
			WaitingOn:      "Zach",
			NeedsOwner:     true,
			BotName:        botLabel,
			FallbackNotice: botLabel + " has not answered (bot is paused)",
		}, nil
	}

	canAnswer, err := botHasActiveSessionForRun(ctx, q, p, now)
	if err != nil {
		return RunWaitTarget{}, err
	}
	if !canAnswer {
		return RunWaitTarget{
			WaitingOn:      "Zach",
			NeedsOwner:     true,
			BotName:        botLabel,
			FallbackNotice: botLabel + " has not answered (no active session that can answer this run)",
		}, nil
	}

	if !p.WaitedSince.IsZero() && now.Sub(p.WaitedSince) > BotOwnerWaitTimeout {
		return RunWaitTarget{
			WaitingOn:      "Zach",
			NeedsOwner:     true,
			BotName:        botLabel,
			FallbackNotice: botLabel + " has not answered in over 12 hours",
		}, nil
	}

	return RunWaitTarget{
		WaitingOn:  botLabel,
		NeedsOwner: false,
		BotName:    botLabel,
	}, nil
}

func botHasActiveSessionForRun(ctx context.Context, q RunWaitQuerier, p RunWaitParams, now time.Time) (bool, error) {
	if !uuidRe.MatchString(p.OwnerBotID) {
		return false, nil
	}
	var rows pgx.Rows
	var err error
	if p.AccountID != 0 {
		rows, err = q.Query(ctx, `SELECT scope, scope_value, coalesce(workflow_ids, '{}'::uuid[])::text[], coalesce(actions, '{}'::text[])
			FROM agent_approval_tokens
			WHERE bot_id = $1 AND account_id = $2 AND status = 'approved' AND claimed_at IS NOT NULL AND revoked_at IS NULL AND expires_at > $3`,
			p.OwnerBotID, p.AccountID, now)
	} else {
		rows, err = q.Query(ctx, `SELECT scope, scope_value, coalesce(workflow_ids, '{}'::uuid[])::text[], coalesce(actions, '{}'::text[])
			FROM agent_approval_tokens
			WHERE bot_id = $1 AND status = 'approved' AND claimed_at IS NOT NULL AND revoked_at IS NULL AND expires_at > $2`,
			p.OwnerBotID, now)
	}
	if err != nil {
		return false, err
	}
	defer rows.Close()

	needAction := AgentTokenInput
	if p.IsSignoff {
		needAction = AgentTokenApprove
	}
	for rows.Next() {
		var tok AgentToken
		if err := rows.Scan(&tok.Scope, &tok.ScopeValue, &tok.WorkflowIDs, &tok.Actions); err != nil {
			return false, err
		}
		if !tok.HasAction(needAction) {
			continue
		}
		if agentTokenScopeMatches(tok, p.RunID, p.WorkflowID, p.Repo, p.RepoURL) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// runWaitTargetTx loads the run's owner/ask/secret state inside tx and evaluates EvaluateRunWaitTarget.
func (e *Engine) runWaitTargetTx(ctx context.Context, tx pgx.Tx, r run) (RunWaitTarget, error) {
	var ownerBotID, ownerBotSlug, askBlockedBy, repoURL string
	var escalated bool
	var updatedAt time.Time
	if err := tx.QueryRow(ctx, `SELECT coalesce(owner_bot_id::text, ''), owner_bot_slug, ask_blocked_by, escalated_to_owner, coalesce(repo_url, ''), updated_at
		FROM workflow_runs WHERE id = $1`, r.ID).Scan(&ownerBotID, &ownerBotSlug, &askBlockedBy, &escalated, &repoURL, &updatedAt); err != nil {
		return RunWaitTarget{}, err
	}
	if ownerBotID == "" && ownerBotSlug == "" {
		return RunWaitTarget{WaitingOn: "Zach", NeedsOwner: true}, nil
	}
	var hasPendingSecret bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_run_secrets WHERE run_id = $1 AND status = 'pending')`, r.ID).Scan(&hasPendingSecret); err != nil {
		return RunWaitTarget{}, err
	}
	var waitedSince time.Time
	if r.Status == Waiting || r.Status == ParkedSignoff {
		var askAt *time.Time
		if err := tx.QueryRow(ctx, `SELECT max(at) FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, r.ID).Scan(&askAt); err != nil {
			return RunWaitTarget{}, err
		}
		if askAt != nil {
			waitedSince = *askAt
		} else {
			waitedSince = updatedAt
		}
	}
	isSignoff := r.Status == ParkedSignoff || (r.Step >= 0 && r.Step < len(r.Def.Steps) && (r.Def.Steps[r.Step].Kind == KindSignoff || r.Def.Steps[r.Step].RequireHumanSignoff))
	return EvaluateRunWaitTarget(ctx, tx, RunWaitParams{
		AccountID:        r.Account,
		RunID:            r.ID,
		WorkflowID:       r.WorkflowID,
		Repo:             r.Repo,
		RepoURL:          repoURL,
		IsSignoff:        isSignoff,
		OwnerBotID:       ownerBotID,
		OwnerBotSlug:     ownerBotSlug,
		AskBlockedBy:     askBlockedBy,
		EscalatedToOwner: escalated,
		HasPendingSecret: hasPendingSecret,
		WaitedSince:      waitedSince,
	}, e.Now())
}

// escalateWithAgentToken explicitly escalates a waiting/parked_signoff run to Zach, updating
// activity_waiting_on to "Zach" and sending Zach the ask notification.
func (e *Engine) escalateWithAgentToken(ctx context.Context, t AgentToken, runID, reason, agentID string) error {
	reason = strings.TrimSpace(reason)
	if len(reason) > 2000 {
		return bad("escalation reason is longer than 2000 bytes")
	}
	if strings.ContainsRune(reason, 0) {
		return bad("escalation reason cannot contain a NUL character")
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		if !agentTokenLive(cur, e.Now()) {
			return ErrAgentTokenInvalid
		}
		r, err := e.lockQueueAndRun(ctx, tx, cur.Account, runID)
		if err != nil {
			return err
		}
		var repoURL, ownerBotID, summary, note string
		if err := tx.QueryRow(ctx, `SELECT coalesce(repo_url, ''), coalesce(owner_bot_id::text, ''), task_summary, note FROM workflow_runs WHERE id = $1`, r.ID).Scan(&repoURL, &ownerBotID, &summary, &note); err != nil {
			return err
		}
		ownsRun := cur.BotID != "" && cur.BotID == ownerBotID
		if !ownsRun && !agentTokenScopeMatches(cur, r.ID, r.WorkflowID, r.Repo, repoURL) {
			return forbidden("this run is outside the agent approval token's scope (%s)", AgentTokenScopeLabel(cur.Scope, cur.ScopeValue))
		}
		if r.Status != Waiting && r.Status != ParkedSignoff {
			return conflict("this run is %s, not waiting on an ask or sign-off", r.Status)
		}
		now := e.Now()
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET escalated_to_owner = true, escalated_reason = $2, updated_at = $3 WHERE id = $1`, r.ID, reason, now); err != nil {
			return err
		}
		evText := reason
		if evText == "" {
			evText = "Escalated to Zach"
		}
		actx := withAgentTokenActor(ctx, agentTokenActor{TokenID: cur.ID, AgentID: agentID})
		if err := e.event(actx, tx, r, "escalate", ptr(r.Step), nil, evText); err != nil {
			return err
		}
		if err := e.refreshActivity(ctx, tx, r); err != nil {
			return err
		}
		label := runPushLabel(summary, r.Title)
		pushNote := note
		if reason != "" {
			pushNote = reason + "\n\n" + note
		}
		p := askPush(r.Account, r.ID, label, pushNote)
		p.msg.SuppressAndroidBrowserIfSSE = e.recordRunNotification(ctx, tx, r.Account, r.ID, "workflow_ask", label, p.msg)
		if e.Push != nil {
			addPush(ctx, p)
		}
		if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, cur.ID, now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO agent_approval_token_uses (token_id, account_id, run_id, workflow_id, action, agent_id, at, allowed, bot_turn_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8)`, cur.ID, cur.Account, r.ID, r.WorkflowID, AgentTokenEscalate, agentID, now, botTurnOf(ctx))
		return err
	})
	if err != nil {
		var runRef, wfRef any
		if uuidRe.MatchString(runID) {
			var wf string
			if qerr := e.p.QueryRow(ctx, `SELECT workflow_id::text FROM workflow_runs WHERE id = $1 AND account_id = $2`, runID, t.Account).Scan(&wf); qerr == nil {
				runRef, wfRef = runID, wf
			}
		}
		return e.recordAgentTokenRefusal(ctx, t, AgentTokenEscalate, agentID, runRef, wfRef, "", err, "no such run in this account")
	}
	flushPushes()
	return nil
}

// waitsOnPerson reports whether r, live, waits on Zach or its owning bot: it is on an ask, parked
// for sign-off or at a sign-off step.
func waitsOnPerson(r run) bool {
	return r.Status == Waiting || r.Status == ParkedSignoff ||
		(r.Step >= 0 && r.Step < len(r.Def.Steps) && r.Def.Steps[r.Step].Kind == KindSignoff)
}

// botOwnedLive selects the bot-owned runs whose wait target may change without a move of theirs.
const botOwnedLive = `SELECT id::text FROM workflow_runs
	WHERE (owner_bot_id IS NOT NULL OR owner_bot_slug <> '')
	  AND status IN ('waiting', 'parked_signoff', 'running', 'stalled')`

// ReconcileBotWaitFallbacks refreshes workflow_runs.activity_waiting_on for live bot-owned runs
// whose effective wait target changed (for example after 12 hours, or when a bot is deleted,
// paused, or loses its active session).
func (e *Engine) ReconcileBotWaitFallbacks(ctx context.Context) error {
	return e.refreshRunsWaitingOn(ctx, botOwnedLive+" ORDER BY id")
}

// RefreshBotWaitingRuns updates workflow_runs.activity_waiting_on for live runs owned by the bot
// botRef names (its id or slug) after a bot state change (pause, resume, delete).
func (e *Engine) RefreshBotWaitingRuns(ctx context.Context, account int64, botRef string) error {
	return e.refreshRunsWaitingOn(ctx, botOwnedLive+` AND account_id = $1 AND (owner_bot_id::text = $2 OR owner_bot_slug = $2) ORDER BY id`,
		account, strings.TrimSpace(botRef))
}

// refreshRunsWaitingOn refreshes each run query selects in a transaction of its own, so one that
// fails holds up no other.
func (e *Engine) refreshRunsWaitingOn(ctx context.Context, query string, args ...any) error {
	rows, err := e.p.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.refreshWaitingOnTx(ctx, tx, id) }); err != nil {
			failures = append(failures, fmt.Errorf("run %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

// refreshBotWaitingRunsTx is RefreshBotWaitingRuns inside tx, which ends the bot's session.
func (e *Engine) refreshBotWaitingRunsTx(ctx context.Context, tx pgx.Tx, account int64, botID string) error {
	rows, err := tx.Query(ctx, botOwnedLive+` AND account_id = $1 AND owner_bot_id::text = $2 ORDER BY id`, account, botID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := e.refreshWaitingOnTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// refreshWaitingOnTx records who run id waits on now, if it waits on a person. It leaves any other
// wait alone: what a running run's orchestrator reported, or model quota. A run locked by a move is
// skipped (the move records its own wait, and the next sweep catches the rest), so refreshing
// several runs in one transaction cannot deadlock.
func (e *Engine) refreshWaitingOnTx(ctx context.Context, tx pgx.Tx, id string) error {
	r, err := scanRun(tx.QueryRow(ctx, runSelect+`WHERE r.id = $1 AND r.status IN ('waiting', 'parked_signoff', 'running', 'stalled') FOR UPDATE OF r SKIP LOCKED`, id))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil || !waitsOnPerson(r) {
		return err
	}
	target, err := e.runWaitTargetTx(ctx, tx, r)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET activity_waiting_on = $2
		WHERE id = $1 AND activity_waiting_on NOT IN ($2, $3)`, r.ID, target.WaitingOn, ModelQuotaWaitingOn)
	return err
}
