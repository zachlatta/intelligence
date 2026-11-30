-- A run's host can be "auto": the queue places it on any connected, available host of the
-- account's that reports its repository and has room. A run waiting too long on a named host may
-- be re-placed once on another such host, and a queued run can be moved to another host in place
-- (same run, same approval), instead of proposing it again.
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS host_auto boolean NOT NULL DEFAULT false;
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS moved_at timestamptz;
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS host_moves integer NOT NULL DEFAULT 0;
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS replaced_at timestamptz;
COMMENT ON COLUMN workflow_runs.host_auto IS 'Placed by the queue: any connected, available host of the account''s with the repository and room (host "auto")';
COMMENT ON COLUMN workflow_runs.moved_at IS 'When the queued run last changed host (moved by hand or re-placed by the queue); its queue wait counts from here';
COMMENT ON COLUMN workflow_runs.host_moves IS 'How many times the queued run changed host';
COMMENT ON COLUMN workflow_runs.replaced_at IS 'When the queue re-placed this run on another host after waiting too long; a named-host run is re-placed at most once';

-- Every host change of a queued run: who or what moved it, from where, to where and why.
CREATE TABLE IF NOT EXISTS workflow_run_host_moves (
    id         bigserial PRIMARY KEY,
    run_id     uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
    at         timestamptz NOT NULL,
    from_host  text NOT NULL,
    to_host    text NOT NULL,
    kind       text NOT NULL CHECK (kind IN ('move', 'auto', 'replace')),
    reason     text NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS workflow_run_host_moves_run ON workflow_run_host_moves (run_id, at);
ALTER TABLE workflow_run_host_moves ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_run_host_moves FOR SELECT
    USING (account_id = current_account_id());
COMMENT ON TABLE workflow_run_host_moves IS 'Host changes of queued workflow runs: move (by hand or Grimm), auto (placed by the queue for host "auto") and replace (re-placed after waiting too long on a named host)';
