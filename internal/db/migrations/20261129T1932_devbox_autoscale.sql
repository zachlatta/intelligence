-- On-demand burst devbox autoscaling state (internal/devbox).
--
-- All lifecycle, proposal, wipe-verification and monthly budget-alert state lives in Postgres
-- so server restarts never lose idle timers, hard caps or mid-teardown wipe records, and every
-- account can inspect its own rows through the read-only SQL API.

ALTER TABLE hosts ADD COLUMN ephemeral boolean NOT NULL DEFAULT false;
ALTER TABLE hosts ADD COLUMN draining boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN hosts.ephemeral IS 'ephemeral on-demand host provisioned for burst work and torn down automatically';
COMMENT ON COLUMN hosts.draining IS 'host is draining ahead of teardown and takes no new work (host_status.available = false)';

-- Draining hosts are unavailable for new work while existing runs finish.
CREATE OR REPLACE FUNCTION host_availability(d hosts, at timestamptz) RETURNS text
LANGUAGE sql STABLE AS $$
    SELECT CASE
        WHEN d.draining THEN 'draining'
        WHEN NOT (d.stream_id IS NOT NULL AND d.last_seen > at - interval '1 minute') THEN
            CASE WHEN d.intermittent THEN 'away' ELSE 'offline' END
        WHEN NOT d.intermittent THEN 'available'
        WHEN d.online_since IS NOT NULL AND d.online_since <= at - interval '1 minute'
             AND EXISTS (SELECT 1 FROM host_minutes m WHERE m.host = d.name AND m.minute > at - interval '3 minutes') THEN 'available'
        ELSE 'returning'
    END
$$;

-- Keep host_status's existing columns in order and append ephemeral and draining.
CREATE OR REPLACE VIEW host_status WITH (security_invoker = true) AS
SELECT d.name, d.client_version, d.collected_at, d.last_seen, d.paseo_error, d.paseo_version, d.hostname,
       d.listen, d.pid, d.started_at, d.providers, d.providers_at, d.connected, d.status_error, d.stream_id,
       d.stream_id IS NOT NULL AND d.last_seen > now() - interval '1 minute' AS online,
       (SELECT count(*) FROM workspaces w WHERE w.host = d.name)::int AS workspaces,
       (SELECT count(*) FROM agents ag WHERE ag.host = d.name)::int AS agents,
       (SELECT count(*) FROM agents ag WHERE ag.host = d.name AND ag.status = 'running')::int AS running_agents,
       d.intermittent,
       d.online_since,
       a.availability = 'available' AS available,
       a.availability,
       d.ephemeral,
       d.draining
FROM hosts d
CROSS JOIN LATERAL (SELECT host_availability(d, now()) AS availability) a;

-- Human-only approval proposals for on-demand burst devboxes.
CREATE TABLE devbox_proposals (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    session_id        uuid REFERENCES grimm_sessions(id) ON DELETE SET NULL,
    status            text NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'approved', 'denied', 'expired', 'superseded')),
    provider          text NOT NULL,
    spec_json         jsonb NOT NULL DEFAULT '{}'::jsonb,
    hourly_usd        double precision NOT NULL CHECK (hourly_usd >= 0),
    est_hours         double precision NOT NULL DEFAULT 0 CHECK (est_hours >= 0),
    est_total_usd     double precision NOT NULL DEFAULT 0 CHECK (est_total_usd >= 0),
    idle_timeout_min  integer NOT NULL DEFAULT 60 CHECK (idle_timeout_min > 0),
    hard_lifetime_min integer NOT NULL DEFAULT 480 CHECK (hard_lifetime_min > 0),
    spend_cap_usd     double precision NOT NULL DEFAULT 2.50 CHECK (spend_cap_usd > 0),
    trigger_reason    text NOT NULL DEFAULT '',
    queued_run_ids    uuid[] NOT NULL DEFAULT '{}',
    created_at        timestamptz NOT NULL DEFAULT now(),
    expires_at        timestamptz NOT NULL,
    decided_at        timestamptz,
    decided_by        text NOT NULL DEFAULT '',
    devbox_id         uuid
);

