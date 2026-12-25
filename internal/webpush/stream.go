package webpush

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// StreamClientFreshTTL is how recent a connected SSE client's last_seen_at must be for it to
// count as actively suppressing duplicate Android browser Web Push notifications.
const StreamClientFreshTTL = 2 * time.Minute

// AlertLevelEmergency is the top alert level above urgent (sounds day and night).
// Emergency events keep Urgency = "urgent" so older app versions still treat them as urgent.
const AlertLevelEmergency = "emergency"

// NotificationEvent is a single event written to notification_events and streamed over SSE to
// native clients such as the Intelligence Android app (shown as standard Android notifications).
type NotificationEvent struct {
	ID                int64  `json:"id"`
	Kind              string `json:"kind"`
	ConversationID    string `json:"conversationId"`
	ConversationTitle string `json:"conversationTitle"`
	Title             string `json:"title"`
	Body              string `json:"body"`
	URL               string `json:"url"`
	Tag               string `json:"tag,omitempty"`
	// Urgency is "low", "normal", or "urgent" (default "normal"). Emergency events keep "urgent"
	// here for older app compatibility and set AlertLevel = "emergency".
	Urgency string `json:"urgency,omitempty"`
	// AlertLevel is "" or "emergency" (top level above urgent).
	AlertLevel string `json:"alertLevel,omitempty"`
	// Actions are the notice's buttons (notification_events.actions), as on a Web Push Message.
	Actions []Action `json:"actions,omitempty"`
	// AvatarShape and AvatarColor are a bot's character (bot.Look) for native conversation bubbles, as /bots draws it;
	// BotEmoji and AvatarTone its picture in an app from before characters. All are hydrated when streaming from the bots table and omitted for non-bot events; older clients ignore them.
	BotEmoji    string    `json:"botEmoji,omitempty"`
	AvatarTone  *int      `json:"avatarTone,omitempty"`
	AvatarShape string    `json:"avatarShape,omitempty"`
	AvatarColor string    `json:"avatarColor,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	// TurnID is the bot turn that sends the notice while it runs, MessageID the bot message it is about:
	// the notice counts as read once that message is (the notification_event_reads view).
	TurnID    string `json:"-"`
	MessageID int64  `json:"-"`
	// AskEventID is the ask a workflow_ask notice is about (workflow_run_events.id), which alerts once;
	// AskEscalated says that this notice is an escalation of it, which may alert again.
	AskEventID   int64 `json:"-"`
	AskEscalated bool  `json:"-"`
}

func normalizeUrgencyAndLevel(u, level string) (string, string) {
	uNorm := strings.ToLower(strings.TrimSpace(u))
	lNorm := strings.ToLower(strings.TrimSpace(level))
	if uNorm == AlertLevelEmergency || lNorm == AlertLevelEmergency {
		return "urgent", AlertLevelEmergency
	}
	switch uNorm {
	case "low", "normal", "urgent":
		return uNorm, ""
	default:
		return "normal", ""
	}
}

// RowQuerier is satisfied by both *pgxpool.Pool and pgx.Tx.
type RowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// RecordEvent inserts a notification event for accountID and announces it on Postgres NOTIFY
// in the same statement/transaction so SSE clients wake up only after commit.
func RecordEvent(ctx context.Context, q RowQuerier, accountID int64, ev NotificationEvent) (int64, error) {
	if accountID == 0 || q == nil {
		return 0, nil
	}
	createdAt := ev.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	actions := ev.Actions
	if actions == nil {
		actions = []Action{}
	}
	urgency, alertLevel := normalizeUrgencyAndLevel(ev.Urgency, ev.AlertLevel)
	var id int64
	var ignored string
	err := q.QueryRow(ctx, `WITH ins AS (
		INSERT INTO notification_events
			(account_id, kind, conversation_id, conversation_title, title, body, url, tag, urgency, alert_level, created_at, actions, turn_id, message_id, ask_event_id, ask_escalated)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $13, nullif($14, '')::uuid, $15, nullif($16::bigint, 0), $17)
		RETURNING id
	)
	SELECT ins.id, pg_notify('fleet', $12)::text FROM ins`,
		accountID,
		strings.TrimSpace(ev.Kind),
		strings.TrimSpace(ev.ConversationID),
		strings.TrimSpace(ev.ConversationTitle),
		strings.TrimSpace(ev.Title),
		strings.TrimSpace(ev.Body),
		strings.TrimSpace(ev.URL),
		strings.TrimSpace(ev.Tag),
		urgency,
		alertLevel,
		createdAt,
		fleet.NotificationsTopic(accountID),
		actions,
		ev.TurnID,
		ev.MessageID,
		ev.AskEventID,
		ev.AskEscalated,
	).Scan(&id, &ignored)
	return id, err
}

// UpsertStreamClient records a connected SSE notification client in notification_stream_clients.
func UpsertStreamClient(ctx context.Context, db *pgxpool.Pool, accountID int64, clientID, deviceName, platform string, suppressPhoneWebPush bool, now time.Time) error {
	if db == nil || accountID == 0 || strings.TrimSpace(clientID) == "" {
		return nil
	}
	clientID = clipRunesSimple(strings.TrimSpace(clientID), 128)
	deviceName = clipRunesSimple(strings.TrimSpace(deviceName), 128)
	platform = normalizePlatform(platform)
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var prevName, prevPlatform string
		var prevSuppress bool
		hadBefore := false
		if err := tx.QueryRow(ctx, `SELECT device_name, platform, suppress_phone_web_push FROM notification_stream_clients
			WHERE account_id = $1 AND client_id = $2 FOR UPDATE`, accountID, clientID).
			Scan(&prevName, &prevPlatform, &prevSuppress); err == nil {
			hadBefore = true
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO notification_stream_clients
			(account_id, client_id, device_name, platform, suppress_phone_web_push, connected, connected_at, last_seen_at)
			VALUES ($1, $2, $3, $4, $5, true, $6, $6)
			ON CONFLICT (account_id, client_id) DO UPDATE
			SET device_name = EXCLUDED.device_name,
			    platform = EXCLUDED.platform,
			    suppress_phone_web_push = EXCLUDED.suppress_phone_web_push,
			    connected = true,
			    connected_at = EXCLUDED.connected_at,
			    last_seen_at = EXCLUDED.last_seen_at`,
			accountID, clientID, deviceName, platform, suppressPhoneWebPush, now); err != nil {
			return err
		}
		if !hadBefore || prevName != deviceName || prevPlatform != platform || prevSuppress != suppressPhoneWebPush {
			return audit.RecordTx(ctx, tx, audit.Entry{
				CreatedAt:  now,
				AccountID:  audit.AccountID(accountID),
				Action:     "device.connect",
				ObjectType: "device",
				ObjectID:   clientID,
				Summary: map[string]any{
					"kind":                    "sse_client",
					"device_name":             deviceName,
					"platform":                platform,
					"suppress_phone_web_push": suppressPhoneWebPush,
				},
			})
		}
		return nil
	})
}

