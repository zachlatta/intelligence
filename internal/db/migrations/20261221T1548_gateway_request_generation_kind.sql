-- Antigravity (agy) generation kinds in gateway_requests (README, Agent API gateway, Which agent
-- made a call).
--
-- agy sends no session header. Each streamGenerateContent body labels itself with a top-level
-- requestId and requestType: an agent turn (print mode or ACP) is requestType "agent" with
-- requestId agent/<native session UUID>/<milliseconds>/<request UUID>/<index>, and agy's own
-- checkpoint call is requestType "checkpoint" with requestId checkpoint/<request UUID>, and no
-- session. The gateway reads that label from a run's request (in the replay buffer it already
-- keeps), and keeps only the kind and, for an agent turn, the native session UUID in
-- client_session, where the views match it against the run's reported agent sessions as they do
-- Claude Code's and Codex's. The label is the guest's say-so: it never authenticates an agent,
-- never changes routing, and never makes a request trusted. No request id, prompt, body or the
-- nested numeric request.sessionId is kept.
--
-- Only a run's Cloud Code generation call (run_id set, provider antigravity, path
-- /v1internal:streamGenerateContent) may carry a kind other than unrecorded.
--
-- Existing rows stay unrecorded: nothing is backfilled. A gateway that predates the column keeps
-- writing (its rows read unrecorded), and a newer gateway against a schema without it writes the
-- sessions without the kinds (internal/gateway DBStore.Write).

ALTER TABLE gateway_requests
    ADD COLUMN generation_kind text NOT NULL DEFAULT 'unrecorded';

ALTER TABLE gateway_requests
    ADD CONSTRAINT gateway_requests_generation_kind CHECK (
        generation_kind = 'unrecorded'
        OR (run_id IS NOT NULL AND provider = 'antigravity' AND path = '/v1internal:streamGenerateContent' AND (
            (generation_kind = 'agent' AND client_session_state = 'uuid')
            OR (generation_kind = 'checkpoint' AND client_session_state = 'absent' AND client_session = '')
            OR (generation_kind = 'unclassified' AND client_session_state = 'malformed' AND client_session = '')))) NOT VALID;
ALTER TABLE gateway_requests VALIDATE CONSTRAINT gateway_requests_generation_kind;

COMMENT ON COLUMN gateway_requests.generation_kind IS
    'how a V2 run''s Antigravity generation call labels itself: agent (client_session is the agent''s native session), checkpoint (agy''s own checkpoint call: no session, no agent), unclassified (its requestId and requestType did not agree exactly: nothing kept) or unrecorded (any other request, a row from before this column, or a gateway that predates it); guest-made, never proof of an agent';

-- The same view, with the kind, and a checkpoint or an unclassified generation as its own reason.
-- Every row is still kept, so a checkpoint keeps its charge, assigned to no agent.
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
       CASE WHEN g.run_id IS NOT NULL THEN 'run' WHEN g.credential_id IS NOT NULL THEN 'token' ELSE 'none' END AS trusted_scope,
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
       g.generation_kind
FROM gateway_requests g
CROSS JOIN LATERAL (
    SELECT count(DISTINCT s.agent_id)::int AS n,
           array_agg(DISTINCT s.agent_id ORDER BY s.agent_id) AS agents
    FROM run_agent_sessions s
    WHERE g.run_id IS NOT NULL AND g.client_session <> ''
      AND s.run_id = g.run_id AND s.provider = g.provider AND s.session_id = g.client_session
) m;

COMMENT ON VIEW gateway_request_agents IS
    'Every gateway request with the run agent its client session matches (guest_reported), ambiguous, or unknown with the reason (an Antigravity checkpoint is unknown with reason checkpoint, keeping its own charge); one row per gateway_requests row, so totals by run or login stay whole';

-- The same totals, with checkpoints' requests and tokens beside them (a part of the unknown ones).
CREATE OR REPLACE VIEW gateway_attribution_totals WITH (security_invoker = true) AS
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
       max(started_at) AS last_at,
       count(*) FILTER (WHERE generation_kind = 'checkpoint')::bigint AS requests_checkpoint,
       coalesce(sum(total_tokens) FILTER (WHERE generation_kind = 'checkpoint'), 0)::bigint AS tokens_checkpoint
FROM gateway_request_agents
GROUP BY account_id, run_id, provider, login_id;

COMMENT ON VIEW gateway_attribution_totals IS
    'Gateway requests and tokens by run, provider and login, split into guest_reported, ambiguous and unknown agent attribution (the parts add up to the totals), and the Antigravity checkpoints among the unknown';
