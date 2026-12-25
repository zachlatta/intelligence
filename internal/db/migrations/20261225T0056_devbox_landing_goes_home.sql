-- Landing and deploying run on a run's own computer (internal/workflow/devbox_return.go): a run on a
-- burst devbox goes home as it enters that step, marked 'landing'. Unlike 'returned', nothing was
-- missing, so it keeps only the run itself off boxes, while it lives, and not its retries. A
-- schedule's run becomes 'scheduled_landing' instead, which keeps its retries off them as before.
ALTER TABLE workflow_runs DROP CONSTRAINT workflow_runs_burst_barred_check;
ALTER TABLE workflow_runs ADD CONSTRAINT workflow_runs_burst_barred_check
    CHECK (burst_barred IN ('', 'scheduled', 'returned', 'landing', 'scheduled_landing'));

COMMENT ON COLUMN workflow_runs.burst_barred IS 'Why the system never puts this run on an ephemeral burst host, even when its work is listed as needing no login: scheduled (a schedule started it; kept when the schedule is deleted), returned (it missed a login on one and went back to its own host, which happens once), landing (it left one to land and deploy from its own host) or scheduled_landing (both the first and the last). Empty for other runs';

CREATE OR REPLACE FUNCTION devbox_allows(p_account bigint, p_workflow uuid, p_run uuid, p_directories text[]) RETURNS boolean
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
        AND NOT EXISTS (SELECT 1 FROM lineage WHERE schedule_id IS NOT NULL OR burst_barred NOT IN ('', 'landing'))
        AND NOT EXISTS (SELECT 1 FROM workflow_runs r WHERE r.id = p_run AND r.burst_barred = 'landing'
            AND r.status NOT IN ('succeeded', 'failed', 'canceled'))
        AND NOT EXISTS (SELECT 1 FROM origins o WHERE NOT EXISTS (
            SELECT 1 FROM devbox_allowed_work a
            WHERE a.account_id = p_account AND a.workflow_id = p_workflow AND a.repository = o.repository))
$$;

COMMENT ON FUNCTION devbox_allows(bigint, uuid, uuid, text[]) IS 'Whether the system may put a run on a burst devbox: its workflow is listed in devbox_allowed_work for the repository of every directory it works in, neither it nor a run it retries or continues was started by a schedule or came back from a box for a missing login, and it has not left a box to land';
