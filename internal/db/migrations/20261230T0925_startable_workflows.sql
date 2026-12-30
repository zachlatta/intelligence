-- Starting a GitHub workflow as a fixed action (docs/workflows.md#fixed-actions), and the list of which bot may start which.
-- Zero-downtime: a new table and a wider check.
-- deploy: overlap (the check is replaced in the same statement by a wider one, which takes all that the old version writes)
ALTER TABLE workflow_fixed_actions
    DROP CONSTRAINT workflow_fixed_actions_kind_check,
    ADD CONSTRAINT workflow_fixed_actions_kind_check CHECK (kind IN ('ci_retry', 'skill_edit', 'production_retry', 'workflow_start'));

CREATE TABLE startable_workflows (
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    repo       text NOT NULL CHECK (repo = lower(repo) AND repo ~ '^[a-z0-9][a-z0-9-]*/[a-z0-9._-]+$'),
    file       text NOT NULL CHECK (file ~ '^[A-Za-z0-9_][A-Za-z0-9._-]*[.]ya?ml$'),
    bot_id     uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    inputs     text[] NOT NULL DEFAULT '{}',
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (account_id, repo, file, bot_id)
);
CREATE INDEX startable_workflows_bot ON startable_workflows (bot_id);
COMMENT ON TABLE startable_workflows IS 'Which bots may start which GitHub workflows with a fixed action. Only the owner, or an agent token the owner let edit bots, adds one; a workflow with none is started by no bot';
COMMENT ON COLUMN startable_workflows.repo IS 'The GitHub repository, as owner/name in lower case';
COMMENT ON COLUMN startable_workflows.file IS 'The workflow''s file in .github/workflows';
COMMENT ON COLUMN startable_workflows.inputs IS 'The inputs the bot may give it, by name. Empty: none';
ALTER TABLE startable_workflows ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON startable_workflows FOR SELECT USING (account_id = (SELECT current_account_id()));
