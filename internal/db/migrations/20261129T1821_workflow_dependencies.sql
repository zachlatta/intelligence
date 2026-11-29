-- Workflow dependencies: allow proposals and runs to depend on other runs or proposals
-- (chains and fan-in, with cycle rejection in the engine), wait in waiting_dependency
-- without consuming host capacity, block with notification on failed/canceled dependencies,
-- and expose full dependency status through read-only SQL views.

ALTER TABLE workflow_runs DROP CONSTRAINT workflow_runs_status_check;
ALTER TABLE workflow_runs ADD CONSTRAINT workflow_runs_status_check CHECK (
    status IN (
        'waiting_dependency',
        'dependency_blocked',
        'queued',
        'finding_project',
        'starting',
        'running',
        'waiting',
        'stalled',
        'succeeded',
        'failed',
        'canceled'
    )
);

CREATE TABLE workflow_proposal_dependencies (
    id                     bigserial PRIMARY KEY,
    account_id             bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    proposal_id            uuid NOT NULL REFERENCES workflow_proposals(id) ON DELETE CASCADE,
    depends_on_proposal_id uuid REFERENCES workflow_proposals(id) ON DELETE CASCADE,
    depends_on_run_id      uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    condition              text NOT NULL DEFAULT 'on_success' CHECK (condition IN ('on_success', 'on_any_finish')),
    created_at             timestamptz NOT NULL DEFAULT now(),
    CHECK ((depends_on_proposal_id IS NOT NULL) <> (depends_on_run_id IS NOT NULL)),
    CHECK (depends_on_proposal_id IS NULL OR depends_on_proposal_id <> proposal_id)
);

CREATE UNIQUE INDEX workflow_proposal_dependencies_prop_uniq
    ON workflow_proposal_dependencies (proposal_id, depends_on_proposal_id)
    WHERE depends_on_proposal_id IS NOT NULL;

CREATE UNIQUE INDEX workflow_proposal_dependencies_run_uniq
    ON workflow_proposal_dependencies (proposal_id, depends_on_run_id)
    WHERE depends_on_run_id IS NOT NULL;

CREATE INDEX workflow_proposal_dependencies_dep_prop_idx
    ON workflow_proposal_dependencies (depends_on_proposal_id)
    WHERE depends_on_proposal_id IS NOT NULL;

CREATE INDEX workflow_proposal_dependencies_dep_run_idx
    ON workflow_proposal_dependencies (depends_on_run_id)
    WHERE depends_on_run_id IS NOT NULL;

ALTER TABLE workflow_proposal_dependencies ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_proposal_dependencies FOR SELECT
    USING (account_id = current_account_id());

CREATE TABLE workflow_run_dependencies (
    id                     bigserial PRIMARY KEY,
    account_id             bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id                 uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    depends_on_run_id      uuid REFERENCES workflow_runs(id) ON DELETE CASCADE,
    depends_on_proposal_id uuid REFERENCES workflow_proposals(id) ON DELETE CASCADE,
    condition              text NOT NULL DEFAULT 'on_success' CHECK (condition IN ('on_success', 'on_any_finish')),
    overridden_at          timestamptz,
    created_at             timestamptz NOT NULL DEFAULT now(),
    CHECK (depends_on_run_id IS NOT NULL OR depends_on_proposal_id IS NOT NULL),
    CHECK (depends_on_run_id IS NULL OR depends_on_run_id <> run_id)
);

CREATE UNIQUE INDEX workflow_run_dependencies_run_uniq
    ON workflow_run_dependencies (run_id, depends_on_run_id)
    WHERE depends_on_run_id IS NOT NULL;

CREATE UNIQUE INDEX workflow_run_dependencies_prop_uniq
    ON workflow_run_dependencies (run_id, depends_on_proposal_id)
    WHERE depends_on_proposal_id IS NOT NULL;

CREATE INDEX workflow_run_dependencies_dep_run_idx
    ON workflow_run_dependencies (depends_on_run_id)
    WHERE depends_on_run_id IS NOT NULL;

CREATE INDEX workflow_run_dependencies_dep_prop_idx
    ON workflow_run_dependencies (depends_on_proposal_id)
    WHERE depends_on_proposal_id IS NOT NULL;

ALTER TABLE workflow_run_dependencies ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_run_dependencies FOR SELECT
    USING (account_id = current_account_id());

CREATE TABLE workflow_run_dependency_alerts (
    run_id         uuid PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    workflow_id    uuid NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    title          text NOT NULL DEFAULT '',
    reason         text NOT NULL DEFAULT '',
    opened_at      timestamptz NOT NULL DEFAULT now(),
    notify         boolean NOT NULL DEFAULT false,
    alert_text     text NOT NULL DEFAULT '',
    alert_sent_at  timestamptz,
    alert_attempts integer NOT NULL DEFAULT 0,
    alert_error    text NOT NULL DEFAULT ''
);

CREATE INDEX workflow_run_dependency_alerts_pending
    ON workflow_run_dependency_alerts (opened_at)
    WHERE notify AND alert_sent_at IS NULL;

ALTER TABLE workflow_run_dependency_alerts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON workflow_run_dependency_alerts FOR SELECT
    USING (account_id = current_account_id());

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
       coalesce(nullif(tr.task_summary, ''), nullif(tr.title, ''), p.summary, '') AS target_title,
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
       coalesce(nullif(tr.task_summary, ''), nullif(tr.title, ''), p.summary, '') AS target_title,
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
       ) AS dependents
FROM grimm_workflow_runs g
JOIN workflow_proposal_status p ON p.id = g.proposal_id
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_runs r ON r.id = p.started_run_id
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version;
