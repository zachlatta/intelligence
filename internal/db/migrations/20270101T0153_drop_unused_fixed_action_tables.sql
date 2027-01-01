-- One kind of fixed action is left, the CI retry (docs/workflows.md#fixed-actions). The tables that said which bot
-- may use the other three go: nobody was ever let use one.
-- deploy: overlap (the release before this one took out all that read or wrote these tables and the column, and writes no kind but ci_retry)
-- schema-growth: tables -4, columns -36

-- A table that refers to others locks those too when it goes, until the end. The busiest first, so that the
-- rest is not held while this waits for it.
LOCK TABLE workflow_runs, workflow_fixed_actions, bots, accounts IN ACCESS EXCLUSIVE MODE;

-- Should one have been used after all, this stops and drops nothing.
DO $$
DECLARE
    used text;
BEGIN
    SELECT string_agg(n || ' in ' || place, ', ') INTO used FROM (
        SELECT 'skill_maintainers' AS place, count(*) AS n FROM skill_maintainers
        UNION ALL SELECT 'startable_workflows', count(*) FROM startable_workflows
        UNION ALL SELECT 'production_apps', count(*) FROM production_apps
        UNION ALL SELECT 'production_clearances', count(*) FROM production_clearances
        UNION ALL SELECT 'workflow_fixed_actions of a kind other than ci_retry', count(*) FROM workflow_fixed_actions WHERE kind <> 'ci_retry'
    ) places WHERE n > 0;
    IF used IS NOT NULL THEN
        RAISE EXCEPTION 'the unused kinds of fixed action have rows, which this would lose: %. Nothing was dropped', used;
    END IF;
END
$$;

DROP TABLE skill_maintainers, startable_workflows, production_apps, production_clearances;

ALTER TABLE workflow_fixed_actions
    DROP COLUMN live_at,
    DROP CONSTRAINT workflow_fixed_actions_kind_check,
    ADD CONSTRAINT workflow_fixed_actions_kind_check CHECK (kind IN ('ci_retry'));

COMMENT ON COLUMN workflow_fixed_actions.dedupe_key IS 'What it acts on: the failed job of one attempt';
COMMENT ON COLUMN workflow_fixed_actions.outcome IS 'succeeded; failed; refused (nothing sent); unknown (something may have been sent, and it is not sent again). unchanged was of a kind that is gone';
COMMENT ON COLUMN workflow_fixed_actions.receipt IS 'What the provider said: request id, HTTP status, the resulting attempt and the jobs that ran in it. Never a credential';
