-- Chat commands retain the caller's delivery options, attachment references,
-- delivery budget and command id while the run waits for a place in the host queue.
CREATE TABLE workflow_run_held_commands (
    command_id uuid PRIMARY KEY REFERENCES commands(id) ON DELETE CASCADE,
    run_id uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE
);
CREATE INDEX workflow_run_held_commands_run ON workflow_run_held_commands(run_id);
COMMENT ON TABLE workflow_run_held_commands IS 'Messages to a run''s agents withheld from the host until the run resumes. While held, commands.expires_at minus created_at is the delivery budget: the deadline is set at release.';

ALTER TABLE workflow_run_held_commands ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_run_held_commands FOR SELECT
    USING (run_id IN (SELECT id FROM workflow_runs WHERE account_id = (SELECT current_account_id())));

COMMENT ON COLUMN workflow_runs.paused_at IS
    'Since when the running workflow declared a pause, NULL otherwise. An ordinary run gives its place back only while its host freshly reports it idle.';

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
COMMENT ON FUNCTION fail_held_chats() IS 'Fails the messages held for a queued run (workflow_run_held_commands) when it ends or changes hosts';

CREATE TRIGGER workflow_runs_fail_held_chats
    AFTER UPDATE OF host, status, finished_at ON workflow_runs
    FOR EACH ROW WHEN (OLD.resume_queued_at IS NOT NULL AND
        (NEW.host IS DISTINCT FROM OLD.host OR NEW.finished_at IS NOT NULL
         OR NEW.status IN ('succeeded','failed','canceled')))
    EXECUTE FUNCTION fail_held_chats();
