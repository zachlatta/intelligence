-- Saved setups (README, Saved setups): each time a host made what a repository's setup leaves, for the
-- next runs of it to start from. New tables only: the server before this change runs on it as before.

CREATE TABLE saved_setup_builds (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id    bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    host          text NOT NULL,
    pool          text NOT NULL,
    run_id        uuid REFERENCES workflow_runs(id) ON DELETE SET NULL,
    repo          text NOT NULL,
    commit_sha    text NOT NULL CHECK (commit_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    fingerprint   text NOT NULL CHECK (fingerprint ~ '^[0-9a-f]{64}$'),
    mem           bigint NOT NULL CHECK (mem >= 0),
    credential_id uuid,
    started_at    timestamptz NOT NULL,
    expires_at    timestamptz NOT NULL,
    finished_at   timestamptz,
    removed_at    timestamptz,
    result        text NOT NULL DEFAULT 'running' CHECK (result IN ('running', 'saved', 'failed', 'error', 'interrupted', 'yielded')),
    error         text NOT NULL DEFAULT '',
    bytes         bigint NOT NULL DEFAULT 0 CHECK (bytes >= 0),
    phases        jsonb NOT NULL DEFAULT '[]'::jsonb,
    CHECK ((finished_at IS NULL) = (result = 'running'))
);

CREATE INDEX saved_setup_builds_account ON saved_setup_builds (account_id, started_at DESC);
CREATE INDEX saved_setup_builds_host ON saved_setup_builds (host, started_at DESC);
CREATE INDEX saved_setup_builds_run ON saved_setup_builds (run_id);
CREATE UNIQUE INDEX saved_setup_builds_one_running ON saved_setup_builds (host) WHERE finished_at IS NULL;

COMMENT ON TABLE saved_setup_builds IS
    'Each time a host made a saved setup: the environment of a repository set up and checked at the commit of its default branch, in an empty container of its own, and what the setup left kept on that host for new runs to start from. One at a time on a host, and a run that needs its memory ends it';
COMMENT ON COLUMN saved_setup_builds.id IS 'also names its container, network and services on the host, as the id of a run does its own';
COMMENT ON COLUMN saved_setup_builds.pool IS 'the pool its host gives the room from';
COMMENT ON COLUMN saved_setup_builds.run_id IS 'the run whose start found no saved setup, which it does not belong to: it goes on when that run ends; null once that run is deleted';
COMMENT ON COLUMN saved_setup_builds.fingerprint IS 'the SHA-256 of .intelligence/environment.yaml at that commit';
COMMENT ON COLUMN saved_setup_builds.mem IS 'memory in bytes booked on the host while it runs, for its container and its services together; no run waits for it';
COMMENT ON COLUMN saved_setup_builds.credential_id IS 'derived_credentials.id of the gateway token its setup downloads with, which opens tunnels and nothing else';
COMMENT ON COLUMN saved_setup_builds.expires_at IS 'when its booking ends whatever the host says';
COMMENT ON COLUMN saved_setup_builds.removed_at IS 'when its host said that its container and services were gone, and with them the memory they used; null until then, also of one that is over';
COMMENT ON COLUMN saved_setup_builds.result IS 'running, saved, failed (the setup or check, or what it made cannot be kept), error (Intelligence could not make it), interrupted (its host client stopped, or never said how it ended) or yielded (a run needed the room)';
COMMENT ON COLUMN saved_setup_builds.error IS 'why there is none, credentials redacted';
COMMENT ON COLUMN saved_setup_builds.bytes IS 'the size of the saved setup';
COMMENT ON COLUMN saved_setup_builds.phases IS 'how long each phase took, as the host timed it: [{"phase", "seconds"}]';

ALTER TABLE saved_setup_builds ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON saved_setup_builds FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE saved_setup_build_minutes (
    build_id   uuid NOT NULL REFERENCES saved_setup_builds(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    minute     timestamptz NOT NULL,
    mem        bigint NOT NULL CHECK (mem >= 0),
    PRIMARY KEY (build_id, minute)
);

CREATE INDEX saved_setup_build_minutes_account ON saved_setup_build_minutes (account_id);

COMMENT ON TABLE saved_setup_build_minutes IS
    'The memory the making of a saved setup used in each minute, as its host said every few seconds. host_minutes of the same minute has it as taken, and a run that needs room does not count it: it goes when the run comes';
COMMENT ON COLUMN saved_setup_build_minutes.mem IS 'the most memory in bytes that its container and services held in the minute and the kernel could not take back (no file cache)';

ALTER TABLE saved_setup_build_minutes ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON saved_setup_build_minutes FOR SELECT
    USING (account_id = (SELECT current_account_id()));
