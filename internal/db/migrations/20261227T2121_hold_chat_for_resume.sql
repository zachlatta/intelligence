-- Chat commands retain the caller's delivery options, attachment references,
-- expiry and command id while the run waits for a place in the host queue.
CREATE TABLE workflow_run_held_commands (
    command_id uuid PRIMARY KEY REFERENCES commands(id) ON DELETE CASCADE,
    run_id uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE
);
CREATE INDEX workflow_run_held_commands_run ON workflow_run_held_commands(run_id);
COMMENT ON TABLE workflow_run_held_commands IS 'Transcript messages withheld from the host until the run resumes. Commands still expire at commands.expires_at.';

ALTER TABLE workflow_run_held_commands ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_run_held_commands FOR SELECT
    USING (run_id IN (SELECT id FROM workflow_runs WHERE account_id = (SELECT current_account_id())));

COMMENT ON COLUMN workflow_runs.paused_at IS
    'Since when the running workflow declared a pause, NULL otherwise. An ordinary run gives its place back only while its host freshly reports it idle.';
