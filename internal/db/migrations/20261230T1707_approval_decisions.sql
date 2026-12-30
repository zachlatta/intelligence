-- Count one owner decision per request, including each member of a batch.
-- Keep the original events as the only writes. The caller on a sign-off
-- approval also owns a reply, which isn't a second decision.
CREATE VIEW approval_decisions WITH (security_invoker = true) AS
SELECT account_id, decided_at, kind, decision,
       CASE via WHEN 'mcp_card' THEN 'mcp_card' WHEN 'bots_chat' THEN 'bots_chat' ELSE 'web' END AS surface
FROM (
    SELECT e.account_id, e.at AS decided_at, p.operation AS kind,
           e.kind AS decision, e.caller->>'via' AS via
      FROM workflow_proposal_events e
      JOIN workflow_proposals p ON p.account_id=e.account_id AND p.id=e.proposal_id
     WHERE e.caller->>'kind'='browser' AND NOT e.on_behalf_of AND e.kind IN ('approved','rejected','undone')
    UNION ALL
    SELECT e.account_id, e.at, 'signoff', e.kind, e.caller->>'via'
      FROM workflow_run_events e
      JOIN workflow_runs r ON r.id=e.run_id AND r.account_id=e.account_id
      JOIN workflow_versions v ON v.workflow_id=r.workflow_id AND v.version=r.version
     WHERE e.caller->>'kind'='browser' AND (
        e.kind='signoff_approved' OR (
          -- The ask determines whether a reply is a sign-off. A question
          -- asked ahead can be answered while the run is on a sign-off step.
          e.kind='reply' AND (SELECT a.to_step IS NULL AND v.definition->'steps'->a.step->>'kind'='signoff'
            FROM workflow_run_events a WHERE a.run_id=e.run_id AND a.kind='ask' AND a.id<e.id
            ORDER BY a.id DESC LIMIT 1)
          AND (SELECT n.kind FROM workflow_run_events n WHERE n.run_id=e.run_id AND n.id>e.id
               ORDER BY n.id LIMIT 1) IS DISTINCT FROM 'signoff_approved'
        ))
    UNION ALL
    SELECT account_id, created_at,
           CASE
             WHEN action IN ('workflow_schedule.approve_model','workflow_schedule.keep_model') THEN 'schedule_model'
             WHEN action IN ('workflow_schedule.approve_host','workflow_schedule.keep_host') THEN 'schedule_host'
             WHEN object_type='workflow_schedule' THEN 'schedule'
             WHEN object_type='secret_approval' THEN 'run_access'
             WHEN object_type='workflow_standing_input' THEN 'standing_input'
             WHEN object_type='devbox_proposal' THEN 'devbox'
             ELSE 'agent_token'
           END, split_part(action,'.',2), summary->>'via'
      FROM audit_events
     WHERE result='done' AND actor_kind='browser' AND (
           action IN ('agent_token.approve','agent_token.deny','agent_token.revoke',
                      'workflow_schedule.approve','workflow_schedule.approve_model','workflow_schedule.keep_model',
                      'workflow_schedule.approve_host','workflow_schedule.keep_host',
                      'devbox_proposal.approve','devbox_proposal.deny',
                      'standing_input.approve','secret_approval.approved','secret_approval.denied')
           OR action='workflow_schedule.resume' AND summary->>'granted_approval'='true'
           -- A proposed deletion is already counted by its proposal event.
           OR action='workflow_schedule.delete' AND summary->>'proposal_id' IS NULL
              AND (summary->>'waiting'='true' OR summary->>'via' IN ('bots_chat','mcp_card'))
           OR action='standing_input.withdraw' AND summary->>'waiting'='true'
     )
) decisions;

COMMENT ON VIEW approval_decisions IS 'Owner decisions by request kind (proposal operation for proposals), action and surface (web, mcp_card or bots_chat). Excludes automatic actions and refusals.';

CREATE VIEW pending_review_requests WITH (security_invoker = true) AS
SELECT account_id, 'devbox' AS kind, id, 'Dev box rental' AS title, provider AS source, created_at AS asked_at, '/hosts#devboxes' AS link
  FROM devbox_proposals WHERE status='pending' AND expires_at>now()
UNION ALL
SELECT account_id, 'standing_input', id, 'Standing input', created_by, created_at, '/workflows#standing-inputs'
  FROM workflow_standing_input_status WHERE effective_status='pending'
UNION ALL
SELECT account_id, 'run_access', id, 'Run access', coalesce(request_source,'run'), requested_at, '/workflow-runs/' || run_id
  FROM secret_approval_status WHERE actionable;

COMMENT ON VIEW pending_review_requests IS 'Rentals, standing inputs and access requests waiting on the owner. Call the read-only MCP tool show_ followed by kind with the request id.';
