-- Bots (phase 4 of 4): the container runtime (README, Bots: V2 container turns). A bot whose
-- runtime is container runs each turn in a fenced V2 run container of its own, holding a run
-- credential (irt_) bound to that turn and container, with a gateway token derived from it whose
-- PDW reach is the bot's pdw_capabilities (secret broker, PDW capabilities).
--
-- Additive only: run_credentials gains bot_turn_id, and a credential belongs to exactly one
-- workflow run or one bot turn (run_id stays as it was for every existing row). Readers that read
-- run_id already allow NULL (gateway_token_budgets, the gateway's grant query); a bot turn's
-- gateway tokens count against their own cap (scope credential).

ALTER TABLE run_credentials
    ADD COLUMN bot_turn_id uuid REFERENCES bot_turns(id) ON DELETE CASCADE;
ALTER TABLE run_credentials ALTER COLUMN run_id DROP NOT NULL;
ALTER TABLE run_credentials
    ADD CONSTRAINT run_credentials_run_or_bot_turn CHECK ((run_id IS NULL) <> (bot_turn_id IS NULL));

CREATE UNIQUE INDEX run_credentials_one_live_per_bot_turn ON run_credentials (bot_turn_id)
    WHERE revoked_at IS NULL AND bot_turn_id IS NOT NULL;
CREATE INDEX run_credentials_bot_turn ON run_credentials (bot_turn_id, generation)
    WHERE bot_turn_id IS NOT NULL;

COMMENT ON COLUMN run_credentials.bot_turn_id IS
    'The bot turn (bot_turns.id) the credential belongs to, when it is not a workflow run''s: a container bot''s turn. Exactly one of run_id and bot_turn_id is set';

ALTER TABLE bot_turns
    ADD COLUMN container_id     text NOT NULL DEFAULT '',
    ADD COLUMN pdw_capabilities jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(pdw_capabilities) = 'array');

COMMENT ON COLUMN bot_turns.container_id IS
    'The V2 run container a container bot''s turn runs in (ir-<turn12>-g<generation>), bound to its run credential; empty for a paseo turn';
COMMENT ON COLUMN bot_turns.pdw_capabilities IS
    'JSON array of the bot''s PDW capabilities when the turn started. Its PDW reach is these and the bot''s current ones together (narrowing a bot reaches a running turn; widening waits for its next)';

-- A bot turn that ends (whatever path ends it) revokes its run credentials, and with them every
-- gateway token and PDW child derived from them.
CREATE FUNCTION bot_turns_revoke_credentials_on_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'run_ended'
     WHERE bot_turn_id = NEW.id AND revoked_at IS NULL;
    RETURN NEW;
END;
$$;

CREATE TRIGGER bot_turns_revoke_credentials_on_end
    AFTER UPDATE OF status ON bot_turns
    FOR EACH ROW
    WHEN (NEW.status IN ('succeeded', 'failed', 'canceled') AND OLD.status IS DISTINCT FROM NEW.status)
    EXECUTE FUNCTION bot_turns_revoke_credentials_on_end();

-- The secret broker decides a bot turn's PDW reach from the turn's and its bot's capabilities: it
-- reads those columns and no others (no bot file, message or prompt).
GRANT SELECT (id, account_id, bot_id, status, pdw_capabilities) ON bot_turns TO intelligence_secret_broker;
GRANT SELECT (id, account_id, pdw_capabilities, deleted_at) ON bots TO intelligence_secret_broker;
CREATE POLICY secret_broker_reads ON bot_turns FOR SELECT TO intelligence_secret_broker USING (true);
CREATE POLICY secret_broker_reads ON bots FOR SELECT TO intelligence_secret_broker USING (true);

-- pdw_write is retired: a bot's PDW capabilities are now the secret broker's
-- (secretbroker.PDWCapabilities), and what pdw_write offered (proposals) is pdw_propose_mutation.
-- Each bot that has it gets pdw_propose_mutation in its place, once, the rest kept in order.
-- bot_turns.pdw_capabilities is new here (every row '[]'), so it holds no pdw_write.
UPDATE bots b SET pdw_capabilities = (
    SELECT coalesce(jsonb_agg(to_jsonb(r.cap) ORDER BY r.pos), '[]'::jsonb)
    FROM (
        SELECT DISTINCT ON (c.cap) c.cap, c.pos
        FROM (
            SELECT CASE WHEN e.cap = 'pdw_write' THEN 'pdw_propose_mutation' ELSE e.cap END AS cap, e.pos
            FROM jsonb_array_elements_text(b.pdw_capabilities) WITH ORDINALITY AS e(cap, pos)
        ) c
        ORDER BY c.cap, c.pos
    ) r
)
WHERE b.pdw_capabilities ? 'pdw_write';
