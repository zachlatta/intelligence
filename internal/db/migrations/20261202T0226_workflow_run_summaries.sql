-- Widen workflow_runs.task_summary to 280 characters so runs can carry a clear, descriptive
-- summary (copied from proposals, supplied at launch, or refined by the orchestrator), backfill
-- existing runs started from proposals, and update workflow/Grimm views so readable summaries
-- always take precedence over raw truncated prompt prefixes.

ALTER TABLE workflow_runs DROP CONSTRAINT IF EXISTS workflow_runs_task_summary_check;
ALTER TABLE workflow_runs ADD CONSTRAINT workflow_runs_task_summary_check
    CHECK (char_length(task_summary) <= 280);
COMMENT ON COLUMN workflow_runs.task_summary IS
    'Readable task summary (up to 280 characters) copied from a proposal, supplied at launch, or set by the orchestrator. Empty until available; fall back to title.';

UPDATE workflow_runs r
SET task_summary = CASE
    WHEN char_length(s.cleaned) <= 280 THEN s.cleaned
    ELSE rtrim(left(s.cleaned, 279)) || '…'
END
FROM (
    SELECT DISTINCT ON (p.started_run_id)
           p.started_run_id,
           btrim(regexp_replace(p.summary, E'[[:cntrl:][:space:]\u2028\u2029]+', ' ', 'g')) AS cleaned
    FROM workflow_proposals p
    WHERE p.started_run_id IS NOT NULL
      AND btrim(p.summary) <> ''
    ORDER BY p.started_run_id, p.created_at DESC, p.id DESC
) s
WHERE r.id = s.started_run_id
  AND r.task_summary = ''
  AND s.cleaned <> '';

CREATE OR REPLACE VIEW workflow_run_queue WITH (security_invoker = true) AS
SELECT r.id AS run_id, r.account_id, r.host, r.workflow_id,
       coalesce(
           nullif(r.task_summary, ''),
           (SELECT nullif(btrim(p.summary), '') FROM workflow_proposals p WHERE p.started_run_id = r.id ORDER BY p.created_at DESC, p.id DESC LIMIT 1),
           r.title
       ) AS title,
       row_number() OVER (PARTITION BY r.host ORDER BY
           (r.priority = 'immediate') DESC,
           (r.resume_queued_at IS NOT NULL) DESC,
           coalesce(r.resume_queued_at, r.created_at),
           r.id) AS position,
       r.queue_reason,
       coalesce(r.resume_queued_at, r.created_at) AS queued_at,
       r.priority
FROM workflow_runs r
WHERE r.status = 'queued' OR r.start_retry_queued;

CREATE OR REPLACE VIEW workflow_run_dependency_status WITH (security_invoker = true) AS
SELECT d.id,
       d.account_id,
       d.run_id,
       d.depends_on_run_id,
       d.depends_on_proposal_id,
       coalesce(d.depends_on_run_id, p.started_run_id) AS resolved_run_id,
       d.condition,
       d.overridden_at,
       d.created_at,
       CASE WHEN coalesce(d.depends_on_run_id, p.started_run_id) IS NOT NULL THEN 'run' ELSE 'proposal' END AS target_kind,
       coalesce(tr.status, p.effective_status, '') AS target_status,
       coalesce(nullif(tr.task_summary, ''), nullif(p.summary, ''), nullif(tr.title, ''), '') AS target_title,
       coalesce(tw.name, pw.name, p.before_state->>'name', '') AS target_workflow_name,
       coalesce(tr.host, nullif(p.host, ''), p.before_state->'definition'->>'host', '') AS target_host,
       coalesce(tr.repo, '') AS target_repo,
       CASE
           WHEN d.overridden_at IS NOT NULL THEN 'overridden'
           WHEN tr.id IS NOT NULL THEN
               CASE
                   WHEN tr.status = 'succeeded' THEN 'satisfied'
                   WHEN tr.status IN ('failed', 'canceled') THEN
                       CASE WHEN d.condition = 'on_any_finish' THEN 'satisfied' ELSE 'blocked' END
                   ELSE 'waiting'
               END
           WHEN p.id IS NOT NULL THEN
               CASE
                   WHEN p.effective_status IN ('rejected', 'withdrawn', 'expired', 'stale') THEN
                       CASE WHEN d.condition = 'on_any_finish' THEN 'satisfied' ELSE 'blocked' END
                   ELSE 'waiting'
               END
           ELSE 'blocked'
       END AS state
