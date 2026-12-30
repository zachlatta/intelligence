-- How far each request of the owner's is (docs/bots.md, Steps of a request): the runs started for it, by
-- whichever bot, as its parts, and the one line in the chat that tells of a part that went live or stopped.
-- deploy: overlap (the only column changed is the one this file adds, which the old version never names)

-- A request that was open before this tells of no step from before it. NULL: all since it was asked.
ALTER TABLE bot_requests ADD COLUMN steps_from timestamptz DEFAULT now();
ALTER TABLE bot_requests ALTER COLUMN steps_from DROP DEFAULT;
COMMENT ON COLUMN bot_requests.steps_from IS 'Steps of its parts from before this are not told (the request was open before they were); NULL: all since it was asked are';

CREATE TABLE bot_request_steps (
    asked_message_id bigint NOT NULL REFERENCES bot_messages(id) ON DELETE CASCADE,
    run_id           uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    kind             text NOT NULL CHECK (kind IN ('live', 'failed', 'canceled')),
    at               timestamptz NOT NULL,
    account_id       bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    told_by          text NOT NULL CHECK (told_by IN ('line', 'bot')),
    message_id       bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    told_at          timestamptz NOT NULL,
    push             text NOT NULL DEFAULT 'none' CHECK (push IN ('none', 'due', 'sent', 'dropped')),
    push_at          timestamptz,
    PRIMARY KEY (asked_message_id, run_id, kind, at)
);
CREATE INDEX bot_request_steps_message ON bot_request_steps (message_id) WHERE message_id IS NOT NULL;
CREATE INDEX bot_request_steps_run ON bot_request_steps (run_id);
CREATE INDEX bot_request_steps_account ON bot_request_steps (account_id);
CREATE INDEX bot_request_steps_push ON bot_request_steps (asked_message_id) WHERE push = 'due';
COMMENT ON TABLE bot_request_steps IS 'Each step of a request''s parts that was told, once: a run that went live (its landing verified), failed, or was canceled with no replacement. message_id is the line in the owner''s chat that says it (bot_messages, role system); a line can say several';
COMMENT ON COLUMN bot_request_steps.at IS 'When the part went live, failed or was canceled: a run that is resumed and fails again has a step for each';
COMMENT ON COLUMN bot_request_steps.told_by IS 'line, or bot: the request had this part alone, and its bot told the owner of the end itself';
COMMENT ON COLUMN bot_request_steps.push IS 'For a part that failed: due until nobody works on it again, then sent; dropped when it was taken up again, the request closed or the bot''s notify policy lets no notice through. none for every other step';
ALTER TABLE bot_request_steps ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_request_steps FOR SELECT USING (account_id = (SELECT current_account_id()));

-- A bot starts failed work again with an ordinary launch, which names no run. The server records here which failed
-- run a new one takes up (recordRestarts in internal/bot), soon after the launch: a run's title changes as it goes.
CREATE TABLE bot_run_restarts (
    run_id           uuid PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    restarted_run_id uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    failed_at        timestamptz NOT NULL,
    account_id       bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    launched_at      timestamptz NOT NULL,
    evidence         text NOT NULL CHECK (evidence IN ('title', 'input')),
    recorded_at      timestamptz NOT NULL,
    UNIQUE (restarted_run_id, failed_at),
    CHECK (run_id <> restarted_run_id)
);
CREATE INDEX bot_run_restarts_account ON bot_run_restarts (account_id);
COMMENT ON TABLE bot_run_restarts IS 'New runs that do a failed run''s work again, launched after its bot was told of the failure and with no link of their own (workflow_run_handoffs has those). One new run takes up one failure';
COMMENT ON COLUMN bot_run_restarts.failed_at IS 'The failure it takes up (the failed run''s finished_at then): a run that is resumed can fail again';
COMMENT ON COLUMN bot_run_restarts.evidence IS 'What shows that it is the same work, beside the workflow and the repository: title (the same summary) or input (nearly the same, one of the two having no summary yet)';
ALTER TABLE bot_run_restarts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_run_restarts FOR SELECT USING (account_id = (SELECT current_account_id()));

