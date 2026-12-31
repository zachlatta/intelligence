-- Merge agent for conflicts, failed checks, and batches of three or more waiting branches
-- (docs/workflows.md, Merging pushed branches).
-- deploy: overlap (only grows the builtin check constraint and adds nullable/defaulted columns)

ALTER TABLE workflows
    DROP CONSTRAINT workflows_builtin_check,
    ADD CONSTRAINT workflows_builtin_check CHECK (builtin IN ('', 'repository_setup', 'merge_agent'));

ALTER TABLE merge_branches
    ADD COLUMN agent_run_id uuid REFERENCES workflow_runs(id) ON DELETE SET NULL,
    ADD COLUMN agent_tries integer NOT NULL DEFAULT 0 CHECK (agent_tries >= 0),
    ADD COLUMN agent_reason text NOT NULL DEFAULT '';

CREATE INDEX merge_branches_agent_run ON merge_branches (agent_run_id) WHERE agent_run_id IS NOT NULL;

COMMENT ON COLUMN merge_branches.agent_run_id IS 'The merge-agent V2 workflow run woken to resolve a conflict, fix a failed check, or combine a batch of waiting branches';
COMMENT ON COLUMN merge_branches.agent_tries IS 'How many times a merge agent has been woken for this branch; past the limit it is marked stuck';
COMMENT ON COLUMN merge_branches.agent_reason IS 'Why a merge agent was woken: conflict, checks_failed, or batch';
