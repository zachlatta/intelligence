-- Bot-turn gateway attribution, bot_llm_usage view, and narrow read-only SQL tokens.
--
-- 1. Bot-turn gateway attribution:
--    - derived_credentials gains bot_turn_id (for Paseo bot turns, which have no container root
--      credential; container bot turns already carry bot_turn_id on run_credentials).
--    - bot_turns_revoke_credentials_on_end revokes both run_credentials and derived_credentials
--      for a turn when it ends (triggering NOTIFY run_credential_revoked for each).
--    - gateway_requests gains bot_id, bot_turn_id and routine_id, recorded from the verified igt_
--      gateway token for both container and Paseo bot turns.
-- 2. Observability views:
--    - bot_llm_usage: per bot and turn, request counts, tokens, model, turn kind, routine id,
--      timings and estimated list-price cost.
--    - gateway_request_agents: recognises bot_turn as a trusted_scope and exposes bot_id,
--      bot_turn_id and routine_id.
--    - login_llm_usage_hourly: adds bot_turns beside runs.
-- 3. Narrow read-only SQL tokens (sql_read_tokens + sql_read_token_status):
--    - Scoped credential accepted only on /api/sql, executing queries through the account's
--      read-only Postgres role (RLS enforced, writes refused).

ALTER TABLE derived_credentials
    ADD COLUMN bot_turn_id uuid REFERENCES bot_turns(id) ON DELETE CASCADE;

ALTER TABLE derived_credentials
    ADD CONSTRAINT derived_credentials_run_or_bot_turn
    CHECK (NOT (run_credential_id IS NOT NULL AND bot_turn_id IS NOT NULL)) NOT VALID;
ALTER TABLE derived_credentials VALIDATE CONSTRAINT derived_credentials_run_or_bot_turn;

CREATE INDEX derived_credentials_bot_turn ON derived_credentials (bot_turn_id)
    WHERE bot_turn_id IS NOT NULL;

COMMENT ON COLUMN derived_credentials.bot_turn_id IS
    'The Paseo bot turn (bot_turns.id) this gateway token belongs to when it has no container root credential; container bot turns carry bot_turn_id on run_credentials';

CREATE OR REPLACE FUNCTION bot_turns_revoke_credentials_on_end() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE run_credentials SET revoked_at = now(), revoke_reason = 'run_ended'
     WHERE bot_turn_id = NEW.id AND revoked_at IS NULL;
    -- Paseo bot turns set status = 'succeeded' as soon as the agent runs `intelligence bot done`,
    -- before the agent processes that tool result and finishes its final LLM call. Keep their
    -- derived_credentials live until settled_at (or immediately on failed/canceled).
    IF NEW.status IN ('failed', 'canceled') THEN
        UPDATE derived_credentials SET revoked_at = now(), revoke_result = 'ok'
         WHERE bot_turn_id = NEW.id AND revoked_at IS NULL;
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION bot_turns_revoke_paseo_gateway_on_settle() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE derived_credentials SET revoked_at = now(), revoke_result = 'ok'
     WHERE bot_turn_id = NEW.id AND revoked_at IS NULL;
    RETURN NEW;
END;
$$;

CREATE TRIGGER bot_turns_revoke_paseo_gateway_on_settle
    AFTER UPDATE OF settled_at ON bot_turns
    FOR EACH ROW
    WHEN (NEW.settled_at IS NOT NULL AND OLD.settled_at IS NULL)
    EXECUTE FUNCTION bot_turns_revoke_paseo_gateway_on_settle();

ALTER TABLE gateway_requests
    ADD COLUMN bot_id      uuid REFERENCES bots(id) ON DELETE CASCADE,
    ADD COLUMN bot_turn_id uuid REFERENCES bot_turns(id) ON DELETE CASCADE,
    ADD COLUMN routine_id  uuid REFERENCES bot_routines(id) ON DELETE SET NULL;

CREATE INDEX gateway_requests_bot ON gateway_requests (bot_id, started_at DESC)
    WHERE bot_id IS NOT NULL;
CREATE INDEX gateway_requests_bot_turn ON gateway_requests (bot_turn_id, started_at)
    WHERE bot_turn_id IS NOT NULL;
CREATE INDEX gateway_requests_routine ON gateway_requests (routine_id, started_at DESC)
    WHERE routine_id IS NOT NULL;

COMMENT ON COLUMN gateway_requests.bot_id IS
    'The bot (bots.id) whose turn made this gateway request, from the verified gateway token; NULL when not a bot turn';
COMMENT ON COLUMN gateway_requests.bot_turn_id IS
    'The bot turn (bot_turns.id) that made this gateway request, from the verified gateway token; NULL when not a bot turn';
COMMENT ON COLUMN gateway_requests.routine_id IS
    'The bot routine (bot_routines.id) that fired the bot turn, when the turn is a routine turn; NULL otherwise';

