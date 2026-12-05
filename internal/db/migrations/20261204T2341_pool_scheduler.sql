-- V2's pool scheduler (internal/scheduler): a container run (workflow_runs.runtime 'container') waits
-- in its account's pool, not on a host, until the scheduler finds it a host with room. It reads the
-- hosts' runtime, lifecycle, pool, labels and capacity, books each placed run's request against its
-- host, and records every decision. A host whose stream has been gone for a while becomes lost and
-- its runs are placed again on another host of the pool, once. V1 (paseo) runs are untouched.

ALTER TABLE workflow_runs ADD COLUMN pool text;
COMMENT ON COLUMN workflow_runs.pool IS 'V2: the pool the scheduler places the container run in; null for V1 (paseo) runs';

-- One row per container run the scheduler has been asked to place: what it needs and where it is.
CREATE TABLE run_placements (
    run_id       uuid PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id   bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    pool         text NOT NULL DEFAULT 'default',
    affinity     text NOT NULL DEFAULT '',
    req_cpus     double precision NOT NULL CHECK (req_cpus > 0),
    req_mem      bigint NOT NULL CHECK (req_mem > 0),
    req_disk     bigint NOT NULL CHECK (req_disk >= 0),
    gpus         integer NOT NULL DEFAULT 0 CHECK (gpus >= 0),
    gpu_min_vram bigint NOT NULL DEFAULT 0 CHECK (gpu_min_vram >= 0),
    gpu_model    text NOT NULL DEFAULT '',
    labels       jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(labels) = 'object'),
    arch         text NOT NULL DEFAULT '',
    oci_runtime  text NOT NULL DEFAULT '',
    host         text,
    gpu_uuids    text[] NOT NULL DEFAULT '{}',
    queued_at    timestamptz NOT NULL,
    placed_at    timestamptz,
    losses       integer NOT NULL DEFAULT 0 CHECK (losses >= 0),
    lost_host    text NOT NULL DEFAULT '',
    queue_reason text NOT NULL DEFAULT ''
);
CREATE INDEX run_placements_waiting ON run_placements (account_id, pool, queued_at) WHERE host IS NULL;
CREATE INDEX run_placements_host ON run_placements (host) WHERE host IS NOT NULL;
ALTER TABLE run_placements ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_placements FOR SELECT
    USING (account_id = (SELECT current_account_id()));

COMMENT ON TABLE run_placements IS 'V2 container runs and where the pool scheduler put them: the request it books against the host, and the host (null while it waits)';
COMMENT ON COLUMN run_placements.affinity IS 'a host the run must go on (the definition named one); empty for any host of the pool';
COMMENT ON COLUMN run_placements.req_cpus IS 'CPUs the scheduler books for the run on its host';
COMMENT ON COLUMN run_placements.req_mem IS 'memory in bytes the scheduler books for the run on its host';
COMMENT ON COLUMN run_placements.req_disk IS 'disk in bytes the scheduler books for the run on its host';
COMMENT ON COLUMN run_placements.gpus IS 'whole GPUs the run needs';
COMMENT ON COLUMN run_placements.gpu_min_vram IS 'each GPU''s memory must be at least this many bytes';
COMMENT ON COLUMN run_placements.gpu_model IS 'a glob each GPU''s model must match (path.Match); empty for any';
COMMENT ON COLUMN run_placements.labels IS 'labels the host must carry, {"key": "value"} (hosts.labels)';
COMMENT ON COLUMN run_placements.arch IS 'the CPU architecture the host must have; empty for any';
COMMENT ON COLUMN run_placements.oci_runtime IS 'an OCI runtime the host''s engine must have (hosts.runtimes); empty for any';
COMMENT ON COLUMN run_placements.host IS 'the host the run is placed on; null while it waits for one';
COMMENT ON COLUMN run_placements.gpu_uuids IS 'the GPUs (host_gpus.uuid) given to the run on its host';
COMMENT ON COLUMN run_placements.queued_at IS 'when the run last began waiting for a host (asked, or its host was lost)';
COMMENT ON COLUMN run_placements.placed_at IS 'when the run was last placed on a host';
COMMENT ON COLUMN run_placements.losses IS 'how many hosts the run has lost; it is placed again after the first and fails after the next';
COMMENT ON COLUMN run_placements.lost_host IS 'the host the run last lost; empty before any';
COMMENT ON COLUMN run_placements.queue_reason IS 'why the run waits: the binding constraint on the best host, or that no host of the pool can take it';

-- Every placement decision, with each host the scheduler weighed and why.
CREATE TABLE scheduler_decisions (
    id         bigserial PRIMARY KEY,
    at         timestamptz NOT NULL,
    account_id bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    run_id     uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    pool       text NOT NULL,
    outcome    text NOT NULL CHECK (outcome IN ('placed', 'queued', 'lost', 'failed')),
    host       text NOT NULL DEFAULT '',
    reason     text NOT NULL DEFAULT '',
    candidates jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(candidates) = 'array'),
    weights    jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(weights) = 'object')
);
CREATE INDEX scheduler_decisions_run ON scheduler_decisions (run_id, at);
CREATE INDEX scheduler_decisions_account ON scheduler_decisions (account_id, at DESC);
ALTER TABLE scheduler_decisions ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON scheduler_decisions FOR SELECT
    USING (account_id = (SELECT current_account_id()));

COMMENT ON TABLE scheduler_decisions IS 'the V2 pool scheduler''s decisions: placed (on host), queued (reason: no host has room), lost (its host was lost; it waits again) or failed (it lost a second host)';
COMMENT ON COLUMN scheduler_decisions.candidates IS 'each host weighed: {"host", "eligible", "reason" (why not), "score", "scores" (each weighted term), "free_mem", "free_cpus"}';
COMMENT ON COLUMN scheduler_decisions.weights IS 'the score weights the decision used';

-- A run the scheduler places again after its host was lost moves with kind reschedule.
ALTER TABLE workflow_run_host_moves DROP CONSTRAINT IF EXISTS workflow_run_host_moves_kind_check;
ALTER TABLE workflow_run_host_moves ADD CONSTRAINT workflow_run_host_moves_kind_check
    CHECK (kind IN ('move', 'auto', 'replace', 'burst', 'reschedule'));
COMMENT ON TABLE workflow_run_host_moves IS
    'Host changes of workflow runs: move (by hand or Grimm), auto (placed by the queue for host "auto"), replace (re-placed after waiting too long on a named host), burst (re-homed onto a ready ephemeral burst host) and reschedule (a V2 container run placed again after its host was lost)';
