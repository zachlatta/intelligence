-- What each host has to give (internal/capacity): its CPUs, memory, disk and GPUs, its container
-- engine, the pool and labels it is placed by, and how many runs it takes at once. A host sends it
-- in a capacity frame when its stream comes up and when it changes. It is V2's scheduler input
-- (runtime 'container', not enabled yet) and changes nothing V1 does: the workflow queue still
-- admits by host minutes and host_admission_overrides.

ALTER TABLE hosts
    -- what the host runs: paseo (V1, its Paseo daemon), container (V2, one container a run) or both
    ADD COLUMN runtime text NOT NULL DEFAULT 'paseo' CHECK (runtime IN ('paseo', 'container', 'both')),
    ADD COLUMN lifecycle text NOT NULL DEFAULT 'ready'
        CHECK (lifecycle IN ('enrolling', 'ready', 'draining', 'drained', 'retired', 'lost')),
    ADD COLUMN pool text NOT NULL DEFAULT 'default',
    ADD COLUMN labels jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(labels) = 'object'),
    ADD COLUMN arch text,
    ADD COLUMN cpus integer CHECK (cpus >= 0),
    ADD COLUMN mem_total bigint CHECK (mem_total >= 0),
    ADD COLUMN disk_of text,
    ADD COLUMN disk_total bigint CHECK (disk_total >= 0),
    ADD COLUMN disk_free bigint CHECK (disk_free >= 0),
    ADD COLUMN docker_version text NOT NULL DEFAULT '',
    ADD COLUMN runtimes text[] NOT NULL DEFAULT '{}',
    ADD COLUMN gpu_error text NOT NULL DEFAULT '',
    ADD COLUMN run_slots integer CHECK (run_slots > 0),
    ADD COLUMN system_reserved jsonb NOT NULL DEFAULT '{"cpus": 1, "mem": 2147483648, "disk": 21474836480}',
    ADD COLUMN capacity_at timestamptz;

COMMENT ON COLUMN hosts.runtime IS 'what the host runs: paseo (V1, its Paseo daemon; the default), container (V2, one container a run) or both';
COMMENT ON COLUMN hosts.lifecycle IS 'enrolling, ready, draining, drained, retired or lost; draining and drained are hosts.draining, kept in step by trigger';
COMMENT ON COLUMN hosts.pool IS 'the pool the host is placed in (HOST_POOL); default ''default''';
COMMENT ON COLUMN hosts.labels IS 'the host''s placement labels, {"key": "value"} (HOST_LABELS)';
COMMENT ON COLUMN hosts.arch IS 'the host''s CPU architecture (amd64, arm64), from its newest capacity frame';
COMMENT ON COLUMN hosts.cpus IS 'logical CPUs, from the newest capacity frame';
COMMENT ON COLUMN hosts.mem_total IS 'memory in bytes, from the newest capacity frame';
COMMENT ON COLUMN hosts.disk_of IS 'the filesystem disk_total and disk_free measure: docker (Docker''s data root) or home';
COMMENT ON COLUMN hosts.disk_total IS 'bytes, of the filesystem disk_of names';
COMMENT ON COLUMN hosts.disk_free IS 'bytes available to an ordinary user, of the filesystem disk_of names (to within 1 GiB: a host sends a change of at least that)';
COMMENT ON COLUMN hosts.docker_version IS 'the Docker engine the host can use; empty without one';
COMMENT ON COLUMN hosts.runtimes IS 'the engine''s OCI runtimes (runc, runsc, nvidia, ...)';
COMMENT ON COLUMN hosts.gpu_error IS 'why the host could not read its GPUs (nvidia-smi failed); empty when it could, or it has no NVIDIA tools';
COMMENT ON COLUMN hosts.run_slots IS 'how many runs the host takes at once (HOST_RUN_SLOTS); null sets no limit of its own';
COMMENT ON COLUMN hosts.system_reserved IS 'kept for the OS and the host''s own daemons, never given to runs: {"cpus", "mem", "disk"} (bytes)';
COMMENT ON COLUMN hosts.capacity_at IS 'when the server stored the host''s newest capacity frame; null before its first';

