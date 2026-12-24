-- Trying a repository's environment file (README, Repository environments): the tries a V2 run's
-- host made of commits of its checkout, and runs started without their environment. Everything here
-- is an addition with a default: the server before this change runs on it as before.

CREATE TABLE run_environment_tries (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id       uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    host         text NOT NULL,
    container_id text NOT NULL,
    generation   integer NOT NULL CHECK (generation >= 0),
    commit_sha   text NOT NULL CHECK (commit_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    fingerprint  text NOT NULL CHECK (fingerprint ~ '^[0-9a-f]{64}$'),
    source       text NOT NULL,
    mem          bigint NOT NULL CHECK (mem >= 0),
    started_at   timestamptz NOT NULL,
    expires_at   timestamptz NOT NULL,
    finished_at  timestamptz,
    result       text NOT NULL DEFAULT 'running' CHECK (result IN ('running', 'passed', 'failed', 'error', 'interrupted')),
    error        text NOT NULL DEFAULT '',
    phases       jsonb NOT NULL DEFAULT '[]'::jsonb,
    CHECK ((finished_at IS NULL) = (result = 'running'))
);

CREATE INDEX run_environment_tries_run ON run_environment_tries (run_id, started_at DESC);
CREATE INDEX run_environment_tries_account ON run_environment_tries (account_id, started_at DESC);
CREATE UNIQUE INDEX run_environment_tries_one_running ON run_environment_tries (run_id) WHERE finished_at IS NULL;

COMMENT ON TABLE run_environment_tries IS
    'Each intelligence environment try of a V2 run: a commit of its checkout started for real, with its services, setup and check, in an empty container beside the run. Recorded by the host of the run; a run lands a change of .intelligence/environment.yaml only with a passed one of the commit';
COMMENT ON COLUMN run_environment_tries.id IS 'also names the container, network and services of the try on the host, as the id of a run does its own';
COMMENT ON COLUMN run_environment_tries.container_id IS 'the run container that asked, not the one of the try';
COMMENT ON COLUMN run_environment_tries.commit_sha IS 'the commit tried';
COMMENT ON COLUMN run_environment_tries.fingerprint IS 'the SHA-256 of .intelligence/environment.yaml at that commit';
COMMENT ON COLUMN run_environment_tries.source IS 'the file at that commit: a run started without its environment has its checks of a commit that passed use it';
COMMENT ON COLUMN run_environment_tries.mem IS 'memory in bytes booked on the host while it runs, for its container and its services together';
COMMENT ON COLUMN run_environment_tries.expires_at IS 'when its booking ends whatever the host says';
COMMENT ON COLUMN run_environment_tries.result IS 'running, passed, failed (the file, a service, the setup or the check), error (Intelligence could not try it) or interrupted (the run, its container or its host went first)';
COMMENT ON COLUMN run_environment_tries.error IS 'why it did not pass: the command, its exit code and its last output, credentials redacted';
COMMENT ON COLUMN run_environment_tries.phases IS 'how long each phase took, as the host timed it: [{"phase", "seconds"}]';

ALTER TABLE run_environment_tries ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_environment_tries FOR SELECT
    USING (account_id = (SELECT current_account_id()));

ALTER TABLE workflow_runs ADD COLUMN without_environment boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN workflow_runs.without_environment IS 'whoever started this V2 run chose to start it without the environment its repository declares (.intelligence/environment.yaml): no service, setup or check, to repair a file that keeps runs from starting';

-- A run that waits for its try is working, though its own container is quiet.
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
            WHEN EXISTS (SELECT 1 FROM run_environment_tries t WHERE t.run_id = run AND t.finished_at IS NULL AND t.expires_at > at) THEN 'working_silently'
            WHEN NOT g.gateway_up THEN 'gateway_down'
            WHEN c.cpu_sampled_at IS NULL OR c.cpu_sampled_at <= at - interval '3 minutes' THEN 'no_signal'
            ELSE 'idle'
        END
    FROM g LEFT JOIN c ON true
$$;