FROM workflow_run_dependencies d
LEFT JOIN workflow_proposal_status p ON p.id = d.depends_on_proposal_id
LEFT JOIN workflow_runs tr ON tr.id = coalesce(d.depends_on_run_id, p.started_run_id)
LEFT JOIN workflows tw ON tw.id = tr.workflow_id
LEFT JOIN workflows pw ON pw.id = p.workflow_id;

CREATE OR REPLACE VIEW workflow_proposal_dependency_status WITH (security_invoker = true) AS
SELECT d.id,
       d.account_id,
       d.proposal_id,
       d.depends_on_run_id,
       d.depends_on_proposal_id,
       coalesce(d.depends_on_run_id, p.started_run_id) AS resolved_run_id,
       d.condition,
       d.created_at,
       CASE WHEN coalesce(d.depends_on_run_id, p.started_run_id) IS NOT NULL THEN 'run' ELSE 'proposal' END AS target_kind,
       coalesce(tr.status, p.effective_status, '') AS target_status,
       coalesce(nullif(tr.task_summary, ''), nullif(p.summary, ''), nullif(tr.title, ''), '') AS target_title,
       coalesce(tw.name, pw.name, p.before_state->>'name', '') AS target_workflow_name,
       coalesce(tr.host, nullif(p.host, ''), p.before_state->'definition'->>'host', '') AS target_host,
       coalesce(tr.repo, '') AS target_repo,
       CASE
           WHEN tr.id IS NOT NULL THEN
               CASE
                   WHEN tr.status = 'succeeded' THEN 'satisfied'
                   WHEN tr.status IN ('failed', 'canceled') THEN
                       CASE WHEN d.condition = 'on_any_finish' THEN 'satisfied' ELSE 'blocked' END
                   ELSE 'waiting'
               END
           WHEN p.id IS NOT NULL THEN
               CASE
                   WHEN p.effective_status IN ('rejected', 'withdrawn', 'expired', 'stale') THEN
                       CASE WHEN d.condition = 'on_any_finish' THEN 'satisfied' ELSE 'blocked' END
                   ELSE 'waiting'
               END
           ELSE 'blocked'
       END AS state
FROM workflow_proposal_dependencies d
LEFT JOIN workflow_proposal_status p ON p.id = d.depends_on_proposal_id
LEFT JOIN workflow_runs tr ON tr.id = coalesce(d.depends_on_run_id, p.started_run_id)
LEFT JOIN workflows tw ON tw.id = tr.workflow_id
LEFT JOIN workflows pw ON pw.id = p.workflow_id;

CREATE OR REPLACE VIEW workflow_graph_nodes WITH (security_invoker = true) AS
SELECT n.kind, n.id, n.account_id, n.status,
       CASE
           WHEN n.kind = 'proposal' THEN 'proposal'
           WHEN n.status = 'waiting' THEN CASE n.ask_kind WHEN 'signoff' THEN 'signoff' WHEN 'secret' THEN 'secret' ELSE 'ask' END
           WHEN n.status IN ('finding_project', 'starting') THEN 'starting'
           ELSE n.status
       END AS state,
       n.title, n.workflow_id, n.workflow_name, n.host, n.repo, n.step, n.step_count, n.step_title,
       n.ask_kind, n.queue_reason, n.queue_position, n.current_activity, n.note, n.error,
       n.created_at, n.updated_at,
       coalesce(
           (SELECT jsonb_agg(jsonb_build_object(
                       'session_id', g.session_id::text,
                       'title', s.title,
                       'mode', g.mode,
                       'link_status', g.link_status,
                       'session_status', s.status
                   ) ORDER BY g.created_at, g.id)
            FROM grimm_workflow_runs g
            JOIN grimm_sessions s ON s.id = g.session_id
            WHERE g.link_status <> 'released'
              AND ((n.kind = 'run' AND (g.run_id = n.id
                                        OR g.proposal_id IN (SELECT wp.id FROM workflow_proposals wp WHERE wp.started_run_id = n.id)))
                   OR (n.kind = 'proposal' AND g.proposal_id = n.id))),
           '[]'::jsonb
       ) AS grimm_sessions,
       n.summary
