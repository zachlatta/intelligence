-- One view of the runs in flight: whose each is, whether it moves, what it waits on and which run is
-- at the head of that wait. Until now the answer took five relations and a reading of free text.
-- It repeats none of their rules: who an ask waits on is workflow_run_wait_status, the queue is
-- workflow_run_queue_priority (workflow_run_queue with its order explained), dependencies are
-- workflow_run_dependency_status and whether a status text still holds is workflow_run_activity.
-- Read-only visibility: nothing in the server reads it, and no brief, question, error, command or
-- output is in it.
-- Zero-downtime: a new view, which the version before this one does not know.
CREATE VIEW workflow_runs_in_flight WITH (security_invoker = true) AS
WITH RECURSIVE open_run AS MATERIALIZED (
    SELECT r.id, r.account_id, r.workflow_id, r.host, r.status, r.step, r.created_at, r.paused_at,
           r.current_activity, r.activity_updated_at, r.start_retry_at, r.reconnect_wait_due_at, r.start_check_wait_since,
           r.agent_token_id, r.schedule_id, r.api_key_id,
           coalesce(nullif(btrim(r.task_summary), ''), r.title) AS name,
           v.definition->'steps'->r.step AS step_def,
           lower(btrim(r.activity_waiting_on)) AS says_waiting_on,
           ws.waiting_on, ws.needs_owner, coalesce(nullif(ws.owner_bot_slug, ''), ws.bot_name) AS bot,
           ws.superseded_by,
           q.run_id IS NOT NULL AS queued, q.position AS queue_position, q.queue_reason
    FROM workflow_runs r
    JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
    -- For one run at a time: joined as a whole, these work out who every run there ever was waits on.
    CROSS JOIN LATERAL (
        SELECT w.waiting_on, w.needs_owner, w.owner_bot_slug, w.bot_name, a.activity_superseded_by AS superseded_by
        FROM workflow_run_wait_status w JOIN workflow_run_activity a ON a.run_id = w.run_id
        WHERE w.run_id = r.id AND a.run_id = r.id
        OFFSET 0
    ) ws
    LEFT JOIN workflow_run_queue_priority q ON q.run_id = r.id
    WHERE r.finished_at IS NULL AND r.status NOT IN ('succeeded', 'failed', 'canceled')
), wait AS MATERIALIZED (
    -- a sign-off's approval that is held for another run
    SELECT r.id AS run_id, c.hold_run_id AS on_run_id, NULL::text AS words
    FROM open_run r JOIN signoff_changes c ON c.run_id = r.id AND c.hold_state = 'waiting'
    WHERE r.status IN ('waiting', 'parked_signoff')
    UNION ALL
    SELECT r.id, d.resolved_run_id,
           CASE WHEN d.resolved_run_id IS NULL THEN 'proposal (' || left(d.target_title, 80) || ') to be approved'
                ELSE 'run ' || left(d.resolved_run_id::text, 8) || ' (' || left(d.target_title, 80) || ') to '
                     || CASE d.condition WHEN 'on_any_finish' THEN 'finish' ELSE 'succeed' END END
           || CASE WHEN d.state <> 'blocked' THEN '' WHEN d.target_status = 'failed' THEN ', but it failed' ELSE ', but it is ' || coalesce(nullif(d.target_status, ''), 'gone') END
    FROM open_run r JOIN workflow_run_dependency_status d ON d.run_id = r.id
    WHERE r.status IN ('waiting_dependency', 'dependency_blocked') AND d.state IN ('waiting', 'blocked')
    UNION ALL
    -- what it says it waits on (status --waiting-on <run id>), while that run is live
    SELECT r.id, o.id, 'run ' || left(o.id::text, 8) || ' (' || left(o.name, 80) || ')'
    FROM open_run r JOIN open_run o ON o.id::text = r.says_waiting_on AND o.account_id = r.account_id AND o.id <> r.id
), chain (run_id, at_run_id) AS (
    -- UNION, so runs that wait on each other end the walk
    SELECT run_id, on_run_id FROM wait WHERE on_run_id IS NOT NULL
    UNION
    SELECT c.run_id, w.on_run_id FROM chain c JOIN wait w ON w.run_id = c.at_run_id WHERE w.on_run_id IS NOT NULL
), told AS MATERIALIZED (
    SELECT r.*,
           CASE
               WHEN r.queued THEN coalesce(nullif(r.queue_reason, ''), 'room on ' || r.host)
               WHEN w.words IS NOT NULL THEN w.words
               WHEN r.status = 'waiting_dependency' THEN r.host || ' to be ready'
               WHEN r.status = 'waiting_quota' THEN 'model quota'
               WHEN r.status = 'waiting_gateway' THEN 'the model gateway'
               WHEN r.status = 'waiting_budget' THEN 'its token budget'
               WHEN r.reconnect_wait_due_at IS NOT NULL THEN r.host || ' to reconnect'
               WHEN r.start_retry_at IS NOT NULL THEN 'its next try to start'
               -- a run at its sign-off step that has not asked yet, or was answered, is at work
               WHEN r.status NOT IN ('waiting', 'parked_signoff') AND r.step_def->>'kind' = 'signoff' AND r.waiting_on <> 'model quota' THEN ''
               -- the run it waited on is over
               WHEN r.says_waiting_on ~ '^[0-9a-f]{8}-([0-9a-f]{4}-){3}[0-9a-f]{12}$' AND lower(r.waiting_on) = r.says_waiting_on THEN ''
               ELSE r.waiting_on
           END AS waits_on,
           coalesce(w.run_ids, '{}') AS waits_on_run_ids
    FROM open_run r
    LEFT JOIN LATERAL (
        SELECT string_agg(x.words, '; ' ORDER BY x.on_run_id, x.words) AS words,
               array_agg(DISTINCT x.on_run_id) FILTER (WHERE x.on_run_id IS NOT NULL) AS run_ids
        FROM wait x WHERE x.run_id = r.id
    ) w ON true
), stated AS MATERIALIZED (
    SELECT t.*,
           CASE
               WHEN t.status IN ('stalled', 'dependency_blocked') THEN 'stalled'
               WHEN t.queued THEN 'queued'
               WHEN t.status IN ('waiting', 'parked_signoff', 'waiting_dependency', 'waiting_quota', 'waiting_gateway', 'waiting_budget') THEN 'waiting'
               WHEN t.paused_at IS NOT NULL THEN 'paused'
               WHEN t.waits_on <> '' THEN 'waiting'
               ELSE 'moving'
           END AS state
    FROM told t
)
SELECT s.id AS run_id,
       s.account_id,
       s.name,
       f.name AS workflow_name,
       coalesce(nullif(s.bot, ''), k.name, p.name, a.name, sch.name, 'Zach') AS owner,
       s.state,
       s.waits_on,
       s.waits_on_run_ids,
       coalesce(h.words, CASE WHEN s.waits_on_run_ids <> '{}' THEN 'runs that wait on each other' ELSE '' END) AS head,
       coalesce(h.run_ids, '{}') AS head_run_ids,
       (SELECT count(DISTINCT c.run_id) FROM chain c WHERE c.at_run_id = s.id AND c.run_id <> s.id)::int AS runs_behind,
       s.needs_owner,
       s.current_activity AS status_text,
       floor(extract(epoch FROM now() - s.activity_updated_at) / 60)::int AS status_age_minutes,
       s.current_activity <> '' AND s.superseded_by = '' AND coalesce(s.activity_updated_at > now() - interval '30 minutes', false) AS status_current,
       s.paused_at,
       s.queue_position::int AS queue_position,
       coalesce(s.step_def->>'title', '') AS step_title,
       s.status,
       s.host,
       s.created_at
