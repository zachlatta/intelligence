-- Distinguish optional "Credential" slots inferred only from the ask text heuristic
-- (AskNeedsCredentialSlot matching the note without --secret or --blocked-by credential) from
-- explicit secret requests. An inferred slot still shows on the run page, keeps owner-owned
-- non-sign-off asks on needs_you.action = 'review' (via the existing needs_you view), and is
-- reused when a secret is pasted in a plain reply, while not by itself escalating the run to
-- the owner or blocking a bot/agent from approving its own run.

ALTER TABLE workflow_run_secrets
    ADD COLUMN inferred boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN workflow_run_secrets.inferred IS 'True when this optional Credential slot was inferred only from the ask text heuristic (not from --secret or --blocked-by credential), so it does not by itself escalate the run to the owner or block bot/agent approval.';

CREATE OR REPLACE FUNCTION workflow_run_waits(as_of timestamptz) RETURNS TABLE (
    run_id uuid, account_id bigint, owner_bot_id uuid, owner_bot_slug text, bot_name text, waited_since timestamptz,
    escalated boolean, fallback_reason text, fallback_notice text, needs_owner boolean, waiting_on text, owner_answers boolean)
LANGUAGE sql STABLE AS $$
WITH base AS (
    SELECT r.id AS run_id,
           r.account_id,
           r.status,
           r.owner_bot_id,
           r.owner_bot_slug,
           r.activity_waiting_on,
           h.held_for,
           coalesce(nullif(btrim(b.name), ''), nullif(b.slug, ''), nullif(r.owner_bot_slug, ''), CASE WHEN r.owner_bot_id IS NOT NULL THEN 'bot' ELSE '' END) AS bot_name,
           (r.owner_bot_id IS NOT NULL OR r.owner_bot_slug <> '') AS has_bot_owner,
           (b.id IS NOT NULL AND b.deleted_at IS NULL AND b.status <> 'archived') AS bot_live,
           coalesce(b.status, '') AS bot_status,
           r.status IN ('waiting', 'parked_signoff') AS is_waiting,
           s.is_signoff,
           coalesce((SELECT max(e.at) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), r.updated_at) AS waited_since,
           (r.escalated_to_owner
               OR lower(btrim(r.ask_blocked_by)) IN ('credential', 'money', 'destructive', 'security')
               OR EXISTS (SELECT 1 FROM workflow_run_secrets x WHERE x.run_id = r.id AND x.status = 'pending' AND NOT x.inferred)) AS escalated,
           -- the bot's session, or the token that started the run, still lets its agent answer
           EXISTS (
               SELECT 1
               FROM agent_approval_tokens t
               WHERE t.account_id = r.account_id
                 AND CASE WHEN r.owner_bot_id IS NOT NULL OR r.owner_bot_slug <> '' THEN t.bot_id = r.owner_bot_id ELSE t.id = r.agent_token_id END
                 AND t.status = 'approved'
                 AND t.claimed_at IS NOT NULL
                 AND t.revoked_at IS NULL
                 AND t.expires_at > workflow_run_waits.as_of
                 AND CASE WHEN s.is_signoff THEN 'approve' ELSE 'input' END = ANY (t.actions)
                 AND CASE t.scope
                     WHEN 'all' THEN true
                     WHEN 'workflow' THEN lower(t.scope_value) = r.workflow_id::text
                     WHEN 'workflows' THEN r.workflow_id = ANY (t.workflow_ids)
                     WHEN 'run' THEN lower(t.scope_value) = r.id::text
                     WHEN 'repo' THEN agent_token_repo(t.scope_value) = agent_token_repo(coalesce(nullif(btrim(r.repo_url), ''), r.repo))
                     ELSE false
                 END) AS agent_can_answer
    FROM workflow_runs r
    LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
    LEFT JOIN bots b ON b.id = r.owner_bot_id AND b.account_id = r.account_id
    -- An approval with a hold: the run waits on the run it is held for, and on no person.
    LEFT JOIN LATERAL (
        SELECT 'run ' || left(o.id::text, 8) || ' (' || left(coalesce(nullif(btrim(o.task_summary), ''), o.title), 80) || ') to '
               || CASE c.hold_kind WHEN 'lands' THEN 'land' ELSE 'end its watch' END AS held_for
        FROM signoff_changes c
        JOIN workflow_runs o ON o.id = c.hold_run_id
        WHERE c.run_id = r.id AND c.hold_state = 'waiting' AND r.status IN ('waiting', 'parked_signoff')
    ) h ON true
    CROSS JOIN LATERAL (
        SELECT r.status = 'parked_signoff'
            OR coalesce((v.definition->'steps'->r.step)->>'kind', '') = 'signoff'
            OR coalesce(((v.definition->'steps'->r.step)->>'requireHumanSignoff')::boolean, false) AS is_signoff
    ) s
), fallback AS (
    SELECT base.*,
           CASE
               WHEN escalated OR held_for IS NOT NULL THEN ''
               WHEN has_bot_owner THEN CASE
                   WHEN NOT bot_live THEN 'deleted'
                   WHEN bot_status = 'paused' THEN 'paused'
                   WHEN NOT agent_can_answer THEN 'no_session'
                   WHEN is_waiting AND workflow_run_waits.as_of - waited_since > interval '12 hours' THEN 'timeout'
                   ELSE ''
               END
               WHEN agent_can_answer AND is_waiting AND workflow_run_waits.as_of - waited_since >= interval '30 minutes' THEN 'agent_timeout'
               ELSE ''
           END AS reason
    FROM base
), evaluated AS (
    SELECT fallback.*,
           held_for IS NULL AND (escalated OR reason <> '' OR NOT (has_bot_owner OR agent_can_answer)) AS owner_answers
    FROM fallback
)
SELECT run_id,
       account_id,
       owner_bot_id,
       owner_bot_slug,
       bot_name,
       waited_since,
       escalated,
       CASE WHEN is_waiting THEN reason ELSE '' END,
       CASE CASE WHEN is_waiting THEN reason ELSE '' END
           WHEN 'deleted' THEN bot_name || ' has not answered (bot is deleted)'
           WHEN 'paused' THEN bot_name || ' has not answered (bot is paused)'
           WHEN 'no_session' THEN bot_name || ' has not answered (no active session that can answer this run)'
           WHEN 'timeout' THEN bot_name || ' has not answered in over 12 hours'
           WHEN 'agent_timeout' THEN 'The agent that started it has not answered in 30 minutes'
           ELSE ''
       END,
       is_waiting AND owner_answers,
       CASE
           WHEN held_for IS NOT NULL THEN held_for
           WHEN is_waiting OR (status IN ('running', 'stalled') AND is_signoff AND activity_waiting_on <> 'model quota') THEN
               CASE WHEN owner_answers THEN 'Zach' WHEN has_bot_owner THEN bot_name ELSE 'the agent that started it' END
           ELSE activity_waiting_on
       END,
       owner_answers
