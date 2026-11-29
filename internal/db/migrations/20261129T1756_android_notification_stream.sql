-- Native Android / SSE notification stream and duplicate Web Push suppression:
-- - notification_events: durable per-account notification feed for SSE clients (Android Bubbles, etc.)
-- - notification_stream_clients: live connected SSE notification clients and Android Web Push suppression state

CREATE TABLE notification_events (
    id                 bigserial PRIMARY KEY,
    account_id         bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    kind               text NOT NULL,
    conversation_id    text NOT NULL,
    conversation_title text NOT NULL,
    title              text NOT NULL,
    body               text NOT NULL,
    url                text NOT NULL,
    tag                text NOT NULL DEFAULT '',
    created_at         timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE notification_events IS 'Per-account notification feed streamed over SSE to native clients (e.g. Android Bubbles)';
COMMENT ON COLUMN notification_events.kind IS 'Notification category: grimm_reply, grimm_proposal, grimm_ask, grimm_run_failed, workflow_ask, workflow_failed, test';
COMMENT ON COLUMN notification_events.conversation_id IS 'Stable conversation or bubble identifier, e.g. grimm-<session-id> or workflow-<run-id>';
COMMENT ON COLUMN notification_events.conversation_title IS 'Short display label for the conversation shortcut and bubble';

CREATE INDEX notification_events_account_id_idx ON notification_events (account_id, id DESC);
CREATE INDEX notification_events_created_at_idx ON notification_events (created_at);

ALTER TABLE notification_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON notification_events FOR SELECT
    USING (account_id = current_account_id());

CREATE TABLE notification_stream_clients (
    account_id              bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    client_id               text NOT NULL,
    device_name             text NOT NULL DEFAULT '',
    platform                text NOT NULL DEFAULT 'android',
    suppress_phone_web_push boolean NOT NULL DEFAULT true,
    connected               boolean NOT NULL DEFAULT false,
    connected_at            timestamptz NOT NULL DEFAULT now(),
    last_seen_at            timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, client_id)
);

COMMENT ON TABLE notification_stream_clients IS 'Connected SSE notification stream clients (e.g. Android app); active Android clients can suppress duplicate Android browser Web Push';

CREATE INDEX notification_stream_clients_active_idx
    ON notification_stream_clients (account_id, platform, last_seen_at DESC)
    WHERE connected = true AND suppress_phone_web_push = true;

ALTER TABLE notification_stream_clients ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON notification_stream_clients FOR SELECT
    USING (account_id = current_account_id());
