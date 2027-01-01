-- What five tables kept of a host, one row or a short list each, is on the host's row: host_admission_overrides is
-- limits, host_filesystems is filesystems, host_gpus is gpus, and host_probes and host_provider_refusals are in state.
-- The flags of what its client can do are one list, features. lifecycle alone says whether a host drains: draining is
-- worked out from it.
-- The five tables stay as old_<name>, a copy to look back at, and nothing reads or writes them. A later release drops them.
-- deploy: restart (the version before this writes the five tables, and the columns that go)
-- schema-growth: views -1, columns -1, functions -1, triggers -1

-- In the form of the program's types: fleet.AdmissionOverride, []resources.Filesystem and []capacity.GPU.
ALTER TABLE hosts
    ADD COLUMN limits         jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(limits) = 'object'),
    ADD COLUMN filesystems    jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(filesystems) = 'array'),
    ADD COLUMN filesystems_at timestamptz,
    ADD COLUMN gpus           jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(gpus) = 'array'),
    ADD COLUMN features       text[] NOT NULL DEFAULT '{}',
    ADD COLUMN state          jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(state) = 'object');

COMMENT ON COLUMN hosts.limits IS 'Work limits that somebody set for this host, {} when nobody did: maxConcurrentRuns, reservedMemoryBytes, reservedCpus, note and updatedAt, and for V1 runs cpuPct, memPct, memPeakPct, loadPerCpu and minDiskFreeBytes. For one that is absent the server''s own applies; 0 turns it off';
COMMENT ON COLUMN hosts.filesystems IS 'Its local filesystems, as it read them in the minute filesystems_at: mount, device, type, total and available (bytes)';
COMMENT ON COLUMN hosts.filesystems_at IS 'The minute of filesystems; null before the host''s first reading';
COMMENT ON COLUMN hosts.gpus IS 'Its GPUs as of its newest capacity frame (capacity_at, nvidia-smi): uuid, index, model, vramBytes, and mig when MIG mode is on, which splits the device into slices';
COMMENT ON COLUMN hosts.features IS 'What its host client, as it last reported, can do. start_retry_keys: retries a start without doing it twice. scoped_remove: removes one container of an abandoned run. bot_lanes: gives each bot thread and routine a folder of its own. bot_keep_files: syncs companion skill files, and keeps on disk those a turn could not send. run_handovers: hands a run''s branch to the server and starts one from there. bot_sessions: keeps the provider session of a container bot''s turn for the next one. The first two are only of the current stream, and go when it ends';
COMMENT ON COLUMN hosts.state IS 'What only the server reads. probe: the host''s process probe as it last reported it (running, version, error, tracked, received_at), absent when the host cannot have one. provider_refusals, by provider: that its Paseo daemon refused to start it (error, at), which stands until the daemon restarts (daemon_started_at) or reports the provider differently (catalog_entry)';

UPDATE hosts h SET
    limits = coalesce((SELECT jsonb_strip_nulls(jsonb_build_object('maxConcurrentRuns', o.max_concurrent_runs, 'cpuPct', o.cpu_pct, 'memPct', o.mem_pct,
            'memPeakPct', o.mem_peak_pct, 'loadPerCpu', o.load_per_cpu, 'reservedMemoryBytes', o.reserved_memory_bytes, 'reservedCpus', o.reserved_cpus,
            'minDiskFreeBytes', o.min_disk_free_bytes, 'note', nullif(o.note, ''), 'updatedAt', o.updated_at))
        FROM host_admission_overrides o WHERE o.host = h.name), '{}'),
    filesystems = coalesce((SELECT jsonb_agg(jsonb_build_object('mount', f.mount, 'device', f.device, 'type', f.fs_type, 'total', f.total, 'available', f.available) ORDER BY f.mount)
        FROM host_filesystems f WHERE f.host = h.name), '[]'),
    filesystems_at = (SELECT max(f.minute) FROM host_filesystems f WHERE f.host = h.name),
    gpus = coalesce((SELECT jsonb_agg(jsonb_build_object('uuid', g.uuid, 'index', g.idx, 'model', g.model, 'vramBytes', g.vram_bytes, 'mig', g.mig) ORDER BY g.idx, g.uuid)
        FROM host_gpus g WHERE g.host = h.name), '[]'),
    features = array_remove(ARRAY[CASE WHEN start_retry_keys THEN 'start_retry_keys' END, CASE WHEN scoped_remove THEN 'scoped_remove' END, CASE WHEN bot_lanes THEN 'bot_lanes' END,
        CASE WHEN bot_keep_files THEN 'bot_keep_files' END, CASE WHEN run_handovers THEN 'run_handovers' END, CASE WHEN bot_sessions THEN 'bot_sessions' END], NULL),
    state = jsonb_strip_nulls(jsonb_build_object(
        'probe', (SELECT jsonb_build_object('running', p.running, 'version', p.version, 'error', p.error, 'tracked', p.tracked, 'received_at', p.received_at) FROM host_probes p WHERE p.host = h.name)))
        -- the entry the host gave for the provider is compared whole, so its nulls stay
        || coalesce((SELECT jsonb_build_object('provider_refusals', jsonb_object_agg(r.provider, jsonb_build_object('error', r.error, 'at', r.at, 'daemon_started_at', r.daemon_started_at, 'catalog_entry', r.catalog_entry)))
            FROM host_provider_refusals r WHERE r.host = h.name HAVING count(*) > 0), '{}');