-- What came of telling a bot that a run ended: from each turn that was told, its retries, those it handed on to or
-- that answered it, the later rounds of its goal, and the runs that any of them launched or proposed since; and from
-- each of these runs that failed or was canceled the same. since is from when a turn knew, so that what it launched
-- before is left out. It ends somewhere, however busy the bots are: what follows a run that succeeded is other work, and
-- so is what bots wrote to each other over six hours after the end that was told.
CREATE FUNCTION public.bot_run_wake_tree(ended_run uuid)
RETURNS TABLE (kind text, id uuid, since timestamptz)
LANGUAGE sql STABLE STRICT SECURITY INVOKER AS $$
WITH RECURSIVE tree AS (
    SELECT 'run' AS kind, r.id, r.finished_at AS since, r.finished_at AS stopped FROM workflow_runs r WHERE r.id=ended_run AND r.finished_at IS NOT NULL
    UNION
    SELECT n.kind, n.id, n.since, CASE WHEN n.kind='turn' THEN x.stopped
        ELSE (SELECT r.finished_at FROM workflow_runs r WHERE r.id=n.id AND r.status IN ('failed','canceled')) END
    FROM tree x CROSS JOIN LATERAL (
        SELECT 'turn' AS kind, m.turn_id AS id, o.told_at AS since FROM bot_run_outcomes o JOIN bot_messages m ON m.id=o.message_id
        WHERE x.kind='run' AND o.run_id=x.id AND o.told_at>=x.since AND m.turn_id IS NOT NULL
        UNION ALL
        SELECT 'turn', m.turn_id, w.told_at FROM bot_run_wakes w JOIN bot_messages m ON m.id=w.message_id
        WHERE x.kind='run' AND w.run_id=x.id AND w.kind='ended' AND w.told_at>=x.since AND m.turn_id IS NOT NULL
        UNION ALL
        SELECT 'run', h.next_run_id, greatest(x.since, h.handed_at) FROM workflow_run_handoffs h
        WHERE x.kind='run' AND h.run_id=x.id AND h.status IN ('failed','canceled') AND h.next_run_id IS NOT NULL
        UNION ALL
        -- A retry takes the message along and leaves what the earlier try launched.
        SELECT 'turn', t.id, x.since FROM bot_turns t WHERE x.kind='turn' AND t.retry_of_turn_id=x.id
        UNION ALL
        SELECT 'turn', t.retry_of_turn_id, x.since FROM bot_turns t WHERE x.kind='turn' AND t.id=x.id AND t.retry_of_turn_id IS NOT NULL
        UNION ALL
        SELECT 'turn', m.turn_id, m.created_at FROM bot_messages m
        WHERE x.kind='turn' AND m.from_turn_id=x.id AND m.created_at>=x.since AND m.created_at<x.stopped+interval '6 hours' AND m.turn_id IS NOT NULL
        UNION ALL
        SELECT 'turn', t.id, t.created_at FROM bot_turns g JOIN bot_turns t ON t.goal_id=g.goal_id
        WHERE x.kind='turn' AND g.id=x.id AND t.created_at>=x.since
        UNION ALL
        SELECT 'run', u.run_id, u.at FROM agent_approval_token_uses u
        WHERE x.kind='turn' AND u.bot_turn_id=x.id AND u.allowed AND u.action='launch' AND u.at>=x.since AND u.run_id IS NOT NULL
        UNION ALL
        SELECT CASE WHEN p.started_run_id IS NULL THEN 'proposal' ELSE 'run' END, coalesce(p.started_run_id,p.id), p.created_at
        FROM bot_turns t JOIN workflow_proposals p ON p.account_id=t.account_id AND p.created_at>=x.since AND p.created_at<=coalesce(t.finished_at,'infinity')
            AND (p.filed_by_bot_id=t.bot_id OR p.owner_bot_id=t.bot_id) AND (p.started_run_id IS NOT NULL OR p.status='pending' AND p.expires_at>now())
        CROSS JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
            CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k
        WHERE x.kind='turn' AND t.id=x.id AND k.turn_id=t.id
    ) n WHERE x.stopped IS NOT NULL
)
SELECT t.kind, t.id, min(t.since) FROM tree t GROUP BY t.kind, t.id;
$$;

-- The parts of the requests: the runs that turns at work for each launched, through any chain of hand-overs
-- (bot_request_turn_links), each followed to the run that has its work now. A failed or canceled run is followed
-- through its recorded handoff (workflow_run_handoffs) and one that steered to where it went, so a
-- replacement takes its place and two that ended up in one run are one part. A failed one with no handoff is followed
-- to the run that was started afresh for its work (bot_run_restarts).
--
-- live is a verified landing, on the evidence that lets a run finish (requireLiveCheck in internal/workflow): a live
-- check with a result, or the deploy verified, since its last landing. A run that finished with code landed
-- and a check still to do is open. done is one that finished with nothing to deploy, or from before runs had to say.
CREATE FUNCTION public.bot_request_parts_for(request_ids bigint[])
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
    WHERE q.run_id=r.id AND q.kind='land' AND (q.status='landed' AND q.pushed IS DISTINCT FROM false OR q.status='equivalent')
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

CREATE VIEW bot_request_parts WITH (security_invoker = true) AS
SELECT * FROM public.bot_request_parts_for(ARRAY(SELECT asked_message_id FROM bot_requests WHERE state='open'));
COMMENT ON VIEW bot_request_parts IS 'The parts of each open request of the owner''s: the run that has each now (run_id, runs being all it went through), its state (open, live, done with nothing to deploy, failed or canceled) and since when. title is the run''s summary, empty for one without: its title can be its private input';
