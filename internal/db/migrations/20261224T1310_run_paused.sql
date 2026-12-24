-- Whether a run says that it is paused (intelligence workflow status --paused). Until now a run that
-- had stopped to make room looked like one at work: only the words of current_activity said so.
-- The server ends a pause when the run reports, moves or is told to go on (Engine.goesOn); whatever
-- else moves it changes its status or step, and the trigger ends the pause then, also when an older
-- server version makes the change.
-- Zero-downtime: one nullable column with no default, which the version before this one never reads.
ALTER TABLE workflow_runs ADD COLUMN paused_at timestamptz;
COMMENT ON COLUMN workflow_runs.paused_at IS
    'Since when the run says it is paused (intelligence workflow status --paused), NULL when it is not. It is still running, holds its place and says why in current_activity. Ends by itself when the run reports again without --paused, makes any move, is told to go on, or changes status or step';

CREATE FUNCTION workflow_run_end_pause() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.paused_at := NULL;
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION workflow_run_end_pause() IS 'Clears workflow_runs.paused_at when a paused run changes status or step';

CREATE TRIGGER workflow_runs_end_pause
    BEFORE UPDATE OF status, step ON workflow_runs
    FOR EACH ROW
    WHEN (OLD.paused_at IS NOT NULL AND (NEW.status, NEW.step) IS DISTINCT FROM (OLD.status, OLD.step))
    EXECUTE FUNCTION workflow_run_end_pause();
