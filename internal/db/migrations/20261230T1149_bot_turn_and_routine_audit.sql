-- Keep the first decision even if quiet hours defer delivery. A goal
-- pause belongs to its event so resuming cannot overwrite a receipt.
ALTER TABLE bot_turns
    ADD COLUMN tool_handoff boolean,
    ADD COLUMN failure_notice_state text,
    ADD COLUMN failure_notice_recorded_at timestamptz;
ALTER TABLE bot_goal_events
    ADD COLUMN pause_notice_state text,
    ADD COLUMN pause_notice_recorded_at timestamptz,
    ADD COLUMN pause_event_id bigint;

-- Keep the original clocks, including a message added to an already running
-- turn. NULL durations do not enter the percentiles but the messages stay.
CREATE VIEW public.bot_owner_starts_24h WITH (security_invoker = true) AS
WITH starts AS (
    SELECT m.account_id, m.bot_id, m.thread_id, m.id AS message_id, m.created_at AS message_at,
           m.steered_at, m.turn_id, t.retry_of_turn_id, t.status, t.runtime, t.reused_agent,
           t.started_at, t.running_at, t.start_command_id,
           extract(epoch FROM t.started_at - m.created_at) AS pickup_seconds,
           extract(epoch FROM t.running_at - m.created_at) AS running_seconds,
           extract(epoch FROM c.started_at - t.started_at) AS dispatch_seconds,
           extract(epoch FROM c.finished_at - c.started_at) AS host_seconds,
           extract(epoch FROM t.running_at - c.finished_at) AS report_seconds
    FROM bot_messages m
    LEFT JOIN bot_turns t ON t.id = m.turn_id
    LEFT JOIN commands c ON c.id = t.start_command_id
    WHERE m.created_at >= now() - interval '24 hours' AND m.role = 'user' AND m.origin_class = 'owner'
), percentiles AS (
    SELECT account_id,
           percentile_cont(ARRAY[0.5,0.9,0.95]) WITHIN GROUP (ORDER BY pickup_seconds) AS pickup,
           percentile_cont(ARRAY[0.5,0.9,0.95]) WITHIN GROUP (ORDER BY running_seconds) AS running
    FROM starts GROUP BY account_id
)
SELECT s.*, p.pickup[1] AS pickup_p50, p.pickup[2] AS pickup_p90, p.pickup[3] AS pickup_p95,
       p.running[1] AS running_p50, p.running[2] AS running_p90, p.running[3] AS running_p95
FROM starts s JOIN percentiles p USING (account_id);

-- Never credit an unrelated reply in the same thread or count a policy
-- marker as an event. A retry owns the inputs moved to it.
CREATE VIEW public.bot_turn_audit_24h WITH (security_invoker = true) AS
WITH attempts AS (
    SELECT t.account_id, t.bot_id, t.thread_id, t.id AS turn_id, t.kind, t.routine_id, t.goal_id,
           t.turn_limit_minutes, b.turn_limit_minutes AS bot_limit_minutes,
           t.status, t.outcome, t.timed_out, t.start_failed, t.created_at, t.started_at,
           t.running_at, t.wrap_up_at, t.finished_at, t.start_failures, t.start_uncertain, t.start_command_id,
           extract(epoch FROM coalesce(t.finished_at, now()) - t.running_at) AS elapsed_seconds,
           t.retry_of_turn_id, ARRAY(SELECT r.id FROM bot_turns r WHERE r.retry_of_turn_id = t.id ORDER BY r.created_at) AS retries,
           a.visible_answers, a.answer_ids, a.first_answer_at,
           CASE WHEN t.tool_handoff THEN 'tool_handoff'
                WHEN g.pause_notice_state IS NOT NULL THEN 'goal_pause'
                WHEN t.failure_notice_state IS NOT NULL AND t.retry_of_turn_id IS NOT NULL THEN 'retry'
                WHEN t.failure_notice_state IS NOT NULL THEN 'failure' END AS failure_notice_kind,
           coalesce(g.pause_notice_state, t.failure_notice_state,
                    CASE WHEN t.tool_handoff THEN f.notice_state END) AS failure_notice_state,
           coalesce(g.pause_notice_recorded_at, t.failure_notice_recorded_at,
                    CASE WHEN t.tool_handoff THEN f.notice_recorded_at END) AS failure_notice_recorded_at,
           t.retry_alerted_at AS failure_marked_at, t.start_event_id, se.created_at AS start_alert_at,
           coalesce(g.pause_event_id, t.failure_event_id, f.notice_event_id, CASE WHEN t.start_failed THEN t.start_event_id END) AS alert_event_id,
           coalesce(ev.created_at, f.notice_sent_at, CASE WHEN t.start_failed THEN se.created_at END) AS alert_at
    FROM bot_turns t JOIN bots b ON b.id = t.bot_id
    LEFT JOIN bot_goal_events g ON g.turn_id = t.id AND g.pause_notice_state IS NOT NULL
    LEFT JOIN notification_events ev ON ev.id = coalesce(g.pause_event_id, t.failure_event_id)
    LEFT JOIN notification_events se ON se.id = t.start_event_id
    LEFT JOIN bot_routine_firings f ON f.turn_id = t.id AND f.notice_kind = 'pause'
    CROSS JOIN LATERAL (
        SELECT count(*) AS visible_answers, array_agg(m.id ORDER BY m.id) AS answer_ids, min(m.created_at) AS first_answer_at
        FROM bot_messages m WHERE m.turn_id = t.id AND m.role = 'bot' AND NOT m.ack
    ) a
    WHERE t.created_at >= now() - interval '24 hours' OR t.finished_at >= now() - interval '24 hours'
       OR t.finished_at IS NULL
)
SELECT a.*, elapsed_seconds > 600 AS over_ten,
       extract(epoch FROM alert_at - finished_at) AS alert_seconds,
       alert_at <= finished_at + interval '15 minutes' AS alerted_in_15m
