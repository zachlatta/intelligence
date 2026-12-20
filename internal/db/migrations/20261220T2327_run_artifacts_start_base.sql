-- The commit of the base branch a V2 run started from, carried with each checkpoint so a restored
-- run's sign-off review can still tell when the base branch was reset under it ('' when unknown:
-- a checkpoint from before this column, whose restored run holds its reviews for a human).
ALTER TABLE run_artifacts
    ADD COLUMN start_base text NOT NULL DEFAULT ''
        CHECK (start_base = '' OR start_base ~ '^[0-9a-f]{40}([0-9a-f]{24})?$');

COMMENT ON COLUMN run_artifacts.start_base IS 'the base branch''s commit the run started from, as the runner recorded it; '''' when unknown';
