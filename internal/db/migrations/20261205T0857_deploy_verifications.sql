-- Post-land deploy verification for V2 workflow runs (doc 04 §2.3 d; README, Deploy verification).
-- Nothing in V1 writes these.
--
-- A repository whose gates.yaml names deploy_version_url has each V2 land verified: after the land
-- service pushes, the run's host polls that URL until the deploy reports the landed commit (or a
-- later one that has it), for up to deploy_timeout, then runs the smoke checks. On a failure the
-- repository's deploy_on_failure decides: report (the default) tells the run's orchestrator to
-- report it; auto_revert reverts the landed range through the land service (a land request of kind
-- revert) and then fails the run with the evidence.

CREATE TABLE repo_deploy_verifications (
    id                bigserial PRIMARY KEY,
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id            uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    land_request_id   bigint NOT NULL REFERENCES repo_land_requests(id) ON DELETE CASCADE,
    repo              text NOT NULL,
    step              integer NOT NULL CHECK (step >= 0),
    sha               text NOT NULL CHECK (sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    base_sha          text NOT NULL DEFAULT '',
    version_url       text NOT NULL,
    timeout_seconds   integer NOT NULL CHECK (timeout_seconds > 0),
    policy            text NOT NULL DEFAULT 'report' CHECK (policy IN ('report', 'auto_revert')),
    status            text NOT NULL DEFAULT 'verifying' CHECK (status IN
        ('verifying', 'verified', 'timed_out', 'smoke_failed', 'failed', 'canceled')),
    command_id        uuid,
    seen              text NOT NULL DEFAULT '',
    polls             integer NOT NULL DEFAULT 0 CHECK (polls >= 0),
    checks            jsonb NOT NULL DEFAULT '[]',
    detail            text NOT NULL DEFAULT '',
    revert_sha        text NOT NULL DEFAULT '' CHECK (revert_sha = '' OR revert_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    revert_request_id bigint REFERENCES repo_land_requests(id) ON DELETE SET NULL,
    started_at        timestamptz NOT NULL DEFAULT now(),
    finished_at       timestamptz,
    CHECK ((status = 'verifying') = (finished_at IS NULL))
);

-- A run has at most one verification in flight.
CREATE UNIQUE INDEX repo_deploy_verifications_one_open ON repo_deploy_verifications (run_id) WHERE status = 'verifying';
CREATE INDEX repo_deploy_verifications_run ON repo_deploy_verifications (run_id, id DESC);
CREATE UNIQUE INDEX repo_deploy_verifications_command ON repo_deploy_verifications (command_id) WHERE command_id IS NOT NULL;

COMMENT ON TABLE repo_deploy_verifications IS 'V2 lands'' deploy verifications: the run''s host waits for the deploy to report the landed commit, then runs the smoke checks; a failure is reported or, with auto_revert, reverted through the land service';
COMMENT ON COLUMN repo_deploy_verifications.sha IS 'the landed commit the deploy must report';
COMMENT ON COLUMN repo_deploy_verifications.base_sha IS 'the base branch''s commit the land rebased on: base_sha..sha is what auto_revert reverts';
COMMENT ON COLUMN repo_deploy_verifications.version_url IS 'gates.yaml''s deploy_version_url: where the deploy says which commit it runs';
COMMENT ON COLUMN repo_deploy_verifications.policy IS 'gates.yaml''s deploy_on_failure: report (the default) or auto_revert';
COMMENT ON COLUMN repo_deploy_verifications.status IS 'verifying, verified, timed_out (the deploy never reported the commit), smoke_failed, failed (could not verify: the host''s error) or canceled (the run left its land step)';
COMMENT ON COLUMN repo_deploy_verifications.seen IS 'the version the deploy last reported';
COMMENT ON COLUMN repo_deploy_verifications.checks IS 'the smoke checks'' outcomes (name, result, exit code, the tail of the output)';
COMMENT ON COLUMN repo_deploy_verifications.revert_sha IS 'auto_revert: the commit reverting base_sha..sha that the land service was asked to land';
COMMENT ON COLUMN repo_deploy_verifications.revert_request_id IS 'auto_revert: the land request (kind revert) that lands revert_sha';

ALTER TABLE repo_deploy_verifications ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON repo_deploy_verifications FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- A land request is a run's commit (land) or the revert of a land whose deploy failed (revert): a
-- revert that does not land is not sent back to Build.
ALTER TABLE repo_land_requests ADD COLUMN kind text NOT NULL DEFAULT 'land' CHECK (kind IN ('land', 'revert'));
COMMENT ON COLUMN repo_land_requests.kind IS 'land (the run''s commit) or revert (auto_revert: undoing a land whose deploy failed its verification)';
