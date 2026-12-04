-- Live visibility and low-noise nudges for Grimm sessions.
--
-- grimm_workflow_runs.moved_at / stall_notified_at: when the supervisor last saw a linked run move
-- (a status or step change) and when it last woke the manager because the run had not moved for
-- grimm.StallAfter; cleared again on the next movement, so it wakes once per stall.
-- grimm_workers.quiet_notified_at: when the supervisor woke the worker's parent because the
-- worker's turn had run for grimm.QuietWorkerAfter with no transcript entry or bus post; once per turn.
ALTER TABLE grimm_workflow_runs
    ADD COLUMN moved_at timestamptz,
    ADD COLUMN stall_notified_at timestamptz;
COMMENT ON COLUMN grimm_workflow_runs.moved_at IS 'When the Grimm supervisor last saw the linked run change status or step (NULL until it first looks)';
COMMENT ON COLUMN grimm_workflow_runs.stall_notified_at IS 'When the Grimm supervisor woke the manager because the run had not moved for 45 minutes; NULL again once it moves';

ALTER TABLE grimm_workers
    ADD COLUMN quiet_notified_at timestamptz;
COMMENT ON COLUMN grimm_workers.quiet_notified_at IS 'When the Grimm supervisor woke this worker''s parent because its turn had run 6 minutes with no transcript entry or bus post; once per turn (turn_at)';

-- What the Grimm chat header's Now running bar shows: one row per working worker and per unfinished
-- linked workflow run of an active session. A run's ETA is workflow_run_activity's display-safe one.
CREATE VIEW grimm_now_running WITH (security_invoker = true) AS
SELECT w.session_id,
       w.account_id,
       'worker'::text AS kind,
       w.name AS item_key,
       w.name AS title,
       w.role,
       w.status,
       w.host,
       NULL::uuid AS run_id,
       w.turn_at AS since,
       NULL::integer AS step,
       NULL::integer AS step_count,
       ''::text AS step_title,
       NULL::timestamptz AS step_since,
       NULL::timestamptz AS eta,
       false AS eta_estimated,
       ''::text AS wait_kind,
       ''::text AS wait_reason
FROM grimm_workers w
JOIN grimm_sessions gs ON gs.id = w.session_id AND gs.status = 'active'
WHERE w.status IN ('starting', 'running')

UNION ALL

SELECT s.session_id,
       s.account_id,
       'run'::text AS kind,
       s.run_id::text AS item_key,
       coalesce(nullif(r.task_summary, ''), nullif(s.run_title, ''), nullif(s.summary, ''), s.workflow_name) AS title,
       ''::text AS role,
       s.run_status AS status,
       r.host,
       s.run_id,
       coalesce(r.launched_at, r.created_at) AS since,
       CASE WHEN s.run_step >= 0 THEN s.run_step + 1 END AS step,
       s.step_count,
       s.step_title,
       (SELECT max(e.at) FROM workflow_run_events e
        WHERE e.run_id = r.id AND e.kind IN ('workspace', 'next', 'skip', 'back')) AS step_since,
       a.activity_eta AS eta,
       coalesce(a.activity_eta_estimated, false) AS eta_estimated,
       CASE
           WHEN s.run_status IN ('queued', 'waiting_dependency', 'dependency_blocked', 'waiting', 'stalled', 'finding_project')
               THEN s.run_status
           ELSE ''
       END AS wait_kind,
       CASE
           WHEN s.run_status = 'queued' THEN s.queue_reason
           WHEN s.run_status IN ('waiting_dependency', 'dependency_blocked') THEN coalesce(
               (SELECT 'waiting on ' || string_agg(coalesce(nullif(dr.task_summary, ''), dr.title) || ' (' || dr.status || ')', ', ' ORDER BY dr.created_at)
                FROM workflow_run_dependencies d
                JOIN workflow_runs dr ON dr.id = d.depends_on_run_id
                WHERE d.run_id = r.id AND d.overridden_at IS NULL
                  AND dr.status NOT IN ('succeeded', 'failed', 'canceled')),
               nullif(s.queue_reason, ''),
               'waiting on a dependency')
           WHEN s.run_status = 'waiting' THEN coalesce(nullif(a.activity_waiting_on, ''), 'waiting on Zach')
           WHEN s.run_status = 'stalled' THEN s.run_error
           ELSE coalesce(a.activity_waiting_on, '')
       END AS wait_reason
FROM grimm_workflow_run_status s
JOIN grimm_sessions gs ON gs.id = s.session_id AND gs.status = 'active'
JOIN workflow_runs r ON r.id = s.run_id
LEFT JOIN workflow_run_activity a ON a.run_id = r.id
WHERE s.link_status <> 'released'
  AND r.status NOT IN ('succeeded', 'failed', 'canceled');
COMMENT ON VIEW grimm_now_running IS 'Per active Grimm session: its working workers and unfinished linked workflow runs (step, elapsed, display-safe ETA, queue or dependency wait), for the chat header''s Now running bar';

-- Whether a message sent to an active Grimm session reaches its manager now, for the chat's
-- reconnect banner: host_offline (the host holds no stream to the server), paseo_down (the host is
-- up but not connected to its Paseo daemon), reconnecting (the manager's Paseo agent is being
-- resumed), retrying (a start or a delivery failed and Grimm is trying again), else ok.
-- queued_messages counts the human's messages that have not reached the manager yet (not sent, or
-- in a send_message the host has not run).
CREATE VIEW grimm_session_connection WITH (security_invoker = true) AS
SELECT s.id AS session_id,
       s.account_id,
       s.host,
       CASE
           WHEN h.name IS NULL OR NOT h.online THEN 'host_offline'
           WHEN NOT h.connected THEN 'paseo_down'
           WHEN m.status = 'live' AND m.resume_command_id IS NOT NULL THEN 'reconnecting'
           WHEN m.status = 'failed' AND q.waiting > 0 THEN 'retrying'
           WHEN q.retrying > 0 THEN 'retrying'
           ELSE 'ok'
       END AS state,
       coalesce(h.availability, 'offline') AS host_availability,
       coalesce(h.paseo_error, '') AS paseo_error,
       q.waiting AS queued_messages
FROM grimm_sessions s
LEFT JOIN host_status h ON h.name = s.host
LEFT JOIN LATERAL (
    SELECT gm.status, gm.resume_command_id FROM grimm_managers gm
    WHERE gm.session_id = s.id ORDER BY gm.epoch DESC LIMIT 1
) m ON true
CROSS JOIN LATERAL (
    SELECT count(*) FILTER (WHERE hm.delivered_at IS NULL
                               OR EXISTS (SELECT 1 FROM commands c WHERE c.id = hm.command_id AND c.status IN ('queued', 'sent')))::int AS waiting,
           count(*) FILTER (WHERE hm.delivered_at IS NULL
                               AND coalesce((hm.data->>'delivery_attempts')::int, 0) > 0)::int AS retrying
    FROM grimm_messages hm
    WHERE hm.session_id = s.id AND hm.kind = 'human'
      AND coalesce((hm.data->>'undelivered')::boolean, false) = false
) q
WHERE s.status = 'active';
COMMENT ON VIEW grimm_session_connection IS 'Per active Grimm session: whether its host, Paseo and manager can take a message now (host_offline, paseo_down, reconnecting, retrying or ok) and how many of the human''s messages are queued, for the chat''s reconnect banner';
