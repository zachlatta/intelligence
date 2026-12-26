SELECT /* mcp-app:run */ r.id, coalesce(nullif(r.task_summary, ''), r.title) AS title, r.host,
       r.requested_repo, w.name AS workflow_name, v.definition->'steps'->r.step->>'title' AS step_title,
       r.requested_at, r.status, r.note, r.error, r.answer_expected
FROM workflow_runs r
LEFT JOIN workflows w ON w.id = r.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
WHERE r.id = '$ID' LIMIT 1
