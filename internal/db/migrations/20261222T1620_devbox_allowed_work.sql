-- Which work may run on a burst devbox. A box has no PDW login, vault agent or other login of the
-- account's, so the system puts a run there only when its workflow and repository are listed here as
-- working without them. devbox_allows is the one rule every placement path asks; scheduled runs, runs
-- whose repository is not chosen yet, and anything not listed stay on the account's own computers.
CREATE TABLE devbox_allowed_work (
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    workflow_id uuid NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    repository  text NOT NULL CHECK (repository = lower(repository) AND repository ~ '^[a-z0-9._-]+/[a-z0-9._-]+$'),
    created_at  timestamptz NOT NULL DEFAULT now(),
    created_by  text NOT NULL DEFAULT '',
    PRIMARY KEY (account_id, workflow_id, repository)
);

COMMENT ON TABLE devbox_allowed_work IS 'Work the system may put on a burst devbox: a workflow on a GitHub repository, known to need no PDW, vault or other login of the account''s. Anything not listed never goes to a box by itself (devbox_allows)';
COMMENT ON COLUMN devbox_allowed_work.repository IS 'The GitHub repository, owner/name in lower case, matched against the origin the account''s hosts report for a run''s directory';
COMMENT ON COLUMN devbox_allowed_work.created_by IS 'Who listed it';

ALTER TABLE devbox_allowed_work ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON devbox_allowed_work FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- The first work known to need no login: Intelligence's own repository, under Factory Task.
INSERT INTO devbox_allowed_work (account_id, workflow_id, repository, created_by)
SELECT account_id, id, 'zachlatta/intelligence', 'Intelligence' FROM workflows
WHERE name = 'Factory Task' AND deleted_at IS NULL;

ALTER TABLE workflow_runs
    ADD COLUMN burst_barred text NOT NULL DEFAULT '' CHECK (burst_barred IN ('', 'scheduled', 'returned')),
    ADD COLUMN burst_accepted_at timestamptz;
UPDATE workflow_runs SET burst_barred = 'scheduled' WHERE schedule_id IS NOT NULL;

COMMENT ON COLUMN workflow_runs.burst_barred IS 'Why the system never puts this run on an ephemeral burst host, even when its work is listed as needing no login: scheduled (a schedule started it; kept when the schedule is deleted) or returned (it missed a login on one and went back to its own host, which happens once). Empty for other runs';
COMMENT ON COLUMN workflow_runs.burst_accepted_at IS 'When a person put this run on its ephemeral burst host by name, having been warned that it has no PDW or vault login; NULL otherwise, and after the run leaves it';

-- 'owner/name' in lower case for a GitHub origin URL (HTTPS or SSH), else ''.
CREATE FUNCTION github_repository(origin text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT coalesce(regexp_replace(
        substring(lower(btrim(origin)) FROM '^(?:https?://(?:[^/@]*@)?|ssh://(?:[^/@]*@)?|git@)github\.com(?::[0-9]+/|[:/])/*([a-z0-9._-]+/[a-z0-9._-]+)/*$'),
        '\.git$', ''), '')
$$;

COMMENT ON FUNCTION github_repository(text) IS 'The GitHub repository (owner/name, lower case) an origin URL names, or an empty string';

-- Whether the system may put work on a burst devbox: p_workflow working in every one of
-- p_directories, for the run p_run (NULL for one not made yet, or the run a new one retries). Every
-- directory needs an origin some host of the account's reports, and all it reports must be listed.
CREATE FUNCTION devbox_allows(p_account bigint, p_workflow uuid, p_run uuid, p_directories text[]) RETURNS boolean
LANGUAGE sql STABLE AS $$
    WITH RECURSIVE lineage AS (
        SELECT r.id, r.schedule_id, r.burst_barred, r.retried_from_run_id, r.continued_run_id
        FROM workflow_runs r WHERE r.id = p_run
        UNION
        SELECT r.id, r.schedule_id, r.burst_barred, r.retried_from_run_id, r.continued_run_id
        FROM lineage l JOIN workflow_runs r ON r.id IN (l.retried_from_run_id, l.continued_run_id)
    ), origins AS (
        SELECT w.dir, github_repository(hr.origin_url) AS repository
        FROM unnest(p_directories) w(dir)
        LEFT JOIN host_repositories hr ON hr.directory = w.dir AND hr.origin_url <> ''
            AND hr.host IN (SELECT k.host FROM host_keys k WHERE k.account_id = p_account)
    )
    SELECT coalesce(cardinality(p_directories), 0) > 0
        AND NOT EXISTS (SELECT 1 FROM lineage WHERE schedule_id IS NOT NULL OR burst_barred <> '')
        AND NOT EXISTS (SELECT 1 FROM origins o WHERE NOT EXISTS (
            SELECT 1 FROM devbox_allowed_work a
            WHERE a.account_id = p_account AND a.workflow_id = p_workflow AND a.repository = o.repository))
$$;

COMMENT ON FUNCTION devbox_allows(bigint, uuid, uuid, text[]) IS 'Whether the system may put a run on a burst devbox: its workflow is listed in devbox_allowed_work for the repository of every directory it works in, and neither it nor a run it retries or continues was started by a schedule or came back from a box for a missing login';

ALTER TABLE workflow_run_host_moves DROP CONSTRAINT IF EXISTS workflow_run_host_moves_kind_check;
ALTER TABLE workflow_run_host_moves ADD CONSTRAINT workflow_run_host_moves_kind_check
    CHECK (kind IN ('move', 'auto', 'replace', 'burst', 'reschedule', 'home'));
COMMENT ON TABLE workflow_run_host_moves IS
    'Host changes of workflow runs: move (by hand), auto (placed by the queue for host "auto"), replace (re-placed after waiting), burst (queued run re-homed onto a ready burst host), home (queued run taken off a burst host it may not use, before it starts) and reschedule (started run taken off a burst host)';
