SELECT /* mcp-app:signoff */ r.id, coalesce(nullif(r.task_summary, ''), r.title) AS title, r.host,
       coalesce(nullif(r.repo, ''), r.requested_repo) AS repo, r.runtime, w.name AS workflow_name, r.step,
       v.definition->'steps'->r.step->>'title' AS step_title, v.definition->'steps'->r.step->>'kind' AS step_kind,
       coalesce((v.definition->'steps'->r.step->>'requireHumanSignoff')::boolean, false) AS require_human,
       r.status, r.error,
       (SELECT e.id FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask' AND e.step = r.step
          AND e.id > (SELECT coalesce(max(x.id), 0) FROM workflow_run_events x WHERE x.run_id = r.id AND x.to_step = r.step)
        ORDER BY e.id DESC LIMIT 1) AS ask_event_id,
       a.text AS ask_text, a.at AS asked_at,
       (SELECT e.at FROM workflow_run_events e WHERE e.run_id = r.id AND e.id > a.id AND e.kind = 'signoff_approved' AND e.step = a.step ORDER BY e.id ASC LIMIT 1) AS approved_at,
       (SELECT e.at FROM workflow_run_events e WHERE e.run_id = r.id AND e.id > a.id AND e.kind = 'reply' AND e.step = a.step ORDER BY e.id ASC LIMIT 1) AS replied_at,
       (SELECT e.at FROM workflow_run_events e WHERE e.run_id = r.id AND e.id > a.id AND e.kind = 'cancel' ORDER BY e.id ASC LIMIT 1) AS canceled_at,
       r.finished_at,
       (SELECT count(*) FROM workflow_run_secrets s WHERE s.run_id = r.id AND s.ask_event_id = a.id AND s.status = 'pending' AND NOT s.inferred) AS secrets_pending,
       (SELECT jsonb_build_object('decision', sr.decision, 'reasons', sr.reasons, 'files', coalesce(jsonb_array_length(sr.files), 0))
          FROM signoff_reviews sr WHERE sr.run_id = r.id AND sr.step = a.step AND sr.created_at <= a.at
         ORDER BY sr.id DESC LIMIT 1) AS review
FROM workflow_runs r
LEFT JOIN workflows w ON w.id = r.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
LEFT JOIN workflow_run_events a ON a.id = coalesce(nullif($ASK, 0), (SELECT e.id FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask' ORDER BY e.id DESC LIMIT 1)) AND a.run_id = r.id AND a.kind = 'ask'
WHERE r.id = '$ID' LIMIT 1
