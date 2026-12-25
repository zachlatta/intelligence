-- gateway_requests takes its bot turn from the token that made the request.
--
-- The gateway deploys on its own (deploy/gateway/README.md), so the one that runs may predate bot
-- attribution: it verifies a bot turn's token and records its credential_id, but leaves bot_id,
-- bot_turn_id and routine_id NULL, and bot_llm_usage stays empty. The token's own row says whose it
-- is, by the join the gateway's verifier makes (a Paseo turn's derived_credentials.bot_turn_id, or a
-- container turn's root credential), so the trigger fills them for any gateway, and the update does
-- for the rows already written.

CREATE FUNCTION gateway_requests_bot_turn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    SELECT t.bot_id, t.id, t.routine_id INTO NEW.bot_id, NEW.bot_turn_id, NEW.routine_id
      FROM derived_credentials d
      LEFT JOIN run_credentials r ON r.id = d.run_credential_id
      JOIN bot_turns t ON t.id = coalesce(r.bot_turn_id, d.bot_turn_id)
     WHERE d.id = NEW.credential_id AND t.account_id = NEW.account_id;
    RETURN NEW;
END
$$;

CREATE TRIGGER gateway_requests_bot_turn BEFORE INSERT ON gateway_requests
    FOR EACH ROW WHEN (NEW.bot_turn_id IS NULL AND NEW.run_id IS NULL AND NEW.credential_id IS NOT NULL)
    EXECUTE FUNCTION gateway_requests_bot_turn();

UPDATE gateway_requests g
   SET bot_id = t.bot_id, bot_turn_id = t.id, routine_id = t.routine_id
  FROM derived_credentials d
  LEFT JOIN run_credentials r ON r.id = d.run_credential_id
  JOIN bot_turns t ON t.id = coalesce(r.bot_turn_id, d.bot_turn_id)
 WHERE d.id = g.credential_id AND t.account_id = g.account_id
   AND g.bot_turn_id IS NULL AND g.run_id IS NULL;
