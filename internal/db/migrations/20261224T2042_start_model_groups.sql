-- A workflow's orchestrator and project finder, and a schedule's runs, can take their model from a
-- model group. A definition names the group by its token (orchestrator.modelGroup,
-- project.modelGroup in workflow_versions.definition), as step instructions do. Each time such an
-- agent starts, the group is asked, and its answer is a workflow_model_suggestions row whose role
-- says which agent it was for. A run whose group has no eligible model waits in its host's queue
-- (V2: in its container), with an open workflow_model_waits row of the same role.

ALTER TABLE workflow_model_suggestions
    ADD COLUMN role text NOT NULL DEFAULT '' CHECK (role IN ('', 'orchestrator', 'project_finder'));
COMMENT ON COLUMN workflow_model_suggestions.role IS
    'The agent of the run that starts on this suggestion: orchestrator or project_finder; empty for a step''s workers and for a suggestion outside a run';

COMMENT ON COLUMN workflow_model_suggestions.requested_by IS
    'run, or for a suggestion outside a run: host:<name>, session, mcp:<token id>, bot:<bot id> (a bot turn''s start) or proposal:<proposal id> (the agent answering a question on it)';

ALTER TABLE workflow_model_waits
    ADD COLUMN role text NOT NULL DEFAULT '' CHECK (role IN ('', 'orchestrator', 'project_finder'));
COMMENT ON COLUMN workflow_model_waits.role IS
    'What waits for a model: orchestrator or project_finder (the run has not started that agent), or empty for a running orchestrator''s workers';

ALTER TABLE workflow_runs ADD COLUMN orchestrator_model_group text NOT NULL DEFAULT '';
COMMENT ON COLUMN workflow_runs.orchestrator_model_group IS
    'Model group (its token) this run''s orchestrator uses instead of its workflow version''s model, from its schedule; empty for none. Not set together with orchestrator_provider';

ALTER TABLE workflow_schedules
    ADD COLUMN orchestrator_model_group text NOT NULL DEFAULT '',
    ADD COLUMN pending_model jsonb,
    ADD CONSTRAINT workflow_schedules_one_model CHECK (orchestrator_model_group = '' OR orchestrator_provider = '');
COMMENT ON COLUMN workflow_schedules.orchestrator_model_group IS
    'Model group (its token) its runs'' orchestrators use instead of the workflow''s model; empty for none. Not set together with orchestrator_provider';
COMMENT ON COLUMN workflow_schedules.pending_model IS
    'A change of only the model that a host key asked for on an approved schedule: {provider, model, thinking, modelGroup, by, at}. The schedule keeps firing with its approved model until a browser approves it; NULL when none waits';

-- As 20261224T1551 made it, with the model group: another group is a new version of the schedule. A
-- change of model that only waits is not, until it is approved.
CREATE OR REPLACE FUNCTION workflow_schedules_count_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.revision := OLD.revision;
    IF (NEW.account_id, NEW.workflow_id, NEW.name, NEW.input, NEW.host, NEW.repo, NEW.orchestrator_provider,
            NEW.orchestrator_model, NEW.orchestrator_thinking, NEW.orchestrator_model_group, NEW.cron, NEW.timezone, NEW.every_seconds, NEW.run_at,
            NEW.overlap, NEW.queue_priority, NEW.catch_up_seconds, NEW.max_runs, NEW.expires_at, NEW.source, NEW.runs_may_end,
            NEW.approved_at, NEW.approved_by, NEW.paused_at)
        IS DISTINCT FROM
        (OLD.account_id, OLD.workflow_id, OLD.name, OLD.input, OLD.host, OLD.repo, OLD.orchestrator_provider,
            OLD.orchestrator_model, OLD.orchestrator_thinking, OLD.orchestrator_model_group, OLD.cron, OLD.timezone, OLD.every_seconds, OLD.run_at,
            OLD.overlap, OLD.queue_priority, OLD.catch_up_seconds, OLD.max_runs, OLD.expires_at, OLD.source, OLD.runs_may_end,
            OLD.approved_at, OLD.approved_by, OLD.paused_at)
        OR (NEW.status IS DISTINCT FROM OLD.status AND NEW.status <> 'ended') THEN
        NEW.revision := OLD.revision + 1;
    END IF;
    RETURN NEW;
END $$;

-- As 20261224T1551 made it, with the model its runs use and any change of it waiting for approval.
CREATE OR REPLACE VIEW workflow_schedule_status WITH (security_invoker = true) AS
SELECT s.id, s.account_id, s.name, s.status, s.workflow_id, w.name AS workflow_name,
    s.cron, s.timezone, s.every_seconds, s.run_at, s.host, s.repo, s.overlap,
    s.next_fire_at, s.last_fired_at, s.fired_count, s.max_runs, s.expires_at,
    s.approved_at, s.created_by, s.source, s.end_reason,
    lf.outcome AS last_outcome, lf.slot AS last_slot, lf.reason AS last_reason,
    lr.id AS last_run_id, lr.status AS last_run_status,
    (SELECT count(*) FROM workflow_runs r WHERE r.schedule_id = s.id
        AND r.status NOT IN ('succeeded', 'failed', 'canceled')) AS live_runs,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'started') AS started,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'skipped') AS skipped,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'missed') AS missed,
    (SELECT count(*) FROM workflow_schedule_firings f WHERE f.schedule_id = s.id AND f.outcome = 'refused') AS refused,
    s.queue_priority,
    s.runs_may_end,
    s.orchestrator_provider, s.orchestrator_model, s.orchestrator_thinking, s.orchestrator_model_group,
    s.pending_model, s.updated_at
FROM workflow_schedules s
JOIN workflows w ON w.id = s.workflow_id
LEFT JOIN LATERAL (SELECT f.outcome, f.slot, f.reason FROM workflow_schedule_firings f
    WHERE f.schedule_id = s.id ORDER BY f.created_at DESC, f.id DESC LIMIT 1) lf ON true
LEFT JOIN LATERAL (SELECT r.id, r.status FROM workflow_runs r
    WHERE r.schedule_id = s.id ORDER BY r.created_at DESC LIMIT 1) lr ON true;