FROM attempts a;

-- Include scheduled skips and deliberate no-wake verdicts, and show the
-- next due slot even when no firing has yet been recorded for it.
CREATE VIEW public.bot_routine_audit_24h WITH (security_invoker = true) AS
WITH slots AS (
    SELECT account_id, bot_id, routine_id, id AS firing_id, kind, slot, at, status
    FROM bot_routine_firings
    WHERE at >= now() - interval '24 hours' OR notice_recorded_at >= now() - interval '24 hours'
       OR notice_sent_at >= now() - interval '24 hours' OR status = 'gating'
    UNION ALL
    SELECT account_id, bot_id, id, NULL, 'scheduled', next_at, NULL, 'overdue'
    FROM bot_routines r
    WHERE status = 'active' AND next_at < now() AND NOT EXISTS (
        SELECT 1 FROM bot_routine_firings f WHERE f.routine_id = r.id AND f.kind = 'scheduled' AND f.slot = r.next_at
    )
), receipts AS (
    SELECT s.*, r.status AS routine_status, f.turn_id, t.status AS turn_status, f.gate_command_id,
           c.status AS command_status, c.result->'gate' IS NOT NULL AS gate_result,
           f.expiry_message_id, f.expiry_alerted_at AS expiry_marked_at,
           f.notice_kind, f.notice_state, f.notice_recorded_at,
           coalesce(f.notice_event_id, t.failure_event_id, t.start_event_id) AS alert_event_id,
           coalesce(f.notice_sent_at, ev.created_at) AS alert_at,
           CASE WHEN s.status = 'expired' THEN s.at
                WHEN t.start_event_id IS NOT NULL AND t.failure_event_id IS NULL AND f.notice_event_id IS NULL THEN t.created_at
                ELSE coalesce(t.finished_at, c.finished_at, s.at, s.slot) END AS observed_at
    FROM slots s JOIN bot_routines r ON r.id = s.routine_id
    LEFT JOIN bot_routine_firings f ON f.id = s.firing_id
    LEFT JOIN commands c ON c.id = f.gate_command_id
    LEFT JOIN bot_turns t ON t.id = f.turn_id
    LEFT JOIN notification_events ev ON ev.id = coalesce(t.failure_event_id, t.start_event_id)
)
SELECT r.*, extract(epoch FROM alert_at - observed_at) AS alert_seconds,
       alert_at <= observed_at + interval '15 minutes' AS alerted_in_15m,
       notice_recorded_at <= observed_at + interval '15 minutes' AS recorded_in_15m
FROM receipts r;