-- Every field of every row, read back. A difference stops the deploy, with nothing changed. Rows of a host that has no
-- row in hosts say nothing of any host, and stay behind. Two reports of a host at once could leave filesystems of two minutes,
-- and a host that is gone never puts that right: all of them go along, and the newest minute is theirs.
DO $$ DECLARE bad text; BEGIN
  SELECT string_agg(DISTINCT x, '; ') INTO bad FROM (
    SELECT 'limits ' || h.name AS x FROM hosts h LEFT JOIN host_admission_overrides o ON o.host = h.name
    WHERE (o.host IS NOT NULL, o.max_concurrent_runs, o.cpu_pct, o.mem_pct, o.mem_peak_pct, o.load_per_cpu, o.reserved_memory_bytes, o.reserved_cpus, o.min_disk_free_bytes, coalesce(o.note, ''), o.updated_at)
      IS DISTINCT FROM (h.limits <> '{}', (h.limits ->> 'maxConcurrentRuns')::int, (h.limits ->> 'cpuPct')::float8, (h.limits ->> 'memPct')::float8, (h.limits ->> 'memPeakPct')::float8, (h.limits ->> 'loadPerCpu')::float8,
        (h.limits ->> 'reservedMemoryBytes')::bigint, (h.limits ->> 'reservedCpus')::float8, (h.limits ->> 'minDiskFreeBytes')::bigint, coalesce(h.limits ->> 'note', ''), (h.limits ->> 'updatedAt')::timestamptz)
    UNION ALL
    SELECT 'filesystem ' || coalesce(o.host || ' ' || o.mount, n.name || ' ' || (n.f ->> 'mount')) FROM (SELECT *, max(minute) OVER (PARTITION BY host) AS newest FROM host_filesystems WHERE host IN (SELECT name FROM hosts)) o
    FULL JOIN (SELECT h.name, h.filesystems_at, f FROM hosts h, jsonb_array_elements(h.filesystems) f) n ON n.name = o.host AND n.f ->> 'mount' = o.mount
    WHERE (o.device, o.fs_type, o.total, o.available, o.newest) IS DISTINCT FROM (n.f ->> 'device', n.f ->> 'type', (n.f ->> 'total')::bigint, (n.f ->> 'available')::bigint, n.filesystems_at)
    UNION ALL
    SELECT 'gpu ' || coalesce(o.host || ' ' || o.uuid, n.name || ' ' || (n.g ->> 'uuid')) FROM host_gpus o
    FULL JOIN (SELECT h.name, g FROM hosts h, jsonb_array_elements(h.gpus) g) n ON n.name = o.host AND n.g ->> 'uuid' = o.uuid
    WHERE (o.idx, o.model, o.vram_bytes, o.mig) IS DISTINCT FROM ((n.g ->> 'index')::int, n.g ->> 'model', (n.g ->> 'vramBytes')::bigint, (n.g ->> 'mig')::boolean)
    UNION ALL
    SELECT 'probe ' || h.name FROM hosts h LEFT JOIN host_probes p ON p.host = h.name
    WHERE (p.host IS NOT NULL, p.running, p.version, p.error, p.tracked, p.received_at) IS DISTINCT FROM
      (h.state ? 'probe', (h.state -> 'probe' ->> 'running')::boolean, h.state -> 'probe' ->> 'version', h.state -> 'probe' ->> 'error', (h.state -> 'probe' ->> 'tracked')::int, (h.state -> 'probe' ->> 'received_at')::timestamptz)
    UNION ALL
    SELECT 'refusal ' || coalesce(o.host || ' ' || o.provider, n.name || ' ' || n.provider) FROM (SELECT * FROM host_provider_refusals WHERE host IN (SELECT name FROM hosts)) o
    FULL JOIN (SELECT h.name, r.key AS provider, r.value AS r FROM hosts h, jsonb_each(coalesce(h.state -> 'provider_refusals', '{}')) r) n ON n.name = o.host AND n.provider = o.provider
    WHERE (o.error, o.at, o.daemon_started_at, o.catalog_entry) IS DISTINCT FROM (n.r ->> 'error', (n.r ->> 'at')::timestamptz, (n.r ->> 'daemon_started_at')::timestamptz, nullif(n.r -> 'catalog_entry', 'null'))
    UNION ALL
    SELECT 'features ' || name FROM hosts WHERE (start_retry_keys, scoped_remove, bot_lanes, bot_keep_files, run_handovers, bot_sessions) IS DISTINCT FROM
      ('start_retry_keys' = ANY (features), 'scoped_remove' = ANY (features), 'bot_lanes' = ANY (features), 'bot_keep_files' = ANY (features), 'run_handovers' = ANY (features), 'bot_sessions' = ANY (features))
    UNION ALL
    SELECT 'draining ' || name FROM hosts WHERE draining IS DISTINCT FROM (lifecycle IN ('draining', 'drained'))
    UNION ALL
    SELECT 'mem_ceiling_bytes ' || name FROM hosts WHERE mem_ceiling_bytes <> 0) d;
  IF bad IS NOT NULL THEN RAISE EXCEPTION 'hosts differ from what they were copied from: %', left(bad, 1000); END IF;