FROM (
    SELECT 'run'::text AS kind,
           r.id,
           r.account_id,
           r.status,
           coalesce(nullif(r.task_summary, ''), r.title) AS title,
           r.workflow_id,
           coalesce(w.name, '') AS workflow_name,
           r.host,
           r.repo,
           r.step,
           coalesce(jsonb_array_length(v.definition->'steps'), 0) AS step_count,
           coalesce(v.definition->'steps'->r.step->>'title', '') AS step_title,
           CASE
               WHEN r.status <> 'waiting' THEN ''
               WHEN coalesce(v.definition->'steps'->r.step->>'kind', '') = 'signoff'
                    OR coalesce((v.definition->'steps'->r.step->>'requireHumanSignoff')::boolean, false) THEN 'signoff'
               WHEN EXISTS (
                   SELECT 1 FROM workflow_run_secrets sec
                   WHERE sec.run_id = r.id
                     AND sec.status = 'pending'
                     AND sec.ask_event_id = (SELECT coalesce(max(e.id), 0) FROM workflow_run_events e
                                             WHERE e.run_id = r.id AND e.kind = 'ask')
               ) THEN 'secret'
               ELSE 'clarification'
           END AS ask_kind,
           r.queue_reason,
           coalesce(q.position, 0) AS queue_position,
           r.current_activity,
           left(r.note, 600) AS note,
           left(r.error, 600) AS error,
           r.created_at,
           r.updated_at,
           r.task_summary AS summary
    FROM workflow_runs r
    LEFT JOIN workflows w ON w.id = r.workflow_id
    LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
    LEFT JOIN workflow_run_queue q ON q.run_id = r.id
    WHERE r.status IN ('waiting_dependency', 'dependency_blocked', 'queued', 'finding_project',
                       'starting', 'running', 'waiting', 'stalled')
    UNION ALL
    SELECT 'proposal'::text,
           p.id,
           p.account_id,
           p.effective_status,
           p.summary,
           p.workflow_id,
           coalesce(w.name, p.before_state->>'name', ''),
           coalesce(nullif(p.host, ''), v.definition->>'host', p.before_state->'definition'->>'host', ''),
           coalesce(p.repo, ''),
           -1,
           coalesce(jsonb_array_length(v.definition->'steps'), 0),
           '',
           '',
           '',
           0::bigint,
           '',
           left(p.input, 600),
           '',
           p.created_at,
           p.created_at,
           p.summary
    FROM workflow_proposal_status p
    LEFT JOIN workflows w ON w.id = p.workflow_id
    LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
    WHERE p.operation = 'run' AND p.effective_status = 'pending' AND p.started_run_id IS NULL
) n;

