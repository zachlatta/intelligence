-- One table for the containers on hosts, in place of five: run_containers, run_container_cleanups, run_environment_tries,
-- saved_setup_builds and saved_setup_build_minutes. And the run that a command names gets a column, commands.run_id.
--
-- The five stay as old_<name>, a copy to look back at, and nothing reads or writes them. A later release drops them.
-- gateway_run_activity stays in use: a gateway from before this release goes on writing it.
-- deploy: restart (the version before this writes the five tables, and would not see what is written here)
-- schema-growth: tables +1, columns +38 (this takes the place of five tables, which go in the next release)

CREATE TABLE containers (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id          bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    kind                text NOT NULL CHECK (kind IN ('run', 'try', 'gate', 'land', 'build')),
    host                text NOT NULL CHECK (host <> ''),
    run_id              uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    container_id        text NOT NULL DEFAULT '',
    generation          integer NOT NULL DEFAULT 0 CHECK (generation >= 0),
    current             boolean NOT NULL DEFAULT false,
    image               text NOT NULL DEFAULT '',
    status              text NOT NULL,
    detail              text NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    ready_at            timestamptz,
    expires_at          timestamptz,
    finished_at         timestamptz,
    removed_at          timestamptz,
    -- what it was made of
    repo                text NOT NULL DEFAULT '',
    commit_sha          text NOT NULL DEFAULT '' CHECK (commit_sha = '' OR commit_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    restored            text NOT NULL DEFAULT '' CHECK (restored = '' OR restored ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    fingerprint         text NOT NULL DEFAULT '',
    source              text NOT NULL DEFAULT '',
    phases              jsonb NOT NULL DEFAULT '[]',
    -- what it takes and does
    mem                 bigint NOT NULL DEFAULT 0 CHECK (mem >= 0),
    bytes               bigint NOT NULL DEFAULT 0 CHECK (bytes >= 0),
    credential_id       uuid,
    running             boolean,
    cpu_rate            double precision CHECK (cpu_rate >= 0),
    cpu_busy_at         timestamptz,
    cpu_sampled_at      timestamptz,
    gateway_open_at     timestamptz,
    gateway_called_at   timestamptz,
    -- the removal of one its host was lost with
    cleanup_status      text NOT NULL DEFAULT '' CHECK (cleanup_status IN ('', 'pending', 'queued', 'succeeded', 'failed', 'superseded')),
    cleanup_at          timestamptz,
    cleanup_command_id  uuid REFERENCES commands(id) ON DELETE SET NULL,
    cleanup             jsonb,
    state               jsonb NOT NULL DEFAULT '{}',
    CHECK (status = ANY (CASE kind
        WHEN 'run' THEN ARRAY['creating', 'cloning', 'restoring', 'services', 'setup', 'check', 'starting', 'ready', 'collecting', 'stopped', 'failed', 'removed']
        WHEN 'build' THEN ARRAY['running', 'saved', 'failed', 'error', 'interrupted', 'yielded']
        ELSE ARRAY['running', 'passed', 'failed', 'error', 'interrupted'] END)),
    CHECK (kind = 'run' OR (finished_at IS NULL) = (status = 'running')),
    CHECK (kind = 'build' OR run_id IS NOT NULL AND container_id <> ''),
    CHECK (kind = 'run' OR expires_at IS NOT NULL AND NOT current AND cleanup_status = ''),
    CHECK ((cleanup_status = '') = (cleanup IS NULL))
) WITH (fillfactor = 70);
CREATE UNIQUE INDEX containers_run_current ON containers (run_id) WHERE current;
CREATE UNIQUE INDEX containers_run_generation ON containers (run_id, host, container_id, generation) WHERE kind = 'run';
CREATE UNIQUE INDEX containers_one_try ON containers (run_id) WHERE kind IN ('try', 'gate', 'land') AND finished_at IS NULL;
CREATE UNIQUE INDEX containers_one_build ON containers (host) WHERE kind = 'build' AND finished_at IS NULL;
CREATE INDEX containers_run ON containers (run_id, created_at DESC);
CREATE INDEX containers_build_host ON containers (host, coalesce(removed_at, 'infinity')) WHERE kind = 'build';
CREATE INDEX containers_account ON containers (account_id, created_at DESC);
CREATE INDEX containers_cleanup ON containers (host, cleanup_at) WHERE cleanup_status IN ('pending', 'queued');
CREATE INDEX containers_cleanup_command ON containers (cleanup_command_id) WHERE cleanup_command_id IS NOT NULL;
ALTER TABLE containers ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON containers FOR SELECT USING (account_id = (SELECT current_account_id()));
COMMENT ON TABLE containers IS 'A container on a host: a V2 run''s own (one row for each generation), one that tries a commit''s environment or checks a commit in it, or one that makes a saved setup. As its host reports it';
COMMENT ON COLUMN containers.kind IS 'run; try, gate and land: beside a run''s own, for its commit''s environment alone, its gate''s checks or its landing''s. Only a passed try lets a commit be checked and landed; build: makes a saved setup, and goes on when the run that asked ends';
COMMENT ON COLUMN containers.run_id IS 'The run it is of. build: the run whose start found no saved setup';
COMMENT ON COLUMN containers.id IS 'try, gate, land, build: also names its container, network and services on the host, as the id of a run does its own';
COMMENT ON COLUMN containers.container_id IS 'run: its name on its host, ir-<run12>-g<generation>, also its run credential''s. try, gate, land: the run''s own container that asked for it, at generation';
COMMENT ON COLUMN containers.generation IS 'Goes up each time the run gets a new container (a restart, a move)';
COMMENT ON COLUMN containers.current IS 'The container the run has now. One it had before stays, not current';
COMMENT ON COLUMN containers.status IS 'run: the phase it reported last: creating, cloning, restoring (a checkpoint), services, setup and check (the repository''s environment), starting (its Paseo daemon), ready, collecting (the last checkpoint), stopped, failed or removed. try, gate, land: running, passed, failed, error (Intelligence could not try it) or interrupted. build: running, saved, failed, error, interrupted or yielded (a run needed the room)';
COMMENT ON COLUMN containers.detail IS 'run: what its phase said. Others: why it did not pass or was not saved, credentials redacted';
COMMENT ON COLUMN containers.created_at IS 'run: when it was first reported. Others: when it started';
COMMENT ON COLUMN containers.expires_at IS 'When its booking ends whatever its host says';
COMMENT ON COLUMN containers.removed_at IS 'When it was gone from its host. build: null until then, also of one that is over';
COMMENT ON COLUMN containers.commit_sha IS 'run: its checkout''s HEAD when it last said so. Others: the commit tried, checked or built';
COMMENT ON COLUMN containers.restored IS 'run: the checkpoint''s commit that this generation started from, if from one';
COMMENT ON COLUMN containers.fingerprint IS 'The SHA-256 of .intelligence/environment.yaml at that commit';
COMMENT ON COLUMN containers.source IS 'try, gate, land: that file at that commit';
COMMENT ON COLUMN containers.phases IS 'How long each phase took, as the host timed it: [{"phase", "seconds"}]';
COMMENT ON COLUMN containers.mem IS 'The memory in bytes booked for it, services included. A run''s is booked with its placement, and 0 here';
COMMENT ON COLUMN containers.bytes IS 'build: the size of the saved setup';
COMMENT ON COLUMN containers.credential_id IS 'build: derived_credentials.id of the gateway token its setup downloads with, which opens tunnels and nothing else';
COMMENT ON COLUMN containers.running IS 'run: whether it was running at its newest sample. Null before any';
COMMENT ON COLUMN containers.cpu_rate IS 'run: the CPUs it used between its last two samples (1 is one core all the time)';
COMMENT ON COLUMN containers.cpu_busy_at IS 'run: the newest sample with a rate of at least 0.02';
COMMENT ON COLUMN containers.cpu_sampled_at IS 'run: when its host last sampled it (every minute while it runs)';
COMMENT ON COLUMN containers.gateway_open_at IS 'run: when a request of it was last seen open at the gateway';
COMMENT ON COLUMN containers.gateway_called_at IS 'run: when it last began or ended a request at the gateway';
COMMENT ON COLUMN containers.cleanup_status IS 'run: its removal from a host it was lost with. Empty: none is needed; pending: waits for its host or the next try; queued: a command is under way; succeeded, failed (refused, or no tries left) or superseded (replaced on that host)';
COMMENT ON COLUMN containers.cleanup_at IS 'The earliest time of the next try';
COMMENT ON COLUMN containers.cleanup_command_id IS 'The newest command that removes it';
COMMENT ON COLUMN containers.cleanup IS 'reason (moved: the run went on on another host; terminal_loss: it ended), attempts, max_attempts, error, recovery (the work kept on the host: kept, dir, head, uncommitted, detail), transcripts (how many were copied), created_at, updated_at, completed_at';
COMMENT ON COLUMN containers.state IS 'For the server alone. run: cpu_usage_usec, daemon_restarts, daemon_gone, transcripts_unread_since, transcripts_omitted. build: mem_minutes, the most memory it used in each minute, newest first: [minute, bytes]';

INSERT INTO containers (account_id, kind, host, run_id, container_id, generation, current, image, status, detail, created_at, updated_at, ready_at, removed_at,
    commit_sha, restored, running, cpu_rate, cpu_busy_at, cpu_sampled_at, state)
SELECT account_id, 'run', host, run_id, container_id, generation, true, image, phase, detail, created_at, updated_at, ready_at, removed_at, head, restored, running, cpu_rate, cpu_busy_at, cpu_sampled_at,
    jsonb_strip_nulls(jsonb_build_object('cpu_usage_usec', cpu_usage_usec, 'daemon_restarts', nullif(daemon_restarts, 0), 'daemon_gone', nullif(daemon_gone, false),
        'transcripts_unread_since', transcripts_unread_since, 'transcripts_omitted', nullif(transcripts_omitted, 0)))
FROM run_containers;

-- The ids of tries and makings stay: their hosts end them by id.
INSERT INTO containers (id, account_id, kind, host, run_id, container_id, generation, status, detail, created_at, updated_at, expires_at, finished_at, commit_sha, fingerprint, source, phases, mem)
SELECT id, account_id, purpose, host, run_id, container_id, generation, result, error, started_at, coalesce(finished_at, started_at), expires_at, finished_at, commit_sha, fingerprint, source, phases, mem
FROM run_environment_tries;
INSERT INTO containers (id, account_id, kind, host, run_id, status, detail, created_at, updated_at, expires_at, finished_at, removed_at, repo, commit_sha, fingerprint, phases, mem, bytes, credential_id, state)
SELECT b.id, b.account_id, 'build', b.host, b.run_id, b.result, b.error, b.started_at, coalesce(b.finished_at, b.started_at), b.expires_at, b.finished_at, b.removed_at, b.repo, b.commit_sha, b.fingerprint, b.phases, b.mem, b.bytes, b.credential_id,
    coalesce((SELECT jsonb_build_object('mem_minutes', jsonb_agg(jsonb_build_array(m.minute, m.mem) ORDER BY m.minute DESC))
        FROM saved_setup_build_minutes m WHERE m.build_id = b.id HAVING count(*) > 0), '{}')
FROM saved_setup_builds b;

-- A cleanup is of the container the run has, or of one that is known only by it.
INSERT INTO containers AS c (account_id, kind, host, run_id, container_id, generation, status, created_at, updated_at, removed_at, cleanup_status, cleanup_at, cleanup_command_id, cleanup)
SELECT account_id, 'run', host, run_id, container_id, generation, CASE status WHEN 'succeeded' THEN 'removed' ELSE 'creating' END, created_at, updated_at, CASE status WHEN 'succeeded' THEN completed_at END,
    status, next_attempt_at, command_id, jsonb_strip_nulls(jsonb_build_object('reason', reason, 'attempts', attempts, 'max_attempts', max_attempts, 'error', nullif(last_error, ''),
        'recovery', CASE WHEN recovery_kept OR recovery_dir <> '' OR recovery_head <> '' OR recovery_uncommitted OR recovery_detail <> '' THEN
            jsonb_build_object('kept', recovery_kept, 'dir', recovery_dir, 'head', recovery_head, 'uncommitted', recovery_uncommitted, 'detail', recovery_detail) END,
        'transcripts', nullif(transcript_count, 0), 'created_at', created_at, 'updated_at', updated_at, 'completed_at', completed_at))
FROM run_container_cleanups
ON CONFLICT (run_id, host, container_id, generation) WHERE kind = 'run' DO UPDATE SET cleanup_status = excluded.cleanup_status, cleanup_at = excluded.cleanup_at,
    cleanup_command_id = excluded.cleanup_command_id, cleanup = excluded.cleanup;

-- What the gateway has said of each run's requests. The gateway before its next release goes on writing gateway_run_activity: run_liveness_at reads both.
UPDATE containers c SET gateway_open_at = g.open_at, gateway_called_at = g.called_at
FROM (SELECT run_id, max(updated_at) FILTER (WHERE in_flight > 0) AS open_at, max(last_request_at) AS called_at FROM gateway_run_activity GROUP BY run_id) g
WHERE g.run_id = c.run_id AND c.current;

DO $$ DECLARE bad text; BEGIN
  SELECT string_agg(x, '; ') INTO bad FROM (
    SELECT 'run ' || coalesce(o.run_id, n.run_id) AS x FROM run_containers o FULL JOIN (SELECT * FROM containers WHERE current) n ON n.run_id = o.run_id
    WHERE (o.account_id, o.host, o.container_id, o.generation, o.image, o.phase, o.detail, o.head, o.restored, o.created_at, o.updated_at, o.ready_at, o.removed_at, o.cpu_usage_usec, o.cpu_sampled_at, o.cpu_rate, o.cpu_busy_at, o.running, o.daemon_restarts, o.daemon_gone, o.transcripts_unread_since, o.transcripts_omitted)
      IS DISTINCT FROM (n.account_id, n.host, n.container_id, n.generation, n.image, n.status, n.detail, n.commit_sha, n.restored, n.created_at, n.updated_at, n.ready_at, n.removed_at, (n.state ->> 'cpu_usage_usec')::bigint, n.cpu_sampled_at, n.cpu_rate, n.cpu_busy_at, n.running,
        coalesce((n.state ->> 'daemon_restarts')::int, 0), coalesce((n.state ->> 'daemon_gone')::boolean, false), (n.state ->> 'transcripts_unread_since')::timestamptz, coalesce((n.state ->> 'transcripts_omitted')::int, 0))
    UNION ALL
    SELECT 'try ' || coalesce(o.id, n.id) FROM run_environment_tries o FULL JOIN (SELECT * FROM containers WHERE kind IN ('try', 'gate', 'land')) n ON n.id = o.id
    WHERE (o.run_id, o.account_id, o.host, o.container_id, o.generation, o.commit_sha, o.fingerprint, o.source, o.mem, o.started_at, o.expires_at, o.finished_at, o.result, o.error, o.phases, o.purpose)
      IS DISTINCT FROM (n.run_id, n.account_id, n.host, n.container_id, n.generation, n.commit_sha, n.fingerprint, n.source, n.mem, n.created_at, n.expires_at, n.finished_at, n.status, n.detail, n.phases, n.kind)
    UNION ALL
    SELECT 'build ' || coalesce(o.id, n.id) FROM saved_setup_builds o FULL JOIN (SELECT * FROM containers WHERE kind = 'build') n ON n.id = o.id
    WHERE (o.account_id, o.host, o.run_id, o.repo, o.commit_sha, o.fingerprint, o.mem, o.credential_id, o.started_at, o.expires_at, o.finished_at, o.removed_at, o.result, o.error, o.bytes, o.phases)
      IS DISTINCT FROM (n.account_id, n.host, n.run_id, n.repo, n.commit_sha, n.fingerprint, n.mem, n.credential_id, n.created_at, n.expires_at, n.finished_at, n.removed_at, n.status, n.detail, n.bytes, n.phases)
    UNION ALL
    SELECT 'minute ' || coalesce(o.build_id, n.id) FROM saved_setup_build_minutes o
    FULL JOIN (SELECT c.id, (m ->> 0)::timestamptz AS minute, (m ->> 1)::bigint AS mem FROM containers c, jsonb_array_elements(c.state -> 'mem_minutes') m) n ON n.id = o.build_id AND n.minute = o.minute
    WHERE o.mem IS DISTINCT FROM n.mem
    UNION ALL
    SELECT 'cleanup ' || coalesce(o.run_id, n.run_id) FROM run_container_cleanups o FULL JOIN (SELECT * FROM containers WHERE cleanup_status <> '') n
      ON (n.run_id, n.host, n.container_id, n.generation) = (o.run_id, o.host, o.container_id, o.generation)
    WHERE (o.account_id, o.reason, o.status, o.attempts, o.max_attempts, o.command_id, o.last_error, o.recovery_kept, o.recovery_dir, o.recovery_head, o.recovery_uncommitted, o.recovery_detail, o.transcript_count, o.created_at, o.updated_at, o.next_attempt_at, o.completed_at)
      IS DISTINCT FROM (n.account_id, n.cleanup ->> 'reason', n.cleanup_status, (n.cleanup ->> 'attempts')::int, (n.cleanup ->> 'max_attempts')::int, n.cleanup_command_id, coalesce(n.cleanup ->> 'error', ''),
        coalesce((n.cleanup -> 'recovery' ->> 'kept')::boolean, false), coalesce(n.cleanup -> 'recovery' ->> 'dir', ''), coalesce(n.cleanup -> 'recovery' ->> 'head', ''), coalesce((n.cleanup -> 'recovery' ->> 'uncommitted')::boolean, false), coalesce(n.cleanup -> 'recovery' ->> 'detail', ''),
        coalesce((n.cleanup ->> 'transcripts')::int, 0), (n.cleanup ->> 'created_at')::timestamptz, (n.cleanup ->> 'updated_at')::timestamptz, n.cleanup_at, (n.cleanup ->> 'completed_at')::timestamptz)) d;
  IF bad IS NOT NULL THEN RAISE EXCEPTION 'containers differ from what they were copied from: %', left(bad, 1000); END IF;
END $$;

-- Five places end a making (a run needs its room, its time is up, its host says so), and each leaves the reason on its run.
DROP TRIGGER saved_setup_result ON saved_setup_builds;
CREATE OR REPLACE FUNCTION record_saved_setup_result() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE run_environments SET setup_build_id = NULL,
        setup_build_reason = CASE NEW.status
            WHEN 'saved' THEN NULL
            WHEN 'yielded' THEN 'a run needed the room'
            WHEN 'interrupted' THEN 'the host stopped making it'
            WHEN 'failed' THEN CASE WHEN NEW.detail LIKE '%was stopped at its limit, %'
                THEN 'the setup reached its time limit'
                ELSE 'the setup or check failed or its files could not be saved' END
            WHEN 'error' THEN CASE WHEN NEW.detail = 'it got no gateway token'
                THEN 'the host got no gateway token'
                ELSE 'the host could not save it' END
        END
    WHERE run_id = NEW.run_id AND setup_build_id = NEW.id;
    RETURN NEW;
END $$;
CREATE TRIGGER saved_setup_result AFTER UPDATE OF status ON containers FOR EACH ROW
    WHEN (NEW.kind = 'build' AND OLD.status = 'running' AND NEW.status <> 'running') EXECUTE FUNCTION record_saved_setup_result();

COMMENT ON COLUMN run_environments.setup_build_id IS 'Only the finish of this making (containers.id) may still change the reason';

CREATE OR REPLACE FUNCTION run_liveness_at(run uuid, at timestamptz)
RETURNS TABLE(in_flight integer, last_request_at timestamptz, cpu_rate double precision, cpu_busy_at timestamptz, cpu_sampled_at timestamptz, container_running boolean, phase text, gateway_up boolean, state text)
LANGUAGE sql STABLE AS $$
    WITH c AS (
        SELECT n.cpu_rate, n.cpu_busy_at, n.cpu_sampled_at, n.running, n.status AS phase, n.removed_at, n.gateway_open_at, n.gateway_called_at
        FROM containers n WHERE n.run_id = run AND n.current
    ), g AS (
        SELECT
            -- gateway_run_activity: a gateway from before containers had the two times
            greatest(coalesce((SELECT sum(a.in_flight)::integer FROM gateway_run_activity a WHERE a.run_id = run AND a.updated_at > at - interval '2 minutes'), 0),
                CASE WHEN (SELECT c.gateway_open_at FROM c) > at - interval '2 minutes' THEN 1 ELSE 0 END) AS in_flight,
            greatest((SELECT max(a.last_request_at) FROM gateway_run_activity a WHERE a.run_id = run), (SELECT c.gateway_called_at FROM c),
                (SELECT q.started_at + coalesce(q.duration_ms, 0) * interval '1 millisecond' FROM gateway_requests q
                    WHERE q.run_id = run AND q.error_type <> 'intelligence_budget_exceeded' ORDER BY q.started_at DESC LIMIT 1)) AS last_request_at,
            -- Before any gateway has beaten (none deployed) the gateway is not down.
            coalesce((SELECT max(h.last_seen_at) > at - interval '3 minutes' FROM gateway_heartbeats h), true) AS gateway_up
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
            WHEN EXISTS (SELECT 1 FROM containers t WHERE t.run_id = run AND t.kind IN ('try', 'gate', 'land') AND t.finished_at IS NULL AND t.expires_at > at) THEN 'working_silently'
            WHEN NOT g.gateway_up THEN 'gateway_down'
            WHEN c.cpu_sampled_at IS NULL OR c.cpu_sampled_at <= at - interval '3 minutes' THEN 'no_signal'
            ELSE 'idle'
        END
    FROM g LEFT JOIN c ON true
$$;

-- The run that a command names in its args, as a column. Only these kinds name one, so the large args of the others are not read.
ALTER TABLE commands ADD COLUMN run_id uuid;
COMMENT ON COLUMN commands.run_id IS 'The run its args name (runId), if they name one.';
UPDATE commands SET run_id = (args ->> 'runId')::uuid
WHERE kind NOT IN ('bot_gate_run', 'send_message', 'bot_turn_start', 'bot_workspace_collect', 'create_workspace', 'create_agent', 'archive_workspace', 'archive_agent', 'park_agents', 'merge_queue_plan', 'merge_queue_release')
  AND args ->> 'runId' ~ '^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$';
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM commands WHERE kind LIKE 'run_container_%' AND run_id::text IS DISTINCT FROM lower(args ->> 'runId') AND args ? 'runId'
      OR kind IN ('stop_run_agents', 'continue_email', 'fixed_action', 'devbox_save_branch', 'devbox_push_branch') AND run_id::text IS DISTINCT FROM lower(args ->> 'runId') AND args ? 'runId') THEN
    RAISE EXCEPTION 'a command of a run lacks its run_id';
  END IF;
END $$;
CREATE INDEX commands_run ON commands (run_id, kind, created_at DESC) WHERE run_id IS NOT NULL;
DROP INDEX commands_run_container_gate;

-- Put them aside. A query by an old name fails: it never answers with what was. /api/sql then says what the comment says: where the rows are.
ALTER TABLE run_containers RENAME TO old_run_containers;
ALTER TABLE run_container_cleanups RENAME TO old_run_container_cleanups;
ALTER TABLE run_environment_tries RENAME TO old_run_environment_tries;
ALTER TABLE saved_setup_builds RENAME TO old_saved_setup_builds;
ALTER TABLE saved_setup_build_minutes RENAME TO old_saved_setup_build_minutes;
COMMENT ON TABLE old_run_containers IS 'Its rows are in containers, with kind = ''run'' and current. They change only there: the old table is a copy from when they moved, and a later release drops it';
COMMENT ON TABLE old_run_container_cleanups IS 'Its rows are in containers, in cleanup and the columns that start with cleanup_. They change only there: the old table is a copy from when they moved, and a later release drops it';
COMMENT ON TABLE old_run_environment_tries IS 'Its rows are in containers, with kind = ''try'', ''gate'' or ''land''. They change only there: the old table is a copy from when they moved, and a later release drops it';
COMMENT ON TABLE old_saved_setup_builds IS 'Its rows are in containers, with kind = ''build''. They change only there: the old table is a copy from when they moved, and a later release drops it';
COMMENT ON TABLE old_saved_setup_build_minutes IS 'Its rows are in containers.state, under mem_minutes, with kind = ''build''. They change only there: the old table is a copy from when they moved, and a later release drops it';

ANALYZE containers;
