package bot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// advanceGoals promotes the oldest queued goal for any active bot with no running goal, and
// enqueues the next goal turn for any active/auditing goal whose thread is idle and whose
// next_round_after has passed (calling wakeIn when one is due soon). A goal the bot made itself
// waits for the turn that made it, which may still be at work on it.
func (e *Engine) advanceGoals(ctx context.Context) error {
	now := e.Store.now()
	// 1. Promote oldest queued goal for active bots without an active/auditing goal.
	rows, err := e.Store.DB.Query(ctx, `SELECT DISTINCT g.bot_id::text, g.account_id
		FROM bot_goals g JOIN bots b ON b.id = g.bot_id
		WHERE g.status = 'queued' AND b.status = 'active' AND b.deleted_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM bot_goals r WHERE r.bot_id = g.bot_id AND r.status IN ('active', 'auditing'))
		LIMIT $1`, engineBatch)
	if err != nil {
		return err
	}
	type botRef struct {
		botID   string
		account int64
	}
	toPromote, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (botRef, error) {
		var x botRef
		return x, r.Scan(&x.botID, &x.account)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, ref := range toPromote {
		if err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			if err := lockBot(ctx, tx, ref.botID); err != nil {
				return nil, err
			}
			g, err := promoteNextGoalTx(ctx, tx, ref.account, ref.botID, now)
			if err != nil || g == nil {
				return nil, err
			}
			return nil, publish(ctx, tx, ref.account, ref.botID)
		}); err != nil {
			errs = append(errs, fmt.Errorf("promote goal for bot %s: %w", ref.botID, err))
		}
	}

	// 2. Schedule next round for active/auditing goals whose thread has no queued/active/unsettled turn
	// (another's turn that waits to be tried again holds no goal up).
	grows, err := e.Store.DB.Query(ctx, `SELECT g.id::text, g.account_id, g.bot_id::text, g.next_round_after
		FROM bot_goals g JOIN bots b ON b.id = g.bot_id
		WHERE g.status IN ('active', 'auditing') AND b.status = 'active' AND b.deleted_at IS NULL
		  AND NOT `+goalBusy("$2")+`
		LIMIT $1`, engineBatch, now)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	type schedCand struct {
		goalID  string
		account int64
		botID   string
		after   *time.Time
	}
	cands, err := pgx.CollectRows(grows, func(r pgx.CollectableRow) (schedCand, error) {
		var c schedCand
		return c, r.Scan(&c.goalID, &c.account, &c.botID, &c.after)
	})
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, c := range cands {
		if c.after != nil && c.after.After(now) {
			e.wakeIn(c.after.Sub(now))
			continue
		}
		if err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			b, err := loadBot(ctx, tx, c.account, c.botID, true)
			if err != nil || b.Status != StatusActive {
				return nil, err
			}
			g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE id = $1::uuid FOR UPDATE`, c.goalID))
			if err != nil {
				return nil, err
			}
			if g.Status != GoalActive && g.Status != GoalAuditing {
				return nil, nil
			}
			if g.NextRoundAfter != nil && g.NextRoundAfter.After(now) {
				e.wakeIn(g.NextRoundAfter.Sub(now))
				return nil, nil
			}
			var busy bool
			if err := tx.QueryRow(ctx, `SELECT `+goalBusy("$2")+` FROM bot_goals g WHERE g.id = $1::uuid`, g.ID, now).Scan(&busy); err != nil || busy {
				return nil, err
			}
			if _, err := enqueueGoalTurnTx(ctx, tx, c.account, g, "goal-engine", now); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_goals SET next_round_after = NULL, updated_at = $2 WHERE id = $1::uuid`, g.ID, now); err != nil {
				return nil, err
			}
			return nil, publish(ctx, tx, c.account, b.ID)
		}); err != nil {
			errs = append(errs, fmt.Errorf("schedule goal %s: %w", c.goalID, err))
		}
	}
	return errors.Join(errs...)
}

