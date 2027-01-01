package webpush

import (
	"context"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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

// NotificationEvent is a single notice (a row of notices with a place in the stream), streamed over SSE to
// native clients such as the Intelligence Android app (shown as standard Android notifications).
type NotificationEvent struct {
	ID   int64  `json:"id"`
	Kind string `json:"kind"`
	// ConversationID is that of BotID or RunID when left out.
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
	// Actions are the notice's buttons (notices.actions), as on a Web Push Message.
	Actions []Action `json:"actions,omitempty"`
	// AvatarShape and AvatarColor are a bot's character (bot.Look) for native conversation bubbles, as /bots draws it;
	// BotEmoji and AvatarTone its picture in an app from before characters. All are hydrated when streaming from the bots table and omitted for non-bot events; older clients ignore them.
	BotEmoji    string    `json:"botEmoji,omitempty"`
	AvatarTone  *int      `json:"avatarTone,omitempty"`
	AvatarShape string    `json:"avatarShape,omitempty"`
	AvatarColor string    `json:"avatarColor,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	// BotID is the bot, or RunID the workflow run, that the notice is about.
	BotID string `json:"-"`
	RunID string `json:"-"`
	// TurnID is the bot turn that sends the notice while it runs, MessageID the bot message it is about:
	// the notice counts as read once that message is (SettleReads).
	TurnID    string `json:"-"`
	MessageID int64  `json:"-"`
	// DedupeKey is what is told once for each account; a second notice with it fails.
	DedupeKey string `json:"-"`
	// Data is what only its kind has (notices.data).
	Data map[string]any `json:"-"`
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

// RecordEvent writes a notice for accountID, at the end of the stream to its devices, and announces it on
// Postgres NOTIFY in the same statement/transaction so SSE clients wake up only after commit. It waits for its bot and
// its run before it takes its place: a device goes on from the last place it has, so a notice that waited with a
// place could be passed by a later one and never be sent. So take the locks you need before you call it, not after.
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
	conversation := strings.TrimSpace(ev.ConversationID)
	switch {
	case conversation != "":
	case ev.BotID != "":
		conversation = "bot-" + ev.BotID
	case ev.RunID != "":
		conversation = "workflow-" + ev.RunID
	}
	data := map[string]any{"conversation_title": strings.TrimSpace(ev.ConversationTitle)}
	if tag := strings.TrimSpace(ev.Tag); tag != "" {
		data["tag"] = tag
	}
	maps.Copy(data, ev.Data)
	urgency, alertLevel := normalizeUrgencyAndLevel(ev.Urgency, ev.AlertLevel)
	if alertLevel != "" {
		urgency = alertLevel
	}
	var id int64
	var ignored string
	err := q.QueryRow(ctx, `WITH bot AS MATERIALIZED (SELECT FROM bots WHERE id = nullif($10, '')::uuid FOR KEY SHARE),
	run AS MATERIALIZED (SELECT FROM workflow_runs WHERE id = nullif($13, '')::uuid FOR KEY SHARE),
	place AS (SELECT nextval('notices_id_seq') AS id WHERE (SELECT count(*) FROM bot) + (SELECT count(*) FROM run) >= 0), ins AS (
		INSERT INTO notices (id, stream_id, account_id, kind, dedupe_key, status, urgency, conversation, title, body, url, actions,
			bot_id, turn_id, message_id, run_id, created_at, sent_at, data)
		SELECT id, id, $1, $2, nullif($3, ''), 'sent', $4, $5, $6, $7, $8, $9,
			nullif($10, '')::uuid, nullif($11, '')::uuid, nullif($12::bigint, 0), nullif($13, '')::uuid, $14, $14, $15 FROM place
		RETURNING id
	)
	SELECT ins.id, pg_notify('fleet', $16)::text FROM ins`,
		accountID,
		strings.TrimSpace(ev.Kind),
		ev.DedupeKey,
		urgency,
		conversation,
		strings.TrimSpace(ev.Title),
		strings.TrimSpace(ev.Body),
		strings.TrimSpace(ev.URL),
		actions,
		ev.BotID,
		ev.TurnID,
		ev.MessageID,
		ev.RunID,
		createdAt,
		data,
		fleet.NotificationsTopic(accountID),
	).Scan(&id, &ignored)
	return id, err
}

// Execer is satisfied by both *pgxpool.Pool and pgx.Tx.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// SettleReads writes read_at on the notices of the account's bots that the owner has read by now, on any device: the
// notice's own message is read (bot_reads), or the bot was read after the notice, has nothing unread and is not
// still writing. bot "" is all of them. Notices of runs have no read state. A notice that another transaction is
// changing right now is waited for, or with wait false left to the next call. A stream waits: another stream may
// have stored the read and not committed it yet, and its own device must hear of it too.
func SettleReads(ctx context.Context, q Execer, account int64, bot string, now time.Time, wait bool) error {
	lock := "FOR UPDATE OF e SKIP LOCKED"
	if wait {
		lock = "ORDER BY e.id FOR UPDATE OF e"
	}
	_, err := q.Exec(ctx, `UPDATE notices n SET read_at = $3 FROM (
		SELECT e.id FROM bot_reads rd
		JOIN notices e ON e.account_id = rd.account_id AND e.bot_id = rd.bot_id AND e.stream_id IS NOT NULL AND e.read_at IS NULL
		WHERE rd.account_id = $1 AND ($2 = '' OR rd.bot_id = nullif($2, '')::uuid) AND (
			EXISTS (SELECT 1 FROM bot_messages m
				WHERE m.id = e.message_id AND m.bot_id = rd.bot_id AND m.role = 'bot' AND m.id <= rd.last_read_message_id)
			OR EXISTS (SELECT 1 FROM bot_messages m
				WHERE m.turn_id = e.turn_id AND m.bot_id = rd.bot_id AND m.role = 'bot' AND m.created_at >= e.created_at
					AND m.id <= rd.last_read_message_id)
			OR (rd.updated_at >= e.created_at
				AND NOT EXISTS (SELECT 1 FROM bot_unread_messages x WHERE x.bot_id = rd.bot_id)
				-- its message may still be on the way
				AND NOT EXISTS (SELECT 1 FROM bot_turns t
					WHERE t.bot_id = rd.bot_id AND t.status IN ('starting', 'running')
						AND (t.id = e.turn_id OR (e.turn_id IS NULL AND t.created_at <= e.created_at)))))
		`+lock+`) r
		WHERE n.id = r.id`, account, bot, now)
	return err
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
