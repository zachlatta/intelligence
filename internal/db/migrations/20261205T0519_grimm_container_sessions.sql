-- V2 Grimm sessions on containers (grimm_sessions.runtime 'container'): the pool scheduler places
-- the session's container on a host of its pool, beside container workflow runs, and the host runs
-- it as a run container keyed by the session's id. V1 (paseo) sessions are untouched: nothing here
-- reads or writes them, and every V1 loop still selects only runtime = 'paseo'.

ALTER TABLE grimm_sessions ADD COLUMN pool text;
COMMENT ON COLUMN grimm_sessions.pool IS 'V2: the pool the scheduler places the container session in; null for V1 (paseo) sessions';
COMMENT ON COLUMN grimm_sessions.runtime IS 'Runtime the session''s manager and workers run on: paseo (V1, the host''s Paseo daemon) or container (V2, one container placed by the pool scheduler; only when the server has GRIMM_CONTAINER_RUNTIME on)';

-- One row per container session the scheduler has been asked to place: what its container needs
-- and where it is. The same request as run_placements; a session holds its room while it is active.
CREATE TABLE grimm_session_placements (
    session_id   uuid PRIMARY KEY REFERENCES grimm_sessions(id) ON DELETE CASCADE,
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
    generation   integer NOT NULL DEFAULT 0 CHECK (generation >= 0),
    queued_at    timestamptz NOT NULL,
    placed_at    timestamptz,
    losses       integer NOT NULL DEFAULT 0 CHECK (losses >= 0),
    lost_host    text NOT NULL DEFAULT '',
    queue_reason text NOT NULL DEFAULT ''
);
CREATE INDEX grimm_session_placements_waiting ON grimm_session_placements (account_id, pool, queued_at) WHERE host IS NULL;
CREATE INDEX grimm_session_placements_host ON grimm_session_placements (host) WHERE host IS NOT NULL;
ALTER TABLE grimm_session_placements ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON grimm_session_placements FOR SELECT
    USING (account_id = (SELECT current_account_id()));

COMMENT ON TABLE grimm_session_placements IS 'V2 container Grimm sessions and where the pool scheduler put each one''s container: the request it books against the host while the session is active, and the host (null while it waits)';
COMMENT ON COLUMN grimm_session_placements.affinity IS 'a host the session must go on (named when it was started); empty for any host of the pool';
COMMENT ON COLUMN grimm_session_placements.host IS 'the host the session''s container is placed on; null while it waits for one';
COMMENT ON COLUMN grimm_session_placements.generation IS 'the container generation the last placement started (run_container_create); each placement after a lost host starts the next';
COMMENT ON COLUMN grimm_session_placements.losses IS 'how many hosts the session has lost; a session is always placed again (it does not fail)';
COMMENT ON COLUMN grimm_session_placements.queue_reason IS 'why the session waits: the binding constraint on the best host, or that no host of the pool can take it';

-- The scheduler's decisions now cover sessions too: exactly one of run_id and session_id.
ALTER TABLE scheduler_decisions ALTER COLUMN run_id DROP NOT NULL;
ALTER TABLE scheduler_decisions ADD COLUMN session_id uuid REFERENCES grimm_sessions(id) ON DELETE CASCADE;
ALTER TABLE scheduler_decisions ADD CONSTRAINT scheduler_decisions_run_or_session CHECK ((run_id IS NULL) <> (session_id IS NULL));
CREATE INDEX scheduler_decisions_session ON scheduler_decisions (session_id, at) WHERE session_id IS NOT NULL;
COMMENT ON COLUMN scheduler_decisions.session_id IS 'the container Grimm session decided on, when it is not a workflow run (exactly one of run_id and session_id is set)';

-- Each container session's current container and every phase it reported, as run_containers and
-- run_container_events keep a run's (POST /api/v2/grimm/sessions/{id}/container).
CREATE TABLE grimm_session_containers (
    session_id   uuid PRIMARY KEY REFERENCES grimm_sessions(id) ON DELETE CASCADE,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    host         text NOT NULL CHECK (host <> ''),
    container_id text NOT NULL CHECK (container_id <> ''),
    generation   integer NOT NULL CHECK (generation >= 0),
    image        text NOT NULL DEFAULT '',
    phase        text NOT NULL CHECK (phase IN (
        'creating', 'cloning', 'restoring', 'starting', 'ready', 'collecting', 'stopped', 'failed', 'removed')),
    detail       text NOT NULL DEFAULT '',
    head         text NOT NULL DEFAULT '' CHECK (head = '' OR head ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    ready_at     timestamptz,
    removed_at   timestamptz
);
CREATE INDEX grimm_session_containers_host ON grimm_session_containers (host) WHERE removed_at IS NULL;
ALTER TABLE grimm_session_containers ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON grimm_session_containers FOR SELECT
    USING (account_id = (SELECT current_account_id()));
COMMENT ON TABLE grimm_session_containers IS 'Each V2 container Grimm session''s current container: its host, container (ir-<session12>-g<generation>), generation, image and phase, as the host agent reports them';

CREATE TABLE grimm_session_container_events (
    id           bigserial PRIMARY KEY,
    session_id   uuid NOT NULL REFERENCES grimm_sessions(id) ON DELETE CASCADE,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    at           timestamptz NOT NULL DEFAULT now(),
    host         text NOT NULL,
    container_id text NOT NULL,
    generation   integer NOT NULL,
    phase        text NOT NULL,
    detail       text NOT NULL DEFAULT ''
);
CREATE INDEX grimm_session_container_events_session ON grimm_session_container_events (session_id, id);
ALTER TABLE grimm_session_container_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON grimm_session_container_events FOR SELECT
    USING (account_id = (SELECT current_account_id()));
COMMENT ON TABLE grimm_session_container_events IS 'Every phase each V2 container Grimm session''s container reported, in order';
