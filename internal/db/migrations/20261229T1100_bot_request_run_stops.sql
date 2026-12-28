-- Use the same recorded token as the ended-run digest. Each stopped run
-- in a grouped wake stands on its own, so a failed sibling still counts.
CREATE INDEX bot_run_outcomes_message ON bot_run_outcomes(message_id) WHERE message_id IS NOT NULL;

CREATE VIEW bot_request_run_stops WITH (security_invoker = true) AS
SELECT m.account_id, m.asked_message_id, t.id AS turn_id, o.run_id, t.finished_at,
       CASE WHEN r.status='canceled' AND k.bot_id=r.owner_bot_id AND k.bot_id=t.bot_id
              AND t.status='succeeded' AND t.outcome='no_change' AND NOT t.replied
            THEN nullif(btrim(t.summary),'') END AS quiet_reason
FROM bot_run_outcomes o
JOIN bot_messages m ON m.id=o.message_id
JOIN bot_turns t ON t.id=m.turn_id AND t.bot_id=o.bot_id
JOIN workflow_runs r ON r.id=o.run_id AND r.account_id=m.account_id
LEFT JOIN LATERAL (
    SELECT e.agent_token_id, e.caller->>'kind' AS caller
    FROM workflow_run_events e WHERE e.run_id=r.id AND e.kind='cancel'
    ORDER BY e.id DESC LIMIT 1
) c ON r.status='canceled'
LEFT JOIN agent_approval_tokens k ON k.id=c.agent_token_id AND k.account_id=m.account_id
WHERE m.asked_message_id IS NOT NULL AND r.status IN ('failed','canceled')
  AND c.caller IS DISTINCT FROM 'browser';
