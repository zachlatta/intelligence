-- Which agent made a gateway call (README, Agent API gateway, Which agent made a call).
--
-- The gateway authenticates a request's token, so the run, token and host of each
-- gateway_requests row are trusted. It cannot tell which of a V2 run's agents sent it: every agent
-- shares the container and its relay, so nothing it receives names the agent in a way the guest
-- could not forge, and gateway_requests.agent_id stays empty. What it can keep is the session id
-- the client sent (Claude Code's X-Claude-Code-Session-Id, Codex's session-id), only in the UUID
-- shape those CLIs use, and the host can report which session each agent of the run's Paseo daemon
-- holds (run_agent_sessions). Matching the two gives a guest-reported association: both sides
-- come from inside the container. The views below keep every request, so run and login totals
-- stay whole, and show unknown and ambiguous ones as such. Nothing here holds a body, a prompt, a
-- header value other than a UUID-shaped session id, or a token.

ALTER TABLE gateway_requests
    ADD COLUMN client_session text NOT NULL DEFAULT '',
    ADD COLUMN client_session_state text NOT NULL DEFAULT 'unrecorded';

ALTER TABLE gateway_requests
    ADD CONSTRAINT gateway_requests_client_session_shape CHECK (
        (client_session_state = 'uuid' AND client_session ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')
        OR (client_session_state IN ('unrecorded', 'absent', 'malformed', 'conflicting') AND client_session = '')) NOT VALID;
ALTER TABLE gateway_requests VALIDATE CONSTRAINT gateway_requests_client_session_shape;

COMMENT ON COLUMN gateway_requests.agent_id IS
    'never set: the gateway cannot tell a run''s agents apart from anything they send (see gateway_request_agents)';
COMMENT ON COLUMN gateway_requests.client_session IS
    'the session id the client sent (Claude Code''s X-Claude-Code-Session-Id, Codex''s session-id), only when it is a UUID; client-sent, so never proof of an agent';
COMMENT ON COLUMN gateway_requests.client_session_state IS
    'uuid (client_session holds it), absent (none sent), malformed (something else was sent and not kept), conflicting (more than one was sent: none is kept) or unrecorded (a gateway that predates it, or a secret route)';

CREATE INDEX gateway_requests_run_session ON gateway_requests (run_id, provider, client_session)
    WHERE run_id IS NOT NULL AND client_session <> '';

-- Each session a V2 run's agent held, as the run's host read it from the run's own Paseo daemon
-- (POST /api/v2/runs/{id}/container/agent-sessions). The daemon runs inside the container, so
-- this is the guest's own account of its agents, read by the host.
CREATE TABLE run_agent_sessions (
    run_id         uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    provider       text NOT NULL CHECK (provider ~ '^[a-z][a-z0-9_-]{0,31}$'),
    session_id     text NOT NULL CHECK (session_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'),
    agent_id       text NOT NULL CHECK (agent_id <> '' AND length(agent_id) <= 200),
    parent_id      text NOT NULL DEFAULT '' CHECK (length(parent_id) <= 200),
    host           text NOT NULL CHECK (host <> ''),
    container_id   text NOT NULL CHECK (container_id <> ''),
    generation     integer NOT NULL CHECK (generation >= 0),
    role_at_report text NOT NULL DEFAULT '' CHECK (role_at_report IN ('', 'orchestrator', 'project_finder')),
    step           integer CHECK (step >= 0),
    first_seen_at  timestamptz NOT NULL,
    last_seen_at   timestamptz NOT NULL,
    PRIMARY KEY (run_id, provider, session_id, agent_id)
);

CREATE INDEX run_agent_sessions_account ON run_agent_sessions (account_id, last_seen_at DESC);

COMMENT ON TABLE run_agent_sessions IS
    'Each provider session a V2 run''s agent held, as the run''s host read it from the run''s own Paseo daemon (guest-reported): the key gateway_requests.client_session is matched on';
COMMENT ON COLUMN run_agent_sessions.session_id IS 'the agent''s provider session id (Paseo''s persistence session id), a UUID';
COMMENT ON COLUMN run_agent_sessions.container_id IS 'the container (and generation) whose daemon reported it first';
COMMENT ON COLUMN run_agent_sessions.role_at_report IS
    'orchestrator or project_finder when the run named the agent so when it was first reported (a restarted run names a new one), else empty';
COMMENT ON COLUMN run_agent_sessions.step IS 'the run''s step when it was first reported';

ALTER TABLE run_agent_sessions ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON run_agent_sessions FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Each reported agent of a V2 run with its role, from what the server itself recorded: the run's
-- orchestrator and project finder (now or when first reported), a gate reviewer (it recorded a
-- review), a builder (it was in the run's daemon when the run left a work step), else other.
CREATE VIEW run_agent_roles WITH (security_invoker = true) AS
SELECT s.run_id,
       s.account_id,
       s.agent_id,
       max(s.parent_id) AS parent_id,
       CASE
           WHEN bool_or(s.role_at_report = 'orchestrator') OR s.agent_id = r.orchestrator_id THEN 'orchestrator'
           WHEN bool_or(s.role_at_report = 'project_finder') OR s.agent_id = r.project_agent_id THEN 'project_finder'
           WHEN EXISTS (SELECT 1 FROM gate_attestations a
                        WHERE a.run_id = s.run_id AND a.kind = 'review' AND a.agent_id = s.agent_id) THEN 'reviewer'
           WHEN EXISTS (SELECT 1 FROM workflow_run_step_agents w
                        WHERE w.run_id = s.run_id AND w.agent_id = s.agent_id) THEN 'builder'
           ELSE 'other'
       END AS role,
       count(*)::int AS sessions,
       min(s.first_seen_at) AS first_seen_at,
       max(s.last_seen_at) AS last_seen_at
FROM run_agent_sessions s
JOIN workflow_runs r ON r.id = s.run_id
GROUP BY s.run_id, s.account_id, s.agent_id, r.orchestrator_id, r.project_agent_id;

COMMENT ON VIEW run_agent_roles IS
    'Each V2 run agent that reported a session, with its role (orchestrator, project_finder, reviewer, builder or other) from the run''s own records';

-- One row for every gateway_requests row (so any sum by run or login keeps its total), with the
-- agent it is associated with when exactly one of the run's reported agents held its session.
--   trusted_scope:  what the gateway itself verified: run (a run's token), token (a host-scoped or
--                   client token) or none.
--   agent_evidence: guest_reported (one agent), ambiguous (more than one: candidate_agents lists
--                   them) or unknown (unknown_reason says why). No agent association is trusted.
CREATE VIEW gateway_request_agents WITH (security_invoker = true) AS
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
       CASE WHEN g.run_id IS NOT NULL THEN 'run' WHEN g.credential_id IS NOT NULL THEN 'token' ELSE 'none' END AS trusted_scope,
       CASE WHEN m.n = 1 THEN 'guest_reported' WHEN m.n > 1 THEN 'ambiguous' ELSE 'unknown' END AS agent_evidence,
       CASE WHEN m.n = 1 THEN m.agents[1] END AS agent_id,
       CASE WHEN m.n = 1 THEN (SELECT ro.role FROM run_agent_roles ro WHERE ro.run_id = g.run_id AND ro.agent_id = m.agents[1]) END AS agent_role,
       coalesce(m.agents, ARRAY[]::text[]) AS candidate_agents,
       CASE
           WHEN m.n >= 1 THEN ''
           WHEN g.provider LIKE 'secret:%' THEN 'not_a_model_call'
           WHEN g.run_id IS NULL THEN 'not_a_run'
           WHEN g.client_session_state = 'unrecorded' THEN 'session_not_recorded'
           WHEN g.client_session_state = 'absent' THEN 'no_session'
           WHEN g.client_session_state = 'malformed' THEN 'malformed_session'
           WHEN g.client_session_state = 'conflicting' THEN 'conflicting_sessions'
           ELSE 'session_not_reported'
       END AS unknown_reason,
       (g.client_session <> '' AND EXISTS (
           SELECT 1 FROM run_agent_transcripts t
           WHERE t.run_id = g.run_id AND t.provider = g.provider AND t.session_id = g.client_session)) AS session_in_transcripts
FROM gateway_requests g
CROSS JOIN LATERAL (
    SELECT count(DISTINCT s.agent_id)::int AS n,
           array_agg(DISTINCT s.agent_id ORDER BY s.agent_id) AS agents
    FROM run_agent_sessions s
    WHERE g.run_id IS NOT NULL AND g.client_session <> ''
      AND s.run_id = g.run_id AND s.provider = g.provider AND s.session_id = g.client_session
) m;

COMMENT ON VIEW gateway_request_agents IS
    'Every gateway request with the run agent its client session matches (guest_reported), ambiguous, or unknown with the reason; one row per gateway_requests row, so totals by run or login stay whole';

-- Each run's (or, for host-scoped and client tokens, each run-less) gateway use by login, split by
-- how far it is attributed: requests and tokens in all, guest_reported, ambiguous and unknown. The
-- parts add up to the whole, and the whole is gateway_requests' own.
CREATE VIEW gateway_attribution_totals WITH (security_invoker = true) AS
SELECT account_id,
       run_id,
       provider,
       login_id,
       count(*)::bigint AS requests,
       count(*) FILTER (WHERE agent_evidence = 'guest_reported')::bigint AS requests_guest_reported,
       count(*) FILTER (WHERE agent_evidence = 'ambiguous')::bigint AS requests_ambiguous,
       count(*) FILTER (WHERE agent_evidence = 'unknown')::bigint AS requests_unknown,
       sum(total_tokens)::bigint AS total_tokens,
       coalesce(sum(total_tokens) FILTER (WHERE agent_evidence = 'guest_reported'), 0)::bigint AS tokens_guest_reported,
       coalesce(sum(total_tokens) FILTER (WHERE agent_evidence = 'ambiguous'), 0)::bigint AS tokens_ambiguous,
       coalesce(sum(total_tokens) FILTER (WHERE agent_evidence = 'unknown'), 0)::bigint AS tokens_unknown,
       min(started_at) AS first_at,
       max(started_at) AS last_at
FROM gateway_request_agents
GROUP BY account_id, run_id, provider, login_id;

COMMENT ON VIEW gateway_attribution_totals IS
    'Gateway requests and tokens by run, provider and login, split into guest_reported, ambiguous and unknown agent attribution; the parts add up to the totals';

-- A V2 run's gateway use by agent: one row per (provider, agent or the reason there is none).
CREATE VIEW run_gateway_agent_usage WITH (security_invoker = true) AS
SELECT account_id,
       run_id,
       provider,
       agent_evidence,
       agent_id,
       agent_role,
       candidate_agents,
       unknown_reason,
       count(*)::bigint AS requests,
       count(*) FILTER (WHERE failover_from IS NOT NULL)::bigint AS failovers,
       count(*) FILTER (WHERE status = 0 OR status >= 400)::bigint AS failed_requests,
       sum(input_tokens)::bigint AS input_tokens,
       sum(cache_write_tokens)::bigint AS cache_write_tokens,
       sum(cache_read_tokens)::bigint AS cache_read_tokens,
       sum(output_tokens)::bigint AS output_tokens,
       sum(reasoning_tokens)::bigint AS reasoning_tokens,
       sum(total_tokens)::bigint AS total_tokens,
       min(started_at) AS first_at,
       max(started_at) AS last_at
FROM gateway_request_agents
WHERE run_id IS NOT NULL
GROUP BY account_id, run_id, provider, agent_evidence, agent_id, agent_role, candidate_agents, unknown_reason;

COMMENT ON VIEW run_gateway_agent_usage IS
    'A run''s gateway requests and tokens by agent (guest_reported), by candidate set (ambiguous) or by why none is known (unknown); sums to the run''s total';
