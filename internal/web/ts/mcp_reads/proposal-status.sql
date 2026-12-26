SELECT /* mcp-app:proposal-status */ p.id, p.operation, p.revision, p.effective_status, p.reject_reason,
       p.decided_at, p.started_run_id, r.status AS run_status,
       coalesce(adv.bot_name, '') AS advice_bot_name,
       coalesce(adv.recommendation, '') AS advice_verdict,
       coalesce(adv.note, '') AS advice_reason,
       coalesce(adv.about_self, false) AS advice_about_self,
       md5(coalesce(p.summary, '') || E'\x1f' || coalesce(p.input, '') || E'\x1f' || coalesce(p.host, '') || E'\x1f' || coalesce(p.repo, '') || E'\x1f' || coalesce(p.proposed_state::text, '')) AS content_hash
FROM workflow_proposal_status p
LEFT JOIN LATERAL (
  SELECT pf.bot_name, pf.recommendation, pf.note, pf.about_self
  FROM workflow_prefills pf
  WHERE pf.active AND pf.source = 'primary_bot' AND pf.target_kind = 'proposal' AND pf.proposal_id = p.id
  ORDER BY pf.created_at DESC, pf.id DESC LIMIT 1
) adv ON true
LEFT JOIN workflow_runs r ON r.id = p.started_run_id
WHERE p.id = '$ID' LIMIT 1
