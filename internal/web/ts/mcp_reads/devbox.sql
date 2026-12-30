SELECT /* mcp-app:devbox */ CASE WHEN status='pending' AND expires_at<=now() THEN 'expired' ELSE status END AS status, xmin::text AS version
FROM devbox_proposals WHERE id='$ID' LIMIT 1
