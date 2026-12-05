-- The land service for V2 workflow runs (doc 04 §2.3 c; README, Land service). Nothing in V1
-- writes these.
--
-- repo_land_requests is each V2 run's ask to land a commit on its repository's base branch. The
-- requests of one repository wait in order for its land lease (repo_land_leases, which the land
-- service now writes): the server gives the lease to the oldest waiting request, and the run's host
-- lands the commit under it (run_container_land: fetch, rebase, recheck, public checks, push). The
-- outcome ends the request and releases the lease, and the next request gets it. A conflict or a
-- failing check after the rebase sends the run back to its build step with the text.

CREATE TABLE repo_land_requests (
    id           bigserial PRIMARY KEY,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id       uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    repo         text NOT NULL CHECK (repo ~ '^[a-z0-9.-]+/[a-z0-9-]{1,39}/[a-z0-9._-]{1,100}$'),
    step         integer NOT NULL CHECK (step >= 0),
    sha          text NOT NULL CHECK (sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    attested     text NOT NULL DEFAULT '' CHECK (attested = '' OR attested ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    status       text NOT NULL DEFAULT 'waiting' CHECK (status IN
        ('waiting', 'landing', 'landed', 'conflict', 'checks_failed', 'public_failed', 'failed', 'canceled')),
    lease_id     uuid REFERENCES repo_land_leases(id) ON DELETE SET NULL,
    command_id   uuid,
    attempts     integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    rechecked    boolean NOT NULL DEFAULT false,
    base_sha     text NOT NULL DEFAULT '',
    landed_sha   text NOT NULL DEFAULT '',
    detail       text NOT NULL DEFAULT '',
    sent_back    boolean NOT NULL DEFAULT false,
    requested_at timestamptz NOT NULL DEFAULT now(),
    started_at   timestamptz,
    finished_at  timestamptz,
    CHECK ((status IN ('waiting', 'landing')) = (finished_at IS NULL)),
    CHECK (status <> 'landed' OR landed_sha <> '')
);

-- A run has at most one open request; a repository's waiting requests are served oldest first.
CREATE UNIQUE INDEX repo_land_requests_one_open ON repo_land_requests (run_id) WHERE status IN ('waiting', 'landing');
CREATE INDEX repo_land_requests_queue ON repo_land_requests (account_id, repo, id) WHERE status = 'waiting';
CREATE INDEX repo_land_requests_run ON repo_land_requests (run_id, id DESC);
CREATE UNIQUE INDEX repo_land_requests_command ON repo_land_requests (command_id) WHERE command_id IS NOT NULL;

COMMENT ON TABLE repo_land_requests IS 'V2 runs'' asks to land a commit: each waits for its repository''s land lease, then the run''s host rebases, rechecks, runs the public checks on the rebased range and pushes';
COMMENT ON COLUMN repo_land_requests.repo IS 'the land lease''s key: the run''s repository (github.com/<owner>/<repo>, lower case; local/<hash>/<name> for a file repository)';
COMMENT ON COLUMN repo_land_requests.sha IS 'the run''s commit to land (its checkout''s HEAD when it asked)';
COMMENT ON COLUMN repo_land_requests.attested IS 'a commit of the run whose required checks passed: a rebased tree equal to its tree is not checked again ('''' none)';
COMMENT ON COLUMN repo_land_requests.status IS 'waiting (for the lease), landing (holds it), landed, conflict, checks_failed, public_failed (sent back to Build unless asked too often), failed (could not land: run land again) or canceled (the run left its land step)';
COMMENT ON COLUMN repo_land_requests.attempts IS 'fetch, rebase and push tries: a push rejected because the base branch moved tries again';
COMMENT ON COLUMN repo_land_requests.landed_sha IS 'the commit pushed to the base branch';
COMMENT ON COLUMN repo_land_requests.detail IS 'why it did not land: the conflicted files and hunks, the failing checks'' output, or the error';
COMMENT ON COLUMN repo_land_requests.sent_back IS 'whether the land service sent the run back to its build step for it';

ALTER TABLE repo_land_requests ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON repo_land_requests FOR SELECT
    USING (account_id = (SELECT current_account_id()));
