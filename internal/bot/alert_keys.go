package bot

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// Scoped device alert key prefix, lifetime bounds, text caps, and per-key rate limits.
const (
	AlertKeyPrefix = "ibak_"

	DefaultAlertKeyTTL = 90 * 24 * time.Hour
	MaxAlertKeyTTL     = 365 * 24 * time.Hour

	MaxAlertDeviceNameRunes = 64
	MaxAlertIDRunes         = 128
	MaxAlertTitleRunes      = 120
	MaxAlertBodyRunes       = 1000

	AlertBurstLimit  = 5
	AlertBurstWindow = 5 * time.Minute
	AlertHourLimit   = 20
	AlertHourWindow  = time.Hour
)

// ErrAlertKeyInvalid is returned for unknown, malformed, expired, and revoked keys alike so
// callers cannot distinguish those states.
var ErrAlertKeyInvalid = &Error{Status: 401, Msg: "invalid or expired alert key"}

// ErrAlertBotUnavailable is returned when an active key belongs to an archived or deleted bot.
var ErrAlertBotUnavailable = &Error{Status: 403, Msg: "bot is archived or deleted"}

// AlertRateLimitError signals that a device alert key hit its burst or hourly quota.
type AlertRateLimitError struct {
	RetryAfter time.Duration
}

func (e *AlertRateLimitError) Error() string { return "rate limit exceeded" }

// AlertHeldBackCode is the fixed machine-readable code returned in 409 Conflict JSON responses
// when a bot's notify policy or quiet hours suppress a device alert.
const AlertHeldBackCode = "held_back"

// AlertHeldBackError signals that a bot's notify policy or quiet hours suppressed an alert
// without storing it or consuming the caller's idempotency key or rate-limit quota.
type AlertHeldBackError struct {
	Reason string
}

func (e *AlertHeldBackError) Error() string { return e.Reason }

// AlertKey represents a bot device alert credential. Key is populated only on creation.
type AlertKey struct {
	ID         string     `json:"id"`
	BotID      string     `json:"botId"`
	DeviceName string     `json:"deviceName"`
	Prefix     string     `json:"prefix"`
	Key        string     `json:"key,omitempty"`
	CreatedAt  time.Time  `json:"createdAt" tstype:"string"`
	ExpiresAt  time.Time  `json:"expiresAt" tstype:"string"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty" tstype:"string | null"`
	RevokedAt  *time.Time `json:"revokedAt,omitempty" tstype:"string | null"`
}

// AlertKeyAuth holds the verified identity bound to an active device alert key.
type AlertKeyAuth struct {
	AccountID  int64
	KeyID      string
	BotID      string
	BotSlug    string
	BotName    string
	DeviceName string
}

// DeviceAlertRequest is the caller payload for POST /api/bot-alerts.
type DeviceAlertRequest struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Urgency string `json:"urgency"`
}

// DeviceAlertResult reports the durable notification recorded for a device alert.
type DeviceAlertResult struct {
	ID         string    `json:"id"`
	EventID    int64     `json:"eventId"`
	BotID      string    `json:"botId"`
	BotSlug    string    `json:"botSlug"`
	DeviceName string    `json:"deviceName"`
	Urgency    string    `json:"urgency"`
	CreatedAt  time.Time `json:"createdAt"`
	Replayed   bool      `json:"replayed"`
}