// postGoalNoticeMessageTx posts a concise bot message into the goal's thread when the turn did not
// already post one (or for auto-pause notices).
func postGoalNoticeMessageTx(ctx context.Context, tx pgx.Tx, account int64, g Goal, turnID, body string, now time.Time) error {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil
	}
	var turnRef any
	if turnID != "" {
		turnRef = turnID
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id, created_at)
		VALUES ($1, $2::uuid, $3::uuid, 'bot', 'bot', 'goal-engine', $4, $5, $6)`,
		account, g.BotID, g.ThreadID, clipText(body, maxMessageBytes), turnRef, now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_threads SET last_message_at = $2 WHERE id = $1::uuid`, g.ThreadID, now)
	return err
}

// goalNoteTx tells the bot's main chat, or with OwnerMain its background thread, in one line that links to
// goal g's thread, what became of it: what ("Started", "Finished", ...) and detail. A goal working there needs none.
func goalNoteTx(ctx context.Context, tx pgx.Tx, b Bot, g Goal, what, detail string, now time.Time) error {
	if g.ThreadID == b.DefaultThreadID || g.ThreadID == b.workThread() {
		return nil
	}
	body := fmt.Sprintf("%s goal [%s](%s)", what, linkText(g.Title), threadURL(b, g.ThreadID))
	if detail = oneLineText(detail); detail != "" {
		body += ": " + clipText(detail, maxGoalNoteRunes)
	}
	g.ThreadID = b.workThread()
	return postGoalNoticeMessageTx(ctx, tx, b.Account, g, "", body, now)
}

// maxGoalNoteRunes keeps a goal's note in the main chat short: its thread has the whole.
const maxGoalNoteRunes = 240

