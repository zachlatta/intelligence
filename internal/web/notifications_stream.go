package web

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/webpush"
)

const notificationReplayLimit = 50

// unreadReplayLimit is how many unread bot notices an updated app gets back: emergencies first, then
// urgent ones, then the others, the newest of each. Android shows at most 50 notifications of one app
// (25 on Android 11) and refuses any after that.
const unreadReplayLimit = 30

// notificationReadWindow is how old a notice may be for its read state or its replay to be sent.
const notificationReadWindow = 7 * 24 * time.Hour

// notificationStream is GET /api/notifications/stream.
// Streams live per-account notification_events over Server-Sent Events for native clients
// (such as the Intelligence Android app, which shows them as standard notifications).
//
// Query parameters:
//   - clientId: optional stable device identifier recorded in notification_stream_clients
//   - deviceName: optional human-readable device name
//   - platform: optional platform ("android", "ios", "web", "desktop"; default "android")
//   - suppressPhoneWebPush: optional bool (default true when platform=android, false otherwise)
//   - lastEventId: optional resume cursor (Last-Event-ID header takes precedence)
func (a *app) notificationStream(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		ctx := r.Context()

		clientID := strings.TrimSpace(r.URL.Query().Get("clientId"))
		deviceName := strings.TrimSpace(r.URL.Query().Get("deviceName"))
		if deviceName == "" {
			deviceName = strings.TrimSpace(r.UserAgent())
		}
		platform := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("platform")))
		if platform == "" {
			platform = "android"
		}
		suppressPhoneWebPush := platform == "android"
		if raw := strings.TrimSpace(r.URL.Query().Get("suppressPhoneWebPush")); raw != "" {
			if parsed, err := strconv.ParseBool(raw); err == nil {
				suppressPhoneWebPush = parsed
			}
		}

		// Subscribe BEFORE querying notification_events so no event between read and wait is missed.
		wake, stop := a.changes.Subscribe(fleet.NotificationsTopic(v.acct.ID))
		defer stop()

		if clientID != "" {
			if err := webpush.UpsertStreamClient(ctx, a.cfg.DB, v.acct.ID, clientID, deviceName, platform, suppressPhoneWebPush, a.cfg.Now()); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			defer func() {
				dctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				_ = webpush.DisconnectStreamClient(dctx, a.cfg.DB, v.acct.ID, clientID, a.cfg.Now())
			}()
		}

		var lastID int64
		hasResume := false
		resumeRaw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
		if resumeRaw == "" {
			resumeRaw = strings.TrimSpace(r.URL.Query().Get("lastEventId"))
		}
		if resumeRaw != "" {
			if parsed, err := strconv.ParseInt(resumeRaw, 10, 64); err == nil && parsed >= 0 {
				lastID = parsed
				hasResume = true
			}
		}
		if !hasResume {
			// Fresh connection: start from the latest existing event ID so we don't replay old history.
			if err := v.pool.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM notification_events`).Scan(&lastID); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		if err := writeSSE(w, flusher, "connected", strconv.FormatInt(lastID, 10), map[string]any{
			"lastEventId":          lastID,
			"clientId":             clientID,
			"suppressPhoneWebPush": suppressPhoneWebPush,
		}); err != nil {
			return
		}

		// Replay the past week on connect and each exact change once while
		// connected. Settlement also ends emergencies that passive reads leave.
		changes := func(event, query string) func() error {
			sent := []int64{}
			return func() error {
				rows, err := v.pool.Query(ctx, query, a.cfg.Now().Add(-notificationReadWindow), sent)
				if err != nil {
					return err
				}
				type change struct {
					ConversationID string  `json:"conversationId"`
					EventIDs       []int64 `json:"eventIds"`
				}
				updates, err := pgx.CollectRows(rows, pgx.RowToStructByPos[change])
				if err != nil {
					return err
				}
				for _, u := range updates {
					if err := writeSSE(w, flusher, event, "", u); err != nil {
						return err
					}
					sent = append(sent, u.EventIDs...)
				}
				return nil
			}
		}
		flushReads := changes("conversation_read", `SELECT conversation_id, array_agg(event_id ORDER BY event_id)
			FROM notification_event_reads
			WHERE created_at >= $1 AND event_id <> ALL ($2::bigint[])
			GROUP BY conversation_id ORDER BY min(event_id)`)
		flushClosed := changes("card_closed", `SELECT conversation_id, array_agg(id ORDER BY id)
			FROM notification_events
			WHERE card_closed_at >= $1 AND id <> ALL ($2::bigint[])
			GROUP BY conversation_id ORDER BY min(id)`)

		// The bot notices still unread, for an app that was just updated. Never a run's: runs have no
		// read state, so every failed one of the week would come back after each update.
		flushUnreadReplay := func(upToID int64) error {
			since := a.cfg.Now().Add(-notificationReadWindow)
			rows, err := v.pool.Query(ctx, `SELECT latest.id, latest.kind, latest.conversation_id, latest.conversation_title, latest.title, latest.body, latest.url, latest.tag, latest.urgency, latest.alert_level, latest.created_at, latest.actions,
					coalesce(b.emoji, ''), coalesce(b.slug, ''), coalesce(b.avatar_shape, ''), coalesce(b.avatar_color, ''), coalesce(b.is_primary, false)
				FROM (
					SELECT DISTINCT ON (ev.conversation_id, ev.urgency, ev.alert_level)
					       ev.id, ev.kind, ev.conversation_id, ev.conversation_title, ev.title, ev.body, ev.url, ev.tag, ev.urgency, ev.alert_level, ev.created_at, ev.actions
					FROM notification_events ev
					WHERE ev.id <= $1 AND ev.card_closed_at IS NULL
					  AND ev.created_at >= $2
					  AND ev.conversation_id LIKE 'bot-%'
					  AND NOT EXISTS (
						SELECT 1 FROM notification_event_reads rd
						WHERE rd.event_id = ev.id
					  )
					ORDER BY ev.conversation_id, ev.urgency, ev.alert_level, ev.id DESC
				) latest
				JOIN bots b ON latest.conversation_id = 'bot-' || b.id::text AND b.deleted_at IS NULL
				ORDER BY CASE WHEN latest.alert_level = 'emergency' THEN 0 WHEN latest.urgency = 'urgent' THEN 1 ELSE 2 END,
				         latest.id DESC
				LIMIT $3`, upToID, since, unreadReplayLimit)
			if err != nil {
				return err
			}
			defer rows.Close()
			var events []webpush.NotificationEvent
			for rows.Next() {
				var ev webpush.NotificationEvent
				var b botRow
				if err := rows.Scan(&ev.ID, &ev.Kind, &ev.ConversationID, &ev.ConversationTitle, &ev.Title, &ev.Body, &ev.URL, &ev.Tag, &ev.Urgency, &ev.AlertLevel, &ev.CreatedAt, &ev.Actions, &b.Emoji, &b.Slug, &b.AvatarShape, &b.AvatarColor, &b.Primary); err != nil {
					return err
				}
				b.picture(&ev)
				events = append(events, ev)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			// Oldest first, so the newest is on top in the shade.
			slices.SortFunc(events, func(a, b webpush.NotificationEvent) int { return cmp.Compare(a.ID, b.ID) })
			for _, ev := range events {
				if err := writeSSE(w, flusher, "unread_replay", "", ev); err != nil {
					return err
				}
			}
			return writeSSE(w, flusher, "unread_replay_done", "", map[string]any{"count": len(events)})
		}

		flushNew := func() error {
			rows, err := v.pool.Query(ctx, `SELECT e.id, e.kind, e.conversation_id, e.conversation_title, e.title, e.body, e.url, e.tag, e.urgency, e.alert_level, e.created_at, e.actions,
					coalesce(b.emoji, ''), coalesce(b.slug, ''), coalesce(b.avatar_shape, ''), coalesce(b.avatar_color, ''), coalesce(b.is_primary, false)
				FROM notification_events e
				LEFT JOIN bots b ON e.conversation_id = 'bot-' || b.id::text
				WHERE e.id > $1 AND e.card_closed_at IS NULL
				ORDER BY e.id ASC
				LIMIT $2`, lastID, notificationReplayLimit)
			if err != nil {
				return err
			}
			defer rows.Close()
			var events []webpush.NotificationEvent
			for rows.Next() {
				var ev webpush.NotificationEvent
				var b botRow
				if err := rows.Scan(&ev.ID, &ev.Kind, &ev.ConversationID, &ev.ConversationTitle, &ev.Title, &ev.Body, &ev.URL, &ev.Tag, &ev.Urgency, &ev.AlertLevel, &ev.CreatedAt, &ev.Actions, &b.Emoji, &b.Slug, &b.AvatarShape, &b.AvatarColor, &b.Primary); err != nil {
					return err
				}
				b.picture(&ev)
				events = append(events, ev)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for _, ev := range events {
				if err := writeSSE(w, flusher, "notification", strconv.FormatInt(ev.ID, 10), ev); err != nil {
					return err
				}
				lastID = ev.ID
			}
			return nil
		}

		if err := flushClosed(); err != nil {
			return
		}
		if err := flushReads(); err != nil {
			return
		}
		if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("replayUnread")), "true") {
			if err := flushUnreadReplay(lastID); err != nil {
				return
			}
		}
		if hasResume {
			if err := flushNew(); err != nil {
				return
			}
		}

		keepalive := a.sseKeepalive
		if keepalive <= 0 {
			keepalive = defaultSSEInterval
		}
		ticker := time.NewTicker(keepalive)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
				if err := flushClosed(); err != nil {
					return
				}
				if err := flushNew(); err != nil {
					return
				}
				if err := flushReads(); err != nil {
					return
				}
			case <-ticker.C:
				if clientID != "" {
					_ = webpush.HeartbeatStreamClient(ctx, a.cfg.DB, v.acct.ID, clientID, a.cfg.Now())
				}
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}
}

// picture puts b's picture on a notice about it, for the Android app; a notice of no bot has none.
func (b botRow) picture(ev *webpush.NotificationEvent) {
	if b.Slug == "" {
		return
	}
	tone := b.Tone()
	ev.BotEmoji, ev.AvatarTone = b.Emoji, &tone
	ev.AvatarShape, ev.AvatarColor = b.Look()
}