END $$;

-- It reads lifecycle: a session that has run it before would look for draining where the column was.
CREATE OR REPLACE FUNCTION host_availability(d hosts, at timestamptz) RETURNS text
LANGUAGE sql STABLE AS $$
    SELECT CASE
        WHEN d.archived_at IS NOT NULL THEN 'archived'
        WHEN d.ephemeral AND EXISTS (
            SELECT 1 FROM devbox_instances i
            WHERE i.host_name = d.name AND i.state IN ('failed', 'deleted')
        ) THEN 'archived'
        WHEN d.lifecycle IN ('draining', 'drained') THEN 'draining'
        WHEN d.ephemeral AND EXISTS (
            SELECT 1 FROM devbox_instances i
            WHERE i.host_name = d.name AND i.state IN ('provisioning', 'bootstrapping', 'verifying')
        ) THEN 'provisioning'
        WHEN NOT (d.stream_id IS NOT NULL AND d.last_seen > at - interval '1 minute') THEN
            CASE WHEN d.intermittent THEN 'away' ELSE 'offline' END
        WHEN NOT d.intermittent THEN 'available'
        WHEN d.online_since IS NOT NULL AND d.online_since <= at - interval '1 minute'
             AND EXISTS (SELECT 1 FROM host_minutes m WHERE m.host = d.name AND m.minute > at - interval '3 minutes') THEN 'available'
        ELSE 'returning'
    END
$$;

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
       d.lifecycle IN ('draining', 'drained') AS draining,
       d.archived_at IS NOT NULL AS archived,
       d.archived_at
FROM hosts d
CROSS JOIN LATERAL (SELECT host_availability(d, now()) AS availability) a;

CREATE OR REPLACE VIEW host_capacity WITH (security_invoker = true) AS
SELECT h.name AS host, h.runtime, h.lifecycle, h.pool, h.labels, host_availability(h, now()) AS availability,
       h.arch, h.cpus, h.mem_total, h.disk_of, h.disk_total, h.docker_version, h.runtimes,
       h.system_reserved, h.capacity_at,
       a.allocatable_cpus, a.allocatable_mem, a.allocatable_disk,
       greatest(a.allocatable_cpus - m.cpus * m.cpu_avg_pct / 100, 0) AS cpus_free,
       greatest(least(a.allocatable_mem, m.mem_available_min - a.reserved_mem), 0) AS mem_free,
       greatest(h.disk_free - (h.system_reserved->>'disk')::bigint, 0) AS disk_free,
       jsonb_array_length(h.gpus) AS gpus,
       (SELECT coalesce(sum((g->>'vramBytes')::bigint), 0) FROM jsonb_array_elements(h.gpus) g)::bigint AS gpu_vram_bytes,
       h.gpu_error,
       s.slots,
       r.active_runs,
       greatest(s.slots - r.active_runs, 0) AS slots_free