-- Per-bot, per-turn LLM usage through the gateway, by provider and model.
CREATE VIEW bot_llm_usage WITH (security_invoker = true) AS
SELECT g.account_id,
       g.bot_id,
       b.slug AS bot_slug,
       b.name AS bot_name,
       g.bot_turn_id,
       t.kind AS turn_kind,
       coalesce(g.routine_id, t.routine_id) AS routine_id,
       t.runtime,
       g.provider,
       g.model,
       count(*)::bigint AS requests,
       count(*) FILTER (WHERE g.status >= 400 OR g.error_type <> '')::bigint AS errors,
       count(*) FILTER (WHERE g.status IN (429, 529) OR g.error_type = 'rate_limited')::bigint AS rate_limited,
       sum(g.input_tokens)::bigint AS input_tokens,
       sum(g.cache_write_tokens)::bigint AS cache_write_tokens,
       sum(g.cache_read_tokens)::bigint AS cache_read_tokens,
       sum(g.output_tokens)::bigint AS output_tokens,
       sum(g.reasoning_tokens)::bigint AS reasoning_tokens,
       sum(g.bytes_up)::bigint AS bytes_up,
       sum(g.bytes_down)::bigint AS bytes_down,
       min(g.started_at) AS first_at,
       max(g.started_at) AS last_at,
       t.started_at AS turn_started_at,
       t.finished_at AS turn_finished_at,
       CASE WHEN bool_and(p.model IS NOT NULL) THEN
           round(sum(g.input_tokens * p.input_usd_per_mtok
                     + g.cache_write_tokens * p.cache_write_usd_per_mtok
                     + g.cache_read_tokens * p.cache_read_usd_per_mtok
                     + g.output_tokens * p.output_usd_per_mtok) / 1000000, 6)
       END AS est_cost_usd
FROM gateway_requests g
JOIN bot_turns t ON t.id = g.bot_turn_id
JOIN bots b ON b.id = g.bot_id
LEFT JOIN LATERAL (
    SELECT mp.model, mp.input_usd_per_mtok, mp.cache_write_usd_per_mtok, mp.cache_read_usd_per_mtok, mp.output_usd_per_mtok
    FROM model_prices mp
    WHERE mp.provider = g.provider AND mp.model = g.model AND mp.effective_from <= g.started_at
    ORDER BY mp.effective_from DESC
    LIMIT 1
) p ON true
GROUP BY g.account_id, g.bot_id, b.slug, b.name, g.bot_turn_id, t.kind,
         coalesce(g.routine_id, t.routine_id), t.runtime, g.provider, g.model,
         t.started_at, t.finished_at;

COMMENT ON VIEW bot_llm_usage IS
    'Each bot turn''s gateway use per bot, turn, provider and model: requests, errors, input/cache/output/reasoning tokens, turn kind, routine id, runtime, timings and estimated list-price cost (security_invoker: account rows only)';

-- Fold bot-turn attribution into gateway_request_agents (append columns so existing callers keep
-- positional compatibility).
CREATE OR REPLACE VIEW gateway_request_agents WITH (security_invoker = true) AS
SELECT g.id AS request_id,
       g.account_id,
       g.run_id,
       g.credential_id,
       g.host,
       g.provider,
       g.login_id,
       g.model,
       g.status,
       g.error_type,
       g.started_at,
       g.failover_from,
       g.input_tokens,
       g.cache_write_tokens,
       g.cache_read_tokens,
       g.output_tokens,
       g.reasoning_tokens,
       g.input_tokens + g.cache_write_tokens + g.cache_read_tokens + g.output_tokens AS total_tokens,
       g.client_session_state,
       CASE
           WHEN g.run_id IS NOT NULL THEN 'run'
           WHEN g.bot_turn_id IS NOT NULL THEN 'bot_turn'
           WHEN g.credential_id IS NOT NULL THEN 'token'
           ELSE 'none'
       END AS trusted_scope,
       CASE WHEN m.n = 1 THEN 'guest_reported' WHEN m.n > 1 THEN 'ambiguous' ELSE 'unknown' END AS agent_evidence,
       CASE WHEN m.n = 1 THEN m.agents[1] END AS agent_id,
       CASE WHEN m.n = 1 THEN (SELECT ro.role FROM run_agent_roles ro WHERE ro.run_id = g.run_id AND ro.agent_id = m.agents[1]) END AS agent_role,
       coalesce(m.agents, ARRAY[]::text[]) AS candidate_agents,
       CASE
           WHEN m.n >= 1 THEN ''
           WHEN g.provider LIKE 'secret:%' THEN 'not_a_model_call'
           WHEN g.run_id IS NULL THEN 'not_a_run'
           WHEN g.generation_kind = 'checkpoint' THEN 'checkpoint'
           WHEN g.generation_kind = 'unclassified' THEN 'unclassified_generation'
           WHEN g.client_session_state = 'unrecorded' THEN 'session_not_recorded'
           WHEN g.client_session_state = 'absent' THEN 'no_session'
           WHEN g.client_session_state = 'malformed' THEN 'malformed_session'
           WHEN g.client_session_state = 'conflicting' THEN 'conflicting_sessions'
           ELSE 'session_not_reported'
       END AS unknown_reason,
       (g.client_session <> '' AND EXISTS (
           SELECT 1 FROM run_agent_transcripts t
           WHERE t.run_id = g.run_id AND t.account_id = g.account_id AND t.provider = g.provider
             AND t.client_session = g.client_session)) AS session_in_transcripts,
       g.generation_kind,
       g.bot_id,
       g.bot_turn_id,
       g.routine_id
