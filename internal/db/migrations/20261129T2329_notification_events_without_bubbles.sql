-- The Android app no longer shows Android Bubbles: it shows notification_events as standard
-- notifications, and POST /api/notifications/test (kind 'test') is retired. Describe that.

COMMENT ON TABLE notification_events IS 'Per-account notification feed streamed over SSE to native clients (e.g. the Android app, as standard notifications)';
COMMENT ON COLUMN notification_events.kind IS 'Notification category: grimm_reply, grimm_proposal, grimm_ask, grimm_run_failed, workflow_ask, workflow_failed (test: retired test events)';
COMMENT ON COLUMN notification_events.conversation_id IS 'Stable conversation identifier, e.g. grimm-<session-id> or workflow-<run-id>; one Android notification per conversation';
COMMENT ON COLUMN notification_events.conversation_title IS 'Short display label used as the notification title';
