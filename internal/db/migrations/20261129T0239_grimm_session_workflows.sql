-- Grimm session workflows view: combines workflow runs and proposals requested by a Grimm session
-- (grimm_workflow_run_status) with workflow runs the session interacted with via workflow_run_events
-- (grimm_session_id), deduplicated per session and run, and adds sent_back status.

CREATE INDEX workflow_run_events_by_grimm_session
    ON workflow_run_events (grimm_session_id, run_id)
    WHERE grimm_session_id IS NOT NULL;

CREATE VIEW grimm_session_workflows WITH (security_invoker = true) AS
SELECT 'requested'::text AS link_kind,
       s.proposal_id,
       s.session_id,
       s.account_id,
       s.requested_by,
       s.message_id,
       s.created_at,
       s.workflow_id,
       s.workflow_name,
       s.host,
       s.summary,
       s.input,
       s.proposal_status,
       s.decided_at,
       s.expires_at,
       s.withdraw_reason,
       s.run_id,
       s.run_status,
       s.run_step,
       s.run_title,
       s.run_note,
       s.run_error,
       s.waiting_on,
       s.run_created_at,
       s.run_updated_at,
       s.run_finished_at,
       s.step_count,
       s.step_id,
       s.step_title,
       s.step_kind,
       s.require_human_signoff,
       s.steps,
       s.queue_reason,
       s.ask_kind,
       s.last_back_event_id,
       s.last_back_reason,
       s.last_back_step,
       s.last_back_to_step,
       s.done_summary,
       s.deliverables,
       s.grimm_events,
       (s.run_id IS NOT NULL
        AND s.run_status = 'running'
        AND coalesce(
            (SELECT e.kind
             FROM workflow_run_events e
             WHERE e.run_id = s.run_id
               AND e.kind IN ('start', 'next', 'skip', 'back', 'ask', 'reply', 'done', 'fail', 'cancel')
             ORDER BY e.id DESC LIMIT 1),
            ''
        ) = 'back') AS sent_back
FROM grimm_workflow_run_status s

UNION ALL