var (
	// Protocol-relative //host, dangerous colon schemes, emails, and bare domains (all "://" forms are rejected directly).
	reAlertProtoRel      = regexp.MustCompile(`(?:^|[\s(<\[])//\S`)
	reAlertScriptScheme  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9+.-])(?:javascript|vbscript):`)
	reAlertMailtoScheme  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9+.-])mailto:\S`)
	reAlertPhoneScheme   = regexp.MustCompile(`(?i)(?:^|[^a-z0-9+.-])(?:tel|sms):[+0-9(]`)
	reAlertDataURI       = regexp.MustCompile(`(?i)(?:^|[^a-z0-9+.-])data:(?:[a-z0-9.+-]+/[a-z0-9.+-]+|;base64|,)`)
	reAlertFileURI       = regexp.MustCompile(`(?i)(?:^|[^a-z0-9+.-])file:/\S`)
	reAlertEmail         = regexp.MustCompile(`(?i)(?:^|[^a-z0-9._%+-])[a-z0-9._%+-]+@[a-z0-9-]+(?:\.[a-z0-9-]+)+`)
	reAlertBareDomain    = regexp.MustCompile(`(?i)(?:^|[\s(<\[])(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,24}(?:[/?#:\s)\]>.,;!?]|$)`)
	reAlertMDLink        = regexp.MustCompile(`\[[^\]]+\]\([^)]+\)`)
	reAlertMDRefLink     = regexp.MustCompile(`\[[^\]]+\]\[[^\]]*\]`)
	reAlertMDRefDef      = regexp.MustCompile(`(?m)^\s*\[[^\]]+\]:\s*\S`)
	reAlertHTMLTag       = regexp.MustCompile(`<[!/]?[a-zA-Z][^>]*>`)
	reAlertBacktick      = regexp.MustCompile("`")
	reAlertCodeFence     = regexp.MustCompile(`(?m)^\s*(?:` + "```" + `|~~~)`)
	reAlertMDBoldStar    = regexp.MustCompile(`\*\*[^\n*]+?\*\*`)
	reAlertMDBoldUnder   = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])__[^\n_]+?__(?:$|[^A-Za-z0-9_])`)
	reAlertMDStrike      = regexp.MustCompile(`~~[^\n~]+?~~`)
	reAlertMDItalicStar  = regexp.MustCompile(`(?:^|[^\\*A-Za-z0-9])\*[^\s*](?:[^\n*]*?[^\s*])?\*(?:$|[^*A-Za-z0-9])`)
	reAlertMDItalicUnder = regexp.MustCompile(`(?:^|[^\\_A-Za-z0-9])_[^\s_](?:[^\n_]*?[^\s_])?_(?:$|[^_A-Za-z0-9])`)
	reAlertMDLineMarkup  = regexp.MustCompile(`(?m)^\s*(?:#{1,6}\s+|>\s+)`)
	reAlertMDList        = regexp.MustCompile(`(?m)^\s*[-*+]\s+\S`)
	reAlertMDTable       = regexp.MustCompile(`(?m)^\s*\|.*\|`)
)

func containsMarkupOrLink(s string) bool {
	return strings.Contains(s, "://") ||
		reAlertProtoRel.MatchString(s) ||
		reAlertScriptScheme.MatchString(s) ||
		reAlertMailtoScheme.MatchString(s) ||
		reAlertPhoneScheme.MatchString(s) ||
		reAlertDataURI.MatchString(s) ||
		reAlertFileURI.MatchString(s) ||
		reAlertEmail.MatchString(s) ||
		reAlertBareDomain.MatchString(s) ||
		reAlertMDLink.MatchString(s) ||
		reAlertMDRefLink.MatchString(s) ||
		reAlertMDRefDef.MatchString(s) ||
		reAlertHTMLTag.MatchString(s) ||
		reAlertBacktick.MatchString(s) ||
		reAlertCodeFence.MatchString(s) ||
		reAlertMDBoldStar.MatchString(s) ||
		reAlertMDBoldUnder.MatchString(s) ||
		reAlertMDStrike.MatchString(s) ||
		reAlertMDItalicStar.MatchString(s) ||
		reAlertMDItalicUnder.MatchString(s) ||
		reAlertMDLineMarkup.MatchString(s) ||
		reAlertMDList.MatchString(s) ||
		reAlertMDTable.MatchString(s)
}

func hasDisallowedRune(s string, allowNewlineTab bool) bool {
	for _, r := range s {
		if allowNewlineTab && (r == '\n' || r == '\t') {
			continue
		}
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return true
		}
	}
	return false
}

