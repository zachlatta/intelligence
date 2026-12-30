-- A bot that has read an old message can say what became of it: that it
-- was answered, or asked for nothing. The kind and evidence of the end stay
-- where every other end keeps them. It can also open the request again with
-- a live bot as its carrier. The links alone would hand that one back at
-- once: to the bot first asked, or to the end that nobody could tell. So the
-- rule below takes the bot it was opened with for its carrier when no work is
-- going on, and counts no end from before it was opened. Any other request
-- keeps its rule and its result.
ALTER TABLE bot_requests
    ADD COLUMN settled_by_turn_id uuid,
    ADD COLUMN settled_at timestamptz,
    ADD COLUMN settled_why text,
    ADD COLUMN opened_carrier_bot_id uuid;
COMMENT ON COLUMN bot_requests.settled_by_turn_id IS 'Turn that settled a request whose end was unknown, of any bot of the account. NULL when nobody had to';
COMMENT ON COLUMN bot_requests.settled_at IS 'When that turn settled it. No notice, wake or alert follows for such a request';
COMMENT ON COLUMN bot_requests.settled_why IS 'Why, in the words of that turn';
COMMENT ON COLUMN bot_requests.opened_carrier_bot_id IS 'Bot that the turn in settled_by_turn_id opened the request with, at settled_at. It carries the request whenever no other bot is at work on it';

