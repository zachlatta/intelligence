-- Live devbox monitoring (/hosts#devboxes): each box's provisioning step, its history, and a
-- status view that joins what the Devboxes section shows.
--
-- devbox_instances.step is the provisioning step under way (order, robot_ready, rescue, install,
-- reboot, unlock, connect), set by Create's OnStep callback with step_at. devbox_instance_events
-- keeps one row per step and per state change (the trigger below records every state change,
-- whichever code path makes it, and each new last_error), so a box's whole life reads in order.
-- The same trigger announces the change on the fleet channel as topic 'devbox:<account id>'
-- (fleet.DevboxTopic) in the transaction that makes it, so /api/devboxes/stream wakes for every
-- state change and accrued_usd step (accrued_usd moves once an hour: billing rounds hours up).

ALTER TABLE devbox_instances ADD COLUMN step text NOT NULL DEFAULT ''
    CHECK (step IN ('', 'order', 'robot_ready', 'rescue', 'install', 'reboot', 'unlock', 'connect'));
ALTER TABLE devbox_instances ADD COLUMN step_at timestamptz;

COMMENT ON COLUMN devbox_instances.step IS 'provisioning step under way: order, robot_ready, rescue, install, reboot, unlock, connect ('''' before the first)';
COMMENT ON COLUMN devbox_instances.step_at IS 'when step began';

CREATE TABLE devbox_instance_events (
    id          bigserial PRIMARY KEY,
    instance_id uuid NOT NULL REFERENCES devbox_instances(id) ON DELETE CASCADE,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    at          timestamptz NOT NULL DEFAULT now(),
    state       text NOT NULL,
    step        text NOT NULL DEFAULT '',
    detail      text NOT NULL DEFAULT '',
    error       text NOT NULL DEFAULT ''
);

CREATE INDEX devbox_instance_events_instance ON devbox_instance_events (instance_id, at, id);
CREATE INDEX devbox_instance_events_account_at ON devbox_instance_events (account_id, at DESC);

COMMENT ON TABLE devbox_instance_events IS
    'Each burst devbox''s history: one row per provisioning step (step set) and per state change or new error (step empty), in order';

ALTER TABLE devbox_instance_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON devbox_instance_events FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE FUNCTION devbox_instance_changed() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    happened timestamptz;
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO devbox_instance_events (instance_id, account_id, at, state)
        VALUES (NEW.id, NEW.account_id, NEW.created_at, NEW.state);
    ELSIF NEW.state IS DISTINCT FROM OLD.state THEN
        happened := CASE NEW.state
            WHEN 'ready' THEN NEW.ready_at
            WHEN 'wiping' THEN NEW.wiping_started_at
            WHEN 'deleting' THEN NEW.wipe_verified_at
            WHEN 'deleted' THEN NEW.deleted_at
        END;
        INSERT INTO devbox_instance_events (instance_id, account_id, at, state, detail, error)
        VALUES (NEW.id, NEW.account_id, coalesce(happened, now()), NEW.state,
                CASE NEW.state
                    WHEN 'wiping' THEN NEW.delete_reason
                    WHEN 'deleting' THEN NEW.wipe_method
                    WHEN 'failed' THEN NEW.delete_reason
                    ELSE ''
                END,
                CASE WHEN NEW.state = 'failed' THEN NEW.last_error ELSE '' END);
    ELSIF NEW.last_error <> '' AND NEW.last_error IS DISTINCT FROM OLD.last_error THEN
        INSERT INTO devbox_instance_events (instance_id, account_id, state, error)
        VALUES (NEW.id, NEW.account_id, NEW.state, NEW.last_error);
    END IF;

    IF TG_OP = 'INSERT'
       OR (OLD.state, OLD.step, OLD.accrued_usd, OLD.idle_since, OLD.last_error, OLD.delete_reason,
           OLD.wipe_method, OLD.hard_cap_warned_at, OLD.provider_instance_id)
          IS DISTINCT FROM
          (NEW.state, NEW.step, NEW.accrued_usd, NEW.idle_since, NEW.last_error, NEW.delete_reason,
           NEW.wipe_method, NEW.hard_cap_warned_at, NEW.provider_instance_id) THEN
        -- fleet.DevboxTopic(account): keep the two in step (TestReconcilerNotifiesDevboxTopic).
        PERFORM pg_notify('fleet', 'devbox:' || NEW.account_id);
    END IF;
    RETURN NULL;
END
$$;

CREATE TRIGGER devbox_instance_changed
    AFTER INSERT OR UPDATE ON devbox_instances
    FOR EACH ROW EXECUTE FUNCTION devbox_instance_changed();

-- Everything the Devboxes section shows per box: its row, its host's status, its newest resource
-- minute, its active workflow runs and the queued runs burst moved onto it.
CREATE VIEW devbox_status WITH (security_invoker = true) AS
SELECT d.id,
       d.account_id,
       d.host_name,
       d.provider,
       d.hourly_usd,
       d.monthly_usd,
       d.state,
       d.step,
       d.step_at,
       d.created_at,
       d.ready_at,
       d.last_active_at,
       d.idle_since,
       d.idle_timeout_min,
       d.hard_expires_at,
       d.spend_cap_usd,
       d.accrued_usd,
       d.hard_cap_warned_at,
       d.wiping_started_at,
       d.wipe_method,
       d.wipe_verified_at,
       d.deleted_at,
       d.delete_reason,
       d.last_error,
       d.state NOT IN ('deleted', 'failed') AS active,
       coalesce(h.online, false) AS online,
       coalesce(h.availability, '') AS availability,
       coalesce(h.draining, false) AS host_draining,
       coalesce(h.agents, 0) AS agents,
       coalesce(h.running_agents, 0) AS running_agents,
       m.minute,
       coalesce(m.cpus, 0) AS cpus,
       m.cpu_avg_pct,
       m.load1,
       coalesce(m.mem_total, 0) AS mem_total,
       coalesce(m.mem_available_min, 0) AS mem_available_min,
       CASE WHEN m.mem_total > 0
            THEN round((100.0 * (m.mem_total - m.mem_available_min) / m.mem_total)::numeric, 1)::double precision
       END AS mem_used_pct,
       (SELECT count(*) FROM workflow_runs r
         WHERE r.host = d.host_name
           AND r.status IN ('queued', 'finding_project', 'starting', 'running', 'waiting', 'stalled'))::int AS active_runs,
       (SELECT count(*) FROM workflow_run_host_moves mv
         WHERE mv.to_host = d.host_name AND mv.kind = 'burst')::int AS burst_moves
FROM devbox_instances d
LEFT JOIN host_status h ON h.name = d.host_name
LEFT JOIN LATERAL (
    SELECT hm.minute, hm.cpus, hm.cpu_avg_pct, hm.load1, hm.mem_total, hm.mem_available_min
    FROM host_minutes hm
    WHERE hm.host = d.host_name
    ORDER BY hm.minute DESC
    LIMIT 1
) m ON true;

COMMENT ON VIEW devbox_status IS
    'Each burst devbox with its host''s status, newest resource minute, active workflow runs and burst-moved runs (security_invoker: account rows only)';
