-- A Paseo bot turn gets a PDW child token of its own, as a container bot turn does, so PDW records
-- which bot asked (bot:<slug>). It has no container run credential, so its child names the turn.
ALTER TABLE derived_credentials DROP CONSTRAINT derived_credentials_check;
ALTER TABLE derived_credentials ADD CONSTRAINT derived_credentials_owner
    CHECK (run_credential_id IS NOT NULL
        OR (kind = 'gateway' AND host <> '')
        OR (kind = 'pdw_token' AND host <> '' AND bot_turn_id IS NOT NULL)) NOT VALID;
ALTER TABLE derived_credentials VALIDATE CONSTRAINT derived_credentials_owner;

COMMENT ON COLUMN derived_credentials.bot_turn_id IS
    'The Paseo bot turn (bot_turns.id) this gateway or PDW token belongs to when it has no container root credential; container bot turns carry bot_turn_id on run_credentials';

-- A turn's end, however it ends, ends its PDW child at once: the secret broker then revokes it in
-- PDW (revoke_result stays empty until it has). Gateway tokens end as before.
CREATE OR REPLACE FUNCTION bot_turns_revoke_credentials_on_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'run_ended'
     WHERE bot_turn_id = NEW.id AND revoked_at IS NULL;
    UPDATE derived_credentials SET revoked_at = now()
     WHERE bot_turn_id = NEW.id AND kind = 'pdw_token' AND revoked_at IS NULL;
    -- Paseo bot turns set status = 'succeeded' as soon as the agent runs `intelligence bot done`
    -- (and settled_at can follow within a second), before the agent processes that tool result and
    -- finishes its final LLM call. Keep succeeded Paseo gateway tokens live until a newer turn
    -- of the same bot mints a token or TTL expires; revoke immediately on failed/canceled.
    IF NEW.status IN ('failed', 'canceled') THEN
        UPDATE derived_credentials SET revoked_at = now(), revoke_result = 'ok'
         WHERE bot_turn_id = NEW.id AND kind = 'gateway' AND revoked_at IS NULL;
    END IF;
    RETURN NEW;
END;
$$;

-- The broker names the bot by its slug, and records the child against the turn.
GRANT SELECT (slug) ON bots TO intelligence_secret_broker;
GRANT INSERT (bot_turn_id) ON derived_credentials TO intelligence_secret_broker;
DROP POLICY secret_broker_mints ON derived_credentials;
CREATE POLICY secret_broker_mints ON derived_credentials FOR INSERT TO intelligence_secret_broker
    WITH CHECK (kind <> 'gateway' AND token_hash IS NULL
        AND (run_credential_id IS NOT NULL OR (kind = 'pdw_token' AND bot_turn_id IS NOT NULL)));