FROM stated s
JOIN workflows f ON f.id = s.workflow_id
LEFT JOIN LATERAL (
    -- the runs the chain ends at: those that wait on no run themselves
    SELECT array_agg(o.id ORDER BY o.id) AS run_ids,
           string_agg('run ' || left(o.id::text, 8) || ' (' || left(coalesce(nullif(btrim(o.task_summary), ''), o.title), 80) || '): '
               || CASE WHEN x.id IS NULL THEN o.status
                       WHEN x.state IN ('waiting', 'queued') THEN x.state || CASE x.state WHEN 'queued' THEN ', ' ELSE ' on ' END || x.waits_on
                       ELSE x.state END, '; ' ORDER BY o.id) AS words
    FROM chain c
    JOIN workflow_runs o ON o.id = c.at_run_id
    LEFT JOIN stated x ON x.id = o.id
    WHERE c.run_id = s.id AND NOT EXISTS (SELECT 1 FROM wait n WHERE n.run_id = o.id AND n.on_run_id IS NOT NULL)
) h ON true
-- who asked for a run that no bot owns
LEFT JOIN LATERAL (SELECT 'API key ' || x.name AS name FROM workflow_api_keys x WHERE x.id = s.api_key_id) k ON true
LEFT JOIN LATERAL (
    SELECT coalesce(b.slug, nullif(btrim(g.title), ''), substring(btrim(x.proposed_by) FROM '^[[:alpha:]][[:alpha:] .''-]{0,39}$'), 'an agent') AS name
    FROM workflow_proposals x
    LEFT JOIN LATERAL asking_bot(x.account_id, x.owner_bot_id, CASE WHEN x.proposer LIKE 'host:%' THEN substr(x.proposer, 6) END,
        x.filed_by_agent_id, x.proposed_by, x.created_at) ab ON true
    LEFT JOIN bots b ON b.id = ab.bot_id
    LEFT JOIN agents g ON x.filed_by_agent_id <> '' AND g.id = x.filed_by_agent_id AND 'host:' || g.host = x.proposer
    WHERE x.started_run_id = s.id AND coalesce(s.bot, '') = ''
    ORDER BY x.created_at DESC, x.id DESC LIMIT 1
) p ON true
LEFT JOIN LATERAL (
    SELECT coalesce((SELECT nullif(btrim(g.title), '') FROM agents g WHERE g.host = x.requested_host AND g.id = x.requested_agent_id), 'an agent') AS name
    FROM agent_approval_tokens x WHERE x.id = s.agent_token_id AND coalesce(s.bot, '') = ''
) a ON true
LEFT JOIN LATERAL (SELECT 'schedule ' || x.name AS name FROM workflow_schedules x WHERE x.id = s.schedule_id) sch ON true;