CREATE OR REPLACE FUNCTION public.bot_request_facts_for(request_ids bigint[], include_recovery boolean DEFAULT true)
RETURNS TABLE (
    asked_message_id bigint, decision text, ended_by_kind text, ended_by_id text, ended_at timestamptz,
    carrier_bot_id uuid, waiting_on text, run_id uuid, goal_id uuid, routine_id uuid,
    owner_stopped_at timestamptz, repeat_id bigint, set_for_later_at timestamptz, set_by_message_id bigint,
    later_routine boolean, last_turn_id uuid, had_job boolean, untold_run_ids uuid[]
) LANGUAGE sql STABLE STRICT SECURITY INVOKER AS $$
WITH questions AS MATERIALIZED (
    SELECT asked_message_id AS id, historical, opened_carrier_bot_id,
           CASE WHEN opened_carrier_bot_id IS NOT NULL THEN settled_at END AS opened_at
    FROM bot_requests WHERE state = 'open' AND asked_message_id = ANY(request_ids)
), q AS MATERIALIZED (
    SELECT m.id, m.account_id, m.bot_id, m.thread_id, m.turn_id, m.goal_id, m.created_at, m.steered_at,
           -- A request opened again belongs to the bot it was opened with
           -- while that one lives, whatever became of the bot first asked.
           b.owner_main, CASE WHEN c.id IS NULL THEN b.deleted_at END AS deleted_at, questions.historical,
           questions.opened_at, c.id AS opened_with
    FROM questions JOIN bot_messages m USING (id) JOIN bots b ON b.id = m.bot_id
    LEFT JOIN bots c ON c.id = questions.opened_carrier_bot_id AND c.deleted_at IS NULL
), links AS (
    SELECT q.id AS asked, q.steered_at, q.thread_id AS origin_thread,
           q.bot_id AS origin_bot, q.turn_id AS origin_turn, l.turn_id, l.work_from
    FROM q CROSS JOIN LATERAL public.bot_request_turn_links(q.id,NULL) l
), turns AS MATERIALIZED (
    -- A host can still report a provider failure after an early Done.
    SELECT l.asked, l.steered_at, l.origin_thread, l.origin_bot, l.origin_turn, l.work_from, t.id, t.bot_id,
           CASE WHEN t.status='succeeded' AND t.settled_at IS NULL
                     OR l.work_from='infinity' AND t.finished_at IS NOT NULL
                THEN 'settling' ELSE t.status END AS status,
           t.goal_id, t.finished_at, t.dismissed_at, t.canceled_by, t.from_owner,
           t.created_at, t.agent_id, t.asked_message_id, t.kind, t.routine_id, t.lane_id, t.outcome, t.replied, t.created_by,
           EXISTS (SELECT 1 FROM bot_routines r WHERE r.id=t.routine_id AND r.run_at IS NULL) AS recurring
    FROM links l JOIN bot_turns t ON t.id = l.turn_id
), joined AS MATERIALIZED (
    -- The join and its delivery have the same lifetime as the wait in
    -- tellQuestionJoins. A ready answer returned at join time never waited.
    SELECT t.asked, t.bot_id, j.id, j.told_at FROM turns t
    JOIN bot_owner_post_joins j ON j.turn_id=t.id AND j.joined_at>=t.work_from
    WHERE j.told_at IS NULL OR j.told_at>j.joined_at
), dismissals AS MATERIALIZED (
    -- Whoever opened a request again had read what came before. Only a
    -- later dismissal, stop, repeat or answer says anything new of it.
    SELECT t.asked,t.id,t.dismissed_at FROM turns t JOIN q ON q.id=t.asked
    WHERE t.dismissed_at IS NOT NULL AND (q.opened_at IS NULL OR t.dismissed_at>q.opened_at)
), goals AS MATERIALIZED (
    SELECT x.asked, g.id, g.bot_id, g.status, g.updated_at, g.completed_at,
           cancel.created_at AS canceled_at, cancel.by_owner
    FROM (
        SELECT q.id AS asked, g.id FROM q JOIN bot_goals g ON g.asked_message_id = q.id
        UNION SELECT q.id, o.goal_id FROM q JOIN bot_request_goal_openings o ON o.message_id=q.id
            WHERE q.historical AND o.asked_message_id IS NULL
        UNION SELECT q.id, q.goal_id FROM q WHERE q.goal_id IS NOT NULL
        UNION SELECT q.id, m.goal_id FROM q JOIN bot_messages m ON m.copy_of_message_id=q.id WHERE m.goal_id IS NOT NULL
    ) x JOIN bot_goals g ON g.id = x.id
    -- Settling an in-flight round advances updated_at after cancellation.
    -- Use the same event for the time and the caller. Archives have none.
    LEFT JOIN LATERAL (
        SELECT e.created_at, e.caller->>'kind'='browser' AS by_owner
        FROM bot_goal_events e WHERE g.status='canceled' AND e.goal_id=g.id AND e.kind='canceled'
        ORDER BY e.id DESC LIMIT 1
    ) cancel ON true
), promises AS MATERIALIZED (
    SELECT f.asked_message_id AS asked, f.bot_id, f.turn_id, f.promise_message_id, f.closed_at
    FROM q JOIN bot_followups f ON f.asked_message_id = q.id
), candidates AS MATERIALIZED (
    -- asking_bot can return a turn via the filing agent, a named
    -- bot turn, or an owner post. Preselect that superset, then let
    -- asking_bot resolve precedence, identity and timing as usual.
    SELECT p.account_id,p.id,p.status,p.owner_bot_id,p.started_run_id,p.proposer,
           p.filed_by_agent_id,p.proposed_by,p.created_at
    FROM workflow_proposals p
    -- Coarse index bound only. Apply each message's own bound after
    -- resolving the filing turn, even when several messages share it.
    WHERE p.created_at >= (SELECT min(created_at) FROM q)
      AND (p.status = 'pending' AND p.expires_at > now() OR p.started_run_id IS NOT NULL)
      AND (p.filed_by_agent_id IN (SELECT agent_id FROM turns WHERE agent_id<>'')
        OR p.proposed_by IN (SELECT agent_id FROM turns WHERE agent_id<>'')
        OR substring(lower(p.proposed_by) FROM '^\s*bot[/:].*?([0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12})')::uuid IN (SELECT id FROM turns)
        OR p.id IN (SELECT o.request_id FROM bot_owner_posts o WHERE o.request_id IS NOT NULL
            AND o.turn_id=ANY(ARRAY(SELECT id FROM turns))))
), resolved AS MATERIALIZED (
    -- Resolve once, then join the linked turns once for all proposals.
    SELECT p.status, p.started_run_id, p.created_at, k.turn_id
    FROM candidates p CROSS JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
        CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END,
        p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k
), proposals AS MATERIALIZED (
    SELECT t.asked, p.status, p.started_run_id, t.bot_id
    FROM resolved p JOIN turns t ON t.id=p.turn_id AND t.work_from <= p.created_at
), agent_launches AS MATERIALIZED (
    -- Resolve the historical agent fallback only for a use that
    -- actually matches an agent in this batch.
    SELECT t.asked,t.id,t.bot_id,u.account_id,u.run_id,u.agent_id,u.at
    FROM turns t JOIN agent_approval_token_uses u ON u.agent_id=t.agent_id
    WHERE u.bot_turn_id IS NULL AND t.agent_id<>'' AND u.allowed AND u.action='launch'
      AND t.work_from <= u.at
), launches AS (
    SELECT t.asked,u.run_id,t.bot_id FROM turns t JOIN agent_approval_token_uses u ON u.bot_turn_id=t.id
    WHERE u.allowed AND u.action='launch' AND t.work_from <= u.at
    UNION
    SELECT u.asked,u.run_id,u.bot_id FROM agent_launches u
    WHERE u.id = (SELECT a.id FROM bot_turns a
        WHERE a.account_id = u.account_id AND a.agent_id <> '' AND a.agent_id = u.agent_id AND a.created_at <= u.at
        ORDER BY a.created_at DESC,a.id LIMIT 1)
    UNION SELECT asked, started_run_id, bot_id FROM proposals WHERE started_run_id IS NOT NULL
), runs AS MATERIALIZED (
    SELECT l.*, r.status, r.finished_at, r.owner_bot_id,
           r.status = 'canceled' AND coalesce((SELECT e.caller->>'kind' = 'browser'
               FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'cancel' ORDER BY e.id DESC LIMIT 1), false) AS by_owner
    -- Only probe the runs actually launched. A large estimate for
    -- asking_bot must not turn an empty launch list into a full hash.
    FROM launches l CROSS JOIN LATERAL (
        SELECT id,status,finished_at,owner_bot_id FROM workflow_runs WHERE id=l.run_id OFFSET 0
    ) r
), deliveries AS MATERIALIZED (
    -- Check each delivery key once for the whole batch, not a new
    -- anti-join against the outcomes table for every question.
    SELECT r.asked, r.run_id, r.bot_id, r.finished_at, r.by_owner
    FROM runs r JOIN q ON q.id=r.asked AND NOT q.historical
    WHERE r.finished_at IS NOT NULL AND (include_recovery OR r.finished_at>now()-interval '2 minutes')
      -- An owner cancellation goes to the owning bot. Without one
      -- only the launcher's OwnerMain outcome path can receive it.
      -- A pause can end. An archive retires news from before restoration.
      AND (NOT r.by_owner OR EXISTS (
          SELECT 1 FROM bots b WHERE b.id=coalesce(r.owner_bot_id,r.bot_id)
            AND (r.owner_bot_id IS NOT NULL OR b.owner_main) AND b.deleted_at IS NULL
            AND NOT EXISTS (SELECT 1 FROM bot_archives v WHERE v.bot_id=b.id AND v.restored_at>=r.finished_at)))
      AND NOT EXISTS (SELECT 1 FROM bot_run_outcomes o WHERE o.run_id=r.run_id)
      AND NOT EXISTS (SELECT 1 FROM bot_run_wakes z WHERE z.run_id=r.run_id AND z.kind='ended'
          AND z.event_id=(extract(epoch FROM r.finished_at)*1000000)::bigint
          AND (r.by_owner OR z.bot_id=r.bot_id))
), stops AS MATERIALIZED (
    SELECT asked, min(at) AS first_stop, max(at) AS stopped_at FROM (
        SELECT asked, finished_at AS at FROM turns
        WHERE status='canceled' AND canceled_by LIKE 'account:%'
        UNION ALL SELECT asked, finished_at FROM runs WHERE by_owner
        UNION ALL SELECT asked, canceled_at FROM goals WHERE by_owner
    ) stopped JOIN q ON q.id=stopped.asked WHERE q.opened_at IS NULL OR stopped.at>q.opened_at GROUP BY asked
), repeats AS MATERIALIZED (
    -- Attachment references live in the body, so exact comparison keeps
    -- them. An attachment alone supplies no text to compare.
    SELECT q.id AS asked, x.id, x.created_at FROM stops s JOIN q ON q.id=s.asked
    JOIN bot_messages original ON original.id=q.id
    CROSS JOIN LATERAL (
        SELECT m.id,m.created_at FROM bot_messages m
        WHERE m.thread_id=q.thread_id AND m.id>q.id AND m.created_at>=s.first_stop
          AND m.account_id=q.account_id AND m.bot_id=q.bot_id
          AND m.role='user' AND m.origin_class='owner' AND m.copy_of_message_id IS NULL
          AND (m.created_at>s.first_stop OR q.turn_id IS NULL OR m.turn_id IS DISTINCT FROM q.turn_id)
          AND btrim(m.body) COLLATE "C" = btrim(original.body) COLLATE "C"
        ORDER BY m.id LIMIT 1
    ) x
    WHERE regexp_replace(original.body, '\[attachment:[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}\]', '', 'g') ~ '[^[:space:]]'
), checks AS MATERIALIZED (
    -- Match by question before consulting firing history. Both waiting
    -- and the result proof need this same set of one-time routines.
    SELECT r.asked_message_id AS asked,r.id,r.bot_id,r.created_at,r.run_at,r.status,r.updated_at,r.created_by,
           r.gate_command<>'' AS gated
    FROM q JOIN bot_routines r ON r.asked_message_id=q.id WHERE r.run_at IS NOT NULL
), gates AS MATERIALIZED (
    -- FireDue marks a one-time schedule ended before the gate replies.
    -- Only the quiet verdict for this slot, returned on time, is proof.
    SELECT r.id, r.run_at+interval '1 hour' AS deadline, f.id AS firing,
           CASE WHEN f.status='gate_skipped' AND c.finished_at<=r.run_at+interval '1 hour'
                THEN c.finished_at END AS quiet_at
    FROM checks r LEFT JOIN LATERAL (
        -- A refused gate can be retried at a later slot. The original
        -- run_at still sets the deadline. Ignore manual and older slots.
        SELECT id,status,gate_command_id FROM bot_routine_firings
        WHERE routine_id=r.id AND kind='scheduled' AND slot>=r.run_at
        ORDER BY at DESC,id DESC LIMIT 1
    ) f ON true
    LEFT JOIN commands c ON c.id=f.gate_command_id
    WHERE r.gated AND r.status='ended' AND (f.id IS NULL OR f.status IN ('gating','gate_failed','gate_skipped'))
), check_turns AS MATERIALIZED (
    SELECT * FROM turns WHERE asked_message_id=asked AND (routine_id IS NOT NULL OR kind='routine')
), shared_checks AS MATERIALIZED (
    -- Check sharing once per question, before joining its firing history.
    SELECT q.id AS asked, q.account_id, t.bot_id, t.id AS turn_id
    FROM (
        SELECT id,account_id FROM q
        WHERE EXISTS (SELECT 1 FROM bot_messages s WHERE s.turn_id=q.turn_id AND s.id<>q.id
                      AND s.role='user' AND s.origin_class='owner')
        OFFSET 0
    ) q JOIN checks z ON z.asked=q.id JOIN check_turns t ON t.asked=z.asked AND t.routine_id=z.id
), routine_targets AS (
    -- A shared turn carries just one asked id for several questions.
    -- Prefer a single verified, still-live run the linked one-time check
    -- points to and owns. A prerequisite may predate the question.
    -- It can describe an existing wait, never add to launches or work.
    SELECT t.asked, t.bot_id, (array_agg(DISTINCT r.id))[1] AS run_id
    FROM shared_checks t JOIN comms_messages m ON m.turn_id=t.turn_id
    -- Same run verification as comms_message_refs. We already need
    -- the run itself, so verify it once, without resolving other kinds.
    CROSS JOIN LATERAL jsonb_array_elements(m.refs) v(ref)
    CROSS JOIN LATERAL (
        SELECT id FROM workflow_runs
        WHERE id=CASE WHEN v.ref->>'id' ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'
            THEN (v.ref->>'id')::uuid END AND account_id=m.account_id
          AND owner_bot_id=t.bot_id AND account_id=t.account_id
          AND status NOT IN ('succeeded','failed','canceled') OFFSET 0
    ) r
    WHERE v.ref->>'kind'='run'
    GROUP BY t.asked,t.bot_id HAVING count(DISTINCT r.id)=1
), pending_permissions AS MATERIALIZED (
    -- Read pending permissions once, retaining duplicates for work_count.
    SELECT requested_bot_turn_id FROM agent_approval_tokens
    WHERE status='pending' AND request_expires_at>now()
      AND requested_bot_turn_id=ANY(ARRAY(SELECT id FROM turns))
), active_turns AS MATERIALIZED (
    SELECT * FROM turns WHERE status IN ('queued','starting','running','settling')
), waiting AS (
    SELECT a.asked, coalesce(x.bot_id,a.bot_id) AS bot_id, 'run' AS reason, 1 AS priority,
           coalesce(x.run_id,a.run_id) AS run_id, NULL::uuid AS goal_id, NULL::uuid AS routine_id
    FROM runs a LEFT JOIN routine_targets x USING (asked) WHERE a.status NOT IN ('succeeded','failed','canceled')
    UNION ALL SELECT asked, bot_id, 'goal', 2, NULL, id, NULL FROM goals WHERE status NOT IN ('completed','canceled')
    UNION ALL SELECT t.asked, t.bot_id, 'turn', CASE WHEN t.bot_id <> t.origin_bot THEN 3 ELSE 4 END, NULL, t.goal_id, coalesce(t.routine_id, (SELECT r.id FROM bot_request_removed_routines r
            WHERE r.id=t.lane_id AND r.asked_message_id=t.asked AND t.kind='routine' AND t.status='running'))
        FROM active_turns t WHERE NOT t.recurring
    UNION ALL SELECT asked, bot_id, 'proposal', 4, NULL, NULL, NULL FROM proposals WHERE status = 'pending'
    UNION ALL SELECT t.asked, t.bot_id, 'permission', 5, NULL, NULL, NULL
        FROM turns t JOIN pending_permissions k ON k.requested_bot_turn_id=t.id
    -- Keep the shipped join. Materializing topics changes the input order
    -- of next_work. Its sort leaves equal priorities and ids tied, so the
    -- winning reason still depends on the plan.
    UNION ALL SELECT t.asked, t.bot_id, 'topic', 6, NULL, NULL, NULL FROM turns t JOIN comms_messages m ON m.turn_id = t.id
        JOIN comms_topics o ON o.id = m.topic_id WHERE o.status = 'waiting_owner'
    UNION ALL SELECT asked, bot_id, 'question', 6, NULL, NULL, NULL FROM joined WHERE told_at IS NULL
    UNION ALL SELECT r.asked, r.bot_id, 'routine', 7, NULL, NULL, r.id FROM checks r
        WHERE (r.status IN ('active','pending_approval','paused','auto_paused')
            OR EXISTS (SELECT 1 FROM gates g WHERE g.id=r.id AND g.quiet_at IS NULL AND now()<=g.deadline))
          AND NOT EXISTS (SELECT 1 FROM active_turns t WHERE t.asked=r.asked AND t.routine_id=r.id)
    UNION ALL SELECT asked, bot_id, 'promise', 8, NULL, NULL, NULL FROM promises WHERE closed_at IS NULL
    -- Allow twice runWakeMost for the grouped outcome to arrive. A
    -- cancellation by the owner is informational, not work to report.
    UNION ALL SELECT asked, bot_id, 'run', 9, run_id, NULL, NULL FROM deliveries
        WHERE NOT by_owner AND finished_at>now()-interval '2 minutes'
), next_work AS (
    -- Archiving ends the origin's own turns, but a hand-on can still be live.
    SELECT DISTINCT ON (w.asked) w.*, count(*) OVER (PARTITION BY w.asked) AS work_count
    FROM waiting w JOIN bots b ON b.id=w.bot_id
    WHERE b.deleted_at IS NULL ORDER BY w.asked, w.priority, w.run_id, w.goal_id, w.routine_id, w.bot_id
), proof_questions AS MATERIALIZED (
    -- While work remains, an answer cannot end the request. Only a
    -- posted result can prove a schedule or pass that proof to its child.
    SELECT q.id,q.thread_id,q.bot_id,q.opened_with FROM q LEFT JOIN next_work n ON n.asked=q.id
    WHERE n.asked IS NULL OR EXISTS (
        SELECT 1 FROM bot_owner_posts p WHERE p.asked_message_id=q.id
            AND p.reason='asked' AND p.posted_at IS NOT NULL)
), proof_turns AS MATERIALIZED (
    SELECT t.* FROM turns t WHERE (t.asked IN (SELECT id FROM proof_questions)) IS TRUE
), reports AS MATERIALIZED (
    -- Probe the messages of each request once, not once per turn.
    SELECT q.id AS asked,u.turn_id,o.run_id
    FROM proof_questions q JOIN bot_messages u ON u.asked_message_id=q.id
    JOIN bot_run_outcomes o ON o.message_id=u.id WHERE u.turn_id IS NOT NULL
), work AS MATERIALIZED (
        SELECT asked, run_id AS id, 'run' AS kind, finished_at AS at, by_owner, false AS routine FROM runs
        UNION ALL SELECT asked, id, 'question', told_at, false, false FROM joined
        UNION ALL SELECT asked, id, 'goal', coalesce(completed_at, canceled_at, updated_at), false, false FROM goals
        -- A reply before the other bot finished cannot report its result.
        UNION ALL SELECT t.asked, t.id, 'turn', t.finished_at, false, t.kind='routine' FROM proof_turns t
            WHERE t.goal_id IS NULL AND NOT t.recurring AND (t.bot_id <> t.origin_bot OR t.kind IN ('comms','routine')
                -- A failed report supersedes progress from before the
                -- failure. A retried report moves its message to the retry.
                OR t.status='failed' AND (t.asked,t.id) IN (SELECT asked,turn_id FROM reports)
                OR t.id IS DISTINCT FROM t.origin_turn AND (t.asked,t.id) IN (
                    SELECT q.id,u.turn_id FROM proof_questions q JOIN bot_messages u ON u.copy_of_message_id=q.id
                ))
            -- A manual check waits like any other turn. Once quiet it
            -- leaves the scheduled result alone. Count an unretried
            -- failure, but let a retry speak for its previous attempt.
            AND NOT (t.kind='routine' AND t.created_by<>'scheduler' AND (
                t.status='succeeded' AND t.outcome='no_change' AND NOT t.replied
                OR t.status='failed' AND EXISTS (
                    SELECT 1 FROM bot_turns n WHERE n.retry_of_turn_id=t.id OFFSET 0)))
), last_work AS (
    SELECT DISTINCT ON (asked) * FROM work ORDER BY asked, at DESC NULLS LAST, kind, id
), replies AS (
    SELECT t.asked, m.id, m.thread_id, m.bot_id, m.turn_id, m.created_at
    FROM proof_turns t JOIN bot_messages m ON m.turn_id = t.id AND m.role = 'bot'
    WHERE NOT m.ack AND m.asked_message_id IS NULL AND t.status = 'succeeded' AND t.goal_id IS NULL
      AND (t.steered_at IS NULL OR m.created_at>=t.steered_at)
      -- A failed steer moves the owner message, but the old turn
      -- retains its last asked id. Its own chat reply cannot follow it.
      AND NOT (t.id IS DISTINCT FROM t.origin_turn AND t.asked_message_id IS NOT DISTINCT FROM t.asked
          AND t.kind='message' AND m.thread_id=t.origin_thread AND t.from_owner)
    UNION ALL
    SELECT q.id, m.id, m.thread_id, m.bot_id, p.turn_id, m.created_at
    FROM proof_questions q JOIN bot_messages m ON m.asked_message_id = q.id
    LEFT JOIN bot_owner_posts p ON p.message_id = m.id
    WHERE m.role = 'bot' AND NOT m.ack AND (p.reason = 'asked' OR m.author = 'goal-command')
    UNION ALL
    -- A reply to a goal's question can be carried by a copy into its
    -- thread. The final post may still name the goal's original request.
    SELECT g.asked, m.id, m.thread_id, m.bot_id, p.turn_id, m.created_at
    FROM goals g JOIN bot_owner_posts p ON p.goal_id = g.id AND p.reason = 'asked'
    JOIN bot_messages m ON m.id = p.message_id AND m.role = 'bot' AND NOT m.ack
    WHERE m.asked_message_id IS DISTINCT FROM g.asked
), quiet_stops AS MATERIALIZED (
    -- Several stopped runs can share a reporting turn. Collect it once
    -- per request instead of looking up its outcomes for every reply.
    SELECT DISTINCT t.asked, t.id, t.finished_at
    FROM proof_turns t
    -- Test membership as a boolean so the stopped pairs can be hashed
    -- once even when the planner expects a single reporting turn.
    WHERE t.status='succeeded' AND NOT t.replied AND ((t.asked,t.id) IN (
        SELECT r.asked,r.turn_id FROM reports r JOIN workflow_runs w ON w.id=r.run_id
        WHERE w.status IN ('failed','canceled'))) IS TRUE
), visible_replies AS MATERIALIZED (
    SELECT r.* FROM replies r JOIN proof_questions q ON q.id=r.asked
    WHERE r.bot_id IN (q.bot_id, q.opened_with) AND r.id > q.id
      AND (r.thread_id = q.thread_id OR EXISTS (SELECT 1 FROM bot_threads h WHERE h.id = r.thread_id AND h.is_default)
          -- The bot it was opened with has no part in the original thread.
          OR r.bot_id = q.opened_with AND EXISTS (SELECT 1 FROM bot_messages o WHERE o.thread_id = r.thread_id
              AND o.role = 'user' AND o.origin_class = 'owner' AND o.copy_of_message_id IS NULL))
      AND NOT EXISTS (SELECT 1 FROM promises f WHERE f.asked=q.id AND r.id<=f.promise_message_id)
      -- A single turn can carry several requests. Its promise and
      -- closing remark are evidence for none, even in a one-id read.
      AND NOT EXISTS (
          SELECT 1 FROM bot_followups f JOIN bot_turns s ON s.id=f.turn_id
          WHERE f.turn_id=r.turn_id AND (f.promise_message_id=r.id OR s.finished_at<=r.created_at))
      -- Quiet recovery cannot turn the launcher's progress into a
      -- report of a stop. Keep an actual post by the reporter itself.
      AND NOT EXISTS (
          SELECT 1 FROM quiet_stops t
          WHERE t.asked=r.asked AND t.finished_at>=r.created_at
            AND r.turn_id IS DISTINCT FROM t.id)
), schedules AS (
    SELECT asked,id,bot_id,created_at,run_at,status,updated_at,created_by FROM checks
    UNION ALL
    SELECT r.asked_message_id,r.id,r.bot_id,r.created_at,r.run_at,'removed',r.removed_at,r.created_by
    FROM q JOIN bot_request_removed_routines r ON r.asked_message_id=q.id
    UNION ALL
    -- Before the removal trigger, a scheduled turn retains the routine
    -- lane. Only recover self-deletion with both exact audit links.
    SELECT t.asked,t.lane_id,t.bot_id,c.created_at,NULL::timestamptz,'removed',d.created_at,'turn:'||c.actor_id
    FROM turns t JOIN q ON q.id=t.asked
    JOIN audit_events d ON d.account_id=q.account_id AND d.object_type='bot_routine' AND d.object_id=t.lane_id::text
        AND d.action='bot_routine.delete' AND d.result='done' AND d.actor_kind='bot_turn' AND d.actor_id=t.id::text
    JOIN audit_events c ON c.account_id=q.account_id AND c.object_type=d.object_type AND c.object_id=d.object_id
        AND c.action='bot_routine.create' AND c.result='done' AND c.actor_kind='bot_turn'
    WHERE t.kind='routine' AND t.routine_id IS NULL AND t.created_by='scheduler' AND t.asked_message_id=t.asked
      AND NOT EXISTS (SELECT 1 FROM bot_request_removed_routines r WHERE r.id=t.lane_id)
), scheduled_turns AS MATERIALIZED (
    -- queueRetryTx copies created_by on every attempt. Only retries
    -- of a scheduled firing inherit the scheduler as their creator.
    SELECT * FROM check_turns
    WHERE kind='routine' AND created_by='scheduler'
), slots AS MATERIALIZED (
    -- A manual run does not consume a future scheduled slot.
    SELECT s.*, t.id AS turn_id, t.created_at AS turn_created, t.status AS turn_status,
           t.finished_at, t.outcome, t.replied,
           CASE WHEN t.id IS NULL AND g.quiet_at IS NOT NULL THEN g.firing END AS quiet_firing,
           CASE WHEN s.status='removed' AND t.id IS NULL THEN s.updated_at
                WHEN t.status IN ('failed','canceled','succeeded') THEN t.finished_at
                WHEN g.id IS NOT NULL AND t.id IS NULL THEN coalesce(g.quiet_at,CASE WHEN now()>g.deadline THEN g.deadline END)
                WHEN s.status='ended' AND t.id IS NULL THEN s.updated_at END AS ended_at
    FROM schedules s LEFT JOIN gates g ON g.id=s.id
    LEFT JOIN LATERAL (
        SELECT u.* FROM scheduled_turns u WHERE u.asked=s.asked
          AND (u.routine_id=s.id OR s.status='removed' AND u.routine_id IS NULL AND u.lane_id=s.id)
          AND (s.run_at IS NULL OR u.created_at>=s.run_at OR EXISTS (SELECT 1 FROM bot_routine_firings f
              WHERE f.turn_id=u.id AND f.routine_id=s.id AND f.slot=s.run_at))
        ORDER BY u.created_at DESC,u.id LIMIT 1
    ) t ON true
), posted_slots AS (
    -- Join by question once before selecting the newest post per
    -- schedule. A scheduling reply alone is not proof of a result.
    SELECT DISTINCT ON (s.asked,s.id) s.asked,s.id,v.id AS answer_id,p.posted_at
    FROM slots s JOIN visible_replies v ON v.asked=s.asked
    JOIN bot_owner_posts p ON p.message_id=v.id AND p.asked_message_id=s.asked
    WHERE p.reason='asked' AND p.posted_at IS NOT NULL
      AND (p.posted_at>s.created_at OR s.created_by='turn:'||p.turn_id::text)
      -- A post before another job finished is progress only. A
      -- scheduled check has its own result and loss rules below.
      AND NOT EXISTS (SELECT 1 FROM work x WHERE x.asked=s.asked
          AND (x.at IS NULL OR x.at>p.posted_at)
          AND (x.kind<>'turn' OR x.id IS DISTINCT FROM p.turn_id)
          AND NOT x.routine)
      AND (s.turn_id IS NULL OR p.posted_at<s.turn_created)
      AND (s.status NOT IN ('removed','ended') OR s.turn_id IS NOT NULL OR p.posted_at<s.updated_at)
    ORDER BY s.asked,s.id,p.posted_at DESC,v.id DESC
), answered_slots AS MATERIALIZED (
    -- Only an actual creator link continues a quiet check. Carry the
    -- same proof over any number of hops, preferring a newer result.
    WITH RECURSIVE proof AS (
        SELECT * FROM posted_slots
        UNION
        SELECT child.asked,child.id,p.answer_id,p.posted_at
        FROM proof p JOIN slots parent ON parent.asked=p.asked AND parent.id=p.id
        JOIN slots child ON child.asked=parent.asked AND child.created_by='turn:'||parent.turn_id::text
        WHERE parent.turn_status='succeeded' AND parent.outcome='no_change' AND NOT parent.replied
    )
    SELECT DISTINCT ON (s.asked,s.id) s.*,p.answer_id,p.posted_at
    FROM slots s JOIN proof p USING (asked,id)
    ORDER BY s.asked,s.id,p.posted_at DESC,p.answer_id DESC
), slot_ends AS (
    -- The most recent end can be a quiet sibling. Keep the last loss
    -- separately until an owner-visible answer covers it.
    SELECT asked,max(ended_at) AS at,max(lost_at) AS lost_at FROM (
        SELECT s.asked,s.ended_at,
            CASE WHEN s.quiet_firing IS NOT NULL THEN NULL
                 WHEN s.turn_status IN ('failed','canceled') OR s.turn_id IS NULL AND s.ended_at IS NOT NULL
                    THEN s.ended_at
                 WHEN (s.turn_id IS NULL OR s.turn_status='queued') AND s.run_at<now()-interval '1 hour'
                    THEN s.run_at+interval '1 hour' END AS lost_at
        FROM slots s
        WHERE EXISTS (SELECT 1 FROM answered_slots a WHERE a.asked=s.asked)
           -- A skipped or removed slot is a loss even if all the owner
           -- heard was the scheduling reply. A manual turn cannot fill it.
           OR s.turn_id IS NULL AND s.ended_at IS NOT NULL AND s.quiet_firing IS NULL
           OR s.turn_status IN ('failed','canceled')
              AND EXISTS (SELECT 1 FROM slots sibling WHERE sibling.asked=s.asked AND sibling.id<>s.id)
        UNION ALL
        -- Older deleted checks may retain only the original question.
        SELECT t.asked,t.finished_at,t.finished_at FROM turns t
        WHERE t.kind='routine' AND t.created_by='scheduler' AND t.routine_id IS NULL
          AND t.asked_message_id=t.asked AND t.status IN ('failed','canceled')
          AND EXISTS (SELECT 1 FROM visible_replies v JOIN bot_owner_posts p ON p.message_id=v.id
              WHERE v.asked=t.asked AND p.asked_message_id=t.asked AND p.reason='asked' AND p.posted_at<t.created_at)
    ) ended GROUP BY asked
), later AS MATERIALIZED (
    SELECT s.asked,coalesce(child.id,s.id) AS id,coalesce(child.run_at,s.run_at) AS run_at,s.answer_id
    FROM answered_slots s JOIN next_work n ON n.asked=s.asked AND n.routine_id=s.id
    LEFT JOIN slot_ends i ON i.asked=s.asked
    -- Show the new time during the handoff. Only the running check
    -- and its own unstarted successor may overlap this way.
    LEFT JOIN slots child ON n.work_count=2 AND n.reason='turn' AND s.turn_status='running'
        AND child.asked=s.asked AND child.bot_id=s.bot_id AND child.created_by='turn:'||s.turn_id::text
        AND child.status='active' AND child.turn_id IS NULL AND child.run_at>=now()-interval '1 hour'
        AND EXISTS (SELECT 1 FROM waiting w WHERE w.asked=s.asked AND w.reason='routine' AND w.routine_id=child.id)
    WHERE (n.work_count=1 OR child.id IS NOT NULL) AND s.status IN ('active','ended','removed') AND s.ended_at IS NULL
      AND (i.lost_at IS NULL OR s.posted_at>i.lost_at)
      AND (s.turn_status IN ('starting','running') OR s.run_at>=now()-interval '1 hour')
), told AS MATERIALIZED (
    SELECT r.asked, r.id::text AS id, r.created_at AS at, r.turn_id FROM visible_replies r JOIN q ON q.id = r.asked
    LEFT JOIN last_work w ON w.asked = q.id
    WHERE (w.id IS NULL OR r.created_at >= w.at AND
           (r.turn_id IS DISTINCT FROM q.turn_id OR r.created_at > w.at)
           -- The reporting turn can post before it finishes. Every other
           -- piece must already have ended when that exact post appeared.
           OR w.kind='turn' AND w.id=r.turn_id AND (EXISTS (
               SELECT 1 FROM bot_owner_posts p WHERE p.message_id=r.id AND p.turn_id=w.id
                 AND p.asked_message_id=q.id AND p.reason='asked')
             OR EXISTS (SELECT 1 FROM answered_slots s WHERE s.asked=q.id AND s.turn_id=w.id AND s.turn_status='succeeded')
             OR r.bot_id=q.opened_with AND r.bot_id<>q.bot_id)
             AND NOT EXISTS (SELECT 1 FROM work x WHERE x.asked=q.id AND (x.kind,x.id)<>(w.kind,w.id)
                 AND (x.at IS NULL OR x.at>r.created_at)))
    UNION ALL
    SELECT g.asked, g.id::text, e.created_at, e.turn_id FROM goals g JOIN q ON q.id = g.asked
    JOIN bot_goal_events e ON e.goal_id = g.id AND e.turn_id IS NOT NULL AND e.kind = 'completed'
    JOIN last_work w ON w.asked = q.id AND e.created_at >= w.at
    WHERE g.bot_id = q.bot_id AND NOT q.owner_main AND g.status = 'completed'
), latest_answer AS (
    -- A repeat is final. Filter before choosing the latest answer so a
    -- later post cannot obscure an earlier answer to the original.
    SELECT DISTINCT ON (t.asked) t.* FROM told t JOIN q ON q.id=t.asked LEFT JOIN repeats x ON x.asked=t.asked
    WHERE (x.id IS NULL OR t.at<x.created_at) AND (q.opened_at IS NULL OR t.at>q.opened_at)
    ORDER BY t.asked, t.at DESC, t.id
), progress AS MATERIALIZED (
    -- Keep the planner from searching one large join order across
    -- work, schedules, delivery and the final decision.
    SELECT q.*, n.reason, n.bot_id AS worker, n.run_id, n.goal_id AS work_goal, n.routine_id AS upcoming,
           w.at AS last_at, w.kind AS last_kind, w.id AS last_id,
           s.stopped_at, x.id AS repeat_id, x.created_at AS repeated_at
    FROM q LEFT JOIN next_work n ON n.asked = q.id LEFT JOIN last_work w ON w.asked = q.id
    LEFT JOIN stops s ON s.asked=q.id
    LEFT JOIN repeats x ON x.asked=q.id
), decisions AS MATERIALIZED (
    SELECT q.*, l.run_at AS set_for_later_at, l.answer_id AS set_by_message_id,
        -- Losing a check can keep history open without proving the owner
        -- was told. Only a posted result can cover a missing follow-up.
        i.at IS NOT NULL AND (q.last_at IS NULL OR q.last_at<=i.at) AS ended_check,
        EXISTS (SELECT 1 FROM answered_slots z WHERE z.asked=q.id AND
            (z.id=q.upcoming OR z.ended_at=i.at AND (q.last_at IS NULL OR q.last_at<=i.at))) AS later_routine,
        coalesce(l.id,q.upcoming) AS routine_id,
        -- An older stop still anchors repeats, but cannot suppress a later
        -- failure. A quiet turn reporting a run is not another piece of work.
        CASE WHEN q.reason IS NULL AND q.stopped_at IS NOT NULL
             AND (q.last_at IS NULL OR q.last_at<=q.stopped_at)
             AND NOT EXISTS (SELECT 1 FROM turns t WHERE t.asked=q.id AND t.finished_at>q.stopped_at
                 AND NOT EXISTS (SELECT 1 FROM bot_goal_events e WHERE e.goal_id=t.goal_id
                     AND e.kind='canceled' AND e.caller->>'kind'='browser' AND e.created_at=q.stopped_at
                     AND t.created_at<=e.created_at)
                 AND NOT (t.recurring AND t.status='succeeded' AND t.outcome='no_change' AND NOT t.replied)
                 AND (t.status<>'succeeded' OR NOT EXISTS (SELECT 1 FROM bot_messages m
                     JOIN bot_run_outcomes o ON o.message_id=m.id WHERE m.turn_id=t.id)))
             THEN q.stopped_at END AS owner_stopped_at,
        CASE WHEN d.id IS NOT NULL THEN 'owner'
             WHEN q.reason IS NOT NULL THEN NULL
             WHEN a.id IS NOT NULL THEN CASE WHEN q.last_kind IN ('run','goal') THEN q.last_kind ELSE 'answer' END
             WHEN quiet.id IS NOT NULL THEN 'routine'
             WHEN q.repeat_id IS NOT NULL THEN 'replaced'
             WHEN q.deleted_at IS NOT NULL AND NOT q.historical THEN 'archive'
        END AS ending,
        coalesce(d.id::text, CASE WHEN a.id IS NOT NULL AND q.last_kind IN ('run','goal') THEN q.last_id::text END,
            a.id, quiet.turn_id::text, quiet.quiet_firing::text, q.repeat_id::text, q.bot_id::text) AS evidence_id,
        coalesce(d.dismissed_at, a.at, quiet.ended_at, CASE WHEN q.repeat_id IS NOT NULL THEN greatest(q.repeated_at,q.last_at) END, q.deleted_at) AS evidence_at
    FROM progress q
    LEFT JOIN later l ON l.asked=q.id
    LEFT JOIN slot_ends i ON i.asked=q.id
    -- An archived bot is excluded from next_work. Any schedule still
    -- pending there is a loss, just like one ended by the archive.
    -- A live carrier still wins above.
    LEFT JOIN (SELECT DISTINCT asked,bot_id FROM waiting WHERE routine_id IS NOT NULL) pending
        ON q.deleted_at IS NOT NULL AND pending.asked=q.id AND pending.bot_id=q.bot_id
    LEFT JOIN LATERAL (
        SELECT z.* FROM answered_slots z WHERE z.asked=q.id AND z.ended_at=i.at
          AND (z.quiet_firing IS NOT NULL AND (q.last_at IS NULL OR q.last_at<=z.ended_at)
            OR q.last_kind='turn' AND q.last_id=z.turn_id AND z.turn_status='succeeded' AND z.outcome='no_change' AND NOT z.replied)
          AND (i.lost_at IS NULL OR z.posted_at>i.lost_at)
          AND (q.repeat_id IS NULL OR z.ended_at<q.repeated_at)
          AND (q.deleted_at IS NULL OR z.ended_at<=q.deleted_at)
          AND (q.opened_at IS NULL OR z.ended_at>q.opened_at)
        ORDER BY z.id LIMIT 1
    ) quiet ON pending.asked IS NULL
    LEFT JOIN latest_answer a ON pending.asked IS NULL AND a.asked=q.id
        AND (i.lost_at IS NULL OR a.at>i.lost_at)
        AND (i.at IS NULL OR a.at>=i.at OR EXISTS (SELECT 1 FROM answered_slots z
            WHERE z.asked=q.id AND z.turn_status='succeeded' AND z.finished_at=i.at AND z.turn_id=a.turn_id))
        AND (q.stopped_at IS NULL OR a.at>=q.stopped_at)
        AND (q.deleted_at IS NULL OR a.at<=q.deleted_at)
    LEFT JOIN dismissals d ON d.asked=q.id AND d.id=q.turn_id
), evidence AS (
    SELECT d.*, delivery.ids FROM decisions d LEFT JOIN (
        SELECT asked,array_agg(DISTINCT run_id ORDER BY run_id) AS ids FROM deliveries
        WHERE include_recovery GROUP BY asked
    ) delivery ON delivery.asked=d.id
)
SELECT id AS asked_message_id,
       CASE WHEN ending='replaced' THEN 'replaced' WHEN ending IN ('owner','archive') THEN 'dropped'
            WHEN ending IS NOT NULL THEN 'done'
            -- One opened again stays open, until no bot is left to carry it.
            WHEN historical AND reason IS NULL AND (deleted_at IS NOT NULL OR opened_at IS NULL AND NOT ended_check)
            THEN 'unknown' ELSE 'open' END AS decision,
       ending AS ended_by_kind, CASE WHEN ending IS NOT NULL THEN evidence_id END AS ended_by_id,
       CASE WHEN ending IS NOT NULL THEN evidence_at END AS ended_at,
       coalesce(worker, opened_with, bot_id) AS carrier_bot_id, coalesce(reason, 'answer') AS waiting_on,
       run_id, work_goal AS goal_id, routine_id, owner_stopped_at, repeat_id,
       set_for_later_at, set_by_message_id, later_routine,
       CASE WHEN include_recovery AND reason='turn' AND (SELECT count(*) FROM waiting
             WHERE asked=evidence.id AND reason<>'promise')=1
           THEN (SELECT id FROM active_turns WHERE asked=evidence.id AND NOT recurring AND status<>'settling' ORDER BY id LIMIT 1)
       END AS last_turn_id,
       CASE WHEN include_recovery THEN EXISTS (SELECT 1 FROM runs WHERE asked=evidence.id) OR
           EXISTS (SELECT 1 FROM goals WHERE asked=evidence.id) END AS had_job,
       CASE WHEN include_recovery AND NOT historical THEN coalesce(ids, ARRAY[]::uuid[]) END AS untold_run_ids