FROM hosts h
CROSS JOIN LATERAL (
    SELECT (h.limits->>'reservedMemoryBytes')::bigint AS reserved_memory_bytes, (h.limits->>'reservedCpus')::double precision AS reserved_cpus,
           (h.limits->>'maxConcurrentRuns')::int AS max_concurrent_runs
) o
CROSS JOIN LATERAL (
    SELECT coalesce((h.system_reserved->>'mem')::bigint, 0) + coalesce(o.reserved_memory_bytes, 0) AS reserved_mem,
           coalesce((h.system_reserved->>'cpus')::double precision, 0) + coalesce(o.reserved_cpus, 0) AS reserved_cpus
) rv
CROSS JOIN LATERAL (
    SELECT CASE WHEN h.capacity_at IS NOT NULL THEN greatest(h.cpus - rv.reserved_cpus, 0) END AS allocatable_cpus,
           CASE WHEN h.capacity_at IS NOT NULL THEN greatest(h.mem_total - rv.reserved_mem, 0) END AS allocatable_mem,
           CASE WHEN h.capacity_at IS NOT NULL THEN greatest(h.disk_total - (h.system_reserved->>'disk')::bigint, 0) END AS allocatable_disk,
           rv.reserved_mem
) a
LEFT JOIN LATERAL (
    SELECT hm.cpus, hm.cpu_avg_pct, hm.mem_available_min
    FROM host_minutes hm
    WHERE hm.host = h.name AND hm.minute > now() - interval '3 minutes'
    ORDER BY hm.minute DESC LIMIT 1
) m ON h.capacity_at IS NOT NULL
CROSS JOIN LATERAL (
    SELECT CASE
        WHEN coalesce(h.run_slots, 0) > 0 AND coalesce(o.max_concurrent_runs, 0) > 0 THEN least(h.run_slots, o.max_concurrent_runs)
        ELSE nullif(greatest(coalesce(h.run_slots, 0), coalesce(o.max_concurrent_runs, 0)), 0)
    END AS slots
) s
CROSS JOIN LATERAL (
    SELECT count(*)::int AS active_runs FROM workflow_runs wr
    WHERE wr.host = h.name
      AND wr.status NOT IN ('failed', 'canceled', 'succeeded', 'waiting', 'parked_signoff', 'queued', 'waiting_dependency', 'dependency_blocked')
) r;

COMMENT ON VIEW host_capacity IS 'each host''s capacity (its newest capacity frame) and what of it is free now: allocatable is capacity less reserves, free is allocatable less what the newest minute used; slots is the smaller of hosts.run_slots and hosts.limits'' maxConcurrentRuns';

DROP TRIGGER hosts_lifecycle_draining ON hosts;
DROP FUNCTION hosts_lifecycle_draining();
ALTER TABLE hosts DROP COLUMN draining, DROP COLUMN start_retry_keys, DROP COLUMN scoped_remove, DROP COLUMN bot_lanes, DROP COLUMN bot_keep_files,
    DROP COLUMN run_handovers, DROP COLUMN bot_sessions, DROP COLUMN mem_ceiling_bytes;
ALTER TABLE hosts ADD COLUMN draining boolean NOT NULL GENERATED ALWAYS AS (lifecycle IN ('draining', 'drained')) STORED;
COMMENT ON COLUMN hosts.draining IS 'The host drains ahead of teardown and takes no new work (host_status.available = false): lifecycle is draining or drained';
COMMENT ON COLUMN hosts.lifecycle IS 'enrolling, ready, draining, drained, retired or lost';
COMMENT ON COLUMN run_placements.gpu_uuids IS 'the GPUs (the uuid of hosts.gpus) given to the run on its host';

-- No page or program read it.
DROP VIEW host_days;

-- Put them aside. A query by an old name fails: it never answers with what was. /api/sql then says what the comment says: where the rows are.
ALTER TABLE host_admission_overrides RENAME TO old_host_admission_overrides;
ALTER TABLE host_filesystems RENAME TO old_host_filesystems;
ALTER TABLE host_gpus RENAME TO old_host_gpus;
ALTER TABLE host_probes RENAME TO old_host_probes;
ALTER TABLE host_provider_refusals RENAME TO old_host_provider_refusals;
COMMENT ON TABLE old_host_admission_overrides IS 'Its rows are in hosts.limits. They change only there: the old table is a copy from when they moved, and a later release drops it';
COMMENT ON TABLE old_host_filesystems IS 'Its rows are in hosts.filesystems, and their minute in hosts.filesystems_at. They change only there: the old table is a copy from when they moved, and a later release drops it';
COMMENT ON TABLE old_host_gpus IS 'Its rows are in hosts.gpus. They change only there: the old table is a copy from when they moved, and a later release drops it';
COMMENT ON TABLE old_host_probes IS 'Its rows are in hosts.state, under probe. They change only there: the old table is a copy from when they moved, and a later release drops it';
COMMENT ON TABLE old_host_provider_refusals IS 'Its rows are in hosts.state, under provider_refusals. They change only there: the old table is a copy from when they moved, and a later release drops it';

ANALYZE hosts;
