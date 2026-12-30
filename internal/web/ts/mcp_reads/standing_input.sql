SELECT /* mcp-app:standing_input */ effective_status AS status
FROM workflow_standing_input_status WHERE id='$ID' LIMIT 1
