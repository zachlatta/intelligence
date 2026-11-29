-- Grimm run links: a Grimm session can link to a workflow run it did not propose.
-- grimm_workflow_runs gets a surrogate key, a nullable proposal_id, a run_id, a mode
-- (requested: the session proposed it; watch: read-only tracking; steer: may send input and
-- cancel) and a link_status (pending, active, denied, released). At most one active link may
-- steer a run (the requesting session counts until it is released or taken over).

ALTER TABLE grimm_workflow_runs DROP CONSTRAINT grimm_workflow_runs_pkey;
ALTER TABLE grimm_workflow_runs ADD COLUMN id bigint GENERATED ALWAYS AS IDENTITY;
ALTER TABLE grimm_workflow_runs ADD PRIMARY KEY (id);
ALTER TABLE grimm_workflow_runs ALTER COLUMN proposal_id DROP NOT NULL;
CREATE UNIQUE INDEX grimm_workflow_runs_proposal ON grimm_workflow_runs (proposal_id) WHERE proposal_id IS NOT NULL;

ALTER TABLE grimm_workflow_runs
    ADD COLUMN run_id uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    ADD COLUMN mode text NOT NULL DEFAULT 'requested' CHECK (mode IN ('requested', 'watch', 'steer')),
    ADD COLUMN link_status text NOT NULL DEFAULT 'active' CHECK (link_status IN ('pending', 'active', 'denied', 'released')),
    ADD COLUMN link_reason text NOT NULL DEFAULT '',
    ADD COLUMN steer_message_id bigint REFERENCES grimm_messages(id) ON DELETE SET NULL,
    ADD COLUMN link_decided_at timestamptz,
    ADD COLUMN link_updated_at timestamptz NOT NULL DEFAULT now(),
    ADD CONSTRAINT grimm_workflow_runs_target CHECK (proposal_id IS NOT NULL OR run_id IS NOT NULL);

COMMENT ON COLUMN grimm_workflow_runs.id IS 'Surrogate key of the session-to-run link (ctl attach and the approval routes name it)';
COMMENT ON COLUMN grimm_workflow_runs.run_id IS 'The linked run: set when the session tracks or steers a run, or once its own proposal starts one';
COMMENT ON COLUMN grimm_workflow_runs.mode IS 'requested (this session proposed the run), watch (read-only track) or steer (may send input and cancel)';
COMMENT ON COLUMN grimm_workflow_runs.link_status IS 'pending (steer awaiting the human), active, denied (steer refused; still tracked read-only) or released (untracked)';
COMMENT ON COLUMN grimm_workflow_runs.link_reason IS 'Why the manager asked to steer the run';
COMMENT ON COLUMN grimm_workflow_runs.steer_message_id IS 'The thread card of the newest steer request';

UPDATE grimm_workflow_runs g SET run_id = p.started_run_id
FROM workflow_proposals p
WHERE p.id = g.proposal_id AND p.started_run_id IS NOT NULL;

CREATE UNIQUE INDEX grimm_workflow_runs_session_run ON grimm_workflow_runs (session_id, run_id) WHERE run_id IS NOT NULL;
-- One steerer per run: the requesting session or the session the human approved to steer.
CREATE UNIQUE INDEX grimm_workflow_runs_one_steerer ON grimm_workflow_runs (run_id)
    WHERE run_id IS NOT NULL AND link_status = 'active' AND mode IN ('requested', 'steer');
CREATE INDEX grimm_workflow_runs_run ON grimm_workflow_runs (run_id) WHERE run_id IS NOT NULL;

-- Prefills already key by session and run (20261129T1817), so a tracked run's ask prefill needs
-- nothing new here.

-- grimm_session_workflow_items reads grimm_workflow_run_status; rebuild both. The run status view
-- keeps every column (proposal_id is null for a tracked run, whose proposal_status reads 'applied')
-- and adds the link's own columns and the run's current steerer at the end.
DROP VIEW grimm_session_workflow_items;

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
       coalesce(p.summary, nullif(r.task_summary, ''), r.title, '') AS summary,
       coalesce(p.input, r.input, '') AS input,
       coalesce(p.effective_status, 'applied') AS proposal_status,
       p.decided_at,
       p.expires_at,
       coalesce(p.withdraw_reason, '') AS withdraw_reason,
       coalesce(g.run_id, p.started_run_id) AS run_id,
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
       holder.mode AS steer_holder_mode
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

-- Every workflow item a Grimm session shows: runs it requested (source 'session'), runs it tracks
-- or asked to steer until it releases them (source 'tracked'), and external proposals and runs
-- attached or prefilled in it (source 'attached') that are not one of its links already. The
-- link columns are null on attached rows.
CREATE VIEW grimm_session_workflow_items WITH (security_invoker = true) AS
SELECT s.proposal_id,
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
       s.sent_back,
       s.repo,
       s.reject_reason,
       s.ask_event_id,
       s.pending_secrets,
       s.proposal_prefill,
       s.ask_prefill,
       coalesce(s.proposal_id::text, s.run_id::text) AS item_key,
       CASE WHEN s.mode = 'requested' THEN 'session' ELSE 'tracked' END AS source,
       coalesce(p.operation, '') AS proposal_operation,
       s.link_id,
       s.mode,
       s.link_status,
       s.link_reason,
       s.steer_message_id,
       s.can_steer,
       s.steer_holder_session_id,
       s.steer_holder_title
