package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/webpush"
)

// AgentTokenEscalate is the run action a bot or agent uses to explicitly escalate a waiting ask
// or sign-off to Zach.
const AgentTokenEscalate = "escalate"

// AgentTokenCancel is the run action a bot (for runs it owns) or an agent (for runs its live
// approval token started) uses to cancel a run with a reason. It requires the existing launch
// action on the session/token and never widens it to any other run.
const AgentTokenCancel = "cancel"

// OwnerOnlyBlockedBy reports whether a --blocked-by reason requires the account owner (Zach)
// rather than a bot owner.
func OwnerOnlyBlockedBy(by string) bool {
	switch strings.ToLower(strings.TrimSpace(by)) {
	case "credential", "money", "destructive", "security":
		return true
	}
	return false
}

// ownerOnlyReasonIn is the --blocked-by reason in an ask's note that only Zach can answer, or "". It
// finds the line that askBlockedBy put there, also in the note of an ask that carries the first.
func ownerOnlyReasonIn(note string) string {
	for line := range strings.Lines(note) {
		line = strings.TrimSpace(line)
		for by, meaning := range blockedByMeaning {
			if OwnerOnlyBlockedBy(by) && line == blockedByText(by, meaning) {
				return by
			}
		}
	}
	return ""
}

// ownerOnlyAsk is why r's open ask is Zach's alone to answer (a reason of OwnerOnlyBlockedBy), or "".
// r is locked, so the ask cannot change before the answer is written. workflow_runs.ask_blocked_by
// alone does not say: a message that wakes the run, or an approval with a hold, clears it while an
// ask ahead is still open or the approval can still be taken back. The ask's note keeps the reason.
func ownerOnlyAsk(ctx context.Context, tx pgx.Tx, r run) (string, error) {
	var by, note string
	if err := tx.QueryRow(ctx, `SELECT lower(btrim(ask_blocked_by)), note FROM workflow_runs WHERE id = $1`, r.ID).Scan(&by, &note); err != nil {
		return "", err
	}
	if OwnerOnlyBlockedBy(by) {
		return by, nil
	}
	if reason := ownerOnlyReasonIn(note); reason != "" {
		return reason, nil
	}
	ahead, err := openAheadAsk(ctx, tx, r.ID)
	if err != nil {
		return "", err
	}
	return ownerOnlyReasonIn(ahead.Note), nil
}