func cleanAlertDeviceName(raw string) (string, error) {
	name, err := oneLine("deviceName", raw, MaxAlertDeviceNameRunes, true)
	if err != nil {
		return "", err
	}
	if hasDisallowedRune(name, false) {
		return "", bad("deviceName cannot contain control, format, or line-separator characters")
	}
	if strings.ContainsAny(name, "<>`[]|") || containsMarkupOrLink(name) {
		return "", bad("deviceName must be plain text without links or markup")
	}
	return name, nil
}

func cleanAlertRequest(req DeviceAlertRequest) (id, title, body, urgency string, err error) {
	id = strings.TrimSpace(req.ID)
	if id == "" || !utf8Valid(id) || utf8.RuneCountInString(id) > MaxAlertIDRunes {
		return "", "", "", "", bad("id must be 1 to %d characters", MaxAlertIDRunes)
	}
	if hasDisallowedRune(id, false) {
		return "", "", "", "", bad("id cannot contain control, format, or line-separator characters")
	}
	for _, r := range id {
		if unicode.IsSpace(r) {
			return "", "", "", "", bad("id cannot contain whitespace or control characters")
		}
	}

	title, err = oneLine("title", req.Title, MaxAlertTitleRunes, true)
	if err != nil {
		return "", "", "", "", err
	}
	if hasDisallowedRune(title, false) {
		return "", "", "", "", bad("title cannot contain control, format, or line-separator characters")
	}
	if containsMarkupOrLink(title) {
		return "", "", "", "", bad("title must be plain text without links or markup")
	}

	body = strings.ReplaceAll(req.Body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	body = strings.TrimSpace(body)
	if !utf8Valid(body) || utf8.RuneCountInString(body) > MaxAlertBodyRunes {
		return "", "", "", "", bad("body is longer than %d characters", MaxAlertBodyRunes)
	}
	if hasDisallowedRune(body, true) {
		return "", "", "", "", bad("body cannot contain control, format, or line-separator characters")
	}
	if body != "" && containsMarkupOrLink(body) {
		return "", "", "", "", bad("body must be plain text without links or markup")
	}

	urgency = strings.TrimSpace(req.Urgency)
	if urgency != UrgencyNormal && urgency != UrgencyUrgent {
		return "", "", "", "", bad("urgency must be %q or %q", UrgencyNormal, UrgencyUrgent)
	}
	return id, title, body, urgency, nil
}

func randomAlertToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func formatDeviceAlertTitle(botName, deviceName, title string) string {
	bn := clipText(webpush.PlainTitle(botName), 48)
	if bn == "" {
		bn = "Bot"
	}
	return clipText(fmt.Sprintf("%s [%s]: %s", bn, deviceName, title), maxNoticeTitle)
}

// CreateAlertKey issues a new scoped device alert key for one live (non-archived, non-deleted)
// bot of account. Only the SHA-256 hash and prefix are persisted; the raw key is returned once.
func (s *Store) CreateAlertKey(ctx context.Context, account int64, botRef, deviceName string, expiresAt time.Time) (AlertKey, error) {
	cleanDevice, err := cleanAlertDeviceName(deviceName)
	if err != nil {
		return AlertKey{}, err
	}
	now := s.now()
	if expiresAt.IsZero() {
		expiresAt = now.Add(DefaultAlertKeyTTL)
	} else {
		expiresAt = expiresAt.UTC()
	}
	if !expiresAt.After(now) {
		return AlertKey{}, bad("expiresAt must be in the future")
	}
	if expiresAt.Sub(now) > MaxAlertKeyTTL+time.Minute {
		return AlertKey{}, bad("expiresAt cannot be more than %d days away", int(MaxAlertKeyTTL/(24*time.Hour)))
	}

	raw := AlertKeyPrefix + randomAlertToken()
	prefix := raw[:12]
	out := AlertKey{
		DeviceName: cleanDevice,
		Prefix:     prefix,
		Key:        raw,
		CreatedAt:  now,
		ExpiresAt:  expiresAt,
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, botRef, true)
		if err != nil {
			return err
		}
		out.BotID = b.ID
		if err := tx.QueryRow(ctx, `INSERT INTO bot_alert_keys (account_id, bot_id, device_name, key_prefix, key_hash, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id::text`,
			account, b.ID, cleanDevice, prefix, SHA256(raw), now, expiresAt).Scan(&out.ID); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt: now, AccountID: audit.AccountID(account), Action: "bot_alert_key.create", ObjectType: "bot_alert_key", ObjectID: out.ID,
			Summary: map[string]any{"bot_id": b.ID, "slug": b.Slug, "device_name": cleanDevice, "expires_at": expiresAt.UTC().Format(time.RFC3339)},
		})
	})
	if err != nil {
		return AlertKey{}, err
	}
	return out, nil
}

