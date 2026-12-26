SELECT /* mcp-app:agent-token */ to_jsonb(t) AS request,
       coalesce(
         (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
         (SELECT nullif(btrim(a.title), '') FROM agents a WHERE a.host = t.requested_host AND a.id = t.requested_agent_id),
         'An agent') AS asker_name,
       (SELECT w.name FROM workflows w WHERE t.requested_scope = 'workflow' AND w.id::text = t.requested_scope_value) AS requested_workflow_name,
       (SELECT coalesce(nullif(r.task_summary, ''), r.title) FROM workflow_runs r
         WHERE t.requested_scope = 'run' AND r.id::text = t.requested_scope_value) AS requested_run_title,
       CASE t.requested_scope WHEN 'bot' THEN (SELECT b.name FROM bots b WHERE b.id::text = t.requested_scope_value)
         WHEN 'model_group' THEN (SELECT g.name FROM model_groups g WHERE g.id::text = t.requested_scope_value) END AS requested_target_name,
       CASE t.scope WHEN 'bot' THEN (SELECT b.name FROM bots b WHERE b.id::text = t.scope_value)
         WHEN 'model_group' THEN (SELECT g.name FROM model_groups g WHERE g.id::text = t.scope_value) END AS target_name,
       (SELECT w.name FROM workflows w WHERE t.scope = 'workflow' AND w.id::text = t.scope_value) AS workflow_name,
       (SELECT coalesce(nullif(r.task_summary, ''), r.title) FROM workflow_runs r
         WHERE t.scope = 'run' AND r.id::text = t.scope_value) AS run_title,
       (SELECT coalesce(jsonb_agg(jsonb_build_object('id', w.workflow_id, 'name', w.workflow_name, 'deleted', w.workflow_deleted,
               'requested', w.requested, 'granted', w.granted, 'project', w.project, 'host', w.workflow_host,
               'runtime', w.workflow_runtime) ORDER BY lower(w.workflow_name), w.workflow_id), '[]'::jsonb)
         FROM agent_approval_token_workflows w WHERE w.token_id = t.id) AS workflows,
       coalesce(adv.bot_name, '') AS advice_bot_name,
       coalesce(adv.recommendation, '') AS advice_verdict,
       coalesce(adv.note, '') AS advice_reason,
       coalesce((SELECT b.is_primary FROM bots b WHERE b.id = k.bot_id AND b.deleted_at IS NULL), false) AS from_primary_bot
FROM agent_approval_token_status t
LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at) k ON true
LEFT JOIN LATERAL (
  SELECT pf.bot_name, pf.recommendation, pf.note
  FROM workflow_prefills pf
  WHERE pf.active AND pf.source = 'primary_bot' AND pf.target_kind = 'permission' AND pf.token_id = t.id
  ORDER BY pf.created_at DESC, pf.id DESC LIMIT 1
) adv ON true
WHERE t.id = '$ID' LIMIT 1