FROM grimm_workflow_run_status s
LEFT JOIN workflow_proposals p ON p.id = s.proposal_id
WHERE s.mode = 'requested' OR s.link_status <> 'released'

UNION ALL

SELECT a.proposal_id,
       a.session_id,
       a.account_id,
       a.attached_by AS requested_by,
       NULL::bigint AS message_id,
       a.created_at,
       coalesce(r.workflow_id, p.workflow_id) AS workflow_id,
       coalesce(w.name, p.before_state->>'name', p.proposed_state->>'name', '') AS workflow_name,
       coalesce(r.host, nullif(p.host, ''), p.before_state->'definition'->>'host', p.proposed_state->'definition'->>'host', '') AS host,
       coalesce(p.summary, r.title, '') AS summary,
       coalesce(p.input, r.input, '') AS input,
       coalesce(p.effective_status, '') AS proposal_status,
       p.decided_at,
       p.expires_at,
       coalesce(p.withdraw_reason, '') AS withdraw_reason,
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
                   'index', (st.ord - 1)::int,
                   'id', coalesce(st.elem->>'id', ''),
                   'title', coalesce(st.elem->>'title', ''),
                   'kind', coalesce(st.elem->>'kind', 'step'),
                   'outcome', CASE
                       WHEN r.id IS NULL THEN 'pending'
                       WHEN r.status = 'succeeded' THEN 'passed'
                       WHEN (st.ord - 1) < r.step THEN
                           coalesce((SELECT CASE e.kind WHEN 'skip' THEN 'skipped' ELSE 'passed' END
                                     FROM workflow_run_events e
                                     WHERE e.run_id = r.id AND e.step = (st.ord - 1) AND e.kind IN ('next', 'skip', 'done')
                                     ORDER BY e.id DESC LIMIT 1), 'passed')
                       WHEN (st.ord - 1) = r.step THEN
                           CASE
                               WHEN r.status = 'waiting' THEN 'waiting'
                               WHEN r.status = 'failed' THEN 'failed'
                               WHEN r.status = 'canceled' THEN 'canceled'
                               WHEN r.status = 'stalled' THEN 'stalled'
                               ELSE 'current'
                           END
                       ELSE 'pending'
                   END
               ) ORDER BY st.ord
           )
           FROM jsonb_array_elements(coalesce(v.definition->'steps', '[]'::jsonb)) WITH ORDINALITY AS st(elem, ord)),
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
             AND e.grimm_session_id = a.session_id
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
       coalesce(orig.repo, r.repo, '') AS repo,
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
       CASE
           WHEN a.proposal_id IS NULL THEN NULL
           ELSE (SELECT jsonb_build_object(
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
                 WHERE pf.session_id = a.session_id
                   AND pf.proposal_id = a.proposal_id
                   AND pf.target_kind = 'proposal'
                   AND pf.status = 'pending'
                 ORDER BY pf.created_at DESC LIMIT 1)
       END AS proposal_prefill,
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
                 WHERE pf.session_id = a.session_id
                   AND (pf.run_id = r.id OR (pf.run_id IS NULL AND a.proposal_id IS NOT NULL AND pf.proposal_id = a.proposal_id))
                   AND pf.target_kind = 'ask'
                   AND pf.status = 'pending'
                   AND pf.ask_event_id = coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), 0::bigint)
                 ORDER BY pf.created_at DESC LIMIT 1)
       END AS ask_prefill,
       coalesce(a.proposal_id::text, a.run_id::text) AS item_key,
       'attached'::text AS source,
       coalesce(p.operation, '') AS proposal_operation,
       NULL::bigint AS link_id,
       NULL::text AS mode,
       NULL::text AS link_status,
       NULL::text AS link_reason,
       NULL::bigint AS steer_message_id,
       false AS can_steer,
       NULL::uuid AS steer_holder_session_id,
       NULL::text AS steer_holder_title
FROM grimm_workflow_attachments a
LEFT JOIN workflow_proposal_status p ON p.id = a.proposal_id
LEFT JOIN workflow_runs r ON r.id = coalesce(a.run_id, p.started_run_id)
LEFT JOIN workflows w ON w.id = coalesce(r.workflow_id, p.workflow_id)
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
LEFT JOIN grimm_workflow_runs orig ON orig.proposal_id = a.proposal_id
WHERE NOT EXISTS (
    SELECT 1 FROM grimm_workflow_runs g
    LEFT JOIN workflow_proposals gp ON gp.id = g.proposal_id
    WHERE g.session_id = a.session_id
      AND ((a.proposal_id IS NOT NULL AND g.proposal_id = a.proposal_id)
           OR (r.id IS NOT NULL AND coalesce(g.run_id, gp.started_run_id) = r.id
               AND (g.mode = 'requested' OR g.link_status <> 'released')))
);

COMMENT ON VIEW grimm_session_workflow_items IS 'All workflow proposals and runs visible in a Grimm session: its own requests, the runs it tracks or steers (until released), and external account items attached or prefilled in it';
