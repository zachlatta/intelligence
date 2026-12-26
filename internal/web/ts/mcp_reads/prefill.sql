SELECT /* mcp-app:prefill */ id, target_kind, recommendation, note, summary, input, reply_text,
       repo, host, status, active, created_by
FROM workflow_prefills WHERE id = '$ID' LIMIT 1
