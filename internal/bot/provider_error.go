package bot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/interrupt"
)

// maxProviderErrorLen bounds standalone provider/API error messages emitted as a turn's final
// assistant_message. Longer messages are normal replies that happen to mention an error.
const maxProviderErrorLen = 1000

// Provider/API error patterns observed in recorded transcripts across antigravity, claude and codex.
// Each matches only the provider/CLI's own error shape (status code, reset phrasing, or known CLI
// error sentence) so replies that merely talk about errors are never misclassified. How each begins is in
// errorBeginnings too (cut_answer.go).
var (
	// Antigravity (agy) warning-prefixed provider/executor errors (standalone or appended at end).
	antigravityWarnRe = regexp.MustCompile(
		`^⚠ (` +
			`(NOT_FOUND|UNAVAILABLE|INTERNAL|RESOURCE_EXHAUSTED|DEADLINE_EXCEEDED|PERMISSION_DENIED|UNAUTHENTICATED|INVALID_ARGUMENT|FAILED_PRECONDITION|ABORTED|CANCELLED) \(code \d+\):` +
			`|agent executor error:` +
			`|failed to construct executor:` +
			`|API error \(attempt \d+\):` +
			`|Our servers are experiencing high traffic right now\b` +
			`)`,
	)
	// Paseo system-error wrapper emitted for provider/executor failures across providers.
	systemErrorPrefix = "[System Error] "
	// Claude CLI provider/API error shapes.
	claudeAPIErrorRe = regexp.MustCompile(
		`^API Error: (` +
			`[45]\d\d\s*(\{|"type"|(Bad Request|Unauthorized|Forbidden|Not Found|Too Many Requests|Internal Server Error|Bad Gateway|Service Unavailable|Gateway Timeout|Overloaded)\b)` +
			`|Connection (lost|error|refused|reset)\b` +
			`|Your computer went to sleep mid-response\b` +
			`|Request timed out\b` +
			`|terminated\.?$` +
			`|Stream\b` +
			`|Unable to connect to API\b` +
			`|ECONN|ETIMEDOUT|ENOTFOUND|socket hang up|fetch failed` +
			`)`,
	)
	claudeAuthFailedRe   = regexp.MustCompile(`^Failed to authenticate\b`)
	claudeAuthFollowupRe = regexp.MustCompile(`OAuth|time limit|cannot be renewed|claude auth login|/login|API Error: 401|authentication_error`)
	claudeLoginPromptRe  = regexp.MustCompile(`^(Invalid API key|Not logged in|OAuth token revoked)\b`)
	claudeCreditLowRe    = regexp.MustCompile(`^Credit balance is too low(\.?$|\s*[·—-]\s*|\s+to access\b)`)
	claudePromptLongRe   = regexp.MustCompile(`^Prompt is too long(\.?$|:)`)
	claudeHitLimitRe     = regexp.MustCompile(`(?i)^You've hit your limit(\.?$|[\s·—-]+(resets|please|try again|upgrade))`)
	// Codex CLI provider/API error shapes.
	codexStatusRe       = regexp.MustCompile(`^(stream error: )?unexpected status [45]\d\d\b`)
	codexStreamDropRe   = regexp.MustCompile(`^stream disconnected before completion:`)
	codexUsageLimitRe   = regexp.MustCompile(`(?i)^You've hit your usage limit(\.?$|\.\s*(try again|please try again|upgrade|to get more|resets)|\s+(for (this|the) (plan|model|window|period)|·))`)
	codexQuotaExceedRe  = regexp.MustCompile(`^You exceeded your current quota\b`)
	codexTokenRefreshRe = regexp.MustCompile(`^Your access token could not be refreshed\b`)
)

// DetectProviderError reports whether text (an agent's final assistant_message for provider) is a
// provider or API error ending rather than a real reply, and returns the compact error text.
func DetectProviderError(provider, text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", false
	}
	if r, ok := interrupt.Classify(provider, "assistant_message", trimmed); ok {
		return clipProviderError(r.Message), true
	}
	if len(trimmed) <= maxProviderErrorLen {
		if msg, ok := matchWholeProviderError(provider, trimmed); ok {
			return clipProviderError(msg), true
		}
	}
	// Antigravity can append a bare "⚠ ..." provider error line after partial assistant text when
	// the stream fails mid-turn. Only match an unquoted line outside any fenced code block.
	if provider == "" || provider == "antigravity" {
		if line, ok := trailingProviderWarnLine(trimmed); ok {
			return clipProviderError(line), true
		}
	}
	return "", false
}

func matchWholeProviderError(provider, t string) (string, bool) {
	if strings.HasPrefix(t, systemErrorPrefix) {
		return strings.TrimSpace(strings.TrimPrefix(t, systemErrorPrefix)), true
	}
	if (provider == "" || provider == "antigravity") && antigravityWarnRe.MatchString(t) {
		return strings.TrimSpace(strings.TrimPrefix(t, "⚠")), true
	}
	if provider == "" || provider == "claude" {
		switch {
		case claudeAPIErrorRe.MatchString(t):
			return t, true
		case claudeAuthFailedRe.MatchString(t) && claudeAuthFollowupRe.MatchString(t):
			return t, true
		case claudeLoginPromptRe.MatchString(t) && strings.Contains(t, "/login"):
			return t, true
		case claudeCreditLowRe.MatchString(t) && len(t) <= 200 && !strings.Contains(t, "\n"):
			return t, true
		case claudePromptLongRe.MatchString(t) && len(t) <= 200 && !strings.Contains(t, "\n"):
			return t, true
		case claudeHitLimitRe.MatchString(t) && len(t) <= 200 && !strings.Contains(t, "\n"):
			return t, true
		}
	}
	if provider == "" || provider == "codex" {
		switch {
		case codexStatusRe.MatchString(t),
			codexStreamDropRe.MatchString(t),
			codexUsageLimitRe.MatchString(t) && len(t) <= 240,
			codexQuotaExceedRe.MatchString(t) && len(t) <= 240,
			codexTokenRefreshRe.MatchString(t):
			return t, true
		}
	}
	return "", false
}

