CREATE TABLE plan_fees (
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    provider text NOT NULL CHECK (provider <> ''),
    login text NOT NULL CHECK (login <> ''),
    monthly numeric(11,2) CHECK (monthly >= 0 AND monthly < 1000000000),
    currency text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    renewal date,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, provider, login)
);
ALTER TABLE plan_fees ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON plan_fees FOR SELECT USING (account_id = (SELECT current_account_id()));

-- An enabled enrollment survives a silent meter. For local logins require a
-- report from this account within a week, independent of the meter's freshness.
CREATE VIEW plan_subscriptions WITH (security_invoker = true) AS
SELECT coalesce(b.provider,a.provider) AS provider, coalesce(b.login,a.account) AS login
FROM usage_accounts a FULL JOIN broker_provider_logins b
  ON b.provider = a.provider AND b.login = a.account
WHERE coalesce(b.login,a.account) NOT IN ('','default')
  AND lower(coalesce(nullif(b.plan,''),a.plan,'')) NOT IN ('free','inactive')
  AND NOT EXISTS (SELECT 1 FROM provider_plan_settings p
                  WHERE p.provider = coalesce(b.provider,a.provider) AND NOT p.enabled)
  AND (b.enabled OR (b.id IS NULL AND EXISTS (
      SELECT 1 FROM usage_sources s WHERE s.provider = a.provider AND s.account = a.account
      AND s.auth_source <> 'broker' AND s.received_at >= now() - interval '168 hours'
  )));

-- The last complete hour of login_llm_usage_hourly. Push the time bounds
-- below date_trunc to use gateway_requests_account_at. Keep the pricing and
-- NULL semantics identical, including an hour with just one unpriced model.
CREATE VIEW plan_hour_value WITH (security_invoker = true) AS
SELECT l.provider, l.login,
       CASE WHEN bool_and(p.model IS NOT NULL) THEN
           round(sum(g.input_tokens * p.input_usd_per_mtok
                     + g.cache_write_tokens * p.cache_write_usd_per_mtok
                     + g.cache_write_1h_tokens * p.cache_write_usd_per_mtok * 0.6
                     + g.cache_read_tokens * p.cache_read_usd_per_mtok
                     + g.output_tokens * p.output_usd_per_mtok) / 1000000, 6)
       END AS est_cost_usd
FROM gateway_requests g
JOIN broker_provider_logins l ON l.id = g.login_id
LEFT JOIN LATERAL (
    SELECT mp.model, mp.input_usd_per_mtok, mp.cache_write_usd_per_mtok, mp.cache_read_usd_per_mtok, mp.output_usd_per_mtok
    FROM model_prices mp
    WHERE mp.provider = g.provider AND mp.model = g.model AND mp.effective_from <= g.started_at
    ORDER BY mp.effective_from DESC
    LIMIT 1
) p ON true
WHERE g.started_at >= date_trunc('hour',now()) - interval '1 hour'
  AND g.started_at < date_trunc('hour',now())
GROUP BY l.provider, l.login;

COMMENT ON TABLE plan_fees IS 'What the owner entered on Plans for each subscription login: monthly fee and renewal date (null when unknown) and currency';
COMMENT ON VIEW plan_subscriptions IS 'The subscription logins the Plans summary counts: enabled broker logins, and local logins a host reported within seven days (security_invoker: account rows only)';
COMMENT ON VIEW plan_hour_value IS 'Each login''s gateway use in the last full hour at list API prices; null when any request has no price (security_invoker: account rows only)';
