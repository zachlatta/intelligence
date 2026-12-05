-- V2 sign-off policy (doc 04 §2.3 e). A V2 workflow's signoff is none, risk (the default) or
-- always. Entering a sign-off step, a V2 run's change is classified: signoff_reviews keeps each
-- decision (pending while the runner reads the change, then auto or human, or stale when the run
-- moved on first) with its reasons and the changed files. A run that needs Zach waits for him in
-- parked_signoff, which, like waiting, holds no host room; signoff_digests records each batch push
-- that lists an account's parked runs, at most one every 2 hours.
ALTER TABLE workflow_runs DROP CONSTRAINT workflow_runs_status_check;
ALTER TABLE workflow_runs ADD CONSTRAINT workflow_runs_status_check CHECK (
    status IN (
        'waiting_dependency',
        'dependency_blocked',
        'queued',
        'finding_project',
        'starting',
        'running',
        'waiting',
        'waiting_budget',
        'waiting_gateway',
        'waiting_quota',
        'parked_signoff',
        'stalled',
        'succeeded',
        'failed',
        'canceled'
    )
);

CREATE TABLE signoff_reviews (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id      uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    step        integer NOT NULL CHECK (step >= 0),
    policy      text NOT NULL CHECK (policy IN ('none', 'risk', 'always')),
    decision    text NOT NULL CHECK (decision IN ('pending', 'auto', 'human', 'stale')),
    reasons     jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(reasons) = 'array'),
    files       jsonb CHECK (files IS NULL OR jsonb_typeof(files) = 'array'),
    truncated   boolean NOT NULL DEFAULT false,
    command_id  uuid,
    created_at  timestamptz NOT NULL DEFAULT now(),
    decided_at  timestamptz
);

CREATE INDEX signoff_reviews_run ON signoff_reviews (run_id, id DESC);
CREATE UNIQUE INDEX signoff_reviews_pending_command ON signoff_reviews (command_id) WHERE decision = 'pending';

COMMENT ON TABLE signoff_reviews IS 'each time a V2 run entered a sign-off step: whether it needed Zach (human) or was approved automatically (auto), and why';
COMMENT ON COLUMN signoff_reviews.decision IS 'pending while the runner reads the change (command_id, its checkpoint), then auto or human; stale when the run moved before it was decided';
COMMENT ON COLUMN signoff_reviews.reasons IS 'the path rules and the classifier''s reasons, as text, in the order they were found';
COMMENT ON COLUMN signoff_reviews.files IS 'the changed files classified ({path, oldPath, status, added, deleted, binary}); null when none were read';

ALTER TABLE signoff_reviews ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON signoff_reviews FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE signoff_digests (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    sent_at     timestamptz NOT NULL,
    run_ids     uuid[] NOT NULL
);

CREATE INDEX signoff_digests_latest ON signoff_digests (account_id, sent_at DESC);

COMMENT ON TABLE signoff_digests IS 'each batch push listing an account''s runs parked for sign-off (parked_signoff), at most one every 2 hours';

ALTER TABLE signoff_digests ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON signoff_digests FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- A run parked for sign-off holds no room, as a waiting run does not.
CREATE OR REPLACE VIEW host_capacity WITH (security_invoker = true) AS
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
      AND wr.status NOT IN ('failed', 'canceled', 'succeeded', 'waiting', 'parked_signoff', 'queued', 'waiting_dependency', 'dependency_blocked')
) r;
