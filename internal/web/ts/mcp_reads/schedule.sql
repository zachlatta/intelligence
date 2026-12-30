SELECT /* mcp-app:schedule */ s.id, s.name, s.status, s.approved_at, w.name AS workflow_name,
       s.cron, s.timezone, s.every_seconds, s.run_at, s.host, s.repo, s.input, s.overlap, s.max_runs,
       s.expires_at, s.expires_at <= now() AS expired, s.next_fire_at, s.created_by, s.updated_by, s.source, s.end_reason, s.runs_may_end,
       s.queue_priority, s.catch_up_seconds, jsonb_build_object('modelGroup', s.orchestrator_model_group,
         'provider', s.orchestrator_provider, 'model', s.orchestrator_model, 'thinking', s.orchestrator_thinking) AS model_now,
       s.pending_host, s.pending_model, (SELECT jsonb_object_agg(t, g.name) FROM model_groups g, unnest(g.token || g.token_aliases) t WHERE g.deleted_at IS NULL) AS group_names,
       floor(extract(epoch from s.updated_at) * 1000000)::bigint::text AS version_us,
       coalesce(
         (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
         substring(btrim(s.created_by) FROM '^[[:alpha:]][[:alpha:] .''-]{0,39}$'),
         'An agent') AS asker_name
FROM workflow_schedules s
LEFT JOIN LATERAL asking_bot(s.account_id, NULL, CASE WHEN s.created_by LIKE 'host:%' THEN substr(s.created_by, 6) END, '', s.created_by, s.created_at) k ON true
LEFT JOIN workflows w ON w.id = s.workflow_id
WHERE s.id = '$ID' LIMIT 1
