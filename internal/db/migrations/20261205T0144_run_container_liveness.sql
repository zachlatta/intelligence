-- V2 run container liveness (README, Run container liveness). The stall watchdog's view of a
-- container run gains two signals V1's idle window cannot see: the agent API gateway's calls for
-- the run (in flight and the last one) and the container's cgroup CPU. A CPU-busy run that makes
-- no calls (a 20-hour test suite) is working silently, not stalled; a run with no call, no stream
-- and no CPU is idle, and stalls on the existing schedule. Nothing in V1 writes these.

-- The host agent samples each run container's cgroup CPU every minute (POST
-- /api/v2/runs/{id}/container/usage); the server keeps the newest sample and when the container
-- last used at least 2% of one CPU between two samples.
ALTER TABLE run_containers
    ADD COLUMN cpu_usage_usec bigint CHECK (cpu_usage_usec >= 0),
    ADD COLUMN cpu_sampled_at timestamptz,
    ADD COLUMN cpu_rate       double precision CHECK (cpu_rate >= 0),
    ADD COLUMN cpu_busy_at    timestamptz,
    ADD COLUMN running        boolean;

COMMENT ON COLUMN run_containers.cpu_usage_usec IS 'the container''s cgroup CPU time in microseconds at its newest sample (cpu.stat usage_usec)';
COMMENT ON COLUMN run_containers.cpu_sampled_at IS 'when the host last sampled the container (every minute while it runs)';
COMMENT ON COLUMN run_containers.cpu_rate IS 'CPUs the container used between its last two samples of this generation (1 is one core all the time)';
COMMENT ON COLUMN run_containers.cpu_busy_at IS 'the newest sample whose rate since the one before was at least 0.02 CPUs (2% of one core)';
COMMENT ON COLUMN run_containers.running IS 'whether the container was running at its newest sample; null before any';

-- Each gateway process with a database writes, every 30 seconds, one row per run it served since
-- its last write or still serves: how many of the run's requests (streams, WebSocket sessions,
-- secret-route calls) are open and when the run last started or finished one.
CREATE TABLE gateway_run_activity (
    instance        text NOT NULL CHECK (instance <> ''),
    run_id          uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id      bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    in_flight       integer NOT NULL CHECK (in_flight >= 0),
    last_request_at timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL,
    PRIMARY KEY (run_id, instance)
);

CREATE INDEX gateway_run_activity_account ON gateway_run_activity (account_id, updated_at DESC);

COMMENT ON TABLE gateway_run_activity IS
    'Each gateway process''s requests for each V2 run: how many are in flight and when the run last started or finished one, written every 30 seconds; in_flight counts only while updated_at is fresh';

ALTER TABLE gateway_run_activity ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON gateway_run_activity FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- What the container watchdog last saw of each container run.
ALTER TABLE workflow_runs ADD COLUMN liveness text NOT NULL DEFAULT '' CHECK (liveness IN ('',
    'no_container', 'starting', 'stopping', 'streaming', 'calling', 'working_silently', 'gateway_down', 'no_signal',
    'container_down', 'idle'));
ALTER TABLE workflow_runs ADD COLUMN liveness_at timestamptz;

COMMENT ON COLUMN workflow_runs.liveness IS
    'V2 container runs: the liveness state (run_liveness.state) the stall watchdog last saw; empty for V1 (paseo) runs';
COMMENT ON COLUMN workflow_runs.liveness_at IS 'when the stall watchdog last read the container run''s liveness';

-- run_liveness_at is a container run's liveness at a time: its gateway and CPU signals and the
-- state they add up to. Busy states (streaming, calling, working_silently) and states that say
-- nothing about the run (no_container, starting, stopping, gateway_down, no_signal) hold the stall
-- watchdog off; idle and container_down count toward a stall.
CREATE FUNCTION run_liveness_at(run uuid, at timestamptz)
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
            WHEN c.phase IN ('creating', 'cloning', 'restoring', 'starting') THEN 'starting'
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

COMMENT ON FUNCTION run_liveness_at(uuid, timestamptz) IS
    'a V2 container run''s liveness at a time: gateway calls in flight and the last one, cgroup CPU, and the state (README, Run container liveness)';

CREATE VIEW run_liveness WITH (security_invoker = true) AS
SELECT r.id AS run_id, r.account_id, r.status, r.host, l.*, r.liveness AS watchdog_liveness, r.liveness_at, r.idle_since
FROM workflow_runs r CROSS JOIN LATERAL run_liveness_at(r.id, now()) l
WHERE r.runtime = 'container';

COMMENT ON VIEW run_liveness IS
    'each V2 container run''s liveness now: gateway calls in flight and the last one, cgroup CPU, and the state the stall watchdog reads (README, Run container liveness)';
