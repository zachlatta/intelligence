-- The spend limits an account's owner saved for its burst devboxes on the Settings page
-- (PUT /api/devbox/spend-limits/{monthly|box}). Each set column replaces the server's value
-- (DEVBOXES_MONTHLY_BUDGET_USD, DEVBOXES_BOX_SPEND_CAP_USD) from the next check on; NULL keeps it.
--
-- Only adds relations: a server from before this migration ignores them and holds every account to
-- its own env values. It also keeps working with devbox_budget_alerts, whose key is unchanged.
-- x > 0 AND x < 'Infinity' also refuses NaN, which Postgres sorts above every number.
CREATE TABLE devbox_spend_limits (
    account_id  bigint PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    monthly_usd double precision CHECK (monthly_usd > 0 AND monthly_usd < 'Infinity'),
    box_usd     double precision CHECK (box_usd > 0 AND box_usd < 'Infinity'),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    updated_by  text NOT NULL DEFAULT ''
);

COMMENT ON TABLE devbox_spend_limits IS 'The burst devbox spend limits an account''s owner saved on the Settings page: each set column replaces the server''s value (NULL keeps it). devbox_spend_limit_status has the limits in force';
COMMENT ON COLUMN devbox_spend_limits.monthly_usd IS 'USD the account''s devboxes may cost per UTC month: at it, no new one is proposed, approved or ordered';
COMMENT ON COLUMN devbox_spend_limits.box_usd IS 'USD one devbox may cost before it is torn down; a box keeps the limit it was ordered with (devbox_instances.spend_cap_usd)';
COMMENT ON COLUMN devbox_spend_limits.updated_by IS 'Who saved them';

ALTER TABLE devbox_spend_limits ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON devbox_spend_limits FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE devbox_spend_limit_changes (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    limit_name text NOT NULL CHECK (limit_name IN ('monthly', 'box')),
    old_usd    double precision,
    new_usd    double precision,
    server_usd double precision NOT NULL,
    changed_by text NOT NULL,
    changed_at timestamptz NOT NULL
);

CREATE INDEX devbox_spend_limit_changes_account ON devbox_spend_limit_changes (account_id, id DESC);

COMMENT ON TABLE devbox_spend_limit_changes IS 'Append-only history of devbox_spend_limits: one row per limit changed';
COMMENT ON COLUMN devbox_spend_limit_changes.limit_name IS 'monthly (devbox_spend_limits.monthly_usd) or box (box_usd)';
COMMENT ON COLUMN devbox_spend_limit_changes.old_usd IS 'The saved limit before; NULL: none, so server_usd applied';
COMMENT ON COLUMN devbox_spend_limit_changes.new_usd IS 'The saved limit after; NULL: cleared, so server_usd applies';
COMMENT ON COLUMN devbox_spend_limit_changes.server_usd IS 'The server''s own value when it changed';
COMMENT ON COLUMN devbox_spend_limit_changes.changed_by IS 'The account''s user who changed it, signed in in a browser';

ALTER TABLE devbox_spend_limit_changes ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON devbox_spend_limit_changes FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- The server's own values, which it writes on each reconciler pass that finds them different, so
-- that SQL can say which limit is in force for an account that saved none. One row, no account's.
CREATE TABLE devbox_spend_limit_server (
    only_row    boolean PRIMARY KEY DEFAULT true CHECK (only_row),
    monthly_usd double precision NOT NULL,
    box_usd     double precision NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE devbox_spend_limit_server IS 'The server''s devbox spend limits (DEVBOXES_MONTHLY_BUDGET_USD, DEVBOXES_BOX_SPEND_CAP_USD), for accounts that saved none; empty on a server without devboxes';

ALTER TABLE devbox_spend_limit_server ENABLE ROW LEVEL SECURITY;
CREATE POLICY every_account ON devbox_spend_limit_server FOR SELECT USING (true);

CREATE VIEW devbox_spend_limit_status WITH (security_invoker = true) AS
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
       l.updated_by
FROM accounts a
LEFT JOIN devbox_spend_limits l ON l.account_id = a.id
LEFT JOIN devbox_spend_limit_server s ON true;

COMMENT ON VIEW devbox_spend_limit_status IS 'Each account''s burst devbox spend limits in force (saved, else the server''s) and its devbox spend this UTC month';

COMMENT ON TABLE devbox_budget_alerts IS 'The newest 50%, 80% and 100% monthly devbox budget alert sent per account and UTC month. ceiling_usd is the limit it was for: a higher limit sends it again and updates the row';