// HeartbeatStreamClient refreshes last_seen_at for a connected SSE notification client.
func HeartbeatStreamClient(ctx context.Context, db *pgxpool.Pool, accountID int64, clientID string, now time.Time) error {
	if db == nil || accountID == 0 || strings.TrimSpace(clientID) == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	_, err := db.Exec(ctx, `UPDATE notification_stream_clients
		SET last_seen_at = $3, connected = true
		WHERE account_id = $1 AND client_id = $2`,
		accountID, clipRunesSimple(strings.TrimSpace(clientID), 128), now)
	return err
}

// DisconnectStreamClient marks an SSE notification client as disconnected.
func DisconnectStreamClient(ctx context.Context, db *pgxpool.Pool, accountID int64, clientID string, now time.Time) error {
	if db == nil || accountID == 0 || strings.TrimSpace(clientID) == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	_, err := db.Exec(ctx, `UPDATE notification_stream_clients
		SET connected = false, last_seen_at = $3
		WHERE account_id = $1 AND client_id = $2`,
		accountID, clipRunesSimple(strings.TrimSpace(clientID), 128), now)
	return err
}

// IsAndroidBrowserUserAgent reports whether a Web Push subscription's User-Agent is an Android browser.
func IsAndroidBrowserUserAgent(ua string) bool {
	return strings.Contains(strings.ToLower(ua), "android")
}

func normalizePlatform(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "android", "ios", "web", "desktop":
		return strings.ToLower(strings.TrimSpace(p))
	default:
		return "android"
	}
}

func clipRunesSimple(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}
