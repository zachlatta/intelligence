-- A V2 run may end the schedule that started it, when the schedule's owner allows it (README,
-- Workflow schedules, Ending from a run). The end is an action of its own: the schedule becomes
-- ended and keeps its firings, its runs and who asked for what.

-- The owner's permission, part of the schedule as they approve it. Off for every existing schedule:
-- nobody approved it for them.
ALTER TABLE workflow_schedules ADD COLUMN runs_may_end boolean NOT NULL DEFAULT false;

-- Which version of the schedule this is. The database counts it, whoever writes: any change of what
-- the schedule does, its approval, a pause and a resume make a new version. A firing, the next slot
-- and the end of the schedule do not. A firing keeps the version it started its run from, so a run
-- of an older version is told apart; a firing from before this column has none, and proves nothing.
ALTER TABLE workflow_schedules ADD COLUMN revision integer NOT NULL DEFAULT 1;
ALTER TABLE workflow_schedule_firings ADD COLUMN schedule_revision integer;

CREATE FUNCTION workflow_schedules_count_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.revision := OLD.revision;
    IF (NEW.account_id, NEW.workflow_id, NEW.name, NEW.input, NEW.host, NEW.repo, NEW.orchestrator_provider,
            NEW.orchestrator_model, NEW.orchestrator_thinking, NEW.cron, NEW.timezone, NEW.every_seconds, NEW.run_at,
            NEW.overlap, NEW.queue_priority, NEW.catch_up_seconds, NEW.max_runs, NEW.expires_at, NEW.source, NEW.runs_may_end,
            NEW.approved_at, NEW.approved_by, NEW.paused_at)
        IS DISTINCT FROM
        (OLD.account_id, OLD.workflow_id, OLD.name, OLD.input, OLD.host, OLD.repo, OLD.orchestrator_provider,
            OLD.orchestrator_model, OLD.orchestrator_thinking, OLD.cron, OLD.timezone, OLD.every_seconds, OLD.run_at,
            OLD.overlap, OLD.queue_priority, OLD.catch_up_seconds, OLD.max_runs, OLD.expires_at, OLD.source, OLD.runs_may_end,
            OLD.approved_at, OLD.approved_by, OLD.paused_at)
        OR (NEW.status IS DISTINCT FROM OLD.status AND NEW.status <> 'ended') THEN
        NEW.revision := OLD.revision + 1;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER workflow_schedules_count_revision BEFORE UPDATE ON workflow_schedules
    FOR EACH ROW EXECUTE FUNCTION workflow_schedules_count_revision();

-- Every request of a run to end its schedule, granted or refused. One row for each run, outcome and
-- code, so a run that asks again adds to attempts, not rows. Runs, schedules and credentials are
-- named by id without a foreign key, so the record outlives them.
CREATE TABLE workflow_schedule_end_requests (
    id bigserial PRIMARY KEY,
    account_id bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    run_id uuid NOT NULL,
    schedule_id uuid,
    requested_schedule_id uuid NOT NULL,
    firing_id bigint,
    slot timestamptz,
    schedule_revision integer,
    host text NOT NULL,
    container_id text NOT NULL,
    generation integer NOT NULL,
    run_credential_id uuid NOT NULL,
    outcome text NOT NULL CHECK (outcome IN ('ended', 'already_ended', 'refused')),
    code text NOT NULL CHECK (code <> ''),
    reason text NOT NULL DEFAULT '',
    why text NOT NULL DEFAULT '',
    attempts integer NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL,
    last_at timestamptz NOT NULL,
    UNIQUE (run_id, outcome, code)
);
CREATE INDEX workflow_schedule_end_requests_schedule ON workflow_schedule_end_requests (schedule_id, last_at DESC);
CREATE INDEX workflow_schedule_end_requests_account ON workflow_schedule_end_requests (account_id, last_at DESC);
ALTER TABLE workflow_schedule_end_requests ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_schedule_end_requests FOR SELECT USING (account_id = (SELECT current_account_id()));

-- The view, with runs_may_end last.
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
    s.runs_may_end
FROM workflow_schedules s
JOIN workflows w ON w.id = s.workflow_id
LEFT JOIN LATERAL (SELECT f.outcome, f.slot, f.reason FROM workflow_schedule_firings f
    WHERE f.schedule_id = s.id ORDER BY f.created_at DESC, f.id DESC LIMIT 1) lf ON true
LEFT JOIN LATERAL (SELECT r.id, r.status FROM workflow_runs r
    WHERE r.schedule_id = s.id ORDER BY r.created_at DESC LIMIT 1) lr ON true;

COMMENT ON COLUMN workflow_schedules.runs_may_end IS 'The owner allows a V2 run this schedule started to end it (intelligence schedule end). Set in a browser, or by a host key and then approved in a browser with the rest of the schedule';
COMMENT ON COLUMN workflow_schedules.revision IS 'The schedule''s version, counted by a trigger: it grows with every edit, approval, pause and resume, not with a firing or an end';
COMMENT ON COLUMN workflow_schedule_firings.schedule_revision IS 'workflow_schedules.revision when this slot fired; NULL for firings from before versions were kept, whose runs may not end the schedule';
COMMENT ON TABLE workflow_schedule_end_requests IS 'Each V2 run''s requests to end the schedule that started it: outcome ended, already_ended (nothing to do) or refused, with a code and reason; attempts counts repeats';
COMMENT ON COLUMN workflow_schedule_end_requests.schedule_id IS 'The schedule that started the run; NULL when none did';
COMMENT ON COLUMN workflow_schedule_end_requests.requested_schedule_id IS 'The schedule the run named, the last time it asked';
COMMENT ON COLUMN workflow_schedule_end_requests.schedule_revision IS 'The schedule''s version when the request was decided';
COMMENT ON COLUMN workflow_schedule_end_requests.why IS 'The run''s own words for why, the first time it asked';