-- hosts.draining stays: V1's queue, start retries and the devbox reconciler read and write it. It
-- and lifecycle say the same thing whichever is set: draining is lifecycle IN ('draining', 'drained').
CREATE FUNCTION hosts_lifecycle_draining() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.lifecycle IN ('draining', 'drained') THEN
            NEW.draining := true;
        ELSIF NEW.draining THEN
            NEW.lifecycle := 'draining';
        END IF;
    ELSIF NEW.lifecycle IS DISTINCT FROM OLD.lifecycle THEN
        NEW.draining := NEW.lifecycle IN ('draining', 'drained');
    ELSIF NEW.draining IS DISTINCT FROM OLD.draining THEN
        IF NEW.draining THEN
            NEW.lifecycle := 'draining';
        ELSIF OLD.lifecycle IN ('draining', 'drained') THEN
            NEW.lifecycle := 'ready';
        END IF;
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER hosts_lifecycle_draining BEFORE INSERT OR UPDATE OF draining, lifecycle ON hosts
    FOR EACH ROW EXECUTE FUNCTION hosts_lifecycle_draining();

UPDATE hosts SET lifecycle = 'draining' WHERE draining;

-- Each host's GPUs as of its newest capacity frame (nvidia-smi), replaced whole by each.
CREATE TABLE host_gpus (
    host       text NOT NULL REFERENCES hosts(name) ON DELETE CASCADE,
    uuid       text NOT NULL,
    idx        integer NOT NULL CHECK (idx >= 0),
    model      text NOT NULL DEFAULT '',
    vram_bytes bigint NOT NULL CHECK (vram_bytes >= 0),
    mig        boolean NOT NULL DEFAULT false,
    seen_at    timestamptz NOT NULL,
    PRIMARY KEY (host, uuid)
);
ALTER TABLE host_gpus ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_hosts ON host_gpus FOR SELECT
    USING (host IN (SELECT k.host FROM host_keys k WHERE k.account_id = (SELECT current_account_id())));

COMMENT ON TABLE host_gpus IS 'each host''s GPUs as of its newest capacity frame (nvidia-smi)';
COMMENT ON COLUMN host_gpus.idx IS 'the device''s index on the host';
COMMENT ON COLUMN host_gpus.vram_bytes IS 'the device''s memory in bytes';
COMMENT ON COLUMN host_gpus.mig IS 'MIG mode is on: the device is split into slices';
COMMENT ON COLUMN host_gpus.seen_at IS 'when the capacity frame that listed it was stored';

-- host_capacity: each host's capacity and what of it is free now.
--   allocatable_* = capacity - system_reserved - host_admission_overrides.reserved_* (disk: less system_reserved only)
--   cpus_free     = allocatable_cpus - the CPUs busy in the newest minute (null without one in the last 3 minutes)
--   mem_free      = least(allocatable_mem, memory available in the newest minute - the same reserves)
--   disk_free     = the capacity frame's free disk - system_reserved disk
--   slots         = the smaller of hosts.run_slots and the override's max_concurrent_runs (null: neither limits;
--                   the server's WORKFLOW_QUEUE_MAX_CONCURRENT_RUNS default is not in the database)
--   active_runs   = the host's workflow runs that hold room (not queued, waiting or finished)
CREATE VIEW host_capacity WITH (security_invoker = true) AS
SELECT h.name AS host, h.runtime, h.lifecycle, h.pool, h.labels, host_availability(h, now()) AS availability,
       h.arch, h.cpus, h.mem_total, h.disk_of, h.disk_total, h.docker_version, h.runtimes,
       h.system_reserved, h.capacity_at,
       a.allocatable_cpus, a.allocatable_mem, a.allocatable_disk,
       greatest(a.allocatable_cpus - m.cpus * m.cpu_avg_pct / 100, 0) AS cpus_free,
       greatest(least(a.allocatable_mem, m.mem_available_min - a.reserved_mem), 0) AS mem_free,
       greatest(h.disk_free - (h.system_reserved->>'disk')::bigint, 0) AS disk_free,
       (SELECT count(*) FROM host_gpus g WHERE g.host = h.name)::int AS gpus,
       (SELECT coalesce(sum(g.vram_bytes), 0) FROM host_gpus g WHERE g.host = h.name)::bigint AS gpu_vram_bytes,
       h.gpu_error,
       s.slots,
       r.active_runs,
       greatest(s.slots - r.active_runs, 0) AS slots_free
FROM hosts h
LEFT JOIN host_admission_overrides o ON o.host = h.name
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
      AND wr.status NOT IN ('failed', 'canceled', 'succeeded', 'waiting', 'queued', 'waiting_dependency', 'dependency_blocked')
) r;

COMMENT ON VIEW host_capacity IS 'each host''s capacity (its newest capacity frame) and what of it is free now: allocatable is capacity less reserves, free is allocatable less what the newest minute used; slots is the smaller of hosts.run_slots and the override''s max_concurrent_runs';