func trailingProviderWarnLine(t string) (string, bool) {
	lines := strings.Split(t, "\n")
	lastIdx := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			lastIdx = i
			break
		}
	}
	if lastIdx <= 0 {
		return "", false
	}
	last := strings.TrimSpace(lines[lastIdx])
	if !antigravityWarnRe.MatchString(last) {
		return "", false
	}
	inFence := false
	for i := range lastIdx {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
			inFence = !inFence
		}
	}
	if inFence {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(last, "⚠")), true
}

func clipProviderError(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	// The parser can echo part of the rejected request. Keep that out of
	// the failure notice and the next attempt's context.
	const invalidJSON = "INVALID_ARGUMENT (code 400): Invalid JSON payload received."
	if strings.HasPrefix(s, invalidJSON) {
		return invalidJSON
	}
	return clipText(s, 400)
}

// canRetryProviderTx checks that a message still has input. For a goal,
// its goal must still be active or auditing, and the turn must not have already recorded a
// checkpoint (which settleGoalTurnTx advances cleanly on its own).
func canRetryProviderTx(ctx context.Context, tx pgx.Tx, t Turn) (bool, error) {
	// An error may arrive while a conditional stop is in flight. A
	// handoff with actions must never become a fresh provider attempt.
	var actions bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_turns t JOIN commands c ON c.id=t.stall_command_id
		WHERE t.id=$1 AND c.args->'ifStalled'->'actions' IS NOT NULL)`, t.ID).Scan(&actions); err != nil || actions {
		return false, err
	}
	if t.Kind == "message" {
		return hasRetryInputTx(ctx, tx, t.ID)
	}
	if t.GoalID == nil || *t.GoalID == "" {
		return true, nil
	}
	var goalStatus string
	err := tx.QueryRow(ctx, `SELECT status FROM bot_goals WHERE id = $1::uuid`, *t.GoalID).Scan(&goalStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if goalStatus != GoalActive && goalStatus != GoalAuditing {
		return false, nil
	}
	var hasCheckpoint bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_goal_events WHERE turn_id = $1::uuid AND kind = 'checkpoint')`, t.ID).Scan(&hasCheckpoint); err != nil {
		return false, err
	}
	return !hasCheckpoint, nil
}

