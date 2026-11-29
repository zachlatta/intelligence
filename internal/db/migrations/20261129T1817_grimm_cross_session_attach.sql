-- Allow any Grimm session to attach and prefill any pending workflow proposal
-- or waiting workflow run belonging to the same account, whatever session or
-- workflow created it.

CREATE TABLE grimm_workflow_attachments (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    session_id  uuid NOT NULL REFERENCES grimm_sessions(id) ON DELETE CASCADE,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    proposal_id uuid REFERENCES workflow_proposals(id) ON DELETE CASCADE,
    run_id      uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    attached_by text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    CHECK (proposal_id IS NOT NULL OR run_id IS NOT NULL)
);

COMMENT ON TABLE grimm_workflow_attachments IS 'External workflow proposals or runs attached to a Grimm session for inline human review/action';

CREATE UNIQUE INDEX grimm_workflow_attachments_session_proposal
    ON grimm_workflow_attachments (session_id, proposal_id)
    WHERE proposal_id IS NOT NULL;
CREATE UNIQUE INDEX grimm_workflow_attachments_session_run
    ON grimm_workflow_attachments (session_id, run_id)
    WHERE run_id IS NOT NULL;
CREATE INDEX grimm_workflow_attachments_proposal
    ON grimm_workflow_attachments (proposal_id)
    WHERE proposal_id IS NOT NULL;
CREATE INDEX grimm_workflow_attachments_run
    ON grimm_workflow_attachments (run_id)
    WHERE run_id IS NOT NULL;

ALTER TABLE grimm_workflow_attachments ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON grimm_workflow_attachments FOR SELECT USING (account_id = current_account_id());

-- Broaden grimm_workflow_prefills so prefills can target any account proposal
-- (not only grimm_workflow_runs) or any waiting workflow run (even one without a proposal).
ALTER TABLE grimm_workflow_prefills
    DROP CONSTRAINT grimm_workflow_prefills_proposal_id_fkey;

ALTER TABLE grimm_workflow_prefills
    ALTER COLUMN proposal_id DROP NOT NULL;

ALTER TABLE grimm_workflow_prefills
    ADD CONSTRAINT grimm_workflow_prefills_proposal_id_fkey
        FOREIGN KEY (proposal_id) REFERENCES workflow_proposals(id) ON DELETE CASCADE;

ALTER TABLE grimm_workflow_prefills
    ADD COLUMN run_id uuid REFERENCES workflow_runs(id) ON DELETE CASCADE;

COMMENT ON COLUMN grimm_workflow_prefills.run_id IS 'Workflow run targeted by an ask prefill (set for all waiting-ask prefills, including runs without a proposal)';

UPDATE grimm_workflow_prefills pf
SET run_id = p.started_run_id
FROM workflow_proposals p
WHERE pf.proposal_id = p.id
  AND pf.target_kind = 'ask'
  AND pf.run_id IS NULL
  AND p.started_run_id IS NOT NULL;

ALTER TABLE grimm_workflow_prefills
    ADD CONSTRAINT grimm_workflow_prefills_target_check
        CHECK (
            (target_kind = 'proposal' AND proposal_id IS NOT NULL)
            OR (target_kind = 'ask' AND (run_id IS NOT NULL OR proposal_id IS NOT NULL))
        );

CREATE INDEX grimm_workflow_prefills_session_proposal
    ON grimm_workflow_prefills (session_id, proposal_id, target_kind, created_at DESC)
    WHERE proposal_id IS NOT NULL;
CREATE INDEX grimm_workflow_prefills_session_run
    ON grimm_workflow_prefills (session_id, run_id, target_kind, ask_event_id, created_at DESC)
    WHERE run_id IS NOT NULL;

-- Scope prefills to g.session_id and match ask prefills by run_id as well as proposal_id.
-- Drop first: on a database where 20261129T1821_workflow_dependencies already ran, the view has
-- dependencies/dependents columns this definition lacks, and CREATE OR REPLACE cannot drop columns
-- (SQLSTATE 42P16). 20261129T2139_grimm_run_status_restore_dependencies adds them back.
DROP VIEW IF EXISTS grimm_workflow_run_status;
CREATE VIEW grimm_workflow_run_status WITH (security_invoker = true) AS
SELECT g.proposal_id,
       g.session_id,
       g.account_id,
       g.requested_by,
       g.message_id,
       g.created_at,
       p.workflow_id,
       coalesce(w.name, p.before_state->>'name', '') AS workflow_name,
       coalesce(r.host, nullif(p.host, ''), p.before_state->'definition'->>'host', '') AS host,
       p.summary,
       p.input,
       p.effective_status AS proposal_status,
       p.decided_at,
       p.expires_at,
       p.withdraw_reason,
       p.started_run_id AS run_id,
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
       p.reject_reason,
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
       END AS ask_prefill
FROM grimm_workflow_runs g
JOIN workflow_proposal_status p ON p.id = g.proposal_id
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_runs r ON r.id = p.started_run_id
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version;

-- Unified view of every workflow item visible in a Grimm session: both runs requested by the
-- session itself (source='session') and external proposals/runs attached or prefilled in it
-- (source='attached'). Readable via /api/sql with RLS enforced via security_invoker.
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
       s.proposal_id::text AS item_key,
       'session'::text AS source,
       p.operation AS proposal_operation
FROM grimm_workflow_run_status s
JOIN workflow_proposals p ON p.id = s.proposal_id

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
       coalesce(p.operation, '') AS proposal_operation
FROM grimm_workflow_attachments a
LEFT JOIN workflow_proposal_status p ON p.id = a.proposal_id
LEFT JOIN workflow_runs r ON r.id = coalesce(a.run_id, p.started_run_id)
LEFT JOIN workflows w ON w.id = coalesce(r.workflow_id, p.workflow_id)
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
LEFT JOIN grimm_workflow_runs orig ON orig.proposal_id = a.proposal_id
WHERE NOT (
    a.proposal_id IS NOT NULL
    AND EXISTS (
        SELECT 1 FROM grimm_workflow_runs g
        WHERE g.session_id = a.session_id AND g.proposal_id = a.proposal_id
    )
);

COMMENT ON VIEW grimm_session_workflow_items IS 'All workflow proposals and runs visible in a Grimm session: session-created requests plus external account items attached or prefilled in this session';