SELECT 'interacted'::text AS link_kind,
       NULL::uuid AS proposal_id,
       gr.session_id,
       r.account_id,
       ''::text AS requested_by,
       NULL::bigint AS message_id,
       gr.first_interacted_at AS created_at,
       r.workflow_id,
       coalesce(w.name, '') AS workflow_name,
       coalesce(r.host, '') AS host,
       coalesce(r.title, '') AS summary,
       coalesce(r.input, '') AS input,
       ''::text AS proposal_status,
       NULL::timestamptz AS decided_at,
       NULL::timestamptz AS expires_at,
       ''::text AS withdraw_reason,
       r.id AS run_id,
       coalesce(r.status, '') AS run_status,
       coalesce(r.step, -1) AS run_step,
       coalesce(r.title, '') AS run_title,
       coalesce(r.note, '') AS run_note,
       coalesce(r.error, '') AS run_error,
       coalesce(r.activity_waiting_on, '') AS waiting_on,
       r.created_at AS run_created_at,
       r.updated_at AS run_updated_at,
       r.finished_at AS run_finished_at,
       coalesce(jsonb_array_length(v.definition->'steps'), 0) AS step_count,
       coalesce(v.definition->'steps'->r.step->>'id', '') AS step_id,
       coalesce(v.definition->'steps'->r.step->>'title', '') AS step_title,
       coalesce(v.definition->'steps'->r.step->>'kind', '') AS step_kind,
       coalesce((v.definition->'steps'->r.step->>'requireHumanSignoff')::boolean, false) AS require_human_signoff,
       coalesce(
           (SELECT jsonb_agg(
               jsonb_build_object(
                   'index', (s.ord - 1)::int,
                   'id', coalesce(s.elem->>'id', ''),
                   'title', coalesce(s.elem->>'title', ''),
                   'kind', coalesce(s.elem->>'kind', 'step'),
                   'outcome', CASE
                       WHEN r.status = 'succeeded' THEN 'passed'
                       WHEN (s.ord - 1) < r.step THEN
                           coalesce((SELECT CASE e.kind WHEN 'skip' THEN 'skipped' ELSE 'passed' END
                                     FROM workflow_run_events e
                                     WHERE e.run_id = r.id AND e.step = (s.ord - 1) AND e.kind IN ('next', 'skip', 'done')
                                     ORDER BY e.id DESC LIMIT 1), 'passed')
                       WHEN (s.ord - 1) = r.step THEN
                           CASE
                               WHEN r.status = 'waiting' THEN 'waiting'
                               WHEN r.status = 'failed' THEN 'failed'
                               WHEN r.status = 'canceled' THEN 'canceled'
                               WHEN r.status = 'stalled' THEN 'stalled'
                               ELSE 'current'
                           END
                       ELSE 'pending'
                   END
               ) ORDER BY s.ord
           )
           FROM jsonb_array_elements(coalesce(v.definition->'steps', '[]'::jsonb)) WITH ORDINALITY AS s(elem, ord)),
           '[]'::jsonb
       ) AS steps,
       coalesce(r.queue_reason, '') AS queue_reason,
       CASE
           WHEN r.status <> 'waiting' THEN ''
           WHEN coalesce(v.definition->'steps'->r.step->>'kind', '') = 'signoff'
                OR coalesce((v.definition->'steps'->r.step->>'requireHumanSignoff')::boolean, false) THEN 'signoff'
           WHEN EXISTS (
               SELECT 1 FROM workflow_run_secrets sec
               WHERE sec.run_id = r.id
                 AND sec.status = 'pending'
                 AND sec.ask_event_id = (
                     SELECT coalesce(max(e.id), 0)
                     FROM workflow_run_events e
                     WHERE e.run_id = r.id AND e.kind = 'ask'
                 )
           ) THEN 'secret'
           ELSE 'clarification'
       END AS ask_kind,
       coalesce(
           (SELECT e.id FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'back' ORDER BY e.id DESC LIMIT 1),
           0
       ) AS last_back_event_id,
       coalesce(
           (SELECT e.text FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'back' ORDER BY e.id DESC LIMIT 1),
           ''
       ) AS last_back_reason,
       coalesce(
           (SELECT e.step FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'back' ORDER BY e.id DESC LIMIT 1),
           -1
       ) AS last_back_step,
       coalesce(
           (SELECT e.to_step FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'back' ORDER BY e.id DESC LIMIT 1),
           -1
       ) AS last_back_to_step,
       CASE
           WHEN r.status = 'succeeded' THEN
               coalesce(
                   (SELECT e.text FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind IN ('done', 'next') ORDER BY e.id DESC LIMIT 1),
                   ''
               )
           ELSE ''
       END AS done_summary,
       coalesce(
           (SELECT jsonb_agg(e.text ORDER BY e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'claim' AND e.text <> ''),
           '[]'::jsonb
       ) AS deliverables,
       coalesce(
           (SELECT jsonb_agg(
               jsonb_build_object(
                   'id', e.id,
                   'kind', e.kind,
                   'step', e.step,
                   'text', e.text,
                   'at', e.at
               ) ORDER BY e.id
           )
           FROM workflow_run_events e
           WHERE e.run_id = r.id
             AND e.grimm_session_id = gr.session_id
             AND e.kind IN ('input', 'reply', 'cancel')),
           '[]'::jsonb
       ) AS grimm_events,
       (r.status = 'running'
        AND coalesce(
            (SELECT e.kind
             FROM workflow_run_events e
             WHERE e.run_id = r.id
               AND e.kind IN ('start', 'next', 'skip', 'back', 'ask', 'reply', 'done', 'fail', 'cancel')
             ORDER BY e.id DESC LIMIT 1),
            ''
        ) = 'back') AS sent_back
FROM (
    SELECT e.grimm_session_id AS session_id,
           e.run_id,
           min(e.at) AS first_interacted_at
    FROM workflow_run_events e
    WHERE e.grimm_session_id IS NOT NULL
    GROUP BY e.grimm_session_id, e.run_id
) gr
JOIN workflow_runs r ON r.id = gr.run_id
LEFT JOIN workflows w ON w.id = r.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
WHERE NOT EXISTS (
    SELECT 1
    FROM grimm_workflow_runs g
    JOIN workflow_proposals p ON p.id = g.proposal_id
    WHERE g.session_id = gr.session_id
      AND p.started_run_id = gr.run_id
);

COMMENT ON VIEW grimm_session_workflows IS 'All workflow runs and proposals linked to a Grimm session: ones requested by the session and ones the session interacted with via workflow_run_events';
