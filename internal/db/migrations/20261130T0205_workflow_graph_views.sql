-- The workflow graph: every unfinished run and pending run proposal as a node, and every
-- dependency edge into one of them, read by the DAG on /workflows and in Grimm through /api/sql.
--
-- workflow_graph_nodes: one row a node. kind is 'run' or 'proposal'; id is the run's or the
-- proposal's. state is what the graph draws: running, starting (finding the project or
-- starting its orchestrator), queued, ask, signoff, secret (waiting on a person), stalled,
-- waiting_dependency, dependency_blocked, or proposal (pending approval). grimm_sessions lists
-- the Grimm sessions linked to the node (not released), oldest first.
--
-- workflow_graph_edges: one row an edge, from the upstream (from_*) to the downstream (to_*)
-- node. The downstream is always a node; the upstream may have finished (it is drawn as a
-- settled node from from_status and from_title). A run's dependency on a proposal that has since
-- started a run points at that run.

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
       ) AS grimm_sessions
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
           r.updated_at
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
           p.created_at
    FROM workflow_proposal_status p
    LEFT JOIN workflows w ON w.id = p.workflow_id
    LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
    WHERE p.operation = 'run' AND p.effective_status = 'pending' AND p.started_run_id IS NULL
) n;

CREATE OR REPLACE VIEW workflow_graph_edges WITH (security_invoker = true) AS
SELECT ds.account_id,
       ds.target_kind AS from_kind,
       coalesce(ds.resolved_run_id, ds.depends_on_proposal_id) AS from_id,
       'run'::text AS to_kind,
       ds.run_id AS to_id,
       ds.condition,
       ds.state,
       ds.target_status AS from_status,
       ds.target_title AS from_title,
       ds.target_workflow_name AS from_workflow_name,
       ds.target_host AS from_host
FROM workflow_run_dependency_status ds
JOIN workflow_runs r ON r.id = ds.run_id
WHERE r.status IN ('waiting_dependency', 'dependency_blocked', 'queued', 'finding_project',
                   'starting', 'running', 'waiting', 'stalled')
  AND coalesce(ds.resolved_run_id, ds.depends_on_proposal_id) IS NOT NULL
UNION ALL
SELECT ds.account_id,
       ds.target_kind,
       coalesce(ds.resolved_run_id, ds.depends_on_proposal_id),
       'proposal'::text,
       ds.proposal_id,
       ds.condition,
       ds.state,
       ds.target_status,
       ds.target_title,
       ds.target_workflow_name,
       ds.target_host
FROM workflow_proposal_dependency_status ds
JOIN workflow_proposal_status p ON p.id = ds.proposal_id
WHERE p.operation = 'run' AND p.effective_status = 'pending' AND p.started_run_id IS NULL
  AND coalesce(ds.resolved_run_id, ds.depends_on_proposal_id) IS NOT NULL;
