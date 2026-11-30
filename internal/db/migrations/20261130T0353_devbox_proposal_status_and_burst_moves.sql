-- Read-only status view for burst devbox proposals and 'burst' host-move kind for queue re-homing.

ALTER TABLE workflow_run_host_moves
    DROP CONSTRAINT IF EXISTS workflow_run_host_moves_kind_check;

ALTER TABLE workflow_run_host_moves
    ADD CONSTRAINT workflow_run_host_moves_kind_check
    CHECK (kind IN ('move', 'auto', 'replace', 'burst'));

COMMENT ON TABLE workflow_run_host_moves IS
    'Host changes of queued workflow runs: move (by hand or Grimm), auto (placed by the queue for host "auto"), replace (re-placed after waiting too long on a named host) and burst (re-homed onto a ready ephemeral burst host)';

CREATE OR REPLACE VIEW devbox_proposal_status WITH (security_invoker = true) AS
SELECT p.id,
       p.account_id,
       p.session_id,
       p.status,
       CASE
           WHEN p.status = 'pending' AND p.expires_at <= now() THEN 'expired'
           ELSE p.status
       END AS effective_status,
       p.provider,
       p.spec_json,
       p.hourly_usd,
       p.est_hours,
       p.est_total_usd,
       p.idle_timeout_min,
       p.hard_lifetime_min,
       p.spend_cap_usd,
       p.trigger_reason,
       p.queued_run_ids,
       p.created_at,
       p.expires_at,
       p.decided_at,
       p.decided_by,
       p.devbox_id,
       coalesce(d.host_name, '') AS devbox_host_name,
       coalesce(d.state, '') AS devbox_state,
       coalesce(d.last_error, '') AS devbox_error
FROM devbox_proposals p
LEFT JOIN devbox_instances d ON d.id = p.devbox_id;

COMMENT ON VIEW devbox_proposal_status IS
    'Burst devbox proposals with live expiry (effective_status) and linked devbox instance state, account-isolated via security_invoker RLS';
