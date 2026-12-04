-- The secret broker's pdw engine (V2): per-run PDW child tokens minted with the PDW issuer token
-- the broker holds sealed (secret_broker_roots name pdw_issuer). Nothing in V1 reads or writes these.
--
-- A catalog entry may now point at the pdw engine instead of a Vaultwarden item. Such an entry has
-- no vault item and no proxy rule, and is delivered only through the gateway's /pdw/ route
-- (delivery proxy): the child token never enters a container. An account has at most one.
--
-- access narrows what a minted credential may do: read refuses every PDW tool that writes (proposed
-- mutations, feed_push and the rest) at the gateway and in the broker. A grant may pin it (from a
-- browser session), a run's request may ask for it (a workflow that declares pdw: read); either one
-- saying read makes it read. NULL is write: PDW's own review gate still decides every mutation.

ALTER TABLE secret_catalog DROP CONSTRAINT secret_catalog_engine_check;
ALTER TABLE secret_catalog ADD CONSTRAINT secret_catalog_engine_check CHECK (engine IN ('static', 'pdw'));
ALTER TABLE secret_catalog ADD CONSTRAINT secret_catalog_pdw_shape CHECK (
    engine <> 'pdw' OR (vault_item_id = '' AND delivery_default = 'proxy' AND proxy_rule IS NULL));
CREATE UNIQUE INDEX secret_catalog_one_pdw ON secret_catalog (account_id) WHERE engine = 'pdw';

COMMENT ON COLUMN secret_catalog.engine IS
    'static: a Vaultwarden item; pdw: a per-run PDW child token minted by the broker, only through the gateway''s /pdw/ route';

ALTER TABLE secret_grants ADD COLUMN access text CHECK (access IN ('read', 'write'));
ALTER TABLE secret_requests ADD COLUMN access text CHECK (access IN ('read', 'write'));

COMMENT ON COLUMN secret_grants.access IS
    'For a minting engine (pdw): read refuses writes; NULL or write: as the engine allows. Read on the grant or the request wins';
COMMENT ON COLUMN secret_requests.access IS
    'What the run asked for (a workflow declaring pdw: read asks read); NULL: as granted. It narrows, never widens, the grant';

-- The broker records what a run asked for, access included.
GRANT INSERT (access) ON secret_requests TO intelligence_secret_broker;