COMMENT ON VIEW workflow_runs_in_flight IS
    'What is in flight, and what does it wait for: one row for each run that is not over. SELECT name, owner, state, waits_on, head, needs_owner FROM workflow_runs_in_flight ORDER BY state, runs_behind DESC. state is moving, paused, queued, waiting or stalled. The run at the head of a wait has runs_behind > 0 and an empty head_run_ids: move that one and the others follow. It is read from what the server records, never from the words of a status';
COMMENT ON COLUMN workflow_runs_in_flight.run_id IS 'workflow_runs.id';
COMMENT ON COLUMN workflow_runs_in_flight.account_id IS 'The account the run is in';
COMMENT ON COLUMN workflow_runs_in_flight.name IS 'The run in plain words: its task summary, else its title';
COMMENT ON COLUMN workflow_runs_in_flight.workflow_name IS 'The workflow it runs';
COMMENT ON COLUMN workflow_runs_in_flight.owner IS 'Whose run it is: the slug of the bot that owns it, else who asked for it (an API key, a proposal''s asker, an agent with an approval token, a schedule), else Zach';
COMMENT ON COLUMN workflow_runs_in_flight.state IS
    'moving (at work, starting or finding its project), paused (it said so: workflow_runs.paused_at), queued (for room on its host), waiting (for an answer, a run, a dependency, a model or its host: see waits_on) or stalled (it stopped and does not go on by itself: the watchdog gave up, or a dependency failed). A moving run that only says in status_text that it waits is moving here';
COMMENT ON COLUMN workflow_runs_in_flight.waits_on IS
    'What it waits on, in words: Zach or a bot, the run its approval is held for (signoff_changes.hold_run_id), its dependencies, the run or party it named (activity_waiting_on), why it is queued, model quota or its host. Empty when it waits on nothing';
COMMENT ON COLUMN workflow_runs_in_flight.waits_on_run_ids IS 'The runs it waits on directly; {} for none';
COMMENT ON COLUMN workflow_runs_in_flight.head IS 'The run or runs at the head of its wait, however long the chain, each with its state and what it waits on in turn; empty when it waits on no run';
COMMENT ON COLUMN workflow_runs_in_flight.head_run_ids IS 'Their ids; {} when it waits on no run, or only on runs that wait on each other (head says so)';
COMMENT ON COLUMN workflow_runs_in_flight.runs_behind IS 'How many runs in flight wait on it, directly or through others';
COMMENT ON COLUMN workflow_runs_in_flight.needs_owner IS 'Whether it waits for the account owner''s own answer now (workflow_run_wait_status.needs_owner)';
COMMENT ON COLUMN workflow_runs_in_flight.status_text IS 'What its orchestrator last said it does (workflow_runs.current_activity). Read it with status_current: it may be from before the run was queued, held or parked';
COMMENT ON COLUMN workflow_runs_in_flight.status_age_minutes IS 'How many minutes ago it said so; NULL when it never did';
COMMENT ON COLUMN workflow_runs_in_flight.status_current IS 'Whether status_text is what it does now: said in the last 30 minutes, and the run was not queued, held, parked or stalled since (workflow_run_activity.activity_superseded_by)';
COMMENT ON COLUMN workflow_runs_in_flight.paused_at IS 'Since when it says it is paused; NULL when it does not';
COMMENT ON COLUMN workflow_runs_in_flight.queue_position IS 'Its place in its host''s queue (workflow_run_queue_priority.position), 1 next; NULL when not queued';
COMMENT ON COLUMN workflow_runs_in_flight.step_title IS 'The step it is on';
COMMENT ON COLUMN workflow_runs_in_flight.status IS 'workflow_runs.status, which state is read from';
COMMENT ON COLUMN workflow_runs_in_flight.host IS 'The host it runs on or is queued for';
COMMENT ON COLUMN workflow_runs_in_flight.created_at IS 'When the run was made';
