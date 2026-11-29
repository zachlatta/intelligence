package grimm

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/webpush"
)

const (
	// PushDebounce collapses bursts of Grimm events for a session into one push notification.
	PushDebounce = 20 * time.Second
	// maxPushDebounceWindow bounds trailing debounce so continuous activity still notifies promptly.
	maxPushDebounceWindow = 40 * time.Second
	// PresenceTTL is how long a visible-page heartbeat suppresses push notifications.
	PresenceTTL = 45 * time.Second
	// maxPushBodyRunes is the target length for notification bodies.
	maxPushBodyRunes = 120
)

// PushSender delivers a Web Push notification to one specific subscription owned by accountID.
type PushSender interface {
	SendSubscription(ctx context.Context, accountID int64, subscriptionID string, msg webpush.Message) (sent, expired bool, err error)
}

// MessageOrigin records which device sent a human Grimm message and whether it was a phone.
type MessageOrigin struct {
	DeviceID       string
	SubscriptionID string
	IsPhone        bool
}

type duePush struct {
	accountID int64
	subID     string
	msg       webpush.Message
}

// UpdatePresence records whether a subscribed device currently has a Grimm session open and visible.
// While visible and recently seen, push notifications for that session to that subscription are suppressed.
func (s *Service) UpdatePresence(ctx context.Context, account int64, sessionID, subscriptionID string, visible, focused bool) error {
	if !ValidID(sessionID) {
		return ErrNotFound
	}
	subscriptionID = strings.TrimSpace(subscriptionID)
	if !ValidID(subscriptionID) {
		return badRequest("subscriptionId must be a UUID")
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		sess, err := session(ctx, tx, account, sessionID)
		if err != nil {
			return err
		}
		var ownsSub bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM push_subscriptions WHERE id = $1::uuid AND account_id = $2)`,
			subscriptionID, sess.Account).Scan(&ownsSub); err != nil {
			return err
		}
		if !ownsSub {
			return refuse(404, "push subscription not found")
		}
		now := s.now()
		if _, err := tx.Exec(ctx, `INSERT INTO grimm_session_presence
			(session_id, account_id, subscription_id, visible, focused, last_seen_at)
			VALUES ($1, $2, $3::uuid, $4, $5, $6)
			ON CONFLICT (session_id, subscription_id) DO UPDATE
			SET visible = EXCLUDED.visible,
			    focused = EXCLUDED.focused,
			    last_seen_at = EXCLUDED.last_seen_at`,
			sess.ID, sess.Account, subscriptionID, visible, focused, now); err != nil {
			return err
		}
		if visible {
			// The user is looking at this session on this phone now; drop any pending push for it.
			if _, err := tx.Exec(ctx, `UPDATE grimm_push_state
				SET pending_subscription_id = NULL, pending_kind = '', pending_title = '', pending_body = '',
				    pending_url = '', pending_count = 0, pending_since = NULL, pending_send_after = NULL
				WHERE session_id = $1 AND pending_subscription_id = $2::uuid`,
				sess.ID, subscriptionID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) sessionConversationTitle(sess Session) string {
	name := strings.TrimSpace(sess.Title)
	if name == "" {
		name = path.Base(strings.TrimSpace(sess.Repo))
	}
	if name == "" || name == "." || name == "/" {
		return "Grimm"
	}
	return clipRunes(name, 60)
}

func (s *Service) sessionPushTitle(sess Session) string {
	name := strings.TrimSpace(sess.Title)
	if name == "" {
		name = path.Base(strings.TrimSpace(sess.Repo))
	}
	if name == "" || name == "." || name == "/" {
		return "Grimm"
	}
	return clipRunes("Grimm · "+name, 80)
}

func (s *Service) emitNotificationEvent(ctx context.Context, tx pgx.Tx, sess Session, kind, title, body, url string) error {
	var enabled bool
	if err := tx.QueryRow(ctx, `SELECT grimm_phone_notifications FROM accounts WHERE id = $1`, sess.Account).Scan(&enabled); err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	_, err := webpush.RecordEvent(ctx, tx, sess.Account, webpush.NotificationEvent{
		Kind:              "grimm_" + kind,
		ConversationID:    "grimm-" + sess.ID,
		ConversationTitle: s.sessionConversationTitle(sess),
		Title:             title,
		Body:              body,
		URL:               url,
		Tag:               "grimm-" + sess.ID,
		CreatedAt:         s.now(),
	})
	return err
}

var (
	mdImageRe      = regexp.MustCompile(`!\[([^\]]*)\]\([^)]+\)`)
	mdLinkRe       = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	mdFenceRe      = regexp.MustCompile("(?m)^```[a-zA-Z0-9_-]*\\s*$")
	mdHeadingRe    = regexp.MustCompile(`(?m)^\s*#{1,6}\s+`)
	mdQuoteRe      = regexp.MustCompile(`(?m)^\s*>\s?`)
	mdListRe       = regexp.MustCompile(`(?m)^\s*(?:[-*+]|\d+\.)\s+`)
	mdInlineCodeRe = regexp.MustCompile("`([^`]+)`")
	mdEmphasisRe   = regexp.MustCompile(`(\*\*|__|~~|\*|_)`)
)

