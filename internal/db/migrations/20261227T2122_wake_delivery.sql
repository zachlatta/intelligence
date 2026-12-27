-- A report taken before a send finished cannot show the resulting turn.
CREATE INDEX commands_recent_sends ON commands(host, finished_at)
    WHERE kind IN ('send_message', 'continue_email') AND finished_at IS NOT NULL;

COMMENT ON TABLE workflow_run_held_commands IS
    'Transcript messages withheld until the run resumes. While held, expires_at minus created_at is the delivery budget. The deadline is set at release.';

-- Terminal transitions include cancellation, failed dequeue and evacuation
-- to another host. A chat targets an agent on the old host, so it cannot
-- follow the run. Publish its failure in the same transaction.
CREATE FUNCTION fail_held_chats() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    message text;
BEGIN
    message := CASE WHEN NEW.host IS DISTINCT FROM OLD.host THEN 'Run moved to another host'
                    WHEN NEW.status = 'canceled' THEN 'Run canceled'
                    ELSE 'Run ended' END || ' before the queued message could be sent';
    PERFORM pg_notify('fleet', 'command:' || command_id)
      FROM workflow_run_held_commands WHERE run_id = OLD.id;
    WITH held AS (
        DELETE FROM workflow_run_held_commands WHERE run_id = OLD.id RETURNING command_id
    )
    UPDATE commands SET status = 'failed', error = message, finished_at = now()
      FROM held WHERE commands.id = held.command_id AND commands.status = 'queued';
    RETURN NEW;
END;
$$;

CREATE TRIGGER workflow_runs_fail_held_chats
    AFTER UPDATE OF host, status, finished_at ON workflow_runs
    FOR EACH ROW WHEN (OLD.resume_queued_at IS NOT NULL AND
        (NEW.host IS DISTINCT FROM OLD.host OR NEW.finished_at IS NOT NULL
         OR NEW.status IN ('succeeded','failed','canceled')))
    EXECUTE FUNCTION fail_held_chats();
