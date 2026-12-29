-- A container bot's routine gate runs in a short-lived V2 container of its own (docs/bots.md, V2
-- container turns: Its gates), with a run credential of its own: bound to the bot_gate_run command that
-- runs it, and to the bot whose gate it is, never to a turn or a workflow run. It opens the account's
-- read-only SQL and, through a gateway token, PDW, and nothing else.
--
-- Additive only: every credential there is keeps its one owner. The gateway and the secret broker
-- deploy on their own: one from before this knows no gate, and refuses it PDW.

-- deploy: overlap (the constraint replaced is a CHECK, which no upsert names; the new one takes every row the old version writes, and the new columns are nullable)

ALTER TABLE run_credentials
    ADD COLUMN gate_command_id uuid REFERENCES commands(id) ON DELETE CASCADE,
    ADD COLUMN gate_bot_id     uuid REFERENCES bots(id) ON DELETE CASCADE;

ALTER TABLE run_credentials
    DROP CONSTRAINT run_credentials_one_owner,
    ADD CONSTRAINT run_credentials_one_owner CHECK (num_nonnulls(run_id, bot_turn_id, train_id, gate_command_id) = 1),
    ADD CONSTRAINT run_credentials_gate_bot CHECK ((gate_command_id IS NULL) = (gate_bot_id IS NULL));

CREATE UNIQUE INDEX run_credentials_one_live_per_gate ON run_credentials (gate_command_id)
    WHERE revoked_at IS NULL AND gate_command_id IS NOT NULL;
CREATE INDEX run_credentials_gate ON run_credentials (gate_command_id, generation)
    WHERE gate_command_id IS NOT NULL;
CREATE INDEX run_credentials_gate_bot ON run_credentials (gate_bot_id)
    WHERE gate_bot_id IS NOT NULL;

COMMENT ON COLUMN run_credentials.gate_command_id IS
    'The bot_gate_run command (commands.id) the credential belongs to, when it is a container bot''s routine gate''s. Exactly one of run_id, bot_turn_id, train_id and gate_command_id is set';
COMMENT ON COLUMN run_credentials.gate_bot_id IS
    'The bot (bots.id) whose gate gate_command_id runs; set with it';

-- A gate command that ends, however it ends, revokes its credential, and with it the gateway token
-- and PDW child derived from it. The host revokes it too, before it reports the verdict.
CREATE FUNCTION commands_revoke_gate_credentials_on_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'run_ended'
     WHERE gate_command_id = NEW.id AND revoked_at IS NULL;
    RETURN NEW;
END;
$$;

CREATE TRIGGER commands_revoke_gate_credentials_on_end
    AFTER UPDATE OF status ON commands
    FOR EACH ROW
    WHEN (NEW.kind = 'bot_gate_run' AND NEW.status IN ('succeeded', 'failed', 'expired') AND OLD.status IS DISTINCT FROM NEW.status)
    EXECUTE FUNCTION commands_revoke_gate_credentials_on_end();

-- A gate's PDW requests are its bot's, with no turn.
CREATE OR REPLACE FUNCTION gateway_requests_bot_turn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    SELECT coalesce(t.bot_id, r.gate_bot_id), t.id, t.routine_id INTO NEW.bot_id, NEW.bot_turn_id, NEW.routine_id
      FROM derived_credentials d
      LEFT JOIN run_credentials r ON r.id = d.run_credential_id
      LEFT JOIN bot_turns t ON t.id = coalesce(r.bot_turn_id, d.bot_turn_id) AND t.account_id = NEW.account_id
     WHERE d.id = NEW.credential_id AND d.account_id = NEW.account_id;
    RETURN NEW;
END
$$;