// providerErrorFailedTx records turn t as failed with why (never posting a reply). On a first try
// of an active bot (and active, uncheckpointed goal if it is a goal turn) it queues one retry turn,
// avoiding t's provider/model when the bot uses a model group; on a retry (or when no retry can be
// queued) it counts the failure against any routine and tells the owner once in plain words. A reflection
// is not retried: its bot tries again hours later (reflectBackoff).
func providerErrorFailedTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, why string, now time.Time) (retried bool, push *pending, err error) {
	why = clipText(why, maxSummaryBytes/4)
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = $2, finished_at = $3
		WHERE id = $1`, t.ID, why, now); err != nil {
		return false, nil, err
	}
	t.Replied = t.Replied || t.Held // posted as its status changed
	decision, err := oneShotWakeTx(ctx, tx, t, true)
	if err != nil {
		return false, nil, err
	}
	if decision {
		return false, nil, publish(ctx, tx, account, t.BotID)
	}
	if t.RetryOfTurnID == nil && t.Kind != KindReflect {
		b, err := loadBot(ctx, tx, account, t.BotID, false)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return false, nil, err
		}
		eligible := false
		if err == nil && b.Status == StatusActive {
			if eligible, err = canRetryProviderTx(ctx, tx, t); err != nil {
				return false, nil, err
			}
		}
		if eligible {
			var exclude string
			if t.Provider != "" && t.Model != "" {
				exclude = t.Provider + "/" + t.Model
			}
			if _, err := queueRetryTx(ctx, tx, t.ID, exclude, now); err != nil {
				return false, nil, err
			}
			if err := publish(ctx, tx, account, t.BotID); err != nil {
				return false, nil, err
			}
			return true, nil, nil
		}
	}
	if err := publish(ctx, tx, account, t.BotID); err != nil {
		return false, nil, err
	}
	p, err := finishFailedRetryNoticeTx(ctx, tx, account, t, why, true, now)
	return false, p, err
}

// queueRetryTx queues a turn that tries failed turn id again, on another route than exclude
// (provider/model, or ""), and moves id's messages and routine firing to it.
func queueRetryTx(ctx context.Context, tx pgx.Tx, id, exclude string, now time.Time) (string, error) {
	var retry, kind string
	if err := tx.QueryRow(ctx, `INSERT INTO bot_turns (
			account_id, bot_id, thread_id, lane_id, kind, model_class, routine_id, goal_id, goal_round, goal_phase,
			created_by, created_at, gate_summary, gate_data, retry_of_turn_id, exclude_model, urgent, asked_message_id, reports, topic_id, turn_limit_minutes
		)
		SELECT account_id, bot_id, thread_id, lane_id, kind, model_class, routine_id, goal_id, goal_round, goal_phase,
			created_by, $2, gate_summary, gate_data, id, $3, urgent, asked_message_id, reports, topic_id, turn_limit_minutes
		FROM bot_turns WHERE id = $1
		RETURNING id::text, kind`, id, now, exclude).Scan(&retry, &kind); err != nil {
		return "", err
	}
	if err := takeMessagesTx(ctx, tx, id, 0, now); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_messages SET turn_id = $2 WHERE turn_id = $1 AND role = 'user'`, id, retry); err != nil {
		return "", err
	}
	if kind == "message" {
		// Move even withdrawn messages so the old failure leaves Needs you.
		// bot_message_turn chose the newest message, including withdrawn ones.
		if err := refreshQuestionTx(ctx, tx, &Turn{ID: retry}); err != nil {
			return "", err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET turn_id = $2 WHERE turn_id = $1`, id, retry)
	return retry, err
}

// finishFailedRetryNoticeTx handles routine failure counting and owner notification when a turn
// ends without spawning a retry. Goals leave alerting to settleGoalTurnTx so they alert once, and a
// reflection's failure is told to nobody.
func finishFailedRetryNoticeTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, why string, providerErr bool, now time.Time) (*pending, error) {
	if t.Kind == KindReflect {
		return nil, nil
	}
	var p *pending
	var err error
	if t.Kind == KindComms {
		if err := topicTurnFailedTx(ctx, tx, account, t, why, now); err != nil || !t.TimedOut {
			return nil, err
		}
		_, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = NULL WHERE id = $1`, t.ID) // told in its topic, and yet to be told here
		if err != nil {
			return nil, err
		}
		return tryRetryFailedAlertTx(ctx, tx, account, t, why, providerErr, UrgencyNormal, now)
	}
	if t.RoutineID != nil {
		var pausedNow bool
		if pausedNow, p, err = routineFailedTx(ctx, tx, *t.RoutineID, t.ID, 0, now); err != nil {
			return nil, err
		}
		// Only when THIS failure transitioned the routine to auto_paused does the pause alert
		// (sent now or after quiet hours) cover the failure; a manual run of an already
		// auto_paused routine still alerts on failure.
		if pausedNow && p == nil && t.TimedOut {
			tell, err := tellTimeoutNotPauseTx(ctx, tx, t, now)
			if err != nil {
				return nil, err
			}
			if tell {
				return tryRetryFailedAlertTx(ctx, tx, account, t, why, providerErr, UrgencyNormal, now)
			}
		}
		if pausedNow {
			if t.RetryOfTurnID != nil || t.TimedOut || t.toolHandoff {
				if _, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now); err != nil {
					return nil, err
				}
			}
			return p, nil
		}
	}
	// A verified tool stop leaves no automatic recovery. Its notice is
	// independent of who supplied the input, including routine work.
	if t.toolHandoff {
		return tryRetryFailedAlertTx(ctx, tx, account, t, why, false, UrgencyNormal, now)
	}
	if t.Kind == "goal" || t.GoalID != nil {
		// Goals alert once through settleGoalTurnTx (and bot_goals.pause_alerted_at when paused).
		return p, nil
	}
	if p != nil {
		if t.RetryOfTurnID != nil {
			if _, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now); err != nil {
				return nil, err
			}
		}
		return p, nil
	}
	if t.RetryOfTurnID != nil {
		// An automatic recovery shares the original failure notice, even
		// if the recovery itself runs out of time.
		var told bool
		if err := tx.QueryRow(ctx, `SELECT retry_alerted_at IS NOT NULL FROM bot_turns WHERE id=$1`, t.ID).Scan(&told); err != nil || told {
			return nil, err
		}
	}
	if t.TimedOut { // whatever else it did, the owner hears that it was stopped
		known, err := toldHostDiedTx(ctx, tx, t, now)
		if err != nil {
			return nil, err
		}
		if known {
			_, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now)
			return nil, err
		}
		return tryRetryFailedAlertTx(ctx, tx, account, t, why, providerErr, UrgencyNormal, now)
	}
	unansweredOwnerMsg, err := hasUnansweredOwnerMessageTx(ctx, tx, t)
	if err != nil {
		return nil, err
	}
	// Non-retry failure (agent gone/closed/error, bot fail): alert only when an owner's
	// message went unanswered (T2), or the turn stopped at work after a reply on the way. Routines and
	// bot-to-bot chats stay silent on first-try failure.
	if t.RetryOfTurnID == nil {
		if t.Kind != "message" {
			return nil, nil
		}
		if !unansweredOwnerMsg {
			if stopped, err := stoppedAfterReplyTx(ctx, tx, t); err != nil || !stopped {
				return nil, err
			}
		}
		return tryRetryFailedAlertTx(ctx, tx, account, t, why, providerErr, UrgencyNormal, now)
	}
	// If either try already answered the owner's message and no newer owner message arrived after
	// that reply, show the newest reply (at most once) instead of claiming the message went
	// unanswered (RB4/T1), and stamp retry_alerted_at so alertPendingFailures does not send a
	// failure notice later.
	if t.Kind == "message" && !unansweredOwnerMsg {
		var prevReplied bool
		var prevNotifyCount int
		if err := tx.QueryRow(ctx, `SELECT replied, notify_count FROM bot_turns WHERE id = $1::uuid`, *t.RetryOfTurnID).Scan(&prevReplied, &prevNotifyCount); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		replyTurnID := ""
		if t.Replied {
			replyTurnID = t.ID
		} else if prevReplied {
			replyTurnID = *t.RetryOfTurnID
		}
		if replyTurnID != "" {
			hasOwner, err := turnHasOwnerMessageTx(ctx, tx, t.ID)
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now); err != nil {
				return nil, err
			}
			if !hasOwner || t.NotifyCount > 0 || prevNotifyCount > 0 {
				return nil, nil
			}
			b, err := loadBotAny(ctx, tx, account, t.BotID)
			if err != nil {
				return nil, err
			}
			var replyMsgID int64
			var body string
			if err := tx.QueryRow(ctx, `SELECT id, body FROM bot_messages WHERE turn_id = $1 AND role = 'bot' AND NOT ack ORDER BY id DESC LIMIT 1`, replyTurnID).Scan(&replyMsgID, &body); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
			return turnNoticeMessageTx(ctx, tx, b, t.ID, t.ThreadID, replyMsgID, "bot_reply", b.Name, body, now)
		}
	}
	// If this turn already sent a notice (for example, a routine that called bot notify), skip the
	// generic failed-retry alert and stamp retry_alerted_at so alertPendingFailures does not send a
	// second notice later — EXCEPT when an owner's message ended with no answer (R1/RB3), which
	// always alerts the phone even if an ordinary notice went out earlier in the turn.
	if t.NotifyCount > 0 && !unansweredOwnerMsg {
		if _, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if !unansweredOwnerMsg {
		hears, err := askedBotHearsTx(ctx, tx, t)
		if err != nil {
			return nil, err
		}
		if hears {
			_, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now)
			return nil, err
		}
	}
	return tryRetryFailedAlertTx(ctx, tx, account, t, why, providerErr, UrgencyNormal, now)
}

