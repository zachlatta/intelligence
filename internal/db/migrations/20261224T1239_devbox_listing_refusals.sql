-- Orders a provider refused though the listing was for sale (Hetzner Robot's 412
-- PRECONDITION_FAILED). A refused listing is neither quoted nor ordered again until retry_after.
-- Refusals of one listing after another are about the provider's account, not the listing: from
-- the second in a row, orders_paused_until stops the queue detector's proposals for a while.
--
-- Only adds a table: a server from before it goes on as it did, quoting refused listings again.
CREATE TABLE devbox_listing_refusals (
    id                  bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id          bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    provider            text NOT NULL,
    product_id          text NOT NULL,
    code                text NOT NULL DEFAULT '',
    message             text NOT NULL DEFAULT '',
    refused_at          timestamptz NOT NULL,
    retry_after         timestamptz NOT NULL,
    orders_paused_until timestamptz
);

CREATE INDEX devbox_listing_refusals_provider ON devbox_listing_refusals (provider, refused_at DESC);

COMMENT ON TABLE devbox_listing_refusals IS 'Burst host orders the provider refused (Hetzner Robot''s 412), newest last: nothing was bought. Hetzner Robot''s web interface says why';
COMMENT ON COLUMN devbox_listing_refusals.account_id IS 'The account whose approved order was refused; the cooldowns hold for every account, as they share the provider''s';
COMMENT ON COLUMN devbox_listing_refusals.product_id IS 'The auction listing';
COMMENT ON COLUMN devbox_listing_refusals.message IS 'What the provider answered';
COMMENT ON COLUMN devbox_listing_refusals.retry_after IS 'Until then the listing is neither quoted nor ordered';
COMMENT ON COLUMN devbox_listing_refusals.orders_paused_until IS 'Set from the second refusal in a row: until then, or until an order goes through, a long queue proposes no burst host (a person still can)';

ALTER TABLE devbox_listing_refusals ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON devbox_listing_refusals FOR SELECT
    USING (account_id = (SELECT current_account_id()));
