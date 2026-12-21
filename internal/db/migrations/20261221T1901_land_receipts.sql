-- Land receipts (README, V2 workflow runs, Land service). A land request now keeps what its land
-- proved, not only its outcome: whether this land pushed, the base branch and the range it pushed,
-- the files it changed, why it did not recheck, the checks it ran (their outcomes, not their output),
-- the landed commit's deploy configuration, and the host's receipt that binds the result to the
-- request, command, container generation, repository, branch, commit and attestation it ran for.
--
-- A land whose push may have happened, with nothing to prove it, ends uncertain: never landed, never
-- retried on its own. Older requests keep their columns as they were: nothing is backfilled, and
-- their new columns stay NULL.

ALTER TABLE repo_land_requests DROP CONSTRAINT IF EXISTS repo_land_requests_status_check;
ALTER TABLE repo_land_requests ADD CONSTRAINT repo_land_requests_status_check CHECK (status IN
    ('waiting', 'landing', 'landed', 'conflict', 'checks_failed', 'public_failed', 'failed', 'canceled', 'uncertain', 'equivalent'));

ALTER TABLE repo_land_requests
    ADD COLUMN pushed          boolean,
    ADD COLUMN branch          text,
    ADD COLUMN land_range      text CHECK (land_range IS NULL OR land_range = '' OR land_range ~ '^[0-9a-f]{40}([0-9a-f]{24})?\.\.[0-9a-f]{40}([0-9a-f]{24})?$'),
    ADD COLUMN files           integer CHECK (files IS NULL OR files >= 0),
    ADD COLUMN recheck_skipped text,
    ADD COLUMN checks          jsonb,
    ADD COLUMN deploy          jsonb,
    ADD COLUMN receipt         jsonb,
    ADD CONSTRAINT repo_land_requests_pushed_range CHECK (pushed IS NOT TRUE OR (status = 'landed' AND land_range = base_sha || '..' || landed_sha));

COMMENT ON COLUMN repo_land_requests.status IS 'waiting (for the lease), landing (holds it), landed, conflict, checks_failed, public_failed (sent back to Build unless asked too often), failed (nothing was pushed: run land again), equivalent (the base branch already has every change, from other commits: nothing was pushed; the run resets its checkout to the base branch), uncertain (the push may have happened and nothing proves it: check the base branch) or canceled (the run left its land step)';
COMMENT ON COLUMN repo_land_requests.pushed IS 'true: the remote reported this land''s own push of landed_sha; false: this land pushed nothing (a landed one: the base branch already had the commit); NULL: not known (uncertain, or a request from before receipts)';
COMMENT ON COLUMN repo_land_requests.branch IS 'the base branch the land ran on (NULL before receipts)';
COMMENT ON COLUMN repo_land_requests.land_range IS 'base_sha..landed_sha: what the land pushed and its public checks read ('''' none; NULL before receipts)';
COMMENT ON COLUMN repo_land_requests.files IS 'how many files the pushed range changed (NULL before receipts)';
COMMENT ON COLUMN repo_land_requests.recheck_skipped IS 'why the required checks did not run again on the rebased commit ('''' they did; NULL before receipts)';
COMMENT ON COLUMN repo_land_requests.checks IS 'the land''s rechecks and public checks: name, command, required, heavy and result, without their output';
COMMENT ON COLUMN repo_land_requests.deploy IS 'the landed commit''s own deploy configuration (gates.yaml), when this land pushed it';
COMMENT ON COLUMN repo_land_requests.receipt IS 'the host''s receipt: request, command, run, container generation, repository, branch, commit, attestation, and whether the answer was a replay';
