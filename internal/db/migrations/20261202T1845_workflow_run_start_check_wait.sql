-- A dependent run's start-time validation can fail on a brief host state that fixes itself: the
-- host reports no repositories at all for a moment, or a read of its Git outline does not come back
-- in time. Such a run stays waiting_dependency and retries the check, failing only once the start
-- retry wait has run out. These say when the check first failed that way and when it is next
-- tried. Both NULL when not waiting; its error says why it waits.
ALTER TABLE workflow_runs ADD COLUMN start_check_wait_since timestamptz;
ALTER TABLE workflow_runs ADD COLUMN start_check_retry_at timestamptz;
COMMENT ON COLUMN workflow_runs.start_check_wait_since IS 'When a dependent run''s start-time validation first failed on a host state that fixes itself (no repositories reported, a Git outline read that did not come back); it fails if that has not cleared RetryWaitLimit later (ReconnectWaitLimit while the host is not connected). NULL when not waiting';
COMMENT ON COLUMN workflow_runs.start_check_retry_at IS 'When a dependent run waiting on such a host state next retries its start-time validation. NULL when not waiting';
-- While the host is ready (online, its Paseo daemon connected), the run has RetryWaitLimit from when
-- this wait first saw it ready, so a host that comes back after a long time away has the whole
-- RetryWaitLimit, as a start retry has once its host reconnects. Cleared whenever the host is seen
-- not ready; ReconnectWaitLimit from start_check_wait_since still bounds the wait while it is away.
ALTER TABLE workflow_runs ADD COLUMN start_check_ready_since timestamptz;
COMMENT ON COLUMN workflow_runs.start_check_ready_since IS 'When a dependent run waiting to retry its start-time validation first saw its host ready (online, Paseo daemon connected) since it was last away; it fails if the check still fails RetryWaitLimit after this. NULL while the host is away or when not waiting';