FROM evidence;
$$;

CREATE OR REPLACE FUNCTION bot_request_archive() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- This archive is a live event even for a request open since the backfill.
    -- One that a bot opened again goes back to unknown in the next pass, with
    -- no drop to show: it can be opened again with a live bot.
    UPDATE bot_requests r SET carrier_bot_id=f.carrier_bot_id,
        state=CASE WHEN f.decision='unknown' THEN 'dropped' ELSE f.decision END,
        ended_by_kind=CASE WHEN f.decision='unknown' THEN 'archive' ELSE f.ended_by_kind END,
        ended_by_id=CASE WHEN f.decision='unknown' THEN NEW.id::text ELSE f.ended_by_id END,
        ended_at=CASE WHEN f.decision='unknown' THEN NEW.deleted_at ELSE f.ended_at END,
        why=CASE WHEN f.decision='unknown' OR f.ended_by_kind='archive' THEN 'Bot archived' ELSE r.why END
    FROM public.bot_request_facts_for(ARRAY(SELECT asked_message_id FROM bot_requests
        WHERE bot_id=NEW.id AND state='open' AND opened_carrier_bot_id IS NULL FOR UPDATE SKIP LOCKED)) f
    WHERE r.asked_message_id=f.asked_message_id AND r.bot_id=NEW.id AND r.state='open'
      -- Give an unanswered hand-on the same opportunity for Undo
      -- whether or not the carrier change held the row. The next
      -- pass drops it if still archived, otherwise recovery can run.
      AND NOT ((f.ended_by_kind IS NOT DISTINCT FROM 'archive' OR f.decision='unknown')
          AND EXISTS (SELECT 1 FROM bot_turns t WHERE t.asked_message_id=r.asked_message_id
              AND t.bot_id<>NEW.id AND t.finished_at<=NEW.deleted_at));
    UPDATE bot_requests SET carrier_bot_id=bot_id WHERE asked_message_id IN (
        SELECT asked_message_id FROM bot_requests WHERE carrier_bot_id=NEW.id AND state='open' FOR UPDATE SKIP LOCKED
    );
    RETURN NULL;
END
$$;

-- One turn can carry several requests, and its run is a part of one of them, an open one first. A bot that opens an
-- old request again must not take such a run from the one that has it: nothing is told of the steps of a settled
-- request (request_steps.go), and the other would lose its line. So a settled one ranks as closed here.
CREATE OR REPLACE FUNCTION public.bot_request_parts_for(request_ids bigint[])
RETURNS TABLE (asked_message_id bigint, run_id uuid, state text, at timestamptz, title text, runs uuid[], goal_ids uuid[])
LANGUAGE sql STABLE STRICT SECURITY INVOKER AS $$
WITH RECURSIVE q AS MATERIALIZED (
    SELECT asked_message_id AS id, account_id, asked_at, state='open' AND settled_at IS NULL AS open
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
          AND ROW(x.state='open' AND x.settled_at IS NULL, coalesce(t.asked_message_id=o.asked_message_id,false), o.asked_at, o.asked_message_id)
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
