-- A model group's ID can change without breaking what already uses it: the IDs it had before stay in
-- token_aliases and still name the group in workflow instructions, `workflow suggest`, the API, MCP
-- and bots. No other group of the account may take one, as a token or as an alias.
ALTER TABLE model_groups ADD COLUMN token_aliases text[] NOT NULL DEFAULT '{}';
COMMENT ON COLUMN model_groups.token IS 'The group''s ID, written {{token}} in workflow instructions. Changing the group''s name keeps it.';
COMMENT ON COLUMN model_groups.token_aliases IS 'IDs the group had before its token changed. Each still names the group everywhere its token does.';

-- The two tier groups get IDs that match their names.
UPDATE model_groups g SET token = n.token, token_aliases = ARRAY[g.token]
FROM (VALUES
    ('a tier', 'a_tier_models_model', 'a_tier_model'),
    ('s tier', 'frontier_models_model', 's_tier_model')
) AS n (name, old_token, token)
WHERE lower(g.name) = n.name AND g.token = n.old_token AND g.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM model_groups o WHERE o.account_id = g.account_id AND o.token = n.token);
