-- Moving a V1 run off a burst devbox. The devbox hands the run's branch to the server as a git bundle
-- (only the commits its default branch lacks) over the host's own connection, and the run's home
-- host fetches it from here: nothing is pushed to any remote. Additions only: the server version
-- before this one never reads or writes any of it.

CREATE TABLE run_handovers (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id   bigint NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    run_id       uuid NOT NULL REFERENCES workflow_runs (id) ON DELETE CASCADE,
    command_id   uuid,
    from_host    text NOT NULL,
    branch       text NOT NULL DEFAULT '',
    head         text NOT NULL DEFAULT '',
    saved_commit text NOT NULL DEFAULT '',
    made_commits text[] NOT NULL DEFAULT '{}',
    bytes        bigint NOT NULL DEFAULT 0 CHECK (bytes >= 0),
    sha256       text NOT NULL DEFAULT '',
    started_at   timestamptz NOT NULL,
    stored_at    timestamptz,
    collected_at timestamptz,
    collected_by text NOT NULL DEFAULT '',
    dropped_at   timestamptz,
    dropped_why  text NOT NULL DEFAULT ''
);
CREATE INDEX run_handovers_run ON run_handovers (run_id, stored_at DESC);
CREATE INDEX run_handovers_open ON run_handovers (started_at) WHERE collected_at IS NULL AND dropped_at IS NULL;

COMMENT ON TABLE run_handovers IS 'Each time a temporary burst host handed a run''s branch to the server for its home host; its bundle is in run_handover_chunks until the home host has it';
COMMENT ON COLUMN run_handovers.command_id IS 'The save command it answers; NULL when the run had started nothing on that host';
COMMENT ON COLUMN run_handovers.head IS 'The branch''s last commit on that host; empty when the run had started nothing there, so there is no work to carry';
COMMENT ON COLUMN run_handovers.saved_commit IS 'The first commit Intelligence made of uncommitted work, without the repository''s commit hooks; empty when there was none';
COMMENT ON COLUMN run_handovers.made_commits IS 'The commits the run made on that host that head has, newest first, at most 100: the reflogs of its worktree at home do not show them, and it accounts for them as it finishes';
COMMENT ON COLUMN run_handovers.bytes IS 'The bundle''s size; 0 when the default branch already had every commit';
COMMENT ON COLUMN run_handovers.stored_at IS 'When the whole bundle was here and checked; NULL while it uploads';
COMMENT ON COLUMN run_handovers.collected_at IS 'When the home host confirmed its worktree has head; the bundle was deleted then';
COMMENT ON COLUMN run_handovers.dropped_at IS 'When its bundle was deleted uncollected, and why in dropped_why: superseded by a newer one, or expired; at once, with nothing to carry, when head is empty';

-- The bundle in pieces of up to 1 MiB, so neither side holds it whole. Each is sealed with the
-- server's key (AES-256-GCM, bound to its handover and place): every host key of an account can read
-- its rows by SQL, and only the run's home host may read the bundle, from the server.
CREATE TABLE run_handover_chunks (
    handover_id uuid NOT NULL REFERENCES run_handovers (id) ON DELETE CASCADE,
    seq         integer NOT NULL CHECK (seq >= 0),
    account_id  bigint NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    sealed      bytea NOT NULL,
    PRIMARY KEY (handover_id, seq)
);
ALTER TABLE run_handover_chunks ALTER COLUMN sealed SET STORAGE EXTERNAL;

COMMENT ON TABLE run_handover_chunks IS 'A run handover''s git bundle, in order, each piece sealed with the server''s key; deleted once the home host has it';

ALTER TABLE run_handovers ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_handovers FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE run_handover_chunks ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_handover_chunks FOR SELECT USING (account_id = (SELECT current_account_id()));

ALTER TABLE hosts ADD COLUMN run_handovers boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN hosts.run_handovers IS 'Its host client, as it last reported, hands a run''s branch to the server and starts one from there (its save command, create_workspace''s handover); false for an older one, which is sent neither';

ALTER TABLE devbox_instances ADD COLUMN evacuation_started_at timestamptz;
COMMENT ON COLUMN devbox_instances.evacuation_started_at IS 'When a teardown at its cap first held the wipe to save its runs'' work; the wipe budget counts from here';

-- A message to a run that is leaving its burst host waits to go home with it (workflow_run_held_commands),
-- though the run itself is not queued: when the run ends first, the message fails as a queued run's does.
CREATE TRIGGER workflow_runs_fail_leaving_chats
    AFTER UPDATE OF finished_at ON workflow_runs
    FOR EACH ROW WHEN (OLD.resume_queued_at IS NULL AND OLD.finished_at IS NULL AND NEW.finished_at IS NOT NULL)
    EXECUTE FUNCTION fail_held_chats();
