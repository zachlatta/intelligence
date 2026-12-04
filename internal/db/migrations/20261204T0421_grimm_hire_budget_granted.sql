-- Grimm worker trees: the hire budget a worker was given, so the roster and the Team panel can show
-- a manager worker's budget as used and left (hire_budget is what is left; it only goes down).

ALTER TABLE grimm_workers
    ADD COLUMN hire_budget_granted integer NOT NULL DEFAULT 0 CHECK (hire_budget_granted >= 0);

COMMENT ON COLUMN grimm_workers.hire_budget_granted IS 'Hire budget the worker was given when hired (ctl hire --budget); hire_budget is what is left of it';

-- Existing workers: what is left, plus what their subtree took (1 for each hire below them, plus
-- what each of those has left), as each hire charges 1 plus the budget it hands down.
UPDATE grimm_workers w SET hire_budget_granted = w.hire_budget + coalesce((
    WITH RECURSIVE sub(name, lvl) AS (
        SELECT c.name, 1 FROM grimm_workers c WHERE c.session_id = w.session_id AND c.parent = w.name
        UNION ALL
        SELECT c.name, sub.lvl + 1 FROM grimm_workers c JOIN sub ON c.parent = sub.name
        WHERE c.session_id = w.session_id AND sub.lvl < 16
    )
    SELECT count(*) + sum(d.hire_budget) FROM sub JOIN grimm_workers d ON d.session_id = w.session_id AND d.name = sub.name
), 0);

-- w.* was expanded when the view was made, so it is recreated to carry hire_budget_granted, as in
-- 20261204T0018_grimm_codex_service_tier.sql.
DROP VIEW grimm_worker_status;
CREATE VIEW grimm_worker_status WITH (security_invoker = true) AS
SELECT w.*, coalesce(a.status, '') AS agent_status, coalesce(a.requires_attention, false) AS requires_attention,
       coalesce(a.attention_reason, '') AS attention_reason, last.item AS activity, last.at AS activity_at
FROM grimm_workers w
LEFT JOIN agents a ON a.host = w.host AND a.id = w.agent_id AND w.agent_id <> ''
LEFT JOIN LATERAL (
    SELECT e.item, e.at FROM transcript_entries e
    WHERE w.agent_id <> '' AND e.host = w.host AND e.agent_id = w.agent_id AND e.kind IN ('tool_call', 'assistant_message', 'reasoning')
    ORDER BY e.seq_start DESC LIMIT 1
) last ON true;
