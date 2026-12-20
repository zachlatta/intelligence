-- Codex transcripts in gateway_request_agents.session_in_transcripts (README, Agent API gateway,
-- Which agent made a call).
--
-- A run's host records each copied session file with the file's name, less .jsonl, as its
-- session_id (runner CopyTranscripts). Claude Code names a session's file by its UUID, but Codex
-- names it rollout-YYYY-MM-DDTHH-MM-SS-<UUID>.jsonl, where the UUID is the session-id it sends the
-- gateway. Matched literally, no Codex request was ever found in its run's transcripts.
-- client_session is the session id a file's name stands for, derived from the stored row, so rows
-- copied before this change, and by hosts that predate it, match too, and the path and session_id
-- a host recorded are kept as they were: a name that is exactly a lower-case UUID (any provider), or
-- for Codex exactly a rollout name, with a real Gregorian date and clock time, ending in one.
-- Anything else (a suffix after the UUID, another prefix, an impossible or malformed date or time,
-- upper case, a rollout name in a Claude project) is still recorded but stands for none.
-- Transcript evidence is guest-made and only ever sets session_in_transcripts: it never names an
-- agent, and the views keep one row per request.

ALTER TABLE run_agent_transcripts
    ADD COLUMN client_session text NOT NULL GENERATED ALWAYS AS (
        CASE
            WHEN session_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN session_id
            -- rollout-YYYY-MM-DDTHH-MM-SS-<UUID>: the pattern bounds each field (month 01-12, day
            -- 01-31, hour 00-23, minute and second 00-59), so the casts below only ever see digits
            -- (CASE evaluates in order: no name can make an insert fail), and they check the day
            -- against its month's length, leap years by the Gregorian rule, and a year from 0001.
            WHEN provider = 'codex'
                AND session_id ~ '^rollout-[0-9]{4}-(0[1-9]|1[0-2])-(0[1-9]|[12][0-9]|3[01])T([01][0-9]|2[0-3])-[0-5][0-9]-[0-5][0-9]-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                THEN CASE
                    WHEN substr(session_id, 9, 4)::int >= 1
                        AND substr(session_id, 17, 2)::int <= CASE substr(session_id, 14, 2)::int
                            WHEN 2 THEN CASE
                                WHEN substr(session_id, 9, 4)::int % 400 = 0 THEN 29
                                WHEN substr(session_id, 9, 4)::int % 100 = 0 THEN 28
                                WHEN substr(session_id, 9, 4)::int % 4 = 0 THEN 29
                                ELSE 28 END
                            WHEN 4 THEN 30 WHEN 6 THEN 30 WHEN 9 THEN 30 WHEN 11 THEN 30
                            ELSE 31 END
                        THEN right(session_id, 36)
                    ELSE '' END
            ELSE ''
        END) STORED;

COMMENT ON COLUMN run_agent_transcripts.client_session IS
    'the session id the file stands for, as gateway_requests.client_session keeps it: session_id when it is a UUID, the UUID at the end of a Codex rollout name (rollout-YYYY-MM-DDTHH-MM-SS-<UUID>) whose date and time are real, else empty';

CREATE INDEX run_agent_transcripts_client_session ON run_agent_transcripts (run_id, provider, client_session)
    WHERE client_session <> '';

-- The same view, with the transcript match on client_session (and the request's own account).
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
           WHEN g.client_session_state = 'unrecorded' THEN 'session_not_recorded'
           WHEN g.client_session_state = 'absent' THEN 'no_session'
           WHEN g.client_session_state = 'malformed' THEN 'malformed_session'
           WHEN g.client_session_state = 'conflicting' THEN 'conflicting_sessions'
           ELSE 'session_not_reported'
       END AS unknown_reason,
       (g.client_session <> '' AND EXISTS (
           SELECT 1 FROM run_agent_transcripts t
           WHERE t.run_id = g.run_id AND t.account_id = g.account_id AND t.provider = g.provider
             AND t.client_session = g.client_session)) AS session_in_transcripts
FROM gateway_requests g
CROSS JOIN LATERAL (
    SELECT count(DISTINCT s.agent_id)::int AS n,
           array_agg(DISTINCT s.agent_id ORDER BY s.agent_id) AS agents
    FROM run_agent_sessions s
    WHERE g.run_id IS NOT NULL AND g.client_session <> ''
      AND s.run_id = g.run_id AND s.provider = g.provider AND s.session_id = g.client_session
) m;
