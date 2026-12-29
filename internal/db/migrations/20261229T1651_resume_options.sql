-- The prompt stays plain text so later messages can still append to it.
ALTER TABLE workflow_runs ADD COLUMN resume_options jsonb;
COMMENT ON COLUMN workflow_runs.resume_options IS
    'send_message options for this queued wake, including unparkAgents, behavior and afterCommand. NULL for default delivery.';

-- A wake belongs to one queue entry and one orchestrator. Also clear it
-- when an older server dequeues, cancels or moves the run.
CREATE FUNCTION clear_resume_options() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.resume_options := NULL;
    RETURN NEW;
END;
$$;

CREATE TRIGGER workflow_runs_clear_resume_options
    BEFORE UPDATE OF status, resume_queued_at, host, orchestrator_id, finished_at ON workflow_runs
    FOR EACH ROW WHEN (OLD.resume_options IS NOT NULL AND
        (NEW.status <> 'queued' OR NEW.finished_at IS NOT NULL OR
         (NEW.resume_queued_at, NEW.host, NEW.orchestrator_id) IS DISTINCT FROM
         (OLD.resume_queued_at, OLD.host, OLD.orchestrator_id)))
    EXECUTE FUNCTION clear_resume_options();
