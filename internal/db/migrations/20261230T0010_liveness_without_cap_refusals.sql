-- A call the gateway refused because the run is over its token cap is not life: a run that only makes
-- such calls is idle. Everything else is as 20261226T0417_run_environment_tries.sql left it.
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
                    WHERE q.run_id = run AND q.error_type <> 'intelligence_budget_exceeded' ORDER BY q.started_at DESC LIMIT 1)) AS last_request_at,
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
            WHEN EXISTS (SELECT 1 FROM run_environment_tries t WHERE t.run_id = run AND t.finished_at IS NULL AND t.expires_at > at) THEN 'working_silently'
            WHEN NOT g.gateway_up THEN 'gateway_down'
            WHEN c.cpu_sampled_at IS NULL OR c.cpu_sampled_at <= at - interval '3 minutes' THEN 'no_signal'
            ELSE 'idle'
        END
    FROM g LEFT JOIN c ON true
$$;