FROM gateway_requests g
CROSS JOIN LATERAL (
    SELECT count(DISTINCT s.agent_id)::int AS n,
           array_agg(DISTINCT s.agent_id ORDER BY s.agent_id) AS agents
    FROM run_agent_sessions s
    WHERE g.run_id IS NOT NULL AND g.client_session <> ''
      AND s.run_id = g.run_id AND s.provider = g.provider AND s.session_id = g.client_session
) m;

COMMENT ON VIEW gateway_request_agents IS
    'Every gateway request with its trusted scope (run, bot_turn, token or none), bot turn identity when present, and the run agent its client session matches (guest_reported), ambiguous, or unknown with the reason; one row per gateway_requests row';

-- Fold bot_turns count into login_llm_usage_hourly (appended at end).
CREATE OR REPLACE VIEW login_llm_usage_hourly WITH (security_invoker = true) AS
SELECT g.account_id,
       g.login_id,
       l.provider,
       l.login,
       date_trunc('hour', g.started_at) AS hour,
       count(*)::bigint AS requests,
       count(*) FILTER (WHERE g.status >= 400 OR g.error_type <> '')::bigint AS errors,
       count(*) FILTER (WHERE g.status IN (429, 529) OR g.error_type = 'rate_limited')::bigint AS rate_limited,
       count(*) FILTER (WHERE g.failover_from IS NOT NULL)::bigint AS failovers,
       count(DISTINCT g.run_id)::bigint AS runs,
       sum(g.input_tokens)::bigint AS input_tokens,
       sum(g.cache_write_tokens)::bigint AS cache_write_tokens,
       sum(g.cache_read_tokens)::bigint AS cache_read_tokens,
       sum(g.output_tokens)::bigint AS output_tokens,
       sum(g.reasoning_tokens)::bigint AS reasoning_tokens,
       CASE WHEN bool_and(p.model IS NOT NULL) THEN
           round(sum(g.input_tokens * p.input_usd_per_mtok
                     + g.cache_write_tokens * p.cache_write_usd_per_mtok
                     + g.cache_read_tokens * p.cache_read_usd_per_mtok
                     + g.output_tokens * p.output_usd_per_mtok) / 1000000, 6)
       END AS est_cost_usd,
       count(DISTINCT g.bot_turn_id)::bigint AS bot_turns
FROM gateway_requests g
JOIN broker_provider_logins l ON l.id = g.login_id
LEFT JOIN LATERAL (
    SELECT mp.model, mp.input_usd_per_mtok, mp.cache_write_usd_per_mtok, mp.cache_read_usd_per_mtok, mp.output_usd_per_mtok
    FROM model_prices mp
    WHERE mp.provider = g.provider AND mp.model = g.model AND mp.effective_from <= g.started_at
    ORDER BY mp.effective_from DESC
    LIMIT 1
) p ON true
GROUP BY g.account_id, g.login_id, l.provider, l.login, date_trunc('hour', g.started_at);

COMMENT ON VIEW login_llm_usage_hourly IS
    'Each subscription login''s hourly gateway use: requests, errors, rate limits, failovers, distinct runs and bot turns, tokens and estimated list-price cost (security_invoker: account rows only)';

-- Narrow read-only SQL tokens: scoped credentials accepted only on /api/sql, reading through
-- the account's own read-only Postgres role (RLS enforced, writes refused).
CREATE TABLE sql_read_tokens (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name         text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
    token_prefix text NOT NULL CHECK (char_length(token_prefix) BETWEEN 1 AND 20),
    token_hash   text NOT NULL UNIQUE,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    last_used_at timestamptz,
    revoked_at   timestamptz,
    CHECK (expires_at > created_at)
);

CREATE INDEX sql_read_tokens_account ON sql_read_tokens (account_id, created_at DESC);

COMMENT ON TABLE sql_read_tokens IS
    'Scoped read-only SQL tokens (isql_) accepted only on /api/sql; only the SHA-256 hash and prefix are stored, never the raw token';

ALTER TABLE sql_read_tokens ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON sql_read_tokens FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE VIEW sql_read_token_status WITH (security_invoker = true) AS
SELECT id,
       account_id,
       name,
       token_prefix,
       created_at,
       expires_at,
       last_used_at,
       revoked_at,
       (revoked_at IS NULL AND expires_at > now()) AS active
FROM sql_read_tokens;

COMMENT ON VIEW sql_read_token_status IS
    'Each read-only SQL token of the account without its hash, with active (not revoked and not expired)';
