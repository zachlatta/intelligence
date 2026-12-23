-- Scoped device alert keys for bots (ibak_) and their idempotent alert deliveries.
--
-- A device alert key is bound to one bot and one named trusted device, expires at expires_at,
-- and can only post plain-text alerts to POST /api/bot-alerts (writing a bot_alert row in
-- notification_events and pushing to the owner's phone without starting any turn or run, even
-- when all hosts are offline). Only its SHA-256 hash and short prefix are stored.

CREATE TABLE bot_alert_keys (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id       uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    device_name  text NOT NULL CHECK (char_length(device_name) BETWEEN 1 AND 64),
    key_prefix   text NOT NULL CHECK (char_length(key_prefix) BETWEEN 1 AND 20),
    key_hash     text NOT NULL UNIQUE,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    last_used_at timestamptz,
    revoked_at   timestamptz,
    CHECK (expires_at > created_at)
);

CREATE INDEX bot_alert_keys_bot ON bot_alert_keys (bot_id, created_at DESC, id DESC);
CREATE INDEX bot_alert_keys_account ON bot_alert_keys (account_id);

COMMENT ON TABLE bot_alert_keys IS
    'Scoped device alert keys (ibak_) bound to one bot and one named device, accepted only on POST /api/bot-alerts; only the SHA-256 hash and prefix are stored, never the raw key';

ALTER TABLE bot_alert_keys ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_alert_keys FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE VIEW bot_alert_key_status WITH (security_invoker = true) AS
SELECT id,
       account_id,
       bot_id,
       device_name,
       key_prefix,
       created_at,
       expires_at,
       last_used_at,
       revoked_at,
       (revoked_at IS NULL AND expires_at > now()) AS active
FROM bot_alert_keys;

COMMENT ON VIEW bot_alert_key_status IS
    'Each bot device alert key of the account without its hash, with active (not revoked and not expired)';

CREATE TABLE bot_alert_deliveries (
    id                    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id            bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    key_id                uuid NOT NULL REFERENCES bot_alert_keys(id) ON DELETE CASCADE,
    bot_id                uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    idempotency_key       text NOT NULL CHECK (char_length(idempotency_key) BETWEEN 1 AND 128),
    notification_event_id bigint REFERENCES notification_events(id) ON DELETE SET NULL,
    urgency               text NOT NULL CHECK (urgency IN ('normal', 'urgent')),
    title                 text NOT NULL,
    body                  text NOT NULL,
    created_at            timestamptz NOT NULL DEFAULT now(),
    UNIQUE (key_id, idempotency_key)
);

CREATE INDEX bot_alert_deliveries_key_created ON bot_alert_deliveries (key_id, created_at DESC);
CREATE INDEX bot_alert_deliveries_account ON bot_alert_deliveries (account_id);

COMMENT ON TABLE bot_alert_deliveries IS
    'Accepted device alerts per bot_alert_keys row, providing durable idempotency by (key_id, idempotency_key) and durable per-key rate limiting';

ALTER TABLE bot_alert_deliveries ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_alert_deliveries FOR SELECT
    USING (account_id = (SELECT current_account_id()));
