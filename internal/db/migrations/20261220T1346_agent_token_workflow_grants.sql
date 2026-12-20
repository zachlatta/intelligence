-- Agent approval tokens over a selection of workflows, and two new actions, both off unless the
-- human grants them: launch (start runs of the token's selected workflows, optionally only in
-- approved repositories) and create (make a new workflow definition, which starts nothing). Every
-- existing token and request keeps exactly the scope and actions it had: the new columns are
-- empty and no row's actions change.

ALTER TABLE agent_approval_tokens
    DROP CONSTRAINT agent_approval_tokens_requested_scope_check,
    DROP CONSTRAINT agent_approval_tokens_scope_check,
    DROP CONSTRAINT agent_approval_tokens_requested_actions_check,
    DROP CONSTRAINT agent_approval_tokens_actions_check;

ALTER TABLE agent_approval_tokens
    ADD CONSTRAINT agent_approval_tokens_requested_scope_check
        CHECK (requested_scope IN ('all', 'repo', 'workflow', 'workflows', 'run')),
    ADD CONSTRAINT agent_approval_tokens_scope_check
        CHECK (scope IN ('all', 'repo', 'workflow', 'workflows', 'run')),
    ADD CONSTRAINT agent_approval_tokens_requested_actions_check
        CHECK (cardinality(requested_actions) > 0
            AND requested_actions <@ ARRAY['approve', 'deny', 'input', 'launch', 'create']::text[]),
    ADD CONSTRAINT agent_approval_tokens_actions_check
        CHECK (actions IS NULL OR (cardinality(actions) > 0
            AND actions <@ ARRAY['approve', 'deny', 'input', 'launch', 'create']::text[])),
    ADD COLUMN requested_workflow_ids uuid[] NOT NULL DEFAULT '{}',
    ADD COLUMN workflow_ids           uuid[] NOT NULL DEFAULT '{}',
    ADD COLUMN requested_launch_repos text[] NOT NULL DEFAULT '{}',
    ADD COLUMN launch_repos           text[] NOT NULL DEFAULT '{}',
    ADD CONSTRAINT agent_approval_tokens_workflows_scope
        CHECK ((requested_scope = 'workflows') = (cardinality(requested_workflow_ids) > 0)),
    ADD CONSTRAINT agent_approval_tokens_granted_workflows_scope
        CHECK (scope IS NULL OR (scope = 'workflows') = (cardinality(workflow_ids) > 0)),
    ADD CONSTRAINT agent_approval_tokens_launch_repos_need_launch
        CHECK (cardinality(launch_repos) = 0 OR 'launch' = ANY (actions));

COMMENT ON COLUMN agent_approval_tokens.requested_scope IS 'Scope the agent asked for: all (every run of the account), repo, workflow, workflows (the selection in requested_workflow_ids) or run';
COMMENT ON COLUMN agent_approval_tokens.requested_actions IS 'Actions the agent asked for: approve (sign-off), deny (refuse an ask or sign-off), input (reply to an ask or send more input), launch (start runs of the selected workflows) or create (make a new workflow definition)';
COMMENT ON COLUMN agent_approval_tokens.requested_workflow_ids IS 'For a workflows scope: the workflows the agent asked for (see agent_approval_token_workflows for names)';
COMMENT ON COLUMN agent_approval_tokens.workflow_ids IS 'For a workflows scope: the workflows the human granted, a subset or change of what was asked; the runs they cover and, with launch, what the token may start';
COMMENT ON COLUMN agent_approval_tokens.requested_launch_repos IS 'Repositories the agent asked to launch into (empty: none named); canonical as a repo scope keeps them';
COMMENT ON COLUMN agent_approval_tokens.launch_repos IS 'Repositories the human allowed launches into; empty with launch means the workflow''s own project choice';

-- Each use now records the workflow it touched, and launches and creations their idempotency key
-- and a hash of what was asked, so a retry returns the first result instead of a second run.
ALTER TABLE agent_approval_token_uses
    ADD COLUMN workflow_id      uuid REFERENCES workflows(id) ON DELETE SET NULL,
    ADD COLUMN idempotency_key  text NOT NULL DEFAULT '',
    ADD COLUMN request_hash     text NOT NULL DEFAULT '';

CREATE UNIQUE INDEX agent_approval_token_uses_idempotency
    ON agent_approval_token_uses (token_id, action, idempotency_key)
    WHERE allowed AND idempotency_key <> '';

COMMENT ON COLUMN agent_approval_token_uses.workflow_id IS 'Workflow the use touched: the run''s workflow, the workflow launched, or the workflow created';
COMMENT ON COLUMN agent_approval_token_uses.idempotency_key IS 'Idempotency-Key the agent sent with a launch or create; a retry with the same key returns the first result';
COMMENT ON COLUMN agent_approval_token_uses.request_hash IS 'SHA-256 of what a launch or create asked for, to refuse reusing a key for something else';

