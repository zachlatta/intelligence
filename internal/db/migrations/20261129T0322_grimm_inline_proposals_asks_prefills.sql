-- Support inline proposal editing (repo/host/summary/brief), proposal deny reasons,
-- inline workflow asks (clarification, sign-off, secrets), and Grimm prefills (suggestions
-- Zach can accept/edit/dismiss; never auto-executed by Grimm).

ALTER TABLE workflow_proposals
    ADD COLUMN reject_reason text NOT NULL DEFAULT '';

COMMENT ON COLUMN workflow_proposals.reject_reason IS 'Optional reason recorded when the account owner rejects/denies a proposal';

ALTER TABLE grimm_workflow_runs
    ADD COLUMN repo text NOT NULL DEFAULT '',
    ADD COLUMN last_ask_event_id bigint NOT NULL DEFAULT 0;

COMMENT ON COLUMN grimm_workflow_runs.repo IS 'Optional repository path chosen for this workflow request';
COMMENT ON COLUMN grimm_workflow_runs.last_ask_event_id IS 'Latest workflow_run_events.id (kind=ask) posted inline to the Grimm thread';

CREATE TABLE grimm_workflow_prefills (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    session_id     uuid NOT NULL REFERENCES grimm_sessions(id) ON DELETE CASCADE,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    proposal_id    uuid NOT NULL REFERENCES grimm_workflow_runs(proposal_id) ON DELETE CASCADE,
    target_kind    text NOT NULL CHECK (target_kind IN ('proposal', 'ask')),
    ask_event_id   bigint NOT NULL DEFAULT 0,
    summary        text NOT NULL DEFAULT '',
    input          text NOT NULL DEFAULT '',
    repo           text NOT NULL DEFAULT '',
    host           text NOT NULL DEFAULT '',
    reply_text     text NOT NULL DEFAULT '',
    recommendation text NOT NULL DEFAULT '' CHECK (recommendation IN ('', 'approve', 'send_back', 'deny', 'answer')),
    note           text NOT NULL DEFAULT '',
    created_by     text NOT NULL DEFAULT '',
    status         text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'accepted', 'dismissed', 'superseded')),
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE grimm_workflow_prefills IS 'Grimm-suggested edits to pending workflow proposals and drafted answers/recommendations for workflow asks; human-only actions';

CREATE INDEX grimm_workflow_prefills_lookup
    ON grimm_workflow_prefills (proposal_id, target_kind, ask_event_id, created_at DESC);
CREATE INDEX grimm_workflow_prefills_session
    ON grimm_workflow_prefills (session_id, status, created_at DESC);

ALTER TABLE grimm_workflow_prefills ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON grimm_workflow_prefills FOR SELECT USING (account_id = current_account_id());

-- Append reject_reason at the end so workflow_proposal_status keeps its existing column order.
CREATE OR REPLACE VIEW workflow_proposal_status WITH (security_invoker = true) AS
SELECT p.id, p.account_id, p.proposer, p.operation, p.workflow_id, p.summary, p.proposed_by, p.run_id,
    p.withdraw_reason, p.replaces_id, p.before_state, p.proposed_state, p.after_state, p.status,
    p.created_at, p.expires_at, p.decided_at, p.undone_at, p.undo_state, p.input, p.started_run_id,
    CASE
    WHEN p.status <> 'pending' THEN p.status
    WHEN p.expires_at <= now() THEN 'expired'
    WHEN p.operation <> 'create' AND p.before_state IS DISTINCT FROM
        jsonb_build_object('name', w.name, 'description', w.description,
          'version', w.version, 'isDefault', w.is_default,
          'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition) THEN 'stale'
    ELSE 'pending'
END AS effective_status,
    p.host,
    p.reject_reason
FROM workflow_proposals p
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version;

-- Append repo, reject_reason, ask_event_id, pending_secrets, proposal_prefill, ask_prefill
-- at the end so grimm_workflow_run_status keeps its existing column order.
CREATE OR REPLACE VIEW grimm_workflow_run_status WITH (security_invoker = true) AS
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
        WHERE pf.proposal_id = g.proposal_id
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
                 WHERE pf.proposal_id = g.proposal_id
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
