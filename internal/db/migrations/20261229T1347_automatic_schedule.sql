-- The schedule link and its firing history disappear on deletion. Keep how the run
-- started so a queued or replacement orchestrator gets the same cache lifetime.
ALTER TABLE workflow_runs ADD COLUMN automatic_schedule boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN workflow_runs.automatic_schedule IS
    'A schedule slot started this run. False for Run now, other starts and unknown origins. Survives schedule deletion.';

-- Only backfill a run whose firing can still be identified unambiguously.
UPDATE workflow_runs r SET automatic_schedule = true
FROM workflow_schedule_firings f
WHERE f.run_id = r.id AND f.schedule_id = r.schedule_id AND f.account_id = r.account_id
  AND f.kind = 'scheduled' AND f.outcome = 'started'
  AND NOT EXISTS (SELECT 1 FROM workflow_schedule_firings other WHERE other.run_id = r.id AND other.id <> f.id);
