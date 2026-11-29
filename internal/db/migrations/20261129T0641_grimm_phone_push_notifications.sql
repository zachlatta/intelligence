-- Phone-originated Grimm push notifications:
-- - accounts.grimm_phone_notifications: per-account toggle (on by default)
-- - grimm_messages.origin_*: device/subscription id and phone flag for each human message
-- - grimm_session_presence: Page Visibility / focus heartbeat per (session, subscription)
-- - grimm_push_state: per-session finished-reply cursor and 20s debounce queue

ALTER TABLE accounts
    ADD COLUMN grimm_phone_notifications boolean NOT NULL DEFAULT true;

COMMENT ON COLUMN accounts.grimm_phone_notifications IS 'Whether Grimm sends Web Push notifications to the originating phone for phone-started chats (on by default)';

ALTER TABLE grimm_messages
    ADD COLUMN origin_device_id       text NOT NULL DEFAULT '',
    ADD COLUMN origin_subscription_id uuid REFERENCES push_subscriptions(id) ON DELETE SET NULL,
    ADD COLUMN origin_is_phone        boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN grimm_messages.origin_device_id IS 'Client-supplied device identifier that sent this human message';
COMMENT ON COLUMN grimm_messages.origin_subscription_id IS 'Web Push subscription of the device that sent this human message, if subscribed';
COMMENT ON COLUMN grimm_messages.origin_is_phone IS 'Whether this human message was sent from a phone (mobile UA or standalone phone PWA)';

CREATE TABLE grimm_session_presence (
    session_id      uuid NOT NULL REFERENCES grimm_sessions(id) ON DELETE CASCADE,
    account_id      bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    subscription_id uuid NOT NULL REFERENCES push_subscriptions(id) ON DELETE CASCADE,
    visible         boolean NOT NULL DEFAULT true,
    focused         boolean NOT NULL DEFAULT true,
    last_seen_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, subscription_id)
);

COMMENT ON TABLE grimm_session_presence IS 'Live Page Visibility and focus heartbeat for each subscribed device viewing a Grimm session';

CREATE INDEX grimm_session_presence_account ON grimm_session_presence (account_id, last_seen_at DESC);

ALTER TABLE grimm_session_presence ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON grimm_session_presence FOR SELECT
    USING (account_id = current_account_id());

CREATE TABLE grimm_push_state (
    session_id                     uuid PRIMARY KEY REFERENCES grimm_sessions(id) ON DELETE CASCADE,
    account_id                     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    last_reply_epoch               integer NOT NULL DEFAULT 0,
    last_reply_seq                 integer NOT NULL DEFAULT 0,
    last_notified_human_message_id bigint NOT NULL DEFAULT 0,
    last_pushed_at                 timestamptz,
    pending_subscription_id uuid REFERENCES push_subscriptions(id) ON DELETE SET NULL,
    pending_kind            text NOT NULL DEFAULT '',
    pending_title           text NOT NULL DEFAULT '',
    pending_body            text NOT NULL DEFAULT '',
    pending_url             text NOT NULL DEFAULT '',
    pending_count           integer NOT NULL DEFAULT 0,
    pending_since           timestamptz,
    pending_send_after      timestamptz
);

COMMENT ON TABLE grimm_push_state IS 'Per-session Grimm phone push cursor and 20s debounce queue';

CREATE INDEX grimm_push_state_pending ON grimm_push_state (pending_send_after) WHERE pending_send_after IS NOT NULL;

ALTER TABLE grimm_push_state ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON grimm_push_state FOR SELECT
    USING (account_id = current_account_id());