// StripMarkdownForPush converts markdown reply text into compact single-line plain text
// suitable for a mobile push notification body, clipped to maxRunes.
func StripMarkdownForPush(s string, maxRunes int) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = mdFenceRe.ReplaceAllString(s, " ")
	s = mdImageRe.ReplaceAllString(s, "$1")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = mdHeadingRe.ReplaceAllString(s, "")
	s = mdQuoteRe.ReplaceAllString(s, "")
	s = mdListRe.ReplaceAllString(s, "")
	s = mdInlineCodeRe.ReplaceAllString(s, "$1")
	s = mdEmphasisRe.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ")
	return clipRunes(s, maxRunes)
}

func clipRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	if maxRunes == 1 {
		return "…"
	}
	return strings.TrimSpace(string(r[:maxRunes-1])) + "…"
}

func (s *Service) phonePushTarget(ctx context.Context, tx pgx.Tx, sess Session) (subID string, ok bool, err error) {
	var enabled bool
	if err := tx.QueryRow(ctx, `SELECT grimm_phone_notifications FROM accounts WHERE id = $1`, sess.Account).Scan(&enabled); err != nil {
		return "", false, err
	}
	if !enabled {
		return "", false, nil
	}
	var isPhone bool
	err = tx.QueryRow(ctx, `SELECT origin_is_phone, coalesce(origin_subscription_id::text, '')
		FROM grimm_messages
		WHERE session_id = $1 AND channel = 'thread' AND kind = 'human'
		ORDER BY id DESC LIMIT 1`, sess.ID).Scan(&isPhone, &subID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !isPhone || subID == "" {
		return "", false, nil
	}
	return subID, true, nil
}

func (s *Service) isSessionVisibleOnSub(ctx context.Context, tx pgx.Tx, sessionID, subID string) (bool, error) {
	if subID == "" {
		return false, nil
	}
	var visible bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM grimm_session_presence
		WHERE session_id = $1 AND subscription_id = $2::uuid
		  AND visible = true AND last_seen_at >= $3
	)`, sessionID, subID, s.now().Add(-PresenceTTL)).Scan(&visible)
	return visible, err
}

func (s *Service) queuePhonePush(ctx context.Context, tx pgx.Tx, sess Session, kind, title, body, url string) error {
	subID, ok, err := s.phonePushTarget(ctx, tx, sess)
	if err != nil || !ok {
		return err
	}
	visible, err := s.isSessionVisibleOnSub(ctx, tx, sess.ID, subID)
	if err != nil || visible {
		return err
	}
	now := s.now()
	sendAfter := now.Add(PushDebounce)
	_, err = tx.Exec(ctx, `INSERT INTO grimm_push_state
		(session_id, account_id, pending_subscription_id, pending_kind, pending_title, pending_body, pending_url, pending_count, pending_since, pending_send_after)
		VALUES ($1, $2, $3::uuid, $4, $5, $6, $7, 1, $8, $9)
		ON CONFLICT (session_id) DO UPDATE
		SET pending_subscription_id = EXCLUDED.pending_subscription_id,
		    pending_kind = EXCLUDED.pending_kind,
		    pending_title = EXCLUDED.pending_title,
		    pending_body = EXCLUDED.pending_body,
		    pending_url = EXCLUDED.pending_url,
		    pending_count = CASE WHEN grimm_push_state.pending_send_after IS NULL THEN 1 ELSE grimm_push_state.pending_count + 1 END,
		    pending_since = coalesce(grimm_push_state.pending_since, EXCLUDED.pending_since),
		    pending_send_after = LEAST(
		        coalesce(grimm_push_state.pending_since, EXCLUDED.pending_since) + ($10::bigint * interval '1 millisecond'),
		        EXCLUDED.pending_send_after
		    )`,
		sess.ID, sess.Account, subID, kind, title, body, url, now, sendAfter, maxPushDebounceWindow.Milliseconds())
	return err
}

// reconcileReplyPush detects when the live manager finishes a reply (agent idle, no pending human
// delivery) and queues a debounced phone push if the session's latest human message came from a phone.
func (s *Service) reconcileReplyPush(ctx context.Context, tx pgx.Tx, sess Session) (bool, error) {
	m, ok, err := currentManager(ctx, tx, sess.ID)
	if err != nil || !ok || m.Status != "live" || m.AgentID == "" {
		return false, err
	}
	var agentStatus string
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT status FROM agents WHERE host = $1 AND id = $2), ''),
		EXISTS (SELECT 1 FROM commands WHERE host = $1 AND kind = 'send_message' AND args->>'agentId' = $2 AND status IN ('queued', 'sent', 'running'))
		OR EXISTS (SELECT 1 FROM grimm_messages WHERE session_id = $3 AND kind = 'human' AND delivered_at IS NULL)`,
		sess.Host, m.AgentID, sess.ID).Scan(&agentStatus, &busy); err != nil {
		return false, err
	}
	if agentStatus != "idle" || busy {
		return false, nil
	}
	var seq int
	var body string
	err = tx.QueryRow(ctx, `SELECT seq, body FROM grimm_thread
		WHERE session_id = $1 AND kind = 'assistant_message' AND epoch = $2
		ORDER BY seq DESC LIMIT 1`, sess.ID, m.Epoch).Scan(&seq, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var lastEpoch, lastSeq int
	var lastHumanID int64
	err = tx.QueryRow(ctx, `SELECT last_reply_epoch, last_reply_seq, last_notified_human_message_id FROM grimm_push_state WHERE session_id = $1`, sess.ID).Scan(&lastEpoch, &lastSeq, &lastHumanID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if m.Epoch < lastEpoch || (m.Epoch == lastEpoch && seq <= lastSeq) {
		return false, nil
	}
	var latestHumanID int64
	var originIsPhone bool
	var originSubID string
	err = tx.QueryRow(ctx, `SELECT id, origin_is_phone, coalesce(origin_subscription_id::text, '')
		FROM grimm_messages
		WHERE session_id = $1 AND channel = 'thread' AND kind = 'human' AND delivered_at IS NOT NULL
		ORDER BY id DESC LIMIT 1`, sess.ID).Scan(&latestHumanID, &originIsPhone, &originSubID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	nextHumanID := max(lastHumanID, latestHumanID)
	// Always advance cursors (including for non-human update turns and desktop turns)
	// so old assistant messages never re-trigger later.
	if _, err := tx.Exec(ctx, `INSERT INTO grimm_push_state (session_id, account_id, last_reply_epoch, last_reply_seq, last_notified_human_message_id)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (session_id) DO UPDATE
		SET last_reply_epoch = EXCLUDED.last_reply_epoch,
		    last_reply_seq = EXCLUDED.last_reply_seq,
		    last_notified_human_message_id = GREATEST(grimm_push_state.last_notified_human_message_id, EXCLUDED.last_notified_human_message_id)`,
		sess.ID, sess.Account, m.Epoch, seq, nextHumanID); err != nil {
		return false, err
	}
	// Only notify when this finished turn answers a new delivered human message,
	// never for turns triggered solely by a "[Grimm update]" worker wakeup.
	if latestHumanID <= lastHumanID {
		return true, nil
	}
	plain := StripMarkdownForPush(body, maxPushBodyRunes)
	if plain == "" {
		plain = "Grimm replied."
	}
	title := s.sessionPushTitle(sess)
	targetURL := fmt.Sprintf("/grimm/%s#item-t%d.%d", sess.ID, m.Epoch, seq)
	// Always emit to the SSE notification stream (e.g. Android Bubbles), regardless of origin Web Push subscription.
	if err := s.emitNotificationEvent(ctx, tx, sess, "reply", title, plain, targetURL); err != nil {
		return false, err
	}
	// Web Push still targets only phone-started chats with a Web Push subscription.
	if !originIsPhone || originSubID == "" {
		return true, nil
	}
	if err := s.queuePhonePush(ctx, tx, sess, "reply", title, plain, targetURL); err != nil {
		return false, err
	}
	return true, nil
}

// claimDuePush checks whether a debounced push for sess is ready to send.
// If still inside the debounce window, it returns the remaining wait duration.
// If due, it clears the pending queue and returns the push to deliver after tx commits.
func (s *Service) claimDuePush(ctx context.Context, tx pgx.Tx, sess Session) (*duePush, time.Duration, error) {
	var subID, title, body, targetURL string
	var sendAfter *time.Time
	err := tx.QueryRow(ctx, `SELECT coalesce(pending_subscription_id::text, ''), pending_title, pending_body, pending_url, pending_send_after
		FROM grimm_push_state WHERE session_id = $1`, sess.ID).Scan(&subID, &title, &body, &targetURL, &sendAfter)
	if errors.Is(err, pgx.ErrNoRows) || sendAfter == nil {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	now := s.now()
	if now.Before(*sendAfter) {
		return nil, sendAfter.Sub(now), nil
	}
	// Clear pending state in the DB before returning the push to send outside the tx.
	if _, err := tx.Exec(ctx, `UPDATE grimm_push_state
		SET last_pushed_at = $2,
		    pending_subscription_id = NULL, pending_kind = '', pending_title = '', pending_body = '',
		    pending_url = '', pending_count = 0, pending_since = NULL, pending_send_after = NULL
		WHERE session_id = $1`, sess.ID, now); err != nil {
		return nil, 0, err
	}
	// Re-check account setting, latest human origin, and live phone visibility at send time.
	targetSub, ok, err := s.phonePushTarget(ctx, tx, sess)
	if err != nil || !ok || targetSub != subID {
		return nil, 0, err
	}
	visible, err := s.isSessionVisibleOnSub(ctx, tx, sess.ID, targetSub)
	if err != nil || visible {
		return nil, 0, err
	}
	return &duePush{
		accountID: sess.Account,
		subID:     targetSub,
		msg: webpush.Message{
			Title:                       title,
			Body:                        body,
			URL:                         targetURL,
			Tag:                         "grimm-" + sess.ID,
			SuppressAndroidBrowserIfSSE: true,
		},
	}, 0, nil
}

func (s *Service) deliverPushBestEffort(ctx context.Context, due *duePush) {
	if due == nil || s.Push == nil {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, _, err := s.Push.SendSubscription(bounded, due.accountID, due.subID, due.msg); err != nil && ctx.Err() == nil {
		log.Printf("grimm push (%s): %v", due.msg.Tag, err)
	}
}
