-- A follow-up run (from an email naming a model, or from the run page's model picker) can
-- override the workflow version's orchestrator provider, model and thinking level. Empty means
-- the run uses its workflow version's orchestrator settings as defined.

ALTER TABLE workflow_runs
    ADD COLUMN orchestrator_provider text NOT NULL DEFAULT '',
    ADD COLUMN orchestrator_model text NOT NULL DEFAULT '',
    ADD COLUMN orchestrator_thinking text NOT NULL DEFAULT '';

COMMENT ON COLUMN workflow_runs.orchestrator_provider IS 'Orchestrator provider override for this run (for example from an email follow-up or run page model picker); empty uses the workflow version''s orchestrator provider';
COMMENT ON COLUMN workflow_runs.orchestrator_model IS 'Orchestrator model override for this run; empty uses the workflow version''s orchestrator model';
COMMENT ON COLUMN workflow_runs.orchestrator_thinking IS 'Orchestrator thinking level override for this run; empty uses the default for the overridden model or the workflow version''s setting';
