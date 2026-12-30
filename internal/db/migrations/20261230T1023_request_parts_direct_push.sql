-- A V1 run that pushed by itself gets a row of its landing now, and one that never reported its push gets it when it
-- finishes, with that time. bot_request_parts_for took that for the time of the push, so a live check that had passed
-- before it no longer counted, and the part stayed open in the owner's progress line. Such a push counts by its report alone.
-- deploy: overlap (the function keeps its name, arguments and columns, and the old version reads it the same way)
CREATE OR REPLACE FUNCTION public.bot_request_parts_for(request_ids bigint[])
RETURNS TABLE (asked_message_id bigint, run_id uuid, state text, at timestamptz, title text, runs uuid[], goal_ids uuid[])
LANGUAGE sql STABLE STRICT SECURITY INVOKER AS $$
WITH RECURSIVE q AS MATERIALIZED (
    SELECT asked_message_id AS id, account_id, asked_at, state='open' AS open
    FROM bot_requests WHERE asked_message_id = ANY(request_ids)
), turns AS MATERIALIZED (
    SELECT q.id AS asked, q.account_id, q.asked_at, q.open, l.work_from,
           t.id, t.agent_id, t.goal_id, coalesce(t.asked_message_id=q.id, false) AS own
    FROM q CROSS JOIN LATERAL public.bot_request_turn_links(q.id,NULL) l JOIN bot_turns t ON t.id=l.turn_id
), candidates AS MATERIALIZED (
    -- As in bot_request_facts_for: a cheap superset, which asking_bot then resolves.
    SELECT p.* FROM workflow_proposals p
    WHERE p.created_at >= (SELECT min(asked_at) FROM q) AND p.started_run_id IS NOT NULL
      AND (p.filed_by_agent_id IN (SELECT agent_id FROM turns WHERE agent_id<>'')
        OR p.proposed_by IN (SELECT agent_id FROM turns WHERE agent_id<>'')
        OR substring(lower(p.proposed_by) FROM '^\s*bot[/:].*?([0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12})')::uuid IN (SELECT id FROM turns)
        OR p.id IN (SELECT o.request_id FROM turns t JOIN bot_owner_posts o ON o.turn_id=t.id WHERE o.request_id IS NOT NULL))
), launches AS MATERIALIZED (
    SELECT t.*, u.run_id, u.at FROM turns t JOIN agent_approval_token_uses u ON u.bot_turn_id=t.id
    WHERE u.allowed AND u.action='launch' AND t.work_from<=u.at
    UNION ALL
    SELECT t.*, u.run_id, u.at FROM turns t JOIN agent_approval_token_uses u ON u.agent_id=t.agent_id AND u.account_id=t.account_id
    WHERE u.bot_turn_id IS NULL AND t.agent_id<>'' AND u.allowed AND u.action='launch' AND t.work_from<=u.at
      AND t.id = (SELECT a.id FROM bot_turns a WHERE a.account_id=u.account_id AND a.agent_id<>'' AND a.agent_id=u.agent_id AND a.created_at<=u.at
                  ORDER BY a.created_at DESC,a.id LIMIT 1)
    UNION ALL
    SELECT t.*, p.started_run_id, p.created_at FROM candidates p CROSS JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
        CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k
    JOIN turns t ON t.id=k.turn_id AND t.work_from<=p.created_at
), owned AS MATERIALIZED (
    -- One turn can carry several requests. The run is a part of one of them: the one its end is told for.
    SELECT DISTINCT ON (l.run_id) l.asked, l.run_id, l.goal_id
    FROM launches l
    WHERE NOT EXISTS (
        SELECT 1 FROM public.bot_request_turn_links(NULL,l.id) o JOIN bot_requests x ON x.asked_message_id=o.asked_message_id
        JOIN bot_turns t ON t.id=l.id
        WHERE o.work_from<=l.at AND o.asked_message_id<>l.asked
          AND ROW(x.state='open', coalesce(t.asked_message_id=o.asked_message_id,false), o.asked_at, o.asked_message_id)
            > ROW(l.open, l.own, l.asked_at, l.asked))
    ORDER BY l.run_id, l.open DESC, l.own DESC, l.asked_at DESC, l.asked DESC
), walk AS (
    SELECT o.asked, o.run_id AS root, o.goal_id, r.id, r.status, ARRAY[r.id] AS path
    FROM owned o JOIN workflow_runs r ON r.id=o.run_id
    UNION ALL
    SELECT w.asked, w.root, w.goal_id, n.id, n.status, w.path||n.id
    FROM walk w CROSS JOIN LATERAL (
        SELECT r.id, r.status FROM (
            SELECT h.next_run_id AS id, h.handed_at AS at FROM workflow_run_handoffs h
            WHERE w.status IN ('failed','canceled') AND h.run_id=w.id AND h.next_run_id IS NOT NULL
            UNION ALL
            SELECT s.run_id, s.launched_at FROM workflow_runs f JOIN bot_run_restarts s ON s.restarted_run_id=f.id AND s.failed_at=f.finished_at
            WHERE w.status='failed' AND f.id=w.id
            UNION ALL
            SELECT s.steered_to, s.at FROM workflow_run_answer_resolutions s
            WHERE w.status='succeeded' AND s.run_id=w.id AND s.kind='steered'
              AND NOT EXISTS (SELECT 1 FROM workflow_run_live_checks c WHERE c.run_id=w.id)
        ) link JOIN workflow_runs r ON r.id=link.id
        ORDER BY link.at DESC, r.id LIMIT 1
    ) n
    WHERE n.id<>ALL(w.path) AND cardinality(w.path)<64
), ends AS (
    SELECT DISTINCT ON (asked, root) * FROM walk ORDER BY asked, root, cardinality(path) DESC
), parts AS (
    SELECT e.asked, e.id, array_agg(DISTINCT v.id) AS runs,
           coalesce(array_agg(DISTINCT e.goal_id) FILTER (WHERE e.goal_id IS NOT NULL), '{}') AS goals
    FROM ends e CROSS JOIN LATERAL unnest(e.path) v(id) GROUP BY e.asked, e.id
)
SELECT p.asked, p.id, s.state,
       CASE s.state WHEN 'live' THEN live.at WHEN 'open' THEN NULL ELSE r.finished_at END,
       btrim(r.task_summary), p.runs, p.goals
