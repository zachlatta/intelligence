-- Abandoned V2 run container cleanup after scheduler host loss (internal/scheduler, internal/runner).
--
-- When a V2 container host is lost and its run either moves to another host (verified move) or fails
-- terminally (second loss or canceled while queued after loss), the former host may still be running
-- the old container when it reconnects, even after a host process restart or prolonged absence.
-- Each row binds one abandoned guest cleanup to its account, run, host, container_id and generation,
-- tracks bounded retry state and incomplete cleanup errors, and records separately preserved
-- uncheckpointed work and copied transcript counts. V1 (paseo) runs never write this table.

CREATE TABLE run_container_cleanups (
    id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id           bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id               uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    host                 text NOT NULL CHECK (host <> ''),
    container_id         text NOT NULL CHECK (container_id <> ''),
    generation           integer NOT NULL CHECK (generation >= 0),
    reason               text NOT NULL CHECK (reason IN ('moved', 'terminal_loss')),
    status               text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'queued', 'succeeded', 'failed', 'superseded')),
    attempts             integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    max_attempts         integer NOT NULL DEFAULT 5 CHECK (max_attempts > 0),
    command_id           uuid REFERENCES commands(id) ON DELETE SET NULL,
    last_error           text NOT NULL DEFAULT '',
    recovery_kept        boolean NOT NULL DEFAULT false,
    recovery_dir         text NOT NULL DEFAULT '' CHECK (recovery_dir = '' OR (recovery_dir !~ '(^|/)\.\.(/|$)' AND left(recovery_dir, 1) <> '/')),
    recovery_head        text NOT NULL DEFAULT '' CHECK (recovery_head = '' OR recovery_head ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    recovery_uncommitted boolean NOT NULL DEFAULT false,
    recovery_detail      text NOT NULL DEFAULT '',
    transcript_count     integer NOT NULL DEFAULT 0 CHECK (transcript_count >= 0),
    created_at           timestamptz NOT NULL DEFAULT now(),
    updated_at           timestamptz NOT NULL DEFAULT now(),
    next_attempt_at      timestamptz NOT NULL DEFAULT now(),
    completed_at         timestamptz,
    UNIQUE (run_id, host, container_id, generation)
);

CREATE INDEX run_container_cleanups_active ON run_container_cleanups (host, next_attempt_at)
    WHERE status IN ('pending', 'queued');
CREATE INDEX run_container_cleanups_account ON run_container_cleanups (account_id, updated_at DESC);
CREATE INDEX run_container_cleanups_command ON run_container_cleanups (command_id)
    WHERE command_id IS NOT NULL;

COMMENT ON TABLE run_container_cleanups IS 'Durable reconciliation state for stopping and retiring abandoned V2 run containers on hosts that return after scheduler host loss';
COMMENT ON COLUMN run_container_cleanups.account_id IS 'the account that owns both the run and the host';
COMMENT ON COLUMN run_container_cleanups.run_id IS 'the V2 workflow run whose abandoned guest is being retired';
COMMENT ON COLUMN run_container_cleanups.host IS 'the lost host that ran the abandoned container';
COMMENT ON COLUMN run_container_cleanups.container_id IS 'the exact container id bound to this cleanup (ir-<run12>-g<generation>)';
COMMENT ON COLUMN run_container_cleanups.generation IS 'the exact container generation bound to this cleanup';
COMMENT ON COLUMN run_container_cleanups.reason IS 'why the guest is abandoned: moved (placed on another host) or terminal_loss (run failed or ended after host loss)';
COMMENT ON COLUMN run_container_cleanups.status IS 'pending (waiting for host or retry), queued (scoped command in flight), succeeded, failed (retries exhausted or refused), or superseded (replaced on the same host)';
COMMENT ON COLUMN run_container_cleanups.attempts IS 'how many scoped cleanup commands have been dispatched so far';
COMMENT ON COLUMN run_container_cleanups.max_attempts IS 'maximum scoped cleanup attempts before marking incomplete cleanup failed';
COMMENT ON COLUMN run_container_cleanups.command_id IS 'the latest scoped run_container_remove command dispatched for this cleanup';
COMMENT ON COLUMN run_container_cleanups.last_error IS 'the last failure or refusal reason, empty once succeeded or superseded';
COMMENT ON COLUMN run_container_cleanups.recovery_kept IS 'whether uncheckpointed work was preserved separately on the host';
COMMENT ON COLUMN run_container_cleanups.recovery_dir IS 'relative recovery directory under the host runner state directory where uncheckpointed work was preserved';
COMMENT ON COLUMN run_container_cleanups.recovery_head IS 'git HEAD commit of the preserved checkout, if readable';
COMMENT ON COLUMN run_container_cleanups.recovery_uncommitted IS 'whether the preserved work may hold uncommitted changes: true for any preserved work, as the host never runs git in it to tell';
COMMENT ON COLUMN run_container_cleanups.recovery_detail IS 'short summary of the preserved recovery state';
COMMENT ON COLUMN run_container_cleanups.transcript_count IS 'number of agent session transcript files reported copied by the cleanup';
COMMENT ON COLUMN run_container_cleanups.created_at IS 'when the abandoned cleanup was armed';
COMMENT ON COLUMN run_container_cleanups.updated_at IS 'when the cleanup row last changed';
COMMENT ON COLUMN run_container_cleanups.next_attempt_at IS 'earliest time the next cleanup attempt may be dispatched';
COMMENT ON COLUMN run_container_cleanups.completed_at IS 'when the cleanup reached a terminal state (succeeded, failed, or superseded)';

ALTER TABLE hosts ADD COLUMN scoped_remove boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN hosts.scoped_remove IS 'true once the host''s current stream reports support for container-scoped abandoned run_container_remove';

ALTER TABLE run_container_cleanups ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_container_cleanups FOR SELECT
    USING (account_id = (SELECT current_account_id()));
