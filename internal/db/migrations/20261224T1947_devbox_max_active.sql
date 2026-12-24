-- How many burst devboxes an account may have active at once, saved by its owner on the Settings page
-- (PUT /api/devbox/max-active) beside the two spend limits. It replaces the server's value
-- (DEVBOXES_MAX_ACTIVE_BOXES) from the next check on; NULL keeps it.
--
-- Only adds nullable columns and a view: a server from before this migration ignores them and holds
-- every account to its own env value, and its writes leave them as they are.
ALTER TABLE devbox_spend_limits ADD COLUMN max_active integer CHECK (max_active BETWEEN 1 AND 50);
ALTER TABLE devbox_spend_limit_server ADD COLUMN max_active integer;

COMMENT ON COLUMN devbox_spend_limits.max_active IS 'How many of the account''s devboxes may be active at once: with that many, no new one is proposed or approved, and none is stopped';
COMMENT ON COLUMN devbox_spend_limit_server.max_active IS 'DEVBOXES_MAX_ACTIVE_BOXES; NULL until a server that knows the column has written it';

CREATE OR REPLACE VIEW devbox_spend_limit_status WITH (security_invoker = true) AS
SELECT a.id AS account_id,
       coalesce(l.monthly_usd, s.monthly_usd) AS monthly_usd,
       coalesce(l.box_usd, s.box_usd) AS box_usd,
       l.monthly_usd AS saved_monthly_usd,
       l.box_usd AS saved_box_usd,
       s.monthly_usd AS server_monthly_usd,
       s.box_usd AS server_box_usd,
       (SELECT coalesce(sum(i.accrued_usd), 0) FROM devbox_instances i
        WHERE i.account_id = a.id
          AND i.created_at >= date_trunc('month', now(), 'UTC')
          AND i.created_at < date_trunc('month', now(), 'UTC') + interval '1 month') AS month_spent_usd,
       l.updated_at,
       l.updated_by,
       coalesce(l.max_active, s.max_active) AS max_active,
       l.max_active AS saved_max_active,
       s.max_active AS server_max_active,
       (SELECT count(*)::int FROM devbox_instances i
        WHERE i.account_id = a.id
          AND i.state IN ('provisioning', 'bootstrapping', 'verifying', 'ready', 'draining')) AS active_now
FROM accounts a
LEFT JOIN devbox_spend_limits l ON l.account_id = a.id
LEFT JOIN devbox_spend_limit_server s ON true;

COMMENT ON VIEW devbox_spend_limit_status IS 'Each account''s burst devbox limits in force (saved, else the server''s), its devbox spend this UTC month and how many of its devboxes are active now';

-- One history of all three limits. A change of the count is an audit_events row and not one of
-- devbox_spend_limit_changes, whose columns are dollars: the previous server's Settings page would
-- show it as a change of the limit per devbox.
CREATE VIEW devbox_spend_limit_history WITH (security_invoker = true) AS
SELECT c.account_id,
       c.limit_name,
       'usd'::text AS unit,
       c.old_usd AS old_value,
       c.new_usd AS new_value,
       c.server_usd AS server_value,
       c.changed_by,
       c.changed_at
FROM devbox_spend_limit_changes c
UNION ALL
SELECT e.account_id,
       'active'::text,
       'count'::text,
       (e.summary->'before'->>'count')::double precision,
       (e.summary->'after'->>'count')::double precision,
       (e.summary->>'server_count')::double precision,
       coalesce(nullif(e.actor_id, ''), e.actor_kind),
       e.created_at
FROM audit_events e
WHERE e.object_type = 'spending_limit' AND e.object_id = 'devbox_max_active' AND e.result = 'done';

COMMENT ON VIEW devbox_spend_limit_history IS 'Every change of an account''s devbox limits: limit_name is monthly or box (unit usd), or active, how many at once (unit count). old_value and new_value are the saved limit, NULL for none, so server_value applied';
