-- A start retry whose host is not connected (offline, or its Paseo daemon disconnected) when its
-- RetryWaitLimit runs out, for a run that has started no agent, waits in its place in the queue for
-- the host to reconnect instead of failing the run. This is when that retry was first due: the run
-- fails if the host has not reconnected ReconnectWaitLimit after it. NULL when not waiting.
ALTER TABLE workflow_runs ADD COLUMN reconnect_wait_due_at timestamptz;
COMMENT ON COLUMN workflow_runs.reconnect_wait_due_at IS 'When a start retry waiting for its host to reconnect was first due; the run fails if the host has not reconnected ReconnectWaitLimit (60 minutes) after it. NULL when not waiting';
