SELECT /* mcp-app:proposal-prefill */ id, target_kind, recommendation, note, summary, input,
       reply_text, repo, host, status, active, created_by
FROM workflow_prefills WHERE proposal_id = '$ID' AND target_kind = 'proposal' AND active AND source <> 'primary_bot'
ORDER BY created_at DESC, id LIMIT 1
