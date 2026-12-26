-- Prompt cache writes by lifetime (README, Prompt cache lifetimes).
--
-- Anthropic reports how much of a response's cache write is kept for 5 minutes and how much for an
-- hour (usage.cache_creation.ephemeral_5m_input_tokens and ephemeral_1h_input_tokens). The gateway
-- stores both beside cache_write_tokens, their total, so SQL can tell which lifetime a session got.
--
-- Existing rows keep 0 in both: nothing is backfilled. A gateway that predates the columns keeps
-- writing (its rows read 0 in both), and a newer gateway against a schema without them writes the
-- rest (internal/gateway DBStore.Write).

ALTER TABLE gateway_requests
    ADD COLUMN cache_write_5m_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_write_5m_tokens >= 0),
    ADD COLUMN cache_write_1h_tokens bigint NOT NULL DEFAULT 0 CHECK (cache_write_1h_tokens >= 0);

COMMENT ON COLUMN gateway_requests.cache_write_5m_tokens IS
    'The part of cache_write_tokens cached for 5 minutes (Anthropic); 0 in both this and cache_write_1h_tokens beside a cache write: not reported, or a row from before the columns';
COMMENT ON COLUMN gateway_requests.cache_write_1h_tokens IS
    'The part of cache_write_tokens cached for an hour (Anthropic)';

-- The usage views with both, appended. est_cost_usd: model_prices holds the 5-minute write's rate
-- (1.25 times the input price); an hour's write is 2 times it, so 0.6 of the 5-minute rate more.
-- Only Claude rows have such writes, and older rows, with 0, keep their estimate.

CREATE OR REPLACE VIEW run_llm_usage WITH (security_invoker = true) AS
SELECT g.account_id,
       g.run_id,
       r.workflow_id,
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
       CASE WHEN bool_and(p.model IS NOT NULL) THEN
           round(sum(g.input_tokens * p.input_usd_per_mtok
                     + g.cache_write_tokens * p.cache_write_usd_per_mtok
                     + g.cache_write_1h_tokens * p.cache_write_usd_per_mtok * 0.6
                     + g.cache_read_tokens * p.cache_read_usd_per_mtok
                     + g.output_tokens * p.output_usd_per_mtok) / 1000000, 6)
       END AS est_cost_usd,
       sum(g.cache_write_5m_tokens)::bigint AS cache_write_5m_tokens,
       sum(g.cache_write_1h_tokens)::bigint AS cache_write_1h_tokens
FROM gateway_requests g
JOIN workflow_runs r ON r.id = g.run_id
LEFT JOIN LATERAL (
    SELECT mp.model, mp.input_usd_per_mtok, mp.cache_write_usd_per_mtok, mp.cache_read_usd_per_mtok, mp.output_usd_per_mtok
    FROM model_prices mp
    WHERE mp.provider = g.provider AND mp.model = g.model AND mp.effective_from <= g.started_at
    ORDER BY mp.effective_from DESC
    LIMIT 1
) p ON true
GROUP BY g.account_id, g.run_id, r.workflow_id, g.provider, g.model;

CREATE OR REPLACE VIEW workflow_llm_usage WITH (security_invoker = true) AS
SELECT u.account_id,
       u.workflow_id,
       w.name AS workflow_name,
       u.provider,
       u.model,
       count(*)::bigint AS runs,
       sum(u.requests)::bigint AS requests,
       sum(u.errors)::bigint AS errors,
       sum(u.rate_limited)::bigint AS rate_limited,
       sum(u.input_tokens)::bigint AS input_tokens,
       sum(u.cache_write_tokens)::bigint AS cache_write_tokens,
       sum(u.cache_read_tokens)::bigint AS cache_read_tokens,
       sum(u.output_tokens)::bigint AS output_tokens,
       sum(u.reasoning_tokens)::bigint AS reasoning_tokens,
       min(u.first_at) AS first_at,
       max(u.last_at) AS last_at,
       CASE WHEN bool_and(u.est_cost_usd IS NOT NULL) THEN sum(u.est_cost_usd) END AS est_cost_usd,
       sum(u.cache_write_5m_tokens)::bigint AS cache_write_5m_tokens,
       sum(u.cache_write_1h_tokens)::bigint AS cache_write_1h_tokens
FROM run_llm_usage u
JOIN workflows w ON w.id = u.workflow_id
GROUP BY u.account_id, u.workflow_id, w.name, u.provider, u.model;

CREATE OR REPLACE VIEW bot_llm_usage WITH (security_invoker = true) AS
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
                     + g.cache_write_1h_tokens * p.cache_write_usd_per_mtok * 0.6
                     + g.cache_read_tokens * p.cache_read_usd_per_mtok
                     + g.output_tokens * p.output_usd_per_mtok) / 1000000, 6)
       END AS est_cost_usd,
       sum(g.cache_write_5m_tokens)::bigint AS cache_write_5m_tokens,
       sum(g.cache_write_1h_tokens)::bigint AS cache_write_1h_tokens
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
                     + g.cache_write_1h_tokens * p.cache_write_usd_per_mtok * 0.6
                     + g.cache_read_tokens * p.cache_read_usd_per_mtok
                     + g.output_tokens * p.output_usd_per_mtok) / 1000000, 6)
       END AS est_cost_usd,
       count(DISTINCT g.bot_turn_id)::bigint AS bot_turns,
       sum(g.cache_write_5m_tokens)::bigint AS cache_write_5m_tokens,
       sum(g.cache_write_1h_tokens)::bigint AS cache_write_1h_tokens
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
       g.routine_id,
       g.cache_write_5m_tokens,
       g.cache_write_1h_tokens
FROM gateway_requests g
CROSS JOIN LATERAL (
    SELECT count(DISTINCT s.agent_id)::int AS n,
           array_agg(DISTINCT s.agent_id ORDER BY s.agent_id) AS agents
    FROM run_agent_sessions s
    WHERE g.run_id IS NOT NULL AND g.client_session <> ''
      AND s.run_id = g.run_id AND s.provider = g.provider AND s.session_id = g.client_session
) m;