FROM parts p JOIN workflow_runs r ON r.id=p.id
LEFT JOIN LATERAL (
    SELECT q.id, q.finished_at FROM repo_land_requests q
    WHERE q.run_id=r.id AND q.kind='land' AND (q.status='landed' AND q.pushed IS DISTINCT FROM false AND (q.handover IS NOT NULL OR r.runtime='container') OR q.status='equivalent')
    ORDER BY q.finished_at DESC NULLS LAST, q.id DESC LIMIT 1
) last ON true
CROSS JOIN LATERAL (
    SELECT greatest((SELECT max(e.at) FROM workflow_run_events e WHERE e.run_id=r.id AND e.kind='landed'), last.finished_at,
        (SELECT a.landed_at FROM workflow_run_landing_answers a WHERE a.run_id=r.id)) AS at
) landed
CROSS JOIN LATERAL (
    SELECT least(
        (SELECT min(c.closed_at) FROM workflow_run_live_checks c WHERE c.run_id=r.id AND c.closed_at IS NOT NULL
            AND (landed.at IS NULL OR c.created_at>=landed.at)),
        (SELECT min(v.finished_at) FROM repo_deploy_verifications v WHERE v.run_id=r.id AND v.land_request_id=last.id
            AND v.status='verified' AND last.finished_at=landed.at)) AS at
) live
CROSS JOIN LATERAL (
    SELECT CASE
        WHEN r.status='failed' THEN 'failed'
        WHEN live.at IS NOT NULL THEN 'live'
        WHEN r.status='canceled' THEN 'canceled'
        WHEN r.status='succeeded' AND NOT (r.finish_rule AND landed.at IS NOT NULL)
            AND NOT EXISTS (SELECT 1 FROM workflow_run_live_checks c WHERE c.run_id=r.id) THEN 'done'
        ELSE 'open' END AS state
) s;
$$;
