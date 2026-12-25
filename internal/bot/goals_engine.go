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

// advanceGoals promotes the oldest queued goals of any active bot that runs fewer goals than it may (and puts
// back in the queue what runs past that, once its round is over), and
// enqueues the next goal turn for any active/auditing goal whose thread is idle and whose
// next_round_after has passed (calling wakeIn when one is due soon). A goal the bot made itself
// waits for the turn that made it, which may still be at work on it.
func (e *Engine) advanceGoals(ctx context.Context) error {
	var errs []error
	if err := e.advanceProposalGoals(ctx); err != nil {
		errs = append(errs, err)
	}
	now := e.Store.now()
	// 1. Promote the oldest queued goals of active bots that run fewer than they may.
	rows, err := e.Store.DB.Query(ctx, `SELECT DISTINCT g.bot_id::text, g.account_id
		FROM bot_goals g JOIN bots b ON b.id = g.bot_id
		WHERE g.status = 'queued' AND b.status = 'active' AND b.deleted_at IS NULL
		  AND (SELECT count(*) FROM bot_goals r WHERE r.bot_id = g.bot_id AND r.status IN ('active', 'auditing')) < bot_goal_limit(b)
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
	for _, ref := range toPromote {
		if err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			if err := lockBot(ctx, tx, ref.botID); err != nil {
				return nil, err
			}
			n, err := promoteGoalsTx(ctx, tx, ref.account, ref.botID, now)
			if err != nil || n == 0 {
				return nil, err
			}
			return nil, publish(ctx, tx, ref.account, ref.botID)
		}); err != nil {
			errs = append(errs, fmt.Errorf("promote goal for bot %s: %w", ref.botID, err))
		}
	}

	errs = append(errs, e.requeueGoals(ctx))

	// 2. Schedule next round for active/auditing goals whose thread has no queued/active/unsettled turn
	// (another's turn that waits to be tried again holds no goal up), the goal that has waited longest since
	// its last round first.
	grows, err := e.Store.DB.Query(ctx, `SELECT g.id::text, g.account_id, g.bot_id::text, g.next_round_after
		FROM bot_goals g JOIN bots b ON b.id = g.bot_id
		WHERE g.status IN ('active', 'auditing') AND b.status = 'active' AND b.deleted_at IS NULL
		  AND NOT `+goalBusy("$2")+`
		ORDER BY (SELECT max(r.created_at) FROM bot_turns r WHERE r.goal_id = g.id) NULLS FIRST, g.created_at, g.id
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
			if wait, err := e.goalWaitsTurn(ctx, tx, b, g, now); err != nil || wait {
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

// goalWaitsTurn reports whether goal g's next round stays unmade while the bot's other goals take their turns.
// Goals at work share the places the bot has for them (goalPlaces): a round is queued only once one is free.
// When there are more goals than places, a round also waits goalRoundGap after the end of any goal's, its own too,
// counted from when that round's files are back: without that pause a goal's round would always be next, and what
// runs only while no work of the bot's is due (a topic in Channels, a reflection) would wait until the goals are
// done. As all wait equally long, the one whose last round is oldest is next (advanceGoals).
func (e *Engine) goalWaitsTurn(ctx context.Context, tx pgx.Tx, b Bot, g Goal, now time.Time) (bool, error) {
	var running, busy int
	var last *time.Time
	held := "a.status IN ('starting', 'running')"
	if b.oneAtATime() {
		held = blocksNextTurn("$3")
	}
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM bot_goals r WHERE r.bot_id = $1 AND r.status IN ('active', 'auditing')),
			count(*) FILTER (WHERE a.status = 'queued' AND (a.start_retry_at IS NULL OR a.start_retry_at <= $3) OR `+held+`),
			(SELECT max(greatest(l.finished_at, l.settled_at, l.collected_at)) FROM bot_turns l WHERE l.bot_id = $1 AND l.goal_id IS NOT NULL AND l.finished_at > $3::timestamptz - interval '1 day')
		FROM bot_turns a WHERE a.bot_id = $1 AND a.goal_id <> $2::uuid`, b.ID, g.ID, now).Scan(&running, &busy, &last); err != nil {
		return false, err
	}
	places := b.goalPlaces()
	if busy >= places {
		return true, nil
	}
	if running > places && last != nil && last.Add(goalRoundGap).After(now) {
		e.wakeIn(last.Add(goalRoundGap).Sub(now))
		return true, nil
	}
	return false, nil
}

// requeueGoals puts back in the queue the goals that run past what their bot may run at once: its setting was
// lowered, or its turns share a checkout now. Each first ends the round it is in. One in its last round, the
// audit, stays before others, and an older goal before a newer.
func (e *Engine) requeueGoals(ctx context.Context) error {
	rows, err := e.Store.DB.Query(ctx, `SELECT b.id::text, b.account_id FROM bots b WHERE b.status = 'active' AND b.deleted_at IS NULL
		AND (SELECT count(*) FROM bot_goals r WHERE r.bot_id = b.id AND r.status IN ('active', 'auditing')) > bot_goal_limit(b) LIMIT $1`, engineBatch)
	if err != nil {
		return err
	}
	type over struct {
		Bot     string
		Account int64
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[over])
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range list {
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			b, err := loadBot(ctx, tx, o.Account, o.Bot, true)
			if err != nil {
				return nil, err
			}
			rows, err := tx.Query(ctx, `SELECT `+goalColumns+` FROM bot_goals g WHERE id IN (SELECT r.id FROM bot_goals r WHERE r.bot_id = $1 AND r.status IN ('active', 'auditing')
				ORDER BY r.status = 'auditing' DESC, r.created_at, r.id OFFSET $2) AND NOT `+goalBusy("$3")+` FOR UPDATE`, b.ID, b.goalsAtOnce(), now)
			if err != nil {
				return nil, err
			}
			back, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Goal, error) { return scanGoal(r) })
			if err != nil || len(back) == 0 {
				return nil, err
			}
			why := fmt.Sprintf("this bot works on %d goals at once now", b.goalsAtOnce())
			if b.goalsAtOnce() == 1 {
				why = "this bot works on one goal at a time now"
			}
			for _, g := range back {
				if _, err := tx.Exec(ctx, `UPDATE bot_goals SET status = 'queued', next_round_after = NULL, updated_at = $2 WHERE id = $1::uuid`, g.ID, now); err != nil {
					return nil, err
				}
				if err := insertGoalEventTx(ctx, tx, b.Account, g.ID, b.ID, "", g.RoundCount, "paused", "", true, "goal_limit", "Back in the queue: "+why, now); err != nil {
					return nil, err
				}
				if err := postGoalNoticeMessageTx(ctx, tx, b.Account, g, "", "Back in the queue: "+why+". This goal goes on by itself when it is its turn.", now); err != nil {
					return nil, err
				}
			}
			return nil, publish(ctx, tx, b.Account, b.ID)
		}))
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

// settleGoalTurnTx is settleGoalTx of each goal whose turn t was: its own, or for a chat or routine that made
// goals itself, each one it checkpointed.
func (e *Engine) settleGoalTurnTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, t Turn, now time.Time) (notified bool, pushes []pending, kick bool, err error) {
	goals := []string{""}
	if t.GoalID == nil {
		rows, err := tx.Query(ctx, `SELECT goal_id::text FROM bot_goal_events WHERE turn_id = $1::uuid AND kind = 'checkpoint' GROUP BY goal_id ORDER BY min(id)`, t.ID)
		if err != nil {
			return false, nil, false, err
		}
		if goals, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return false, nil, false, err
		}
	}
	if len(goals) > 0 && t.GoalID == nil {
		if err := lockBot(ctx, tx, b.ID); err != nil {
			return false, nil, false, err
		}
	}
	for _, g := range goals {
		told, p, k, err := e.settleGoalTx(ctx, tx, account, b, t, g, now)
		if err != nil {
			return false, nil, false, err
		}
		notified, pushes, kick = notified || told, append(pushes, p...), kick || k
	}
	return notified, pushes, kick, nil
}

// settleGoalTx applies the goal state machine when a goal turn (or a turn that recorded a
// goal checkpoint after self-creating a goal) finishes; of names that goal, "" the turn's own. notified is true only when settleGoalTx
// already emitted its own goal alert (auto-pause, complete, or needs_input), so settleTurn skips
// a duplicate reply notice in those cases while still notifying of replies to the owner.
func (e *Engine) settleGoalTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, t Turn, of string, now time.Time) (notified bool, pushes []pending, kick bool, err error) {
	goalID := ""
	if t.GoalID != nil && *t.GoalID != "" {
		goalID = *t.GoalID
	}
	// Check if this turn recorded a checkpoint (even for a self-created goal on a message/routine turn).
	var cpGoalID, decision, cpReason, cpSummary string
	var cpMadeProgress bool
	hasCheckpoint := false
	err = tx.QueryRow(ctx, `SELECT goal_id::text, decision, made_progress, reason, summary
		FROM bot_goal_events WHERE turn_id = $1::uuid AND kind = 'checkpoint' AND $2 IN ('', goal_id::text)
		ORDER BY id DESC LIMIT 1`, t.ID, of).Scan(&cpGoalID, &decision, &cpMadeProgress, &cpReason, &cpSummary)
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
		} else {
			p, err := goalAlertTx(ctx, tx, b, t, g, b.Name+": goal completed", cpSummary, now)
			if err != nil {
				return false, nil, false, err
			}
			pushes = addPending(pushes, p)
		}
		promoted, err := promoteNextGoalTx(ctx, tx, account, g.BotID, now)
		if err != nil {
			return false, nil, false, err
		}
		return true, pushes, promoted != nil, publish(ctx, tx, account, g.BotID)

	case GoalDecisionNeedsInput:
		g.RoundCount++
		blocked := cmp.Or(strings.TrimSpace(cpReason), cpSummary)
		id, err := goalReviewTx(ctx, tx, account, t, g.Title+"\n"+blocked)
		if err != nil {
			return false, nil, false, err
		}
		if id != "" {
			// Defer the question until review ends. Even the
			// needs_input state itself would publish a card in Needs you.
			if _, err := tx.Exec(ctx, `UPDATE bot_goals SET status='paused', pause_reason='proposal_review',
				round_count=$2, next_round_after=NULL, updated_at=$3 WHERE id=$1`, g.ID, g.RoundCount, now); err != nil {
				return false, nil, false, err
			}
			if err := insertGoalEventTx(ctx, tx, account, g.ID, b.ID, t.ID, g.RoundCount, "paused", decision, true, id, "Waiting for proposal review", now); err != nil {
				return false, nil, false, err
			}
			return true, nil, false, publish(ctx, tx, account, b.ID)
		}
		out, err := askGoalQuestionTx(ctx, tx, b, t, g, blocked, cpSummary, now)
		return true, out, false, err
	}
	return false, nil, false, nil
}
