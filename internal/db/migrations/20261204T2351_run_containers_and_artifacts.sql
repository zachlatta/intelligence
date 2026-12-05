-- V2 run containers and their checkpoints (README, Run containers). Nothing in V1 writes these: a
-- host agent with the runner on (HOST_RUNNER) reports each run container's phase, and uploads the
-- run's checkpoints to object storage and records them here.
--
-- run_containers is each container run's current container: where it is, which generation and
-- image, and its phase. run_container_events keeps every phase it went through. run_artifacts is
-- each checkpoint's files (a git bundle of the run's commits, a diff of its uncommitted changes)
-- in object storage, by key; never their contents.

CREATE TABLE run_containers (
    run_id       uuid PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    host         text NOT NULL CHECK (host <> ''),
    container_id text NOT NULL CHECK (container_id <> ''),
    generation   integer NOT NULL CHECK (generation >= 0),
    image        text NOT NULL DEFAULT '',
    phase        text NOT NULL CHECK (phase IN (
        'creating', 'cloning', 'restoring', 'starting', 'ready', 'collecting', 'stopped', 'failed', 'removed')),
    detail       text NOT NULL DEFAULT '',
    head         text NOT NULL DEFAULT '' CHECK (head = '' OR head ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    restored     text NOT NULL DEFAULT '' CHECK (restored = '' OR restored ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    ready_at     timestamptz,
    removed_at   timestamptz
);

CREATE INDEX run_containers_host ON run_containers (host) WHERE removed_at IS NULL;
CREATE INDEX run_containers_account ON run_containers (account_id, updated_at DESC);

COMMENT ON TABLE run_containers IS 'Each V2 container run''s current container: its host, container, generation, image and phase, as the host agent reports them';
COMMENT ON COLUMN run_containers.container_id IS 'the container''s name on its host, ir-<run12>-g<generation>; also its run credential''s container id';
COMMENT ON COLUMN run_containers.generation IS 'increases each time the run gets a new container (a restart, a move); each gets its own run credential';
COMMENT ON COLUMN run_containers.phase IS 'creating, cloning, restoring (a checkpoint), starting (its Paseo daemon), ready, collecting (the last checkpoint at stop), stopped, failed or removed';
COMMENT ON COLUMN run_containers.head IS 'the checkout''s HEAD when it last reported';
COMMENT ON COLUMN run_containers.restored IS 'the checkpoint head this generation restored, if it started from one';

ALTER TABLE run_containers ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_containers FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE run_container_events (
    id           bigserial PRIMARY KEY,
    run_id       uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    at           timestamptz NOT NULL DEFAULT now(),
    host         text NOT NULL,
    container_id text NOT NULL,
    generation   integer NOT NULL,
    phase        text NOT NULL,
    detail       text NOT NULL DEFAULT ''
);

CREATE INDEX run_container_events_run ON run_container_events (run_id, id);

COMMENT ON TABLE run_container_events IS 'Every phase each V2 run container reported, in order';

ALTER TABLE run_container_events ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_container_events FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE run_artifacts (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    checkpoint_id uuid NOT NULL,
    account_id    bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id        uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    kind          text NOT NULL CHECK (kind IN ('bundle', 'diff')),
    reason        text NOT NULL CHECK (reason IN ('next', 'back', 'skip', 'done', 'collect', 'manual')),
    step          integer,
    host          text NOT NULL,
    container_id  text NOT NULL,
    generation    integer NOT NULL,
    head          text NOT NULL CHECK (head ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    branch        text NOT NULL DEFAULT '',
    base          text NOT NULL DEFAULT '',
    base_commit   text NOT NULL DEFAULT '' CHECK (base_commit = '' OR base_commit ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    object_key    text NOT NULL UNIQUE,
    bytes         bigint NOT NULL CHECK (bytes > 0),
    sha256        text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    created_at    timestamptz NOT NULL DEFAULT now(),
    uploaded_at   timestamptz,
    expires_at    timestamptz NOT NULL,
    UNIQUE (checkpoint_id, kind)
);

CREATE INDEX run_artifacts_latest ON run_artifacts (run_id, created_at DESC) WHERE uploaded_at IS NOT NULL;
CREATE INDEX run_artifacts_expiry ON run_artifacts (expires_at);

COMMENT ON TABLE run_artifacts IS 'V2 run checkpoints in object storage: a git bundle of the run''s commits past its base and a diff of its uncommitted changes, by object key (never contents)';
COMMENT ON COLUMN run_artifacts.checkpoint_id IS 'the checkpoint the file belongs to: a bundle and a diff written together share it';
COMMENT ON COLUMN run_artifacts.reason IS 'the move it was taken at (next, back, skip, done), collect (the container''s last, at removal) or manual';
COMMENT ON COLUMN run_artifacts.uploaded_at IS 'when the host finished uploading it; a checkpoint restores only once all its files are uploaded';
COMMENT ON COLUMN run_artifacts.expires_at IS 'kept until then (14 days)';

ALTER TABLE run_artifacts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_artifacts FOR SELECT
    USING (account_id = (SELECT current_account_id()));
