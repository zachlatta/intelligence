-- The gateway reads quota from every provider response it relays (Codex's x-codex-primary-* and
-- x-codex-secondary-* headers) and keeps it as usage_readings, beside what hosts read with their
-- own meters. source says which wrote a reading: host (every reading before the gateway, and every
-- V1 write, which names no source) or gateway.
ALTER TABLE usage_readings
    ADD COLUMN source text NOT NULL DEFAULT 'host' CHECK (source IN ('host', 'gateway'));

COMMENT ON COLUMN usage_readings.source IS
    'Who read it: host (a host''s own meter) or gateway (quota headers on a relayed provider response)';

-- A login the gateway meters may be one no host of the account reads, so a plan login is also the
-- account's when it is one of the account's broker logins (broker_provider_logins is itself scoped
-- to the account). usage_readings follows usage_accounts, so its rows follow.
CREATE POLICY broker_logins ON usage_accounts FOR SELECT USING (
    EXISTS (SELECT 1 FROM broker_provider_logins b WHERE b.provider = usage_accounts.provider AND b.login = usage_accounts.account));
