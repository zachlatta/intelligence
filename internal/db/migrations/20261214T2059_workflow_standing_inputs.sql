-- Account-level standing inputs: instructions with an expiry and optional scope (workflow and/or
-- repository) that apply automatically to every matching run created while they are active.
-- Agent proposals start unapproved (approved = false) until approved in a signed-in browser;
-- expired or withdrawn entries stop applying and are never deleted.

CREATE TABLE workflow_standing_inputs (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id      bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    text            text NOT NULL CHECK (btrim(text) <> ''),
    workflow_id     uuid REFERENCES workflows(id) ON DELETE CASCADE,
    repo            text NOT NULL DEFAULT '',
    scope           jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(scope) = 'object'),
    created_at      timestamptz NOT NULL DEFAULT now(),
    expires_at      timestamptz NOT NULL CHECK (expires_at > created_at),
    created_by      text NOT NULL DEFAULT '',
    approved        boolean NOT NULL DEFAULT false,
    approved_at     timestamptz,
    approved_by     text NOT NULL DEFAULT '',
    withdrawn_at    timestamptz,
    withdrawn_by    text NOT NULL DEFAULT '',
    withdraw_reason text NOT NULL DEFAULT ''
);

CREATE INDEX workflow_standing_inputs_account_active
    ON workflow_standing_inputs (account_id, expires_at)
    WHERE approved AND withdrawn_at IS NULL;

CREATE INDEX workflow_standing_inputs_account_created
    ON workflow_standing_inputs (account_id, created_at DESC, id DESC);

COMMENT ON TABLE workflow_standing_inputs IS 'Account-level standing instructions with an expiry and optional workflow/repository scope; active ones are recorded as the first input event of each matching new run. Nothing is deleted when expired or withdrawn.';
COMMENT ON COLUMN workflow_standing_inputs.text IS 'Standing instruction text (Markdown) recorded as an input event on each matching new run';
COMMENT ON COLUMN workflow_standing_inputs.workflow_id IS 'Optional workflow UUID scope; NULL applies to all workflows of the account';
COMMENT ON COLUMN workflow_standing_inputs.repo IS 'Optional repository directory, basename or URL scope; empty applies to all repositories';
COMMENT ON COLUMN workflow_standing_inputs.scope IS 'JSON scope object ({} for account-wide, or optional workflow_id and/or repo keys)';
COMMENT ON COLUMN workflow_standing_inputs.expires_at IS 'Timestamp after which this standing input stops applying to new runs';
COMMENT ON COLUMN workflow_standing_inputs.created_by IS 'Who created or proposed this standing input (account:<username>, host:<name>, host:<name>:<agent>, or mcp:<token id>)';
COMMENT ON COLUMN workflow_standing_inputs.approved IS 'Whether the account owner approved this standing input in the browser; unapproved entries never apply';
COMMENT ON COLUMN workflow_standing_inputs.withdrawn_at IS 'When the standing input was withdrawn; NULL while not withdrawn';

ALTER TABLE workflow_standing_inputs ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_standing_inputs FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE VIEW workflow_standing_input_status WITH (security_invoker = true) AS
SELECT si.id,
       si.account_id,
       si.text,
       si.workflow_id,
       coalesce(w.name, '') AS workflow_name,
       si.repo,
       si.scope,
       si.created_at,
       si.expires_at,
       si.created_by,
       si.approved,
       si.approved_at,
       si.approved_by,
       si.withdrawn_at,
       si.withdrawn_by,
       si.withdraw_reason,
       CASE
           WHEN si.withdrawn_at IS NOT NULL THEN 'withdrawn'
           WHEN si.expires_at <= now() THEN 'expired'
           WHEN si.approved THEN 'active'
           ELSE 'pending'
       END AS effective_status,
       (si.approved AND si.withdrawn_at IS NULL AND si.expires_at > now()) AS active
FROM workflow_standing_inputs si
LEFT JOIN workflows w ON w.id = si.workflow_id;

COMMENT ON VIEW workflow_standing_input_status IS 'workflow_standing_inputs with workflow_name, computed effective_status (active, pending, expired, withdrawn), and active boolean';

ALTER TABLE workflow_run_events
    ADD COLUMN standing_input_id uuid REFERENCES workflow_standing_inputs(id) ON DELETE SET NULL;

COMMENT ON COLUMN workflow_run_events.standing_input_id IS 'Standing input (workflow_standing_inputs.id) that produced this input event at run creation; NULL otherwise';

CREATE INDEX workflow_run_events_standing_input
    ON workflow_run_events (run_id, standing_input_id)
    WHERE standing_input_id IS NOT NULL;