ALTER TABLE workflow_runs
    ADD COLUMN agent_token_id uuid REFERENCES agent_approval_tokens(id) ON DELETE SET NULL;
COMMENT ON COLUMN workflow_runs.agent_token_id IS 'Agent approval token an agent used to launch this run (agent_approval_token_uses has the agent); NULL otherwise';

ALTER TABLE workflows
    ADD COLUMN created_by_agent_token_id uuid REFERENCES agent_approval_tokens(id) ON DELETE SET NULL;
COMMENT ON COLUMN workflows.created_by_agent_token_id IS 'Agent approval token an agent used to create this workflow; NULL otherwise';

CREATE OR REPLACE VIEW agent_approval_token_status WITH (security_invoker = true) AS
SELECT t.id,
       t.account_id,
       t.status,
       t.requested_host,
       t.requested_agent_id,
       t.reason,
       t.requested_scope,
       t.requested_scope_value,
       t.requested_actions,
       t.requested_ttl_seconds,
       t.created_at,
       t.request_expires_at,
       t.scope,
       t.scope_value,
       t.actions,
       t.ttl_seconds,
       t.decided_at,
       t.decided_by,
       t.decision_note,
       t.expires_at,
       t.claimed_at,
       t.token_prefix,
       t.revoked_at,
       t.revoked_by,
       t.revoke_reason,
       t.last_used_at,
       t.use_count,
       CASE
           WHEN t.status = 'denied' THEN 'denied'
           WHEN t.status = 'pending' AND t.request_expires_at <= now() THEN 'request_expired'
           WHEN t.status = 'pending' THEN 'pending'
           WHEN t.revoked_at IS NOT NULL THEN 'revoked'
           WHEN t.expires_at <= now() THEN 'expired'
           WHEN t.claimed_at IS NULL THEN 'approved'
           ELSE 'active'
       END AS effective_status,
       (t.status = 'approved' AND t.revoked_at IS NULL AND t.claimed_at IS NOT NULL AND t.expires_at > now()) AS active,
       t.decided_via,
       t.requested_workflow_ids,
       t.workflow_ids,
       t.requested_launch_repos,
       t.launch_repos
FROM agent_approval_tokens t;

COMMENT ON VIEW agent_approval_token_status IS 'agent_approval_tokens without hashes, with effective_status (pending, request_expired, denied, approved = waiting for the agent to claim it, active, expired, revoked) and active';

-- One row per workflow a token names: asked for, granted or both, with the workflow's name and
-- whether it is deleted, so the owner (and SQL) see exactly which workflows a token covers and,
-- with launch, could start. A workflow scope's one workflow is listed too.
CREATE VIEW agent_approval_token_workflows WITH (security_invoker = true) AS
SELECT t.id AS token_id,
       t.account_id,
       x.workflow_id,
       coalesce(w.name, '') AS workflow_name,
       (w.deleted_at IS NOT NULL OR w.id IS NULL) AS workflow_deleted,
       x.requested,
       x.granted,
       (x.granted AND 'launch' = ANY (coalesce(t.actions, '{}'))) AS launchable,
       coalesce(v.definition -> 'project', '{}'::jsonb) AS project,
       coalesce(v.definition ->> 'host', '') AS workflow_host,
       coalesce(v.definition ->> 'runtime', '') AS workflow_runtime
FROM agent_approval_tokens t
CROSS JOIN LATERAL (
    SELECT u.workflow_id,
           bool_or(u.requested) AS requested,
           bool_or(u.granted) AS granted
    FROM (
        SELECT r AS workflow_id, true AS requested, false AS granted FROM unnest(t.requested_workflow_ids) r
        UNION ALL
        SELECT g, false, true FROM unnest(t.workflow_ids) g
        UNION ALL
        SELECT t.requested_scope_value::uuid, true, false
        WHERE t.requested_scope = 'workflow' AND t.requested_scope_value ~ '^[0-9a-f-]{36}$'
        UNION ALL
        SELECT t.scope_value::uuid, false, true
        WHERE t.scope = 'workflow' AND t.scope_value ~ '^[0-9a-f-]{36}$'
    ) u
    GROUP BY u.workflow_id
) x
LEFT JOIN workflows w ON w.id = x.workflow_id AND w.account_id = t.account_id
LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version;

COMMENT ON VIEW agent_approval_token_workflows IS 'Each workflow an agent approval token names: requested by the agent, granted by the human, its name and whether deleted, launchable (granted to a token that carries launch), and the project setup of its current version (project, workflow_host, workflow_runtime): the repositories a launch of it could work in';