// onlyZachAnswers refuses an answer to r's open ask, the one it waits on or one made ahead, from anyone but
// Zach: when it asks for a secret, or is his alone (ownerOnlyAsk).
func onlyZachAnswers(ctx context.Context, tx pgx.Tx, r run) error {
	pending, err := pendingSecretNames(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		return conflict("this run asks for secret(s) %s only Zach can give: answer it on its page", quotedNames(pending))
	}
	switch by, err := ownerOnlyAsk(ctx, tx, r); {
	case err != nil:
		return err
	case by == "credential":
		return conflict("this run asks for a credential only Zach can give: answer it on its page")
	case by != "":
		return conflict("this run's ask is blocked by %s (%s), which only Zach can answer, on its page: nothing was sent", by, blockedByMeaning[by])
	}
	return nil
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

// RunWaitQuerier is what EvaluateRunWaitTarget reads with: a transaction, or an account's pool.
type RunWaitQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// RunWaitTarget is who a run's ask or sign-off waits on (workflow_run_waits).
type RunWaitTarget struct {
	// WaitingOn is "Zach", the owning bot's display name, "the agent that started it", or the run a
	// sign-off's approval is held for.
	WaitingOn string
	// HeldFor is that run's id, "" when the approval has no hold.
	HeldFor string
	// NeedsOwner is true when the run belongs in Zach's Needs you list, counts, and notifications.
	NeedsOwner bool
	// FallbackNotice is non-empty when a run fell back to Zach because its bot or agent has not
	// answered, or cannot.
	FallbackNotice string
}

// EvaluateRunWaitTarget is who an ask or sign-off of run runID waits on at time now, by the one rule
// in SQL (workflow_run_waits, which the needs_you and workflow_run_wait_status views read too):
//   - Zach's own runs wait on Zach;
//   - a bot's run waits on its bot, and a run that an agent started with an agent approval token waits
//     on that agent for 30 minutes, as long as the bot's session or the token can answer it;
//   - an approved run held for another run waits on that run, and on no person;
//   - asks with --blocked-by credential/money/destructive/security, pending secrets and explicit
//     escalations always go to Zach, and so does a bot's run after 12 hours.
func EvaluateRunWaitTarget(ctx context.Context, q RunWaitQuerier, runID string, now time.Time) (RunWaitTarget, error) {
	all, err := EvaluateRunWaitTargets(ctx, q, []string{runID}, now)
	if err != nil {
		return RunWaitTarget{}, err
	}
	t, ok := all[runID]
	if !ok {
		return RunWaitTarget{}, pgx.ErrNoRows
	}
	return t, nil
}

// EvaluateRunWaitTargets is EvaluateRunWaitTarget for several runs, by id, in one read.
func EvaluateRunWaitTargets(ctx context.Context, q RunWaitQuerier, runIDs []string, now time.Time) (map[string]RunWaitTarget, error) {
	rows, err := q.Query(ctx, `SELECT w.run_id::text, w.owner_answers, w.bot_name, w.fallback_notice, w.waiting_on,
		coalesce((SELECT c.hold_run_id::text FROM signoff_changes c WHERE c.run_id = w.run_id AND c.hold_state = 'waiting'), '')
		FROM workflow_run_waits($2) w WHERE w.run_id = ANY($1::uuid[])`, runIDs, now)
	if err != nil {
		return nil, err
	}
	all := make(map[string]RunWaitTarget, len(runIDs))
	var id, name, waitingOn string
	var t RunWaitTarget
	_, err = pgx.ForEachRow(rows, []any{&id, &t.NeedsOwner, &name, &t.FallbackNotice, &waitingOn, &t.HeldFor}, func() error {
		switch {
		case t.HeldFor != "" && !t.NeedsOwner:
			t.WaitingOn = waitingOn
		case t.NeedsOwner:
			t.WaitingOn = "Zach"
		case name != "":
			t.WaitingOn = name
		default:
			t.WaitingOn = "the agent that started it"
		}
		all[id] = t
		return nil
	})
	return all, err
}

// alertAskTx tells Zach that run r waits for an answer to note, and records that it did. The same ask
// tells him once, however often the run comes back to wait on it (an ask ahead, when its step is
// reached), as long as that notice stands. Escalated, it tells him again, but not twice in the same
// words. The caller has locked r, so two alerts of one ask do not race.
func (e *Engine) alertAskTx(ctx context.Context, tx pgx.Tx, r run, note string, escalated bool) error {
	var summary string
	var ask int64
	if err := tx.QueryRow(ctx, `UPDATE workflow_runs SET ask_alerted_at = $2 WHERE id = $1
		RETURNING task_summary, coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = $1 AND e.kind = 'ask'), 0)`, r.ID, e.Now()).Scan(&summary, &ask); err != nil {
		return err
	}
	label := runPushLabel(summary, r.Title)
	p := askPush(r.Account, r.ID, label, note)
	// A notice that was closed, or is about to be (webpush.CloseCards), since the run was answered or approved
	// after this ask, tells him nothing any more.
	var told bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM notification_events WHERE ask_event_id = $1 AND kind = 'workflow_ask'
			AND card_closed_at IS NULL AND (NOT $2 OR ask_escalated AND body = $3))
		AND NOT EXISTS (SELECT 1 FROM workflow_run_events WHERE run_id = $4 AND id > $1 AND kind IN ('reply', 'denied', 'signoff_approved'))`,
		ask, escalated, strings.TrimSpace(p.msg.Body), r.ID).Scan(&told); err != nil || told {
		return err
	}
	if !escalated { // the new notice stands for the ask now (notification_events_ask_once); the old one keeps it as its card_revision
		if _, err := tx.Exec(ctx, `UPDATE notification_events SET ask_event_id = NULL WHERE ask_event_id = $1 AND NOT ask_escalated`, ask); err != nil {
			return err
		}
	}
	p.msg.SuppressAndroidBrowserIfSSE = e.recordRunNotification(ctx, tx, r.Account, r.ID, label, &p.msg,
		webpush.NotificationEvent{Kind: "workflow_ask", AskEventID: ask, AskEscalated: escalated})
	if e.Push != nil {
		addPush(ctx, p)
	}
	return nil
}

// agentAsksDue selects the runs whose ask was left to the agent that started them, and is Zach's now:
// its 30 minutes are over, or its token no longer lets it answer.
const agentAsksDue = `SELECT r.id::text FROM workflow_runs r JOIN workflow_run_waits($1) w ON w.run_id = r.id
	WHERE r.status = 'waiting' AND r.agent_token_id IS NOT NULL AND r.owner_bot_id IS NULL AND r.owner_bot_slug = ''
	  AND w.needs_owner AND (r.ask_alerted_at IS NULL OR r.ask_alerted_at < w.waited_since)`

// SendAgentAskAlerts alerts Zach, once each, of the asks that agentAsksDue selects.
func (e *Engine) SendAgentAskAlerts(ctx context.Context) error {
	rows, err := e.p.Query(ctx, agentAsksDue, e.Now())
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		pctx, flush := e.CollectPushes(ctx)
		err := pgx.BeginFunc(pctx, e.p, func(tx pgx.Tx) error {
			// answered meanwhile, or locked by a move: the next pass looks again
			r, err := scanRun(tx.QueryRow(pctx, runSelect+`WHERE r.id = $2 AND r.id::text IN (`+agentAsksDue+`) `+sweepLock, e.Now(), id))
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			var note string
			if err := tx.QueryRow(pctx, `SELECT note FROM workflow_runs WHERE id = $1`, id).Scan(&note); err != nil {
				return err
			}
			return e.alertAskTx(pctx, tx, r, note, false)
		})
		if err != nil {
			failures = append(failures, fmt.Errorf("run %s: %w", id, err))
			continue
		}
		flush()
	}
	return errors.Join(failures...)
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
		if err := r.checkAgentInput(agentID); err != nil {
			return err
		}
		var repoURL, ownerBotID, note string
		if err := tx.QueryRow(ctx, `SELECT coalesce(repo_url, ''), coalesce(owner_bot_id::text, ''), note FROM workflow_runs WHERE id = $1`, r.ID).Scan(&repoURL, &ownerBotID, &note); err != nil {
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
		if err := askUnchanged(ctx, tx, cur.Account, r.ID, now); err != nil {
			return err
		}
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
		pushNote := note
		if reason != "" {
			pushNote = reason + "\n\n" + note
		}
		if err := e.alertAskTx(ctx, tx, r, pushNote, true); err != nil {
			return err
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

// cancelWithAgentToken cancels a live run owned by the bot (for a bot session) or started by the
// live approval token (for an agent token), requiring the existing launch action.
// It records who and why on the cancel event, sends no notification, and keeps the branch.
func (e *Engine) cancelWithAgentToken(ctx context.Context, t AgentToken, runID, reason, agentID string) error {
	reason = strings.TrimSpace(reason)
	if err := validateCancelReason(reason); err != nil {
		return err
	}
	var endedTitle string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		cur, err := e.lockAgentToken(ctx, tx, t.Account, t.ID)
		if err != nil {
			return err
		}
		if !agentTokenLive(cur, e.Now()) {
			return ErrAgentTokenInvalid
		}
		if !cur.HasAction(AgentTokenLaunch) {
			return forbidden("this agent approval token does not allow %s (needed to cancel runs it owns or started; it allows %s)", AgentTokenLaunch, strings.Join(cur.Actions, ", "))
		}
		r, err := e.lockQueueAndRun(ctx, tx, cur.Account, runID)
		if err != nil {
			return err
		}
		if err := r.checkAgentInput(agentID); err != nil {
			return err
		}
		var ownerBotID, runTokenID string
		if err := tx.QueryRow(ctx, `SELECT coalesce(owner_bot_id::text, ''), coalesce(agent_token_id::text, '') FROM workflow_runs WHERE id = $1`, r.ID).Scan(&ownerBotID, &runTokenID); err != nil {
			return err
		}
		if cur.BotID != "" {
			if ownerBotID != cur.BotID {
				return forbidden("this bot can only cancel runs it owns")
			}
		} else {
			if ownerBotID != "" || runTokenID != cur.ID {
				return forbidden("this agent approval token can only cancel runs it started")
			}
		}
		endedTitle = runLabel(r)
		actx := withAgentTokenActor(ctx, agentTokenActor{TokenID: cur.ID, AgentID: agentID})
		if err := e.cancelRunTx(actx, tx, r, reason); err != nil {
			return err
		}
		now := e.Now()
		if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, cur.ID, now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO agent_approval_token_uses (token_id, account_id, run_id, workflow_id, action, agent_id, at, allowed, bot_turn_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8)`, cur.ID, cur.Account, r.ID, r.WorkflowID, AgentTokenCancel, agentID, now, botTurnOf(ctx))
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
		return e.recordAgentTokenRefusal(ctx, t, AgentTokenCancel, agentID, runRef, wfRef, "", err, "no such run in this account")
	}
	e.wakeWaitersBestEffort(ctx, t.Account, runID, endedTitle, Canceled)
	e.reconcileDependenciesBestEffort(ctx)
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

// ReconcileBotWaitFallbacks refreshes workflow_runs.activity_waiting_on for live runs of a bot, or
// that an agent started with its token, whose effective wait target changed (for example after 12
// hours, or when a bot is deleted, paused, or loses its active session).
func (e *Engine) ReconcileBotWaitFallbacks(ctx context.Context) error {
	return e.refreshRunsWaitingOn(ctx, `SELECT id::text FROM workflow_runs
		WHERE (owner_bot_id IS NOT NULL OR owner_bot_slug <> '' OR agent_token_id IS NOT NULL)
		  AND status IN ('waiting', 'parked_signoff', 'running', 'stalled') ORDER BY id`)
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
	r, err := scanRun(tx.QueryRow(ctx, runSelect+`WHERE r.id = $1 AND r.status IN ('waiting', 'parked_signoff', 'running', 'stalled') `+sweepLock, id))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil || !waitsOnPerson(r) {
		return err
	}
	target, err := EvaluateRunWaitTarget(ctx, tx, r.ID, e.Now())
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET activity_waiting_on = $2
		WHERE id = $1 AND activity_waiting_on NOT IN ($2, $3)`, r.ID, target.WaitingOn, ModelQuotaWaitingOn)
	return err
}
