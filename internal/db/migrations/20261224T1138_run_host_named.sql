-- Whether a run's maker named its host. Until now a run nobody pinned looked the same as one whose
-- maker chose the workflow's own host, so both waited on a full host as if pinned to it.
-- Zero-downtime: one nullable column with no default. The server version before this one leaves it
-- NULL on the runs it makes, and those keep that version's rule (re-placed once, after a long wait).
ALTER TABLE workflow_runs ADD COLUMN IF NOT EXISTS host_named boolean;
COMMENT ON COLUMN workflow_runs.host_named IS
    'Whether a person or agent named the host this run waits on: true (it never leaves that host by itself), false (nobody did, so the queue moves it to a host with room as soon as its own has none), or NULL (unknown: made by a server version before this column, or taken off the burst host it was named for)';
COMMENT ON COLUMN workflow_runs.replaced_at IS
    'When the queue re-placed this run on another host after waiting too long, at most once; never a run on a host someone named (host_named)';
COMMENT ON COLUMN workflow_runs.repo IS
    'The directory the run works in on its host (a V2 run: its repository''s clone URL). A run moved to another host works in that host''s own folder for the same GitHub origin';