// RevokeAlertKey marks one live device alert key revoked for account's bot. Returns false if no
// active key matches keyID for that bot, and ErrNotFound if the bot does not belong to account.
func (s *Store) RevokeAlertKey(ctx context.Context, account int64, botRef, keyID string) (bool, error) {
	if !uuidRe.MatchString(keyID) {
		return false, nil
	}
	var revoked bool
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		b, err := loadBot(ctx, tx, account, botRef, false)
		if err != nil {
			return err
		}
		now := s.now()
		var deviceName string
		err = tx.QueryRow(ctx, `UPDATE bot_alert_keys SET revoked_at = $4
			WHERE account_id = $1 AND bot_id = $2 AND id = $3 AND revoked_at IS NULL RETURNING device_name`,
			account, b.ID, keyID, now).Scan(&deviceName)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		revoked = true
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt: now, AccountID: audit.AccountID(account), Action: "bot_alert_key.revoke", ObjectType: "bot_alert_key", ObjectID: keyID,
			Summary: map[string]any{"bot_id": b.ID, "slug": b.Slug, "device_name": deviceName},
		})
	})
	return revoked, err
}

// AuthenticateAlertKey verifies a raw ibak_ bearer token without distinguishing unknown, expired,
// and revoked keys. Only an active key whose bot was archived or deleted receives ErrAlertBotUnavailable.
func (s *Store) AuthenticateAlertKey(ctx context.Context, rawKey string) (AlertKeyAuth, error) {
	if !strings.HasPrefix(rawKey, AlertKeyPrefix) {
		return AlertKeyAuth{}, ErrAlertKeyInvalid
	}
	wantHash := SHA256(rawKey)
	var (
		auth       AlertKeyAuth
		storedHash string
		expiresAt  time.Time
		revoked    bool
		botStatus  string
		botDeleted bool
	)
	err := s.DB.QueryRow(ctx, `SELECT k.account_id, k.id::text, k.key_hash, k.device_name, k.expires_at, k.revoked_at IS NOT NULL,
			b.id::text, b.slug, b.name, b.status, b.deleted_at IS NOT NULL
		FROM bot_alert_keys k
		JOIN bots b ON b.id = k.bot_id
		WHERE k.key_hash = $1`, wantHash).
		Scan(&auth.AccountID, &auth.KeyID, &storedHash, &auth.DeviceName, &expiresAt, &revoked,
			&auth.BotID, &auth.BotSlug, &auth.BotName, &botStatus, &botDeleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return AlertKeyAuth{}, ErrAlertKeyInvalid
	}
	if err != nil {
		return AlertKeyAuth{}, err
	}
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(wantHash)) != 1 {
		return AlertKeyAuth{}, ErrAlertKeyInvalid
	}
	if revoked || !expiresAt.After(s.now()) {
		return AlertKeyAuth{}, ErrAlertKeyInvalid
	}
	if botDeleted || botStatus == StatusArchived {
		return AlertKeyAuth{}, ErrAlertBotUnavailable
	}
	return auth, nil
}