// failureCardTx distinguishes a failed owner message from routine, goal
// and peer work. Reuse the card's answer, retry and archival predicates. One that
// stopped after a reply has no card, as its message has an answer: none is settled.
func failureCardTx(ctx context.Context, tx pgx.Tx, t Turn) (id string, settled bool, err error) {
	if t.Kind != "message" {
		return "", false, nil
	}
	if stopped, err := stoppedAfterReplyTx(ctx, tx, t); err != nil || stopped {
		return "", false, err
	}
	var owner, open bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM bot_messages WHERE turn_id=$1 AND role='user' AND origin_class='owner'),
 EXISTS(SELECT 1 FROM needs_you_candidates WHERE kind='failed' AND id=$1)`, t.ID).Scan(&owner, &open)
	if !owner || err != nil {
		return "", false, err
	}
	return t.ID, !open, nil
}

// noLaterOwnerAnswer checks the thread of turn t after message m. Use
// the same boundary for deciding whether to alert and whether to retry.
const noLaterOwnerAnswer = `NOT EXISTS (
 SELECT 1 FROM bot_messages r LEFT JOIN bot_turns n ON n.id=r.turn_id
 WHERE r.thread_id=t.thread_id AND r.role='bot' AND NOT r.ack AND r.id>m.id
 AND r.turn_id IS DISTINCT FROM t.id
 AND (n.from_owner OR n.asked_message_id IS NOT NULL OR r.author='goal-command'
      OR r.author='owner-post' AND EXISTS (
          SELECT 1 FROM bot_owner_posts p WHERE p.message_id=r.id AND p.reason='asked')))`

// stoppedAfterReplyTx reports whether chat turn t failed at work after it had replied to all the owner said in it, so
// that nothing of theirs is unanswered and yet the work may not be done: what was to follow the reply never comes. Not
// one that was tried again, nor once the bot has answered the owner in that thread since: they have heard from it.
func stoppedAfterReplyTx(ctx context.Context, tx pgx.Tx, t Turn) (bool, error) {
	if t.Kind != "message" || !t.FromOwner || t.StartFailed || t.RetryOfTurnID != nil {
		return false, nil
	}
	if unanswered, err := hasUnansweredOwnerMessageTx(ctx, tx, t); err != nil || unanswered {
		return false, err
	}
	var stopped bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
        SELECT 1 FROM bot_turns t CROSS JOIN LATERAL (
            SELECT max(l.id) AS id FROM bot_messages l WHERE l.turn_id=t.id AND l.role='bot' AND NOT l.ack
        ) m WHERE t.id=$1 AND m.id IS NOT NULL
        AND NOT EXISTS (SELECT 1 FROM bot_turns n WHERE n.retry_of_turn_id=t.id)
        AND `+noLaterOwnerAnswer+`)`, t.ID).Scan(&stopped)
	return stopped, err
}

// A turn remembers only the newest question. A notice is covered
// only if each owner message has its own reason to stay silent.
const turnQuestions = `SELECT t.asked_message_id AS id WHERE t.asked_message_id IS NOT NULL
 UNION SELECT coalesce(u.copy_of_message_id,u.id) FROM bot_messages u
 WHERE u.turn_id=t.id AND u.role='user' AND u.origin_class='owner'`

