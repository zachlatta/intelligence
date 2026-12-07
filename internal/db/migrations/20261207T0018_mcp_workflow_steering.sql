-- MCP clients can steer runs (workflow_input) and prefill reviews (workflow_prefill) without a
-- Grimm session. Their run input is attributed to the MCP token; their prefills have no session.

ALTER TABLE workflow_run_events
    ADD COLUMN mcp_token_id uuid;

COMMENT ON COLUMN workflow_run_events.mcp_token_id IS 'MCP token (mcp_tokens.id) that sent this input with the workflow_input tool; kept after the token is revoked';

CREATE INDEX workflow_run_events_mcp_input
    ON workflow_run_events (run_id, at)
    WHERE mcp_token_id IS NOT NULL AND kind = 'input';

ALTER TABLE grimm_workflow_prefills
    ALTER COLUMN session_id DROP NOT NULL;

ALTER TABLE grimm_workflow_prefills
    ADD CONSTRAINT grimm_workflow_prefills_attribution_check
        CHECK (session_id IS NOT NULL OR created_by <> '');

COMMENT ON COLUMN grimm_workflow_prefills.session_id IS 'Grimm session whose manager made the prefill; NULL for an account prefill from an MCP client (created_by names it, as mcp:<token id>)';

CREATE INDEX grimm_workflow_prefills_account_target
    ON grimm_workflow_prefills (account_id, target_kind, status, created_at DESC)
    WHERE session_id IS NULL;

CREATE VIEW workflow_prefills WITH (security_invoker = true) AS
SELECT pf.id,
       pf.account_id,
       pf.target_kind,
       pf.proposal_id,
       coalesce(pf.run_id, p.started_run_id) AS run_id,
       pf.ask_event_id,
       pf.summary,
       pf.input,
       pf.repo,
       pf.host,
       pf.reply_text,
       pf.recommendation,
       pf.note,
       pf.created_by,
       pf.session_id,
       CASE WHEN pf.session_id IS NOT NULL THEN 'grimm'
            WHEN pf.created_by LIKE 'mcp:%' THEN 'mcp'
            ELSE 'account' END AS source,
       pf.status,
       pf.created_at,
       pf.updated_at,
       pf.status = 'pending' AND CASE pf.target_kind
           WHEN 'proposal' THEN coalesce(ps.effective_status = 'pending', false)
           ELSE coalesce(r.status IN ('waiting', 'parked_signoff')
               AND pf.ask_event_id = coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), 0::bigint), false)
       END AS active
FROM grimm_workflow_prefills pf
LEFT JOIN workflow_proposals p ON p.id = pf.proposal_id
LEFT JOIN workflow_proposal_status ps ON ps.id = pf.proposal_id
LEFT JOIN workflow_runs r ON r.id = coalesce(pf.run_id, p.started_run_id);

COMMENT ON VIEW workflow_prefills IS 'Suggested edits to pending workflow proposals and drafted replies to waiting asks, from Grimm (source grimm) or an MCP client (source mcp). active: still pending and its proposal or ask still waits on the human. A prefill never approves, edits or answers anything by itself.';
