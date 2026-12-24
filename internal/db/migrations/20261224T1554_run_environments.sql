-- A repository's environment (README, Repository environments): the environment.yaml a V2 run uses
-- for its whole life, as it was on origin when the run first cloned, and the new phases its start
-- goes through. Everything here is an addition: the server before this change runs on it as before,
-- and reads and writes none of it.

CREATE TABLE run_environments (
    run_id       uuid PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    found        boolean NOT NULL,
    commit_sha   text NOT NULL CHECK (commit_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    source       text NOT NULL DEFAULT '',
    definition   jsonb NOT NULL DEFAULT '{}'::jsonb,
    not_applied  text[] NOT NULL DEFAULT '{}',
    services_mem bigint NOT NULL DEFAULT 0 CHECK (services_mem >= 0),
    pinned_at    timestamptz NOT NULL,
    CHECK (found OR (source = '' AND services_mem = 0))
);

CREATE INDEX run_environments_account ON run_environments (account_id, pinned_at DESC);

COMMENT ON TABLE run_environments IS
    'The environment each V2 run uses (.intelligence/environment.yaml), pinned when the run first cloned: no later container of the run, and nothing its agents write, changes it';
COMMENT ON COLUMN run_environments.found IS 'whether the repository had the file; false: the run starts with a checkout and nothing else';
COMMENT ON COLUMN run_environments.commit_sha IS 'the commit of origin''s base branch the file was read at (or found missing at)';
COMMENT ON COLUMN run_environments.source IS 'the file as it was at that commit';
COMMENT ON COLUMN run_environments.definition IS 'the file as parsed: services, env, setup, check, packages, inputs, resources and secrets (names and reasons only)';
COMMENT ON COLUMN run_environments.not_applied IS 'the keys the file sets that nothing acts on yet';
COMMENT ON COLUMN run_environments.services_mem IS 'the memory in bytes its services may use together';

ALTER TABLE run_environments ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_environments FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Beside req_mem, not in it: req_mem is also the run container's own limit.
ALTER TABLE run_placements ADD COLUMN services_mem bigint NOT NULL DEFAULT 0 CHECK (services_mem >= 0);
COMMENT ON COLUMN run_placements.services_mem IS 'memory in bytes the scheduler books for the run''s services beside req_mem, once its environment is pinned';

ALTER TABLE run_containers DROP CONSTRAINT run_containers_phase_check;
ALTER TABLE run_containers ADD CONSTRAINT run_containers_phase_check CHECK (phase IN (
    'creating', 'cloning', 'restoring', 'services', 'setup', 'check', 'starting', 'ready', 'collecting', 'stopped', 'failed', 'removed'));
COMMENT ON COLUMN run_containers.phase IS 'creating, cloning, restoring (a checkpoint), services, setup and check (the repository''s environment), starting (its Paseo daemon), ready, collecting (the last checkpoint at stop), stopped, failed or removed';

-- A run whose environment is being made ready is starting.
CREATE OR REPLACE FUNCTION run_liveness_at(run uuid, at timestamptz)
RETURNS TABLE (
    in_flight         integer,
    last_request_at   timestamptz,
    cpu_rate          double precision,
    cpu_busy_at       timestamptz,
    cpu_sampled_at    timestamptz,
    container_running boolean,
    phase             text,
    gateway_up        boolean,
    state             text
)
LANGUAGE sql STABLE AS $$
    WITH g AS (
        SELECT
            coalesce((SELECT sum(a.in_flight)::integer FROM gateway_run_activity a
                WHERE a.run_id = run AND a.updated_at > at - interval '2 minutes'), 0) AS in_flight,
            greatest(
                (SELECT max(a.last_request_at) FROM gateway_run_activity a WHERE a.run_id = run),
                (SELECT q.started_at + coalesce(q.duration_ms, 0) * interval '1 millisecond' FROM gateway_requests q
                    WHERE q.run_id = run ORDER BY q.started_at DESC LIMIT 1)) AS last_request_at,
            -- Before any gateway has beaten (none deployed) the gateway is not down.
            coalesce((SELECT max(h.last_seen_at) > at - interval '3 minutes' FROM gateway_heartbeats h), true) AS gateway_up
    ), c AS (
        SELECT rc.cpu_rate, rc.cpu_busy_at, rc.cpu_sampled_at, rc.running, rc.phase, rc.removed_at
        FROM run_containers rc WHERE rc.run_id = run
    )
    SELECT g.in_flight, g.last_request_at, c.cpu_rate, c.cpu_busy_at, c.cpu_sampled_at, c.running, c.phase, g.gateway_up,
        CASE
            WHEN c.phase IS NULL OR c.removed_at IS NOT NULL OR c.phase = 'removed' THEN 'no_container'
            WHEN c.phase IN ('failed', 'stopped') THEN 'container_down'
            WHEN c.phase IN ('creating', 'cloning', 'restoring', 'services', 'setup', 'check', 'starting') THEN 'starting'
            WHEN c.phase = 'collecting' THEN 'stopping'
            WHEN c.running = false AND c.cpu_sampled_at > at - interval '3 minutes' THEN 'container_down'
            WHEN g.in_flight > 0 THEN 'streaming'
            WHEN g.last_request_at > at - interval '10 minutes' THEN 'calling'
            WHEN c.cpu_busy_at > at - interval '10 minutes' THEN 'working_silently'
            WHEN NOT g.gateway_up THEN 'gateway_down'
            WHEN c.cpu_sampled_at IS NULL OR c.cpu_sampled_at <= at - interval '3 minutes' THEN 'no_signal'
            ELSE 'idle'
        END
    FROM g LEFT JOIN c ON true
$$;