CREATE OR REPLACE VIEW grimm_workflow_run_status WITH (security_invoker = true) AS
SELECT g.proposal_id,
       g.session_id,
       g.account_id,
       g.requested_by,
       g.message_id,
       g.created_at,
       coalesce(p.workflow_id, r.workflow_id) AS workflow_id,
       coalesce(w.name, p.before_state->>'name', '') AS workflow_name,
       coalesce(r.host, nullif(p.host, ''), p.before_state->'definition'->>'host', '') AS host,
       coalesce(nullif(r.task_summary, ''), nullif(p.summary, ''), r.title, '') AS summary,
       coalesce(p.input, r.input, '') AS input,
       coalesce(p.effective_status, 'applied') AS proposal_status,
       p.decided_at,
       p.expires_at,
       coalesce(p.withdraw_reason, '') AS withdraw_reason,
       coalesce(g.run_id, p.started_run_id) AS run_id,
       coalesce(r.status, '') AS run_status,
       coalesce(r.step, -1) AS run_step,
       coalesce(nullif(r.task_summary, ''), nullif(p.summary, ''), r.title, '') AS run_title,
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
                       WHEN r.id IS NULL THEN 'pending'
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
           WHEN r.id IS NULL OR r.status <> 'waiting' THEN ''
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
             AND e.grimm_session_id = g.session_id
             AND e.kind IN ('input', 'reply', 'cancel')),
           '[]'::jsonb
       ) AS grimm_events,
       (r.id IS NOT NULL
        AND r.status = 'running'
        AND coalesce(
            (SELECT e.kind
             FROM workflow_run_events e
             WHERE e.run_id = r.id
               AND e.kind IN ('start', 'next', 'skip', 'back', 'ask', 'reply', 'done', 'fail', 'cancel')
             ORDER BY e.id DESC LIMIT 1),
            ''
        ) = 'back') AS sent_back,
       g.repo,
       coalesce(p.reject_reason, '') AS reject_reason,
       CASE
           WHEN r.id IS NULL THEN 0::bigint
           ELSE coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), 0::bigint)
       END AS ask_event_id,
       CASE
           WHEN r.id IS NULL OR r.status <> 'waiting' THEN '[]'::jsonb
           ELSE coalesce(
               (SELECT jsonb_agg(
                   jsonb_build_object(
                       'id', sec.id::text,
                       'name', sec.name,
                       'purpose', sec.purpose,
                       'username', sec.username,
                       'multiline', sec.multiline
                   ) ORDER BY sec.position, sec.id
               )
               FROM workflow_run_secrets sec
               WHERE sec.run_id = r.id
                 AND sec.status = 'pending'
                 AND sec.ask_event_id = (
                     SELECT coalesce(max(e.id), 0)
                     FROM workflow_run_events e
                     WHERE e.run_id = r.id AND e.kind = 'ask'
                 )),
               '[]'::jsonb
           )
       END AS pending_secrets,
       (SELECT jsonb_build_object(
            'id', pf.id::text,
            'summary', pf.summary,
            'input', pf.input,
            'repo', pf.repo,
            'host', pf.host,
            'recommendation', pf.recommendation,
            'note', pf.note,
            'created_at', pf.created_at
        )
        FROM grimm_workflow_prefills pf
        WHERE pf.session_id = g.session_id
          AND pf.proposal_id = g.proposal_id
          AND pf.target_kind = 'proposal'
          AND pf.status = 'pending'
        ORDER BY pf.created_at DESC LIMIT 1) AS proposal_prefill,
       CASE
           WHEN r.id IS NULL OR r.status <> 'waiting' THEN NULL
           ELSE (SELECT jsonb_build_object(
                     'id', pf.id::text,
                     'ask_event_id', pf.ask_event_id,
                     'reply_text', pf.reply_text,
                     'recommendation', pf.recommendation,
                     'note', pf.note,
                     'created_at', pf.created_at
                 )
                 FROM grimm_workflow_prefills pf
                 WHERE pf.session_id = g.session_id
                   AND (pf.run_id = r.id OR (pf.run_id IS NULL AND pf.proposal_id = g.proposal_id))
                   AND pf.target_kind = 'ask'
                   AND pf.status = 'pending'
                   AND pf.ask_event_id = coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), 0::bigint)
                 ORDER BY pf.created_at DESC LIMIT 1)
       END AS ask_prefill,
       CASE
           WHEN r.id IS NOT NULL THEN coalesce(
               (SELECT jsonb_agg(
                   jsonb_build_object(
                       'id', coalesce(ds.resolved_run_id::text, ds.depends_on_proposal_id::text),
                       'kind', ds.target_kind,
                       'run_id', coalesce(ds.resolved_run_id::text, ''),
                       'proposal_id', coalesce(ds.depends_on_proposal_id::text, ''),
                       'condition', ds.condition,
                       'state', ds.state,
                       'status', ds.target_status,
                       'title', ds.target_title,
                       'workflow_name', ds.target_workflow_name
                   ) ORDER BY ds.id
               )
               FROM workflow_run_dependency_status ds
               WHERE ds.run_id = r.id),
               '[]'::jsonb
           )
           ELSE coalesce(
               (SELECT jsonb_agg(
                   jsonb_build_object(
                       'id', coalesce(ds.resolved_run_id::text, ds.depends_on_proposal_id::text),
                       'kind', ds.target_kind,
                       'run_id', coalesce(ds.resolved_run_id::text, ''),
                       'proposal_id', coalesce(ds.depends_on_proposal_id::text, ''),
                       'condition', ds.condition,
                       'state', ds.state,
                       'status', ds.target_status,
                       'title', ds.target_title,
                       'workflow_name', ds.target_workflow_name
                   ) ORDER BY ds.id
               )
               FROM workflow_proposal_dependency_status ds
               WHERE ds.proposal_id = g.proposal_id),
               '[]'::jsonb
           )
       END AS dependencies,
       coalesce(
           (SELECT jsonb_agg(dep_obj ORDER BY dep_obj->>'created_at', dep_obj->>'id')
            FROM (
                SELECT jsonb_build_object(
                    'id', dr.id::text,
                    'kind', 'run',
                    'status', dr.status,
                    'title', coalesce(nullif(dr.task_summary, ''), dr.title),
                    'condition', d.condition,
                    'created_at', dr.created_at
                ) AS dep_obj
                FROM workflow_run_dependencies d
                JOIN workflow_runs dr ON dr.id = d.run_id
                WHERE (r.id IS NOT NULL AND d.depends_on_run_id = r.id)
                   OR d.depends_on_proposal_id = g.proposal_id
                UNION ALL
                SELECT jsonb_build_object(
                    'id', dp.id::text,
                    'kind', 'proposal',
                    'status', dp.effective_status,
                    'title', dp.summary,
                    'condition', pd.condition,
                    'created_at', dp.created_at
                ) AS dep_obj
                FROM workflow_proposal_dependencies pd
                JOIN workflow_proposal_status dp ON dp.id = pd.proposal_id
                WHERE dp.started_run_id IS NULL
                  AND ((r.id IS NOT NULL AND pd.depends_on_run_id = r.id)
                       OR pd.depends_on_proposal_id = g.proposal_id)
            ) sub),
           '[]'::jsonb
       ) AS dependents,
       g.id AS link_id,
       g.mode,
       g.link_status,
       g.link_reason,
       g.steer_message_id,
       g.link_decided_at,
       g.link_updated_at,
       (g.link_status = 'active' AND g.mode IN ('requested', 'steer')) AS can_steer,
       holder.session_id AS steer_holder_session_id,
       coalesce(holder.title, '') AS steer_holder_title,
       holder.mode AS steer_holder_mode,
       coalesce(p.secret_slots, '[]'::jsonb) AS secret_slots
FROM grimm_workflow_runs g
LEFT JOIN workflow_proposal_status p ON p.id = g.proposal_id
LEFT JOIN workflow_runs r ON r.id = coalesce(g.run_id, p.started_run_id)
LEFT JOIN workflows w ON w.id = coalesce(p.workflow_id, r.workflow_id)
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
LEFT JOIN LATERAL (
    SELECT h.session_id, hs.title, h.mode
    FROM grimm_workflow_runs h
    LEFT JOIN workflow_proposals hp ON hp.id = h.proposal_id
    LEFT JOIN grimm_sessions hs ON hs.id = h.session_id
    WHERE r.id IS NOT NULL
      AND h.id <> g.id
      AND coalesce(h.run_id, hp.started_run_id) = r.id
      AND h.link_status = 'active'
      AND h.mode IN ('requested', 'steer')
    ORDER BY h.id
    LIMIT 1
) holder ON true;