// tryRetryFailedAlertTx tries to deliver the failed-retry owner notice at urgency, marking
// retry_alerted_at on delivery, terminal suppression or coverage by another notice.
func tryRetryFailedAlertTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, why string, providerErr bool, urgency string, now time.Time) (*pending, error) {
	b, err := loadBotAny(ctx, tx, account, t.BotID)
	if err != nil {
		return nil, err
	}
	// The promise waker and its single notice already cover this
	// failure. The owner may also have withdrawn the request in quiet hours.
	var covered bool
	if t.TimedOut {
		// A timeout reports the turn limit even for an answered request.
		// Only the informational wake for an owner's cancellation stays silent.
		if err := tx.QueryRow(ctx, `SELECT created_by=$2 FROM bot_turns WHERE id=$1`, t.ID, ownerCancelAuthor).Scan(&covered); err != nil {
			return nil, err
		}
	} else if !t.toolHandoff && t.AskedMessageID != 0 {
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (
          SELECT 1 FROM bot_turns t CROSS JOIN LATERAL (`+turnQuestions+`) m
          WHERE t.id=$1 AND NOT EXISTS(SELECT 1 FROM bot_followups f WHERE f.asked_message_id=m.id
            AND (f.closed_at IS NULL OR f.alerted_at IS NOT NULL))
          AND NOT EXISTS(SELECT 1 FROM bot_requests q WHERE q.asked_message_id=m.id AND (q.ended_at IS NOT NULL OR `+openedSince+`t.finished_at))
          AND NOT EXISTS(SELECT 1 FROM public.bot_request_facts_for(ARRAY[m.id]) f WHERE f.owner_stopped_at IS NOT NULL))`, t.ID).Scan(&covered); err != nil {
			return nil, err
		}
	}
	if covered {
		_, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now)
		return nil, err
	}
	card, settled, err := failureCardTx(ctx, tx, t)
	if err != nil {
		return nil, err
	}
	if settled && (t.TimedOut || t.toolHandoff) {
		card = "" // its message has its answer, but the owner still hears that it was stopped, in a notice of no question
	} else if settled {
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at=$2 WHERE id=$1`, t.ID, now)
		return nil, err
	}
	// Check the original urgency even on a later all-day quiet sweep.
	// Preserve the explicit exception for ordinary hard timeouts.
	timeout := t.TimedOut && t.Kind != "goal" && t.GoalID == nil
	if !passes(b.NotifyPolicy, UrgencyNormal) && !(timeout && b.NotifyPolicy == NotifyUrgentOnly) {
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at=$2, failure_notice_state='suppressed',
			failure_notice_recorded_at=coalesce(failure_notice_recorded_at,$2) WHERE id=$1`, t.ID, now)
		return nil, err
	}
	p, err := retryFailedNoticeTx(ctx, tx, b, t, why, providerErr, urgency, now)
	if err != nil {
		return nil, err
	}
	if p == nil {
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET failure_notice_recorded_at=$2, failure_notice_state='deferred'
			WHERE id=$1 AND failure_notice_state IS NULL`, t.ID, now)
		return nil, err
	}
	if err := p.linkCardTx(ctx, tx, "failed", card, ""); err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2, start_alerted = true, start_delayed_since = NULL, failure_event_id=$3,
		failure_notice_state='sent', failure_notice_recorded_at=coalesce(failure_notice_recorded_at,$2) WHERE id = $1`, t.ID, now, p.eventID)
	return p, err
}

// retryFailedNoticeTx tells the owner once in plain words that a turn failed after retrying,
// stating the true reason (only blaming the model provider when providerErr is true).
func retryFailedNoticeTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn, why string, providerErr bool, urgency string, now time.Time) (*pending, error) {
	title := b.Name + " could not finish"
	detail := clipText(why, 200)
	var body string
	switch t.Kind {
	case "message", "goal":
		if t.toolHandoff {
			title, body = b.Name+" stopped before finishing", detail
			break
		}
		if t.RetryOfTurnID == nil {
			if providerErr {
				body = fmt.Sprintf("Your message was not answered because the model provider returned an error: %s", detail)
			} else {
				body = fmt.Sprintf("Your message was not answered: %s", detail)
			}
		} else if providerErr {
			body = fmt.Sprintf("Your message was not answered after retrying because the model provider returned an error: %s", detail)
		} else {
			body = fmt.Sprintf("Your message was not answered after retrying: %s", detail)
		}
		if missed, _, err := missedOfTurnTx(ctx, tx, t.ID); err != nil {
			return nil, err
		} else if len(missed) > 0 && !t.FromOwner {
			body = missedNotice(missed, "The bot did not get to decide what still needs doing: "+detail)
		}
		if stopped, err := stoppedAfterReplyTx(ctx, tx, t); err != nil {
			return nil, err
		} else if stopped { // their message has a reply, so nothing says that it was not answered
			title = b.Name + " stopped before finishing"
			body = fmt.Sprintf("%s: %s", title, detail)
		}
	default:
		var name string
		if t.RoutineID != nil {
			if err := tx.QueryRow(ctx, `SELECT name FROM bot_routines WHERE id = $1`, *t.RoutineID).Scan(&name); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		}
		if t.toolHandoff {
			title, body = b.Name+": "+cmp.Or(name, "routine")+" stopped", detail
		} else if name != "" {
			title = b.Name + ": " + name + " failed"
			if providerErr {
				body = fmt.Sprintf("The routine %q failed on both tries because the model provider returned an error: %s", name, detail)
			} else {
				body = fmt.Sprintf("The routine %q failed after retrying: %s", name, detail)
			}
		} else if providerErr {
			body = fmt.Sprintf("A routine failed on both tries because the model provider returned an error: %s", detail)
		} else {
			body = fmt.Sprintf("A routine failed after retrying: %s", detail)
		}
	}
	if t.TimedOut && t.Kind != "goal" && t.GoalID == nil {
		// The owner hears of every turn that was stopped, but it is no alarm: urgent_only lets it through at
		// normal urgency, so that quiet hours still hold it. With none, nothing comes this far.
		if b.NotifyPolicy == NotifyUrgentOnly {
			b.NotifyPolicy = NotifyImportant
		}
		unanswered, err := hasUnansweredOwnerMessageTx(ctx, tx, t)
		if err != nil {
			return nil, err
		}
		if title, body, err = timedOutNotice(ctx, tx, b, t, detail, unanswered); err != nil {
			return nil, err
		}
	}
	return noticeMessageTx(ctx, tx, b, t.ThreadID, turnMessageIDTx(ctx, tx, t.ID), "bot_alert", title, body, urgency, now)
}

// alertPendingFailures delivers failed-turn, repeated-gate-error and pause alerts that were held back by
// quiet hours once quiet hours end (or urgently once alertAfter has elapsed in all-day quiet hours).
func (e *Engine) alertPendingFailures(ctx context.Context) error {
	now := e.Store.now()
	var errs []error

	// 1. Failed retry turns and unanswered owner message/goal failures not yet alerted. A goal's turn
	// waits until it is settled: settleGoalTurnTx alerts of it first, or pauses the goal.
	trows, err := e.Store.DB.Query(ctx, `SELECT `+turnColumns+` FROM bot_turns
		WHERE status = 'failed' AND retry_alerted_at IS NULL
		  AND finished_at > $1::timestamptz - interval '1 day'
		  AND (settled_at IS NOT NULL OR kind <> 'goal' AND goal_id IS NULL)
		  AND (
		    tool_handoff IS TRUE OR retry_of_turn_id IS NOT NULL
		    OR timed_out AND kind NOT IN ('goal', 'reflect') AND goal_id IS NULL
		    OR (NOT start_failed
		        AND kind IN ('message', 'goal')
		        AND NOT EXISTS (SELECT 1 FROM bot_turns r WHERE r.retry_of_turn_id = bot_turns.id))
		  )
		ORDER BY finished_at LIMIT $2`, now, engineBatch)
	if err != nil {
		return err
	}
	var turns []Turn
	for trows.Next() {
		t, err := scanTurn(trows)
		if err != nil {
			trows.Close()
			return err
		}
		turns = append(turns, t)
	}
	trows.Close()
	if err := trows.Err(); err != nil {
		return err
	}
	for _, item := range turns {
		if err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			t, err := lockTurn(ctx, tx, item.Account, item.ID)
			if err != nil || t.Status != TurnFailed {
				return nil, err
			}
			var alerted *time.Time
			if err := tx.QueryRow(ctx, `SELECT retry_alerted_at FROM bot_turns WHERE id = $1`, t.ID).Scan(&alerted); err != nil || alerted != nil {
				return nil, err
			}
			if t.Kind == "goal" || t.GoalID != nil {
				// Paused goals alert through bot_goals.pause_alerted_at (section 4 below).
				if t.GoalID != nil {
					var gStatus string
					if err := tx.QueryRow(ctx, `SELECT status FROM bot_goals WHERE id = $1::uuid`, *t.GoalID).Scan(&gStatus); err == nil && gStatus == GoalPaused {
						return nil, nil
					}
				}
				unanswered, err := hasUnansweredOwnerMessageTx(ctx, tx, t)
				if err != nil {
					return nil, err
				}
				if !unanswered {
					_, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now)
					return nil, err
				}
			} else if t.RetryOfTurnID == nil && !t.TimedOut && !t.toolHandoff {
				unanswered, err := hasUnansweredOwnerMessageTx(ctx, tx, t)
				if err != nil {
					return nil, err
				}
				stopped, err := stoppedAfterReplyTx(ctx, tx, t)
				if err != nil {
					return nil, err
				}
				if !unanswered && !stopped {
					_, err := tx.Exec(ctx, `UPDATE bot_turns SET retry_alerted_at = $2 WHERE id = $1`, t.ID, now)
					return nil, err
				}
			}
			_, isProv := DetectProviderError(t.Provider, t.Error)
			urgency := UrgencyNormal
			if t.FinishedAt != nil && now.Sub(*t.FinishedAt) >= alertAfter {
				if allDay, err := botAllDayQuietTx(ctx, tx, t.Account, t.BotID, now); err == nil && allDay {
					urgency = UrgencyUrgent
				}
			}
			p, err := tryRetryFailedAlertTx(ctx, tx, t.Account, t, t.Error, isProv, urgency, now)
			return addPending(nil, p), err
		}); err != nil {
			errs = append(errs, err)
		}
	}

	// 2. Routines with repeated gate errors not yet alerted.
	rrows, err := e.Store.DB.Query(ctx, `SELECT r.id::text, r.account_id, r.bot_id::text, r.name, r.consecutive_gate_errors,
			coalesce((SELECT f.reason FROM bot_routine_firings f WHERE f.routine_id = r.id AND f.status = 'gate_failed' ORDER BY f.at DESC, f.id DESC LIMIT 1), '')
		FROM bot_routines r JOIN bots b ON b.id = r.bot_id
		WHERE r.status = 'active' AND b.status = 'active' AND b.deleted_at IS NULL
		  AND r.consecutive_gate_errors >= $1 AND r.gate_error_alerted_at IS NULL
		ORDER BY r.updated_at LIMIT $2`, gateErrorAlertAfter, engineBatch)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	type pendingGate struct {
		id, botID, name, reason string
		account                 int64
		count                   int
	}
	gates, err := pgx.CollectRows(rrows, func(r pgx.CollectableRow) (pendingGate, error) {
		var g pendingGate
		return g, r.Scan(&g.id, &g.account, &g.botID, &g.name, &g.count, &g.reason)
	})
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, g := range gates {
		if err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			var count int
			var alerted *time.Time
			var status string
			var updatedAt time.Time
			err := tx.QueryRow(ctx, `SELECT consecutive_gate_errors, gate_error_alerted_at, status, updated_at FROM bot_routines WHERE id = $1 FOR UPDATE`, g.id).
				Scan(&count, &alerted, &status, &updatedAt)
			if errors.Is(err, pgx.ErrNoRows) || err != nil || status != RoutineActive || count < gateErrorAlertAfter || alerted != nil {
				return nil, err
			}
			urgency := UrgencyNormal
			if now.Sub(updatedAt) >= alertAfter {
				if allDay, err := botAllDayQuietTx(ctx, tx, g.account, g.botID, now); err == nil && allDay {
					urgency = UrgencyUrgent
				}
			}
			p, err := tryGateErrorAlertTx(ctx, tx, g.account, g.id, g.botID, g.name, count, g.reason, urgency, now)
			return addPending(nil, p), err
		}); err != nil {
			errs = append(errs, err)
		}
	}

	// 3. Auto-paused routines whose pause notice was held back by quiet hours.
	prows, err := e.Store.DB.Query(ctx, `SELECT r.id::text, r.account_id, r.bot_id::text, r.name, r.consecutive_failures, r.updated_at
		FROM bot_routines r JOIN bots b ON b.id = r.bot_id
		WHERE r.status = 'auto_paused' AND r.pause_alerted_at IS NULL
		  AND r.updated_at > $1::timestamptz - interval '7 days'
		  AND b.deleted_at IS NULL
		ORDER BY r.updated_at LIMIT $2`, now, engineBatch)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	type pendingPausedRoutine struct {
		id, botID, name string
		account         int64
		failures        int
		updatedAt       time.Time
	}
	pausedRoutines, err := pgx.CollectRows(prows, func(r pgx.CollectableRow) (pendingPausedRoutine, error) {
		var x pendingPausedRoutine
		return x, r.Scan(&x.id, &x.account, &x.botID, &x.name, &x.failures, &x.updatedAt)
	})
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, r := range pausedRoutines {
		if err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			var status string
			var alerted *time.Time
			var failures int
			var updatedAt time.Time
			err := tx.QueryRow(ctx, `SELECT status, pause_alerted_at, consecutive_failures, updated_at FROM bot_routines WHERE id = $1 FOR UPDATE`, r.id).
				Scan(&status, &alerted, &failures, &updatedAt)
			if errors.Is(err, pgx.ErrNoRows) || err != nil || status != RoutineAutoPaused || alerted != nil {
				return nil, err
			}
			urgency := UrgencyNormal
			if now.Sub(updatedAt) >= alertAfter {
				if allDay, err := botAllDayQuietTx(ctx, tx, r.account, r.botID, now); err == nil && allDay {
					urgency = UrgencyUrgent
				}
			}
			p, err := tryRoutinePausedAlertTx(ctx, tx, r.account, r.id, r.botID, r.name, failures, urgency, now)
			return addPending(nil, p), err
		}); err != nil {
			errs = append(errs, err)
		}
	}

	// 4. Auto-paused goals whose pause notice was held back by quiet hours.
	grows, err := e.Store.DB.Query(ctx, `SELECT g.id::text, g.account_id, g.bot_id::text, g.thread_id::text, g.title, g.updated_at,
			coalesce((SELECT e.summary FROM bot_goal_events e WHERE e.goal_id = g.id AND e.kind IN ('stalled', 'paused') ORDER BY e.id DESC LIMIT 1), '')
		FROM bot_goals g JOIN bots b ON b.id = g.bot_id
		WHERE g.status = 'paused' AND g.pause_reason IN ('turn_failed', 'stalled', 'max_rounds_reached')
		  AND g.pause_alerted_at IS NULL
		  AND g.updated_at > $1::timestamptz - interval '7 days'
		  AND b.deleted_at IS NULL
		ORDER BY g.updated_at LIMIT $2`, now, engineBatch)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	type pendingPausedGoal struct {
		id, botID, threadID, title, summary string
		account                             int64
		updatedAt                           time.Time
	}
	pausedGoals, err := pgx.CollectRows(grows, func(r pgx.CollectableRow) (pendingPausedGoal, error) {
		var x pendingPausedGoal
		return x, r.Scan(&x.id, &x.account, &x.botID, &x.threadID, &x.title, &x.updatedAt, &x.summary)
	})
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, g := range pausedGoals {
		if err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			var status string
			var alerted *time.Time
			var updatedAt time.Time
			err := tx.QueryRow(ctx, `SELECT status, pause_alerted_at, updated_at FROM bot_goals WHERE id = $1::uuid FOR UPDATE`, g.id).
				Scan(&status, &alerted, &updatedAt)
			if errors.Is(err, pgx.ErrNoRows) || err != nil || status != GoalPaused || alerted != nil {
				return nil, err
			}
			urgency := UrgencyNormal
			if now.Sub(updatedAt) >= alertAfter {
				if allDay, err := botAllDayQuietTx(ctx, tx, g.account, g.botID, now); err == nil && allDay {
					urgency = UrgencyUrgent
				}
			}
			msg := g.summary
			if msg == "" {
				msg = fmt.Sprintf("Paused goal %q after repeated failures.", g.title)
			}
			p, err := tryGoalPausedAlertTx(ctx, tx, g.account, g.id, g.botID, g.threadID, msg, urgency, now)
			return addPending(nil, p), err
		}); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// A suppressed pause, like a delivered one, is not retried after a policy change.
func tryRoutinePausedAlertTx(ctx context.Context, tx pgx.Tx, account int64, routineID, botID, name string, failures int, urgency string, now time.Time) (*pending, error) {
	b, err := loadBot(ctx, tx, account, botID, false)
	if err != nil {
		return nil, err
	}
	body := fmt.Sprintf("%q failed %d times in a row and paused itself. Fix it, then resume it.", name, failures)
	if failures == 0 { // changed since, which starts its count over
		body = fmt.Sprintf("%q kept failing and paused itself. Fix it, then resume it.", name)
	}
	return sendRoutineNotice(ctx, tx, b, routineID, "pause", b.Name+": routine paused", body, urgency, now)
}

// A goal pause has its own receipt, independent of a later resume.
func tryGoalPausedAlertTx(ctx context.Context, tx pgx.Tx, account int64, goalID, botID, threadID, noticeMsg, urgency string, now time.Time) (*pending, error) {
	b, err := loadBotAny(ctx, tx, account, botID)
	if err != nil {
		return nil, err
	}
	if !passes(b.NotifyPolicy, UrgencyNormal) {
		return nil, recordGoalPause(ctx, tx, goalID, "suppressed", nil, now)
	}
	var msgID int64
	if threadID != "" {
		wantBody := clipText(strings.TrimSpace(noticeMsg), maxMessageBytes)
		_ = tx.QueryRow(ctx, `SELECT coalesce(
			(SELECT id FROM bot_messages
			 WHERE thread_id = $1::uuid AND role = 'bot' AND body = $2
			 ORDER BY (author = 'goal-engine') DESC, id DESC LIMIT 1),
			(SELECT id FROM bot_messages
			 WHERE thread_id = $1::uuid AND role = 'bot' AND author = 'goal-engine'
			 ORDER BY id DESC LIMIT 1),
			0)`, threadID, wantBody).Scan(&msgID)
	}
	p, err := noticeMessageTx(ctx, tx, b, threadID, msgID, "bot_alert", b.Name+": goal paused", noticeMsg, urgency, now)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, recordGoalPause(ctx, tx, goalID, "deferred", nil, now)
	}
	return p, recordGoalPause(ctx, tx, goalID, "sent", p.eventID, now)
}

func recordGoalPause(ctx context.Context, tx pgx.Tx, goalID, state string, event any, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE bot_goal_events SET pause_notice_state=$2, pause_event_id=$3,
		pause_notice_recorded_at=coalesce(pause_notice_recorded_at,$4)
		WHERE id=(SELECT id FROM bot_goal_events WHERE goal_id=$1 AND kind IN ('paused','stalled') ORDER BY id DESC LIMIT 1)
		AND (pause_notice_state IS NULL OR pause_notice_state='deferred' AND $2 <> 'deferred')`, goalID, state, event, now)
	if err != nil || state == "deferred" {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE bot_goals SET pause_alerted_at=$2 WHERE id=$1`, goalID, now)
	return err
}

// A long night can include both now and twelve hours later. Only a
// window with equal endpoints or a single minute off is all-day quiet.
func botAllDayQuietTx(ctx context.Context, tx pgx.Tx, account int64, botID string, now time.Time) (bool, error) {
	b, err := loadBotAny(ctx, tx, account, botID)
	if err != nil {
		return false, err
	}
	var quiet QuietHours
	_ = json.Unmarshal(b.QuietHours, &quiet)
	if !quiet.quiet(now) {
		return false, nil
	}
	span := (minutes(quiet.End) - minutes(quiet.Start) + 1440) % 1440
	return span == 0 || span == 1439, nil
}

// A quiet gate notice waits for the end of quiet hours or a clean verdict.
func tryGateErrorAlertTx(ctx context.Context, tx pgx.Tx, account int64, routineID, botID, rName string, gateErrors int, failure, urgency string, now time.Time) (*pending, error) {
	b, err := loadBotAny(ctx, tx, account, botID)
	if err != nil {
		return nil, err
	}
	return sendRoutineNotice(ctx, tx, b, routineID, "gate_error", b.Name+": routine gate failing",
		fmt.Sprintf("The gate of %q failed %d times in a row: %s", rName, gateErrors, clipText(failure, 200)), urgency, now)
}
