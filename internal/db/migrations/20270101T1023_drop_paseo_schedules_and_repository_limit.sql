-- Two things that the release before this one stopped using. schedules and schedule_runs were a copy of the schedules that a
-- host's own Paseo daemon has: what is still asked of those is hosts.engine_schedules. The limit on a repository's open runs
-- was never on: repository_limit_holds only says which runs it would have held.
-- deploy: overlap (the release before this one took out all that read or wrote these tables, the view and the functions)
-- schema-growth: tables -3, columns -49, views -1, functions -8

-- A table that refers to others locks those too when it goes, until the end. The busiest first, so that the
-- rest is not held while this waits for it.
LOCK TABLE workflow_runs, hosts, accounts, schedules, schedule_runs, repository_limit_holds IN ACCESS EXCLUSIVE MODE;

-- Should the limit have held a run after all, this stops and drops nothing.
DO $$
DECLARE
    held bigint;
BEGIN
    SELECT count(*) INTO held FROM repository_limit_holds WHERE enforced;
    IF held > 0 THEN
        RAISE EXCEPTION 'the limit on a repository''s open runs was on: it held % run(s), and this would lose which. Nothing was dropped', held;
    END IF;
END
$$;

DROP VIEW schedule_status;
DROP TABLE schedule_runs, schedules;

-- The index workflow_run_events_landings was made for the limit too. It stays: other queries use it all the time.
DROP FUNCTION repository_open_runs_at(timestamptz), workflow_run_may_be_held(workflow_runs), workflow_run_waits_for_run(workflow_runs),
    workflow_run_unbegun(workflow_runs), workflow_run_carries(text, text, text), workflow_land_step(jsonb), repository_name(text, text, text),
    git_remote_name(text);
DROP TABLE repository_limit_holds;
