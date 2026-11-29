package web

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/webpush"
)

const notificationReplayLimit = 50

// notificationStream is GET /api/notifications/stream.
// Streams live per-account notification_events over Server-Sent Events for native clients
// (such as the Intelligence Android app for Android Bubbles).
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

		flushNew := func() error {
			rows, err := v.pool.Query(ctx, `SELECT id, kind, conversation_id, conversation_title, title, body, url, tag, created_at
				FROM notification_events
				WHERE id > $1
				ORDER BY id ASC
				LIMIT $2`, lastID, notificationReplayLimit)
			if err != nil {
				return err
			}
			defer rows.Close()
			var events []webpush.NotificationEvent
			for rows.Next() {
				var ev webpush.NotificationEvent
				if err := rows.Scan(&ev.ID, &ev.Kind, &ev.ConversationID, &ev.ConversationTitle, &ev.Title, &ev.Body, &ev.URL, &ev.Tag, &ev.CreatedAt); err != nil {
					return err
				}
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
				if err := flushNew(); err != nil {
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

// testNotificationStream is POST /api/notifications/test {"sessionId"?: "..."}.
// Emits a test notification event onto the account's SSE notification stream.
func (a *app) testNotificationStream(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
		}
		if !decode(w, r, &req) {
			return
		}
		convID := "intelligence-test"
		convTitle := "Intelligence"
		targetURL := "/" // the Grimm home; there is no bare /grimm page
		if sid := strings.TrimSpace(req.SessionID); sid != "" && pushSubIDRe.MatchString(sid) {
			convID = "grimm-" + sid
			convTitle = "Grimm"
			targetURL = "/grimm/" + sid
		}
		ev := webpush.NotificationEvent{
			Kind:              "test",
			ConversationID:    convID,
			ConversationTitle: convTitle,
			Title:             "Intelligence bubbles are connected",
			Body:              "Tap this bubble to open Intelligence.",
			URL:               targetURL,
			Tag:               convID,
			CreatedAt:         a.cfg.Now(),
		}
		id, err := webpush.RecordEvent(r.Context(), a.cfg.DB, v.acct.ID, ev)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		ev.ID = id
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, ev)
	}
}