// linkText is s as the text of a Markdown link.
func linkText(s string) string {
	return strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`, "`", "\\`", `*`, `\*`, `_`, `\_`, `<`, `\<`).Replace(oneLineText(s))
}

// threadURL is where bot b's thread is read: its page for the main chat (or no thread).
func threadURL(b Bot, thread string) string {
	if thread == "" || thread == b.DefaultThreadID {
		return "/bots/" + b.Slug
	}
	return "/bots/" + b.Slug + "?thread=" + thread
}

// messageURL is threadURL with ?message=<id> (or &message=<id>) when msgID > 0.
func messageURL(b Bot, thread string, msgID int64) string {
	u := threadURL(b, thread)
	if msgID <= 0 {
		return u
	}
	if strings.Contains(u, "?") {
		return fmt.Sprintf("%s&message=%d", u, msgID)
	}
	return fmt.Sprintf("%s?message=%d", u, msgID)
}

// settleGoalTurnTx applies the goal state machine when a goal turn (or a turn that recorded a
// goal checkpoint after self-creating a goal) finishes. notified is true only when settleGoalTurnTx
// already emitted its own goal alert (auto-pause, complete, or needs_input), so settleTurn skips
// a duplicate reply notice in those cases while still notifying of replies to the owner.
func (e *Engine) settleGoalTurnTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, t Turn, now time.Time) (notified bool, pushes []pending, kick bool, err error) {
	goalID := ""
	if t.GoalID != nil && *t.GoalID != "" {
		goalID = *t.GoalID
	}
	// Check if this turn recorded a checkpoint (even for a self-created goal on a message/routine turn).
	var cpGoalID, decision, cpReason, cpSummary string
	var cpMadeProgress bool
	hasCheckpoint := false
	err = tx.QueryRow(ctx, `SELECT goal_id::text, decision, made_progress, reason, summary
		FROM bot_goal_events WHERE turn_id = $1::uuid AND kind = 'checkpoint'
		ORDER BY id DESC LIMIT 1`, t.ID).Scan(&cpGoalID, &decision, &cpMadeProgress, &cpReason, &cpSummary)
	switch {
	case err == nil:
		hasCheckpoint = true
		if goalID == "" {
			goalID = cpGoalID
		}
	case !errors.Is(err, pgx.ErrNoRows):
		return false, nil, false, err
	}
	if goalID == "" {
		return false, nil, false, nil
	}
	g, err := scanGoal(tx.QueryRow(ctx, `SELECT `+goalColumns+` FROM bot_goals WHERE id = $1::uuid FOR UPDATE`, goalID))
	if errors.Is(err, ErrNotFound) {
		return false, nil, false, nil
	}
	if err != nil {
		return false, nil, false, err
	}
	// Elapsed time and tokens for this turn.
	var deltaMs int64
	if t.StartedAt != nil && t.FinishedAt != nil {
		if d := t.FinishedAt.Sub(*t.StartedAt).Milliseconds(); d > 0 {
			deltaMs = d
		}
	}
	// Update elapsed_ms regardless of whether the goal was paused/canceled mid-turn.
	if deltaMs > 0 {
		g.ElapsedMs += deltaMs
		if _, err := tx.Exec(ctx, `UPDATE bot_goals SET elapsed_ms = $2, updated_at = $3 WHERE id = $1::uuid`, g.ID, g.ElapsedMs, now); err != nil {
			return false, nil, false, err
		}
	}
	// If the owner paused or canceled the goal while the turn was running, respect that state.
	if g.Status != GoalActive && g.Status != GoalAuditing {
		return false, nil, false, nil
	}

	phase := t.GoalPhase
	if phase == "" {
		if g.Status == GoalAuditing {
			phase = GoalPhaseAudit
		} else {
			phase = GoalPhaseWork
		}
	}

	// alertOwner tells the owner of something the goal needs them for: the turn's messages count as
	// unread even when its notice is held back or the turn already sent one.
	alertOwner := func(title, body string) error {
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET asked_owner = true WHERE id = $1`, t.ID); err != nil {
			return err
		}
		p, err := turnNoticeTx(ctx, tx, b, t.ID, g.ThreadID, "bot_alert", title, body, now)
		pushes = addPending(pushes, p)
		return err
	}
	pauseGoal := func(reason, eventKind, noticeMsg string) error {
		unansweredOwner, err := hasUnansweredOwnerMessageTx(ctx, tx, t)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_goals
			SET status = 'paused', round_count = $2, stall_count = $3, pause_reason = $4, pause_alerted_at = NULL, next_round_after = NULL, updated_at = $5
			WHERE id = $1::uuid`, g.ID, g.RoundCount, g.StallCount, reason, now); err != nil {
			return err
		}
		if err := insertGoalEventTx(ctx, tx, account, g.ID, g.BotID, t.ID, g.RoundCount, eventKind, "", false, reason, noticeMsg, now); err != nil {
			return err
		}
		if err := postGoalNoticeMessageTx(ctx, tx, account, g, t.ID, noticeMsg, now); err != nil {
			return err
		}
		if err := goalNoteTx(ctx, tx, b, g, "Paused", noticeMsg, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET asked_owner = true WHERE id = $1`, t.ID); err != nil {
			return err
		}
		told, sent, err := goalOutcomeTx(ctx, tx, b, t, g, goalPaused, noticeMsg, now)
		if err != nil {
			return err
		}
		if pushes = addPending(pushes, sent); told == toldBot || sent != nil || t.NotifyCount > 0 && !unansweredOwner {
			if _, err := tx.Exec(ctx, `UPDATE bot_goals SET pause_alerted_at = $2 WHERE id = $1::uuid`, g.ID, now); err != nil {
				return err
			}
			if t.RetryOfTurnID != nil {
				if _, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now); err != nil {
					return err
				}
			}
		} else {
			p, err := tryGoalPausedAlertTx(ctx, tx, account, g.ID, g.BotID, g.ThreadID, noticeMsg, UrgencyNormal, now)
			if err != nil {
				return err
			}
			if p != nil {
				if _, err := tx.Exec(ctx, `UPDATE bot_turns SET notify_count = notify_count + 1 WHERE id = $1`, t.ID); err != nil {
					return err
				}
				if t.RetryOfTurnID != nil {
					if _, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now); err != nil {
						return err
					}
				}
			}
			pushes = addPending(pushes, p)
		}
		return publish(ctx, tx, account, g.BotID)
	}

	// Case 5: No explicit checkpoint called before turn ended.
	if !hasCheckpoint {
		if t.Status == TurnFailed {
			var hasRetry bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns WHERE retry_of_turn_id = $1::uuid)`, t.ID).Scan(&hasRetry); err != nil {
				return false, nil, false, err
			}
			if hasRetry {
				// An automatic provider-error retry turn is already queued for this round; let it
				// decide whether the round succeeds or stalls instead of double-counting or pausing.
				return false, nil, false, nil
			}
			g.StallCount++
			if g.StallCount >= g.StallLimit {
				msg := fmt.Sprintf("Paused goal `%s` (**%s**) after %d failed/stalled rounds (%s). Use `/goal resume %s` to retry.",
					g.ID[:8], g.Title, g.StallCount, cmp.Or(t.Error, "turn failed"), g.ID[:8])
				if err := pauseGoal("turn_failed", "stalled", msg); err != nil {
					return false, nil, false, err
				}
				return true, pushes, false, nil
			}
			next := now.Add(goalFailedRetryGap)
			if _, err := tx.Exec(ctx, `UPDATE bot_goals SET stall_count = $2, next_round_after = $3, updated_at = $4 WHERE id = $1::uuid`,
				g.ID, g.StallCount, next, now); err != nil {
				return false, nil, false, err
			}
			e.wakeIn(goalFailedRetryGap)
			if !t.StartFailed {
				unansweredOwner, err := hasUnansweredOwnerMessageTx(ctx, tx, t)
				if err != nil {
					return false, nil, false, err
				}
				if unansweredOwner {
					_, isProv := DetectProviderError(t.Provider, t.Error)
					p, err := tryRetryFailedAlertTx(ctx, tx, account, t, cmp.Or(t.Error, "turn failed"), isProv, UrgencyNormal, now)
					if err != nil {
						return false, nil, false, err
					}
					pushes = addPending(pushes, p)
					return p != nil, pushes, true, publish(ctx, tx, account, g.BotID)
				}
			}
			return false, nil, true, publish(ctx, tx, account, g.BotID)
		}
		// Succeeded without calling checkpoint: count round and stall.
		g.RoundCount++
		g.StallCount++
		if err := insertGoalEventTx(ctx, tx, account, g.ID, g.BotID, t.ID, g.RoundCount, "checkpoint", GoalDecisionContinue, false, "no_checkpoint", "turn ended without goal checkpoint", now); err != nil {
			return false, nil, false, err
		}
		if g.StallCount >= g.StallLimit {
			msg := fmt.Sprintf("Paused goal `%s` (**%s**) after %d stalled rounds without a checkpoint. Use `/goal resume %s` to continue.",
				g.ID[:8], g.Title, g.StallCount, g.ID[:8])
			if err := pauseGoal("stalled", "stalled", msg); err != nil {
				return false, nil, false, err
			}
			return true, pushes, false, nil
		}
		if g.RoundCount >= g.MaxRounds {
			msg := fmt.Sprintf("Paused goal `%s` (**%s**) after reaching its %d-round budget. Use `/goal resume %s` to give it more rounds.",
				g.ID[:8], g.Title, g.MaxRounds, g.ID[:8])
			if err := pauseGoal("max_rounds_reached", "paused", msg); err != nil {
				return false, nil, false, err
			}
			return true, pushes, false, nil
		}
		next := now.Add(goalRoundGap)
		if _, err := tx.Exec(ctx, `UPDATE bot_goals SET round_count = $2, stall_count = $3, next_round_after = $4, updated_at = $5 WHERE id = $1::uuid`,
			g.ID, g.RoundCount, g.StallCount, next, now); err != nil {
			return false, nil, false, err
		}
		e.wakeIn(goalRoundGap)
		return false, nil, true, publish(ctx, tx, account, g.BotID)
	}

	// Explicit checkpoint transitions.
	switch decision {
	case GoalDecisionContinue:
		g.RoundCount++
		if !cpMadeProgress {
			g.StallCount++
		} else {
			g.StallCount = 0
		}
		if phase == GoalPhaseAudit {
			g.AuditDone = false
			if err := insertGoalEventTx(ctx, tx, account, g.ID, g.BotID, t.ID, g.RoundCount, "audit_failed", GoalDecisionContinue, cpMadeProgress, cpReason, cpSummary, now); err != nil {
				return false, nil, false, err
			}
		}
		if g.StallCount >= g.StallLimit {
			msg := fmt.Sprintf("Paused goal `%s` (**%s**) after %d consecutive rounds without forward progress. Last note: %s. Use `/goal resume %s` to continue.",
				g.ID[:8], g.Title, g.StallCount, oneLineText(clipText(cpSummary, 200)), g.ID[:8])
			if err := pauseGoal("stalled", "stalled", msg); err != nil {
				return false, nil, false, err
			}
			return true, pushes, false, nil
		}
		if g.RoundCount >= g.MaxRounds {
			msg := fmt.Sprintf("Paused goal `%s` (**%s**) after reaching its %d-round budget. Last note: %s. Use `/goal resume %s` to give it more rounds.",
				g.ID[:8], g.Title, g.MaxRounds, oneLineText(clipText(cpSummary, 200)), g.ID[:8])
			if err := pauseGoal("max_rounds_reached", "paused", msg); err != nil {
				return false, nil, false, err
			}
			return true, pushes, false, nil
		}
		next := now.Add(goalRoundGap)
		if _, err := tx.Exec(ctx, `UPDATE bot_goals
			SET status = 'active', round_count = $2, stall_count = $3, audit_done = $4, next_round_after = $5, updated_at = $6
			WHERE id = $1::uuid`, g.ID, g.RoundCount, g.StallCount, g.AuditDone, next, now); err != nil {
			return false, nil, false, err
		}
		e.wakeIn(goalRoundGap)
		return false, nil, true, publish(ctx, tx, account, g.BotID)

	case GoalDecisionAudit:
		g.RoundCount++
		g.StallCount = 0
		next := now.Add(goalAuditGap)
		if _, err := tx.Exec(ctx, `UPDATE bot_goals
			SET status = 'auditing', round_count = $2, stall_count = 0, next_round_after = $3, updated_at = $4
			WHERE id = $1::uuid`, g.ID, g.RoundCount, next, now); err != nil {
			return false, nil, false, err
		}
		if err := insertGoalEventTx(ctx, tx, account, g.ID, g.BotID, t.ID, g.RoundCount, "audit_started", GoalDecisionAudit, true, "", "Entering mandatory self-audit round", now); err != nil {
			return false, nil, false, err
		}
		e.wakeIn(goalAuditGap)
		return false, nil, true, publish(ctx, tx, account, g.BotID)

	case GoalDecisionComplete:
		// Mandatory self-audit gate: a work round claiming complete enters auditing first.
		if phase != GoalPhaseAudit && !g.AuditDone {
			g.RoundCount++
			g.StallCount = 0
			next := now.Add(goalAuditGap)
			if _, err := tx.Exec(ctx, `UPDATE bot_goals
				SET status = 'auditing', round_count = $2, stall_count = 0, next_round_after = $3, updated_at = $4
				WHERE id = $1::uuid`, g.ID, g.RoundCount, next, now); err != nil {
				return false, nil, false, err
			}
			if err := insertGoalEventTx(ctx, tx, account, g.ID, g.BotID, t.ID, g.RoundCount, "audit_started", GoalDecisionComplete, true, "", "Work complete claimed; starting mandatory self-audit round", now); err != nil {
				return false, nil, false, err
			}
			e.wakeIn(goalAuditGap)
			return false, nil, true, publish(ctx, tx, account, g.BotID)
		}
		// Audit passed: complete the goal!
		g.RoundCount++
		if _, err := tx.Exec(ctx, `UPDATE bot_goals
			SET status = 'completed', round_count = $2, stall_count = 0, audit_done = true,
			    audit_summary = $3, next_round_after = NULL, completed_at = $4, updated_at = $4
			WHERE id = $1::uuid`, g.ID, g.RoundCount, clipText(cpSummary, maxGoalProgressBytes), now); err != nil {
			return false, nil, false, err
		}
		if err := insertGoalEventTx(ctx, tx, account, g.ID, g.BotID, t.ID, g.RoundCount, "audit_passed", GoalDecisionComplete, true, "", cpSummary, now); err != nil {
			return false, nil, false, err
		}
		if err := insertGoalEventTx(ctx, tx, account, g.ID, g.BotID, t.ID, g.RoundCount, "completed", GoalDecisionComplete, true, "", cpSummary, now); err != nil {
			return false, nil, false, err
		}
		if !t.Replied {
			finalMsg := fmt.Sprintf("Completed goal `%s` (**%s**): %s", g.ID[:8], g.Title, cpSummary)
			if err := postGoalNoticeMessageTx(ctx, tx, account, g, t.ID, finalMsg, now); err != nil {
				return false, nil, false, err
			}
		}
		if err := goalNoteTx(ctx, tx, b, g, "Finished", cpSummary, now); err != nil {
			return false, nil, false, err
		}
		told, p, err := goalOutcomeTx(ctx, tx, b, t, g, goalFinished, cpSummary, now)
		if err != nil {
			return false, nil, false, err
		}
		if told != toldNobody {
			pushes = addPending(pushes, p)
		} else if err := alertOwner(b.Name+": goal completed", fmt.Sprintf("%s — %s", g.Title, oneLineText(clipText(cpSummary, 240)))); err != nil {
			return false, nil, false, err
		}
		promoted, err := promoteNextGoalTx(ctx, tx, account, g.BotID, now)
		if err != nil {
			return false, nil, false, err
		}
		return true, pushes, promoted != nil, publish(ctx, tx, account, g.BotID)

	case GoalDecisionNeedsInput:
		g.RoundCount++
		blocked := cmp.Or(strings.TrimSpace(cpReason), cpSummary)
		if _, err := tx.Exec(ctx, `UPDATE bot_goals
			SET status = 'needs_input', round_count = $2, blocked_reason = $3, next_round_after = NULL, updated_at = $4
			WHERE id = $1::uuid`, g.ID, g.RoundCount, clipText(blocked, maxGoalProgressBytes), now); err != nil {
			return false, nil, false, err
		}
		if err := insertGoalEventTx(ctx, tx, account, g.ID, g.BotID, t.ID, g.RoundCount, "needs_input", GoalDecisionNeedsInput, true, blocked, cpSummary, now); err != nil {
			return false, nil, false, err
		}
		if !t.Replied {
			msg := fmt.Sprintf("Goal `%s` (**%s**) needs your input: %s", g.ID[:8], g.Title, blocked)
			if err := postGoalNoticeMessageTx(ctx, tx, account, g, t.ID, msg, now); err != nil {
				return false, nil, false, err
			}
		}
		if b.OwnerMain && g.ThreadID != b.DefaultThreadID {
			p, err := goalAsksTx(ctx, tx, b, t, g, blocked, now)
			if err != nil {
				return false, nil, false, err
			}
			return true, addPending(pushes, p), false, publish(ctx, tx, account, g.BotID)
		}
		held, err := proposalNoticeHeldTx(ctx, tx, account, "", g.Title+"\n"+blocked)
		if err != nil {
			return false, nil, false, err
		}
		if held {
			return true, pushes, false, publish(ctx, tx, account, g.BotID)
		}
		if err := goalNoteTx(ctx, tx, b, g, "Needs your input on", blocked, now); err != nil {
			return false, nil, false, err
		}
		if err := alertOwner(b.Name+": needs your input", fmt.Sprintf("%s — %s", g.Title, oneLineText(clipText(blocked, 240)))); err != nil {
			return false, nil, false, err
		}
		return true, pushes, false, publish(ctx, tx, account, g.BotID)
	}
	return false, nil, false, nil
}
