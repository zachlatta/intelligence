SELECT /* mcp-app:run_access */ effective_status AS status
FROM secret_approval_status WHERE id='$ID' LIMIT 1
