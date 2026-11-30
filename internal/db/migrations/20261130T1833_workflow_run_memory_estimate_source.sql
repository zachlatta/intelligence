-- Where a run's memory estimate came from, for its queue reason: this host's history of the
-- workflow in the repository, another host's history of the same repository (matched by its
-- directory name, as paths differ between hosts), the workflow's other repositories, the
-- repository's other workflows, or the 4 GiB default. '' for runs estimated before this column.
ALTER TABLE workflow_runs ADD COLUMN estimated_memory_source text NOT NULL DEFAULT '';
COMMENT ON COLUMN workflow_runs.estimated_memory_source IS 'Where estimated_memory_bytes came from, in words (e.g. "from host-a history"); empty before it was recorded';
