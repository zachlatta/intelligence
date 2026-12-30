SELECT /* mcp-app:proposal-details */ p.id, p.operation, p.summary, p.reason, p.input, p.host, p.repo,
       p.proposer, p.revision, p.secret_slots, p.created_at, p.expires_at, p.effective_status, p.reject_reason, p.decided_at, p.started_run_id,
       md5(coalesce(p.summary, '') || E'\x1f' || coalesce(p.input, '') || E'\x1f' || coalesce(p.host, '') || E'\x1f' || coalesce(p.repo, '') || E'\x1f' || coalesce(p.proposed_state::text, '')) AS content_hash,
       r.status AS run_status,
       p.bot_id, p.bot_slug, p.bot_name,
       pa.asker_kind, pa.asker_name AS pa_asker_name, pa.asker_verified, coalesce(pa.asker_run_id::text, '') AS asker_run_id, pa.asker_host,
       coalesce(
         CASE WHEN pa.asker_verified AND pa.asker_name <> '' THEN pa.asker_name END,
         (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
         (SELECT nullif(btrim(a.title), '') FROM agents a WHERE wp.filed_by_agent_id <> '' AND a.id = wp.filed_by_agent_id AND 'host:' || a.host = wp.proposer LIMIT 1),
         substring(btrim(wp.proposed_by) FROM '^[[:alpha:]][[:alpha:] .''-]{0,39}$'),
         'An agent') AS asker_name,
       coalesce(nullif(p.bot_name, ''), p.proposed_state->>'name', p.before_state->>'name', w.name) AS workflow_name,
       p.proposed_state->'definition'->>'host' AS workflow_host,
       p.before_state->'definition'->>'host' AS before_host,
       p.before_state->'definition'->'project'->>'mode' AS project_mode,
       p.before_state->'definition'->'project'->>'directory' AS project_directory,
       (SELECT count(*) FROM workflow_proposal_dependencies d WHERE d.proposal_id = p.id) AS dep_count,
       EXISTS (SELECT 1 FROM hosts h WHERE h.name = p.host AND h.ephemeral) AS on_devbox,
       CASE WHEN jsonb_typeof(p.before_state) IS DISTINCT FROM 'object' THEN NULL -- a new one has none: jsonb null
            WHEN p.operation LIKE 'bot_%' OR p.operation LIKE 'model_group_%' OR p.operation IN ('plan_update', 'channel_post') THEN p.before_state - 'updatedAt'
            WHEN p.operation IN ('workflow_update', 'schedule_update', 'schedule_pause', 'schedule_resume', 'schedule_run', 'schedule_delete') THEN p.before_state
            ELSE jsonb_build_object('name', p.before_state->'name',
              'description', p.before_state->'description', 'definition', p.before_state->'definition') END AS before_doc,
       CASE WHEN jsonb_typeof(p.proposed_state) IS DISTINCT FROM 'object' THEN NULL
            WHEN p.operation LIKE 'bot_%' OR p.operation LIKE 'model_group_%' OR p.operation IN ('plan_update', 'channel_post') THEN p.proposed_state - 'updatedAt'
            WHEN p.operation IN ('workflow_update', 'schedule_update', 'schedule_pause', 'schedule_resume', 'schedule_run', 'schedule_delete') THEN p.proposed_state
            ELSE jsonb_build_object('name', p.proposed_state->'name',
              'description', p.proposed_state->'description', 'definition', p.proposed_state->'definition') END AS proposed_doc,
       proposal_setting_effects(p.operation, p.before_state, p.proposed_state) AS bot_effects,
       CASE WHEN p.operation = 'bot_update' AND p.effective_status = 'pending' THEN coalesce(
         (SELECT jsonb_agg(jsonb_build_object(
            'proposalId', m.proposal_id::text, 'revision', m.revision,
            'botId', coalesce(m.bot_id::text, ''), 'botSlug', m.bot_slug, 'botName', m.bot_name,
            'summary', m.summary, 'reason', m.reason,
            'adviceBotName', m.advice_bot_name, 'adviceVerdict', m.advice_verdict,
            'adviceReason', m.advice_reason, 'adviceAboutSelf', m.advice_about_self,
            'fromPrimaryBot', m.from_primary_bot
          ) ORDER BY lower(m.bot_name), m.created_at DESC, m.proposal_id)
          FROM bot_update_proposal_groups g
          JOIN bot_update_proposal_groups m ON m.account_id = g.account_id AND m.group_key = g.group_key
          WHERE g.proposal_id = p.id), '[]'::jsonb) ELSE '[]'::jsonb END AS group_members,
       coalesce(adv.bot_name, '') AS advice_bot_name,
       coalesce(adv.recommendation, '') AS advice_verdict,
       coalesce(adv.note, '') AS advice_reason,
       coalesce(adv.about_self, false) AS advice_about_self,
       coalesce((SELECT b.is_primary FROM bots b WHERE b.id = k.bot_id AND b.deleted_at IS NULL), false) AS from_primary_bot
FROM workflow_proposal_status p
LEFT JOIN workflow_proposals wp ON wp.id = p.id
CROSS JOIN LATERAL proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id) pa
LEFT JOIN LATERAL asking_bot(wp.account_id, wp.owner_bot_id, CASE WHEN wp.proposer LIKE 'host:%' THEN substr(wp.proposer, 6) END, wp.filed_by_agent_id, wp.proposed_by, wp.created_at, wp.id) k ON true
LEFT JOIN LATERAL (
  SELECT pf.bot_name, pf.recommendation, pf.note, pf.about_self
  FROM workflow_prefills pf
  WHERE pf.active AND pf.source = 'primary_bot' AND pf.target_kind = 'proposal' AND pf.proposal_id = p.id
  ORDER BY pf.created_at DESC, pf.id DESC LIMIT 1
) adv ON true
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_runs r ON r.id = p.started_run_id
WHERE p.id = '$ID' LIMIT 1
