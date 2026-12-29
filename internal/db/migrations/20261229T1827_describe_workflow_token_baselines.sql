-- A workflow's median raises a new run's gateway token cap above the server's default and never
-- lowers it, so default_cap_tokens is the run's cap only when it is the larger of the two.
-- Zero-downtime: comments only.

COMMENT ON VIEW workflow_token_baselines IS
    'Each workflow''s gateway tokens per succeeded run: how many runs, the median, and default_cap_tokens (3 x the median, NULL under three runs), which is a new run''s default cap only when above the server''s default, else the server''s default applies (security_invoker: account rows only)';
