-- The agent API gateway's heartbeat, and the server's alert when it goes stale: a health probe
-- from the server raises one alert per account that depends on the gateway, not one per run.
--
-- Each gateway process with a database writes its gateway_heartbeats row every 30 seconds. The
-- server's gateway health watcher (internal/gatewayhealth) reads the newest; once it is older than
-- its bound (3 minutes) it opens one gateway_health_alerts row for each account holding a live
-- gateway token, with one push, and closes it, with one more, when a heartbeat is fresh again.
-- Before any gateway has beaten (none deployed) nothing alerts.

CREATE TABLE gateway_heartbeats (
    instance     text PRIMARY KEY CHECK (instance <> ''),
    version      text NOT NULL DEFAULT '',
    started_at   timestamptz NOT NULL,
    last_seen_at timestamptz NOT NULL
);

COMMENT ON TABLE gateway_heartbeats IS
    'Each agent API gateway process (instance: its hostname): its version, when it started and when it last beat (every 30 seconds while it has a database)';

ALTER TABLE gateway_heartbeats ENABLE ROW LEVEL SECURITY;
CREATE POLICY every_account ON gateway_heartbeats FOR SELECT USING (true);

CREATE TABLE gateway_health_alerts (
    id                bigserial PRIMARY KEY,
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    last_heartbeat_at timestamptz NOT NULL,
    live_tokens       integer NOT NULL CHECK (live_tokens >= 0),
    opened_at         timestamptz NOT NULL,
    recovered_at      timestamptz,
    notify_error      text NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX gateway_health_alerts_open ON gateway_health_alerts (account_id) WHERE recovered_at IS NULL;
CREATE INDEX gateway_health_alerts_account_opened ON gateway_health_alerts (account_id, opened_at DESC);

COMMENT ON TABLE gateway_health_alerts IS
    'Each time the gateway''s newest heartbeat went stale while the account held live gateway tokens: the last heartbeat, how many tokens, when the server noticed and when the gateway beat again';

ALTER TABLE gateway_health_alerts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON gateway_health_alerts FOR SELECT
    USING (account_id = (SELECT current_account_id()));