FROM evaluated
$$;

CREATE OR REPLACE VIEW workflow_graph_nodes WITH (security_invoker = true) AS
SELECT kind,
    id,
    account_id,
    status,
        CASE
            WHEN kind = 'proposal'::text THEN 'proposal'::text
            WHEN status = ANY (ARRAY['waiting'::text, 'parked_signoff'::text]) THEN
            CASE
                WHEN NOT needs_owner THEN 'waiting_bot'::text
                WHEN ask_kind = 'signoff'::text THEN 'signoff'::text
                WHEN ask_kind = 'secret'::text THEN 'secret'::text
                ELSE 'ask'::text
            END
            WHEN status = ANY (ARRAY['finding_project'::text, 'starting'::text]) THEN 'starting'::text
            ELSE status
        END AS state,
    title,
    workflow_id,
    workflow_name,
    host,
    repo,
    step,
    step_count,
    step_title,
    ask_kind,
    queue_reason,
    queue_position,
    current_activity,
    note,
    error,
    created_at,
    updated_at,
    summary
   FROM ( SELECT 'run'::text AS kind,
            r.id,
            r.account_id,
            r.status,
            ws.needs_owner,
            COALESCE(NULLIF(r.task_summary, ''::text), r.title) AS title,
            r.workflow_id,
            COALESCE(w.name, ''::text) AS workflow_name,
            r.host,
            r.repo,
            r.step,
            COALESCE(jsonb_array_length(v.definition -> 'steps'::text), 0) AS step_count,
            COALESCE(((v.definition -> 'steps'::text) -> r.step) ->> 'title'::text, ''::text) AS step_title,
                CASE
                    WHEN NOT (r.status = ANY (ARRAY['waiting'::text, 'parked_signoff'::text])) THEN ''::text
                    WHEN r.status = 'parked_signoff'::text OR COALESCE(((v.definition -> 'steps'::text) -> r.step) ->> 'kind'::text, ''::text) = 'signoff'::text OR COALESCE((((v.definition -> 'steps'::text) -> r.step) ->> 'requireHumanSignoff'::text)::boolean, false) THEN 'signoff'::text
                    WHEN (EXISTS ( SELECT 1
                       FROM workflow_run_secrets sec
                      WHERE sec.run_id = r.id AND sec.status = 'pending'::text AND NOT sec.inferred AND sec.ask_event_id = (( SELECT COALESCE(max(e.id), 0::bigint) AS "coalesce"
                               FROM workflow_run_events e
                              WHERE e.run_id = r.id AND e.kind = 'ask'::text)))) THEN 'secret'::text
                    ELSE 'clarification'::text
                END AS ask_kind,
            r.queue_reason,
            COALESCE(q."position", 0::bigint) AS queue_position,
            r.current_activity,
            "left"(r.note, 600) AS note,
            "left"(r.error, 600) AS error,
            r.created_at,
            r.updated_at,
            r.task_summary AS summary
           FROM workflow_runs r
             JOIN workflow_run_wait_status ws ON ws.run_id = r.id
             LEFT JOIN workflows w ON w.id = r.workflow_id
             LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
             LEFT JOIN workflow_run_queue q ON q.run_id = r.id
          WHERE r.status = ANY (ARRAY['waiting_dependency'::text, 'dependency_blocked'::text, 'queued'::text, 'finding_project'::text, 'starting'::text, 'running'::text, 'waiting'::text, 'parked_signoff'::text, 'stalled'::text])
        UNION ALL
         SELECT 'proposal'::text AS text,
            p.id,
            p.account_id,
            p.effective_status,
            false AS needs_owner,
            p.summary,
            p.workflow_id,
            COALESCE(w.name, p.before_state ->> 'name'::text, ''::text) AS "coalesce",
            COALESCE(NULLIF(p.host, ''::text), v.definition ->> 'host'::text, (p.before_state -> 'definition'::text) ->> 'host'::text, ''::text) AS "coalesce",
            COALESCE(p.repo, ''::text) AS "coalesce",
            '-1'::integer,
            COALESCE(jsonb_array_length(v.definition -> 'steps'::text), 0) AS "coalesce",
            ''::text,
            ''::text,
            ''::text,
            0::bigint AS int8,
            ''::text,
            "left"(p.input, 600) AS "left",
            ''::text,
            p.created_at,
            p.created_at,
            p.summary
           FROM workflow_proposal_status p
             LEFT JOIN workflows w ON w.id = p.workflow_id
             LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
          WHERE p.operation = 'run'::text AND p.effective_status = 'pending'::text AND p.started_run_id IS NULL) n;
