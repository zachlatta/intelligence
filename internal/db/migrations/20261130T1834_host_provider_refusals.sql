-- A host's Paseo daemon can refuse to start an agent of a provider it lists (or does not list):
-- "Provider 'x' is disabled". A retry there cannot fix that, so the refusal is remembered and
-- placement and admission pass the host over for runs that need the provider, until the daemon
-- restarts or reports that provider differently (internal/workflow/provider_catalog.go).
CREATE TABLE host_provider_refusals (
    host              text NOT NULL,
    provider          text NOT NULL CHECK (provider <> ''),
    error             text NOT NULL DEFAULT '',
    at                timestamptz NOT NULL,
    daemon_started_at timestamptz,
    catalog_entry     jsonb,
    PRIMARY KEY (host, provider)
);

ALTER TABLE host_provider_refusals ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_hosts ON host_provider_refusals FOR SELECT
    USING (host IN (SELECT k.host FROM host_keys k WHERE k.account_id = current_account_id()));

COMMENT ON TABLE host_provider_refusals IS 'Providers a host''s Paseo daemon refused to start an agent of; the queue does not place or start runs needing them there while the refusal stands';
COMMENT ON COLUMN host_provider_refusals.error IS 'The start error, one line (such as Provider ''x'' is disabled)';
COMMENT ON COLUMN host_provider_refusals.at IS 'When the host last refused the provider';
COMMENT ON COLUMN host_provider_refusals.daemon_started_at IS 'hosts.started_at when it refused: the refusal stands until the daemon restarts';
COMMENT ON COLUMN host_provider_refusals.catalog_entry IS 'The host''s hosts.providers entry for the provider when it refused (null if unlisted): the refusal stands until it changes';
