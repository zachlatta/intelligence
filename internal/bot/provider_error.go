package bot

import (
	"context"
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
// Each matches only the provider/CLI's own error shape so replies that merely talk about errors are
// never misclassified.
var (
	// Antigravity (agy) warning-prefixed provider/executor errors (standalone or appended at end).
	antigravityWarnRe = regexp.MustCompile(
		`^⚠ (` +
			`(NOT_FOUND|UNAVAILABLE|INTERNAL|RESOURCE_EXHAUSTED|DEADLINE_EXCEEDED|PERMISSION_DENIED|UNAUTHENTICATED|INVALID_ARGUMENT|FAILED_PRECONDITION|ABORTED|CANCELLED) \(code \d+\):` +
			`|agent executor error:` +
			`|failed to construct executor:` +
			`|API error\b` +
			`|Our servers are experiencing high traffic right now\b` +
			`)`,
	)
	// Paseo system-error wrapper emitted for provider/executor failures across providers.
	systemErrorPrefix = "[System Error] "
	// Claude CLI provider/API error shapes.
	claudeAPIErrorRe     = regexp.MustCompile(`^API Error:`)
	claudeAuthFailedRe   = regexp.MustCompile(`^Failed to authenticate\b`)
	claudeAuthFollowupRe = regexp.MustCompile(`OAuth|time limit|cannot be renewed|claude auth login|/login|API Error: 401|authentication_error`)
	claudeLoginPromptRe  = regexp.MustCompile(`^(Invalid API key|Not logged in|OAuth token revoked)\b`)
	claudeCreditLowRe    = regexp.MustCompile(`^Credit balance is too low\b`)
	claudePromptLongRe   = regexp.MustCompile(`^Prompt is too long(\.?$|:)`)
	claudeHitLimitRe     = regexp.MustCompile(`^You've hit your limit\b`)
	// Codex CLI provider/API error shapes.
	codexStatusRe       = regexp.MustCompile(`^(stream error: )?unexpected status [45]\d\d\b`)
	codexStreamDropRe   = regexp.MustCompile(`^stream disconnected before completion:`)
	codexUsageLimitRe   = regexp.MustCompile(`^You've hit your usage limit\b`)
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
	return clipText(s, 400)
}

// providerErrorFailedTx records turn t as failed with why (never posting a reply). On a first try
// of an active bot it queues one retry turn, avoiding t's provider/model when the bot uses a model
// group; on a retry (or when no retry can be queued) it counts the failure against any routine and
// tells the owner once in plain words.
func providerErrorFailedTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, why string, now time.Time) (retried bool, push *pending, err error) {
	why = clipText(why, maxSummaryBytes/4)
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = $2, finished_at = $3
		WHERE id = $1`, t.ID, why, now); err != nil {
		return false, nil, err
	}
	if t.RetryOfTurnID == nil {
		b, err := loadBot(ctx, tx, account, t.BotID, false)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return false, nil, err
		}
		if err == nil && b.Status == StatusActive {
			var exclude string
			if t.Provider != "" && t.Model != "" {
				exclude = t.Provider + "/" + t.Model
			}
			var retryID string
			err := tx.QueryRow(ctx, `INSERT INTO bot_turns (
					account_id, bot_id, thread_id, lane_id, kind, model_class, routine_id, goal_id, goal_round, goal_phase,
					created_by, created_at, gate_summary, gate_data, retry_of_turn_id, exclude_model
				)
				SELECT account_id, bot_id, thread_id, lane_id, kind, model_class, routine_id, goal_id, goal_round, goal_phase,
					created_by, $2, gate_summary, gate_data, id, $3
				FROM bot_turns WHERE id = $1
				RETURNING id::text`, t.ID, now, exclude).Scan(&retryID)
			if err != nil {
				return false, nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_messages SET turn_id = $2 WHERE turn_id = $1 AND role = 'user'`, t.ID, retryID); err != nil {
				return false, nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET turn_id = $2 WHERE turn_id = $1`, t.ID, retryID); err != nil {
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
	var p *pending
	if t.RoutineID != nil {
		p, err = routineFailedTx(ctx, tx, *t.RoutineID, now)
		if err != nil {
			return false, nil, err
		}
	}
	if p == nil {
		p, err = providerErrorNoticeTx(ctx, tx, account, t, why, now)
		if err != nil {
			return false, nil, err
		}
	}
	return false, p, nil
}

// providerErrorNoticeTx tells the owner once in plain words that a turn failed after retrying.
func providerErrorNoticeTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, why string, now time.Time) (*pending, error) {
	b, err := loadBotAny(ctx, tx, account, t.BotID)
	if err != nil {
		return nil, err
	}
	title := b.Name + " could not finish"
	var body string
	switch t.Kind {
	case "message":
		body = fmt.Sprintf("Your message was not answered after retrying because the model provider returned an error: %s", clipText(why, 200))
	case "goal":
		body = fmt.Sprintf("A goal turn failed after retrying because the model provider returned an error: %s", clipText(why, 200))
	default:
		var name string
		if t.RoutineID != nil {
			if err := tx.QueryRow(ctx, `SELECT name FROM bot_routines WHERE id = $1`, *t.RoutineID).Scan(&name); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		}
		if name != "" {
			title = b.Name + ": " + name + " failed"
			body = fmt.Sprintf("The routine %q failed on both tries because the model provider returned an error: %s", name, clipText(why, 200))
		} else {
			body = fmt.Sprintf("A routine failed on both tries because the model provider returned an error: %s", clipText(why, 200))
		}
	}
	return noticeTx(ctx, tx, b, t.ThreadID, "bot_alert", title, body, UrgencyNormal, now)
}