// SendDeviceAlert durably records a plain-text bot_alert notification for the key's bound bot
// without starting any turn or workflow run and without needing any online host.
//
// The bot's notify_policy and quiet_hours apply through the same noticeHeldBackReason rules as
// bot turns; when held back, SendDeviceAlert returns *AlertHeldBackError (409 Conflict with
// machine-readable code "held_back") without storing a delivery or consuming the idempotency key
// or rate-limit quota. A device whose next step depends on acceptance must send urgency "urgent",
// because quiet hours hold back "normal" alerts while never holding back "urgent" alerts.
// Archiving a bot permanently revokes its alert keys in the same transaction; undoing archive
// does not restore them.
//
// A nil error guarantees that notification_events and bot_alert_deliveries are committed in
// Postgres and Postgres NOTIFY has woken live SSE clients (with Last-Event-ID catch-up), and that
// best-effort Web Push dispatch runs under a detached context (context.WithoutCancel, 15s timeout)
// once for new (non-replayed) alerts so a caller disconnect after commit does not cancel the push.
// A server crash between commit and push dispatch can still miss Web Push while the stored row
// remains in notification_events. A nil error does not guarantee phone connectivity, third-party
// push relay delivery, OS/DND override, an Android banner while that bot's chat is open on screen
// (ConversationNotifier suppresses banners when isConversationVisible is true, and device alerts
// are not written as chat messages), or that unread earlier alerts for the same bot remain
// separate (Android replaces one of the same bot and urgency; Web Push, any of the same bot).
func (s *Store) SendDeviceAlert(ctx context.Context, auth AlertKeyAuth, req DeviceAlertRequest) (DeviceAlertResult, error) {
	id, title, body, urgency, err := cleanAlertRequest(req)
	if err != nil {
		return DeviceAlertResult{}, err
	}
	now := s.now()
	var (
		out            DeviceAlertResult
		accountID      int64
		botID          string
		formattedTitle string
		formattedBody  string
		noticeURL      string
	)
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// Lock bots FOR KEY SHARE before locking bot_alert_keys FOR UPDATE so lock ordering
		// matches archiveBot (bots -> bot_alert_keys) and avoids 40P01 deadlocks on concurrent archive.
		var botLocked int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM bots WHERE id = $1 AND account_id = $2 FOR KEY SHARE`,
			auth.BotID, auth.AccountID).Scan(&botLocked); errors.Is(err, pgx.ErrNoRows) {
			return ErrAlertKeyInvalid
		} else if err != nil {
			return err
		}
		var (
			deviceName      string
			expiresAt       time.Time
			revoked         bool
			botSlug         string
			botName         string
			botStatus       string
			botDeleted      bool
			botNotifyPolicy string
			botQuietHours   json.RawMessage
		)
		// Lock the key row so concurrent retries with the same id and rate-limit checks serialize cleanly.
		err := tx.QueryRow(ctx, `SELECT k.account_id, k.bot_id::text, k.device_name, k.expires_at, k.revoked_at IS NOT NULL,
				b.slug, b.name, b.status, b.deleted_at IS NOT NULL, b.notify_policy, b.quiet_hours
			FROM bot_alert_keys k
			JOIN bots b ON b.id = k.bot_id
			WHERE k.id = $1
			FOR UPDATE OF k`, auth.KeyID).
			Scan(&accountID, &botID, &deviceName, &expiresAt, &revoked, &botSlug, &botName, &botStatus, &botDeleted, &botNotifyPolicy, &botQuietHours)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAlertKeyInvalid
		}
		if err != nil {
			return err
		}
		if revoked || !expiresAt.After(now) {
			return ErrAlertKeyInvalid
		}
		if botDeleted || botStatus == StatusArchived {
			return ErrAlertBotUnavailable
		}

		// Idempotency: return the first accepted result without charging the rate limit or sending twice.
		var (
			existingEventID *int64
			existingUrgency string
			existingAt      time.Time
		)
		err = tx.QueryRow(ctx, `SELECT notification_event_id, urgency, created_at
			FROM bot_alert_deliveries
			WHERE key_id = $1 AND idempotency_key = $2`, auth.KeyID, id).
			Scan(&existingEventID, &existingUrgency, &existingAt)
		if err == nil {
			if _, uerr := tx.Exec(ctx, `UPDATE bot_alert_keys SET last_used_at = $2 WHERE id = $1`, auth.KeyID, now); uerr != nil {
				return uerr
			}
			var evID int64
			if existingEventID != nil {
				evID = *existingEventID
			}
			out = DeviceAlertResult{
				ID:         id,
				EventID:    evID,
				BotID:      botID,
				BotSlug:    botSlug,
				DeviceName: deviceName,
				Urgency:    existingUrgency,
				CreatedAt:  existingAt.UTC(),
				Replayed:   true,
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		// Enforce the bot's notify_policy and quiet_hours without consuming id or rate-limit quota.
		if reason := noticeHeldBackReason(botNotifyPolicy, botQuietHours, urgency, now); reason != "" {
			return &AlertHeldBackError{Reason: reason}
		}

		// Per-key durable rate limits (burst + hourly).
		var (
			burstCount  int
			hourCount   int
			oldestBurst *time.Time
			oldestHour  *time.Time
		)
		burstCutoff := now.Add(-AlertBurstWindow)
		hourCutoff := now.Add(-AlertHourWindow)
		if err := tx.QueryRow(ctx, `SELECT
				count(*) FILTER (WHERE created_at > $2)::int,
				min(created_at) FILTER (WHERE created_at > $2),
				count(*)::int,
				min(created_at)
			FROM bot_alert_deliveries
			WHERE key_id = $1 AND created_at > $3`, auth.KeyID, burstCutoff, hourCutoff).
			Scan(&burstCount, &oldestBurst, &hourCount, &oldestHour); err != nil {
			return err
		}
		var retryAfter time.Duration
		if burstCount >= AlertBurstLimit && oldestBurst != nil {
			if d := oldestBurst.Add(AlertBurstWindow).Sub(now); d > retryAfter {
				retryAfter = d
			}
		}
		if hourCount >= AlertHourLimit && oldestHour != nil {
			if d := oldestHour.Add(AlertHourWindow).Sub(now); d > retryAfter {
				retryAfter = d
			}
		}
		if burstCount >= AlertBurstLimit || hourCount >= AlertHourLimit {
			if retryAfter < time.Second {
				retryAfter = time.Second
			}
			return &AlertRateLimitError{RetryAfter: retryAfter}
		}

		formattedTitle = formatDeviceAlertTitle(botName, deviceName, title)
		formattedBody = body
		noticeURL = "/bots/" + botSlug
		eventID, err := webpush.RecordEvent(ctx, tx, accountID, webpush.NotificationEvent{
			Kind:              "bot_alert",
			ConversationID:    "bot-" + botID,
			ConversationTitle: botName,
			Title:             formattedTitle,
			Body:              formattedBody,
			URL:               noticeURL,
			Tag:               "bot-" + botID,
			Urgency:           urgency,
			CreatedAt:         now,
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO bot_alert_deliveries
			(account_id, key_id, bot_id, idempotency_key, notification_event_id, urgency, title, body, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			accountID, auth.KeyID, botID, id, eventID, urgency, title, body, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bot_alert_keys SET last_used_at = $2 WHERE id = $1`, auth.KeyID, now); err != nil {
			return err
		}
		out = DeviceAlertResult{
			ID:         id,
			EventID:    eventID,
			BotID:      botID,
			BotSlug:    botSlug,
			DeviceName: deviceName,
			Urgency:    urgency,
			CreatedAt:  now.UTC(),
			Replayed:   false,
		}
		return nil
	})
	if err != nil {
		return DeviceAlertResult{}, err
	}
	if !out.Replayed && s.Push != nil {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if _, _, perr := s.Push.SendAccount(pctx, accountID, webpush.Message{
			Title:                       formattedTitle,
			Body:                        formattedBody,
			URL:                         noticeURL,
			Tag:                         "bot-" + botID,
			SuppressAndroidBrowserIfSSE: true,
		}); perr != nil {
			log.Printf("bot %s device alert push: %v", botID, perr)
		}
	}
	return out, nil
}
