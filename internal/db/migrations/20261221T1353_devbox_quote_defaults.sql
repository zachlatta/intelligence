-- The specs and price ceiling an account saved for its burst devbox quotes (POST
-- /api/devbox/quote-defaults, from the Hosts page's propose form). Each set column replaces the env
-- default (DEVBOXES_MIN_RAM_GIB and the detector's RAM, its CPUs, DEVBOXES_MAX_HOURLY_USD,
-- DEVBOXES_LOCATIONS) for every proposal of the account; NULL keeps the env's. A proposal's own
-- specs still win, and what each proposal used is in devbox_proposals.spec_json->'limits'.
CREATE TABLE devbox_quote_defaults (
    account_id     bigint PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    min_ram_gib    integer CHECK (min_ram_gib > 0),
    min_cpus       integer CHECK (min_cpus > 0),
    max_hourly_usd double precision CHECK (max_hourly_usd > 0),
    locations      text[] CHECK (cardinality(locations) > 0),
    prefer_fast    boolean,
    updated_at     timestamptz NOT NULL DEFAULT now(),
    updated_by     text NOT NULL DEFAULT ''
);

COMMENT ON TABLE devbox_quote_defaults IS 'An account''s saved burst devbox quote defaults: each set column replaces the env default for its proposals (NULL keeps it)';
COMMENT ON COLUMN devbox_quote_defaults.min_ram_gib IS 'Minimum RAM in GiB a quote must have';
COMMENT ON COLUMN devbox_quote_defaults.min_cpus IS 'Minimum CPU threads a quote must have';
COMMENT ON COLUMN devbox_quote_defaults.max_hourly_usd IS 'Price ceiling in USD per hour (at most DEVBOXES_MAX_HOURLY_USD_LIMIT)';
COMMENT ON COLUMN devbox_quote_defaults.locations IS 'Datacenter locations a quote may use (of DEVBOXES_LOCATIONS)';
COMMENT ON COLUMN devbox_quote_defaults.prefer_fast IS 'Quote the fastest CPU under the ceiling instead of the cheapest listing';
COMMENT ON COLUMN devbox_quote_defaults.updated_by IS 'Who saved them';

ALTER TABLE devbox_quote_defaults ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON devbox_quote_defaults FOR SELECT
    USING (account_id = (SELECT current_account_id()));