CREATE INDEX devbox_proposals_account_created ON devbox_proposals (account_id, created_at DESC);
CREATE INDEX devbox_proposals_pending ON devbox_proposals (expires_at) WHERE status = 'pending';

-- Provisioned on-demand devbox instances, their lifecycle timers, cost accrual and wipe proof.
CREATE TABLE devbox_instances (
    id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id           bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    proposal_id          uuid REFERENCES devbox_proposals(id) ON DELETE SET NULL,
    host_name            text NOT NULL UNIQUE,
    provider             text NOT NULL,
    provider_instance_id text NOT NULL DEFAULT '',
    provider_ip          text NOT NULL DEFAULT '',
    hourly_usd           double precision NOT NULL CHECK (hourly_usd >= 0),
    monthly_usd          double precision NOT NULL DEFAULT 0 CHECK (monthly_usd >= 0),
    state                text NOT NULL DEFAULT 'provisioning'
                         CHECK (state IN ('provisioning', 'bootstrapping', 'ready', 'draining', 'wiping', 'deleting', 'deleted', 'failed')),
    created_at           timestamptz NOT NULL DEFAULT now(),
    ready_at             timestamptz,
    last_active_at       timestamptz,
    idle_since           timestamptz,
    idle_timeout_min     integer NOT NULL DEFAULT 60 CHECK (idle_timeout_min > 0),
    hard_expires_at      timestamptz NOT NULL,
    spend_cap_usd        double precision NOT NULL DEFAULT 2.50 CHECK (spend_cap_usd > 0),
    accrued_usd          double precision NOT NULL DEFAULT 0 CHECK (accrued_usd >= 0),
    hard_cap_warned_at   timestamptz,
    wiping_started_at    timestamptz,
    wipe_method          text NOT NULL DEFAULT ''
                         CHECK (wipe_method IN ('', 'nvme_crypto', 'nvme_user', 'blkdiscard', 'crypto_erase_only')),
    wipe_verified_at     timestamptz,
    deleted_at           timestamptz,
    delete_reason        text NOT NULL DEFAULT ''
                         CHECK (delete_reason IN ('', 'idle', 'hard_lifetime', 'spend_cap', 'manual', 'orphan', 'provision_failed')),
    tailscale_device_id  text NOT NULL DEFAULT '',
    pdw_token_id         text NOT NULL DEFAULT '',
    last_error           text NOT NULL DEFAULT ''
);

ALTER TABLE devbox_proposals
    ADD CONSTRAINT devbox_proposals_devbox_id_fkey
    FOREIGN KEY (devbox_id) REFERENCES devbox_instances(id) ON DELETE SET NULL;

CREATE INDEX devbox_instances_account_created ON devbox_instances (account_id, created_at DESC);
CREATE INDEX devbox_instances_active ON devbox_instances (state) WHERE state NOT IN ('deleted', 'failed');
CREATE INDEX devbox_instances_provider_id ON devbox_instances (provider, provider_instance_id) WHERE provider_instance_id <> '';

-- One row per (account, UTC month, threshold) so 50%/80%/100% Web Push budget alerts fire once
-- even across server restarts.
CREATE TABLE devbox_budget_alerts (
    account_id    bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    month         text NOT NULL, -- YYYY-MM (UTC)
    threshold_pct integer NOT NULL CHECK (threshold_pct IN (50, 80, 100)),
    spent_usd     double precision NOT NULL,
    ceiling_usd   double precision NOT NULL,
    sent_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, month, threshold_pct)
);

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['devbox_proposals', 'devbox_instances', 'devbox_budget_alerts'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('CREATE POLICY own_rows ON %I FOR SELECT USING (account_id = current_account_id())', t);
    END LOOP;
END $$;
