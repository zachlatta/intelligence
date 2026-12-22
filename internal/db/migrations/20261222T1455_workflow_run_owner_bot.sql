-- Record the bot that owns a workflow run (started or proposed by a bot) so asks and sign-offs
-- wait on the bot rather than the account owner, while preserving escalations (--blocked-by
-- credential/money/destructive/security, explicit escalation) and safety fallbacks (>12h wait,
-- deleted/paused bot, or no active session that can answer the run). Backfills nothing.

ALTER TABLE workflow_runs
    ADD COLUMN owner_bot_id uuid REFERENCES bots(id) ON DELETE SET NULL,
    ADD COLUMN owner_bot_slug text NOT NULL DEFAULT '',
    ADD COLUMN ask_blocked_by text NOT NULL DEFAULT '',
    ADD COLUMN escalated_to_owner boolean NOT NULL DEFAULT false,
    ADD COLUMN escalated_reason text NOT NULL DEFAULT '';

CREATE INDEX workflow_runs_owner_bot
    ON workflow_runs (owner_bot_id)
    WHERE owner_bot_id IS NOT NULL;

COMMENT ON COLUMN workflow_runs.owner_bot_id IS 'Bot that owns this run (started or proposed it); NULL when owned by the account owner';
COMMENT ON COLUMN workflow_runs.owner_bot_slug IS 'Slug of the bot that owns this run at creation; empty when owned by the account owner';
COMMENT ON COLUMN workflow_runs.ask_blocked_by IS 'Normalized --blocked-by reason of the current ask (credential, money, destructive, security, scope-change, other); empty when none or after reply';
COMMENT ON COLUMN workflow_runs.escalated_to_owner IS 'True when a bot explicitly escalated the current ask or sign-off to the account owner; cleared on reply';
COMMENT ON COLUMN workflow_runs.escalated_reason IS 'Optional reason given when a bot explicitly escalated the current ask or sign-off to the account owner';

ALTER TABLE workflow_proposals
    ADD COLUMN owner_bot_id uuid REFERENCES bots(id) ON DELETE SET NULL,
    ADD COLUMN owner_bot_slug text NOT NULL DEFAULT '';

COMMENT ON COLUMN workflow_proposals.owner_bot_id IS 'Bot that proposed this run proposal (copied to workflow_runs.owner_bot_id on approval); NULL otherwise';
COMMENT ON COLUMN workflow_proposals.owner_bot_slug IS 'Slug of the bot that proposed this run proposal (copied to workflow_runs.owner_bot_slug on approval); empty otherwise';

-- Canonical read-only SQL view for who a workflow run is waiting on (account owner vs owning bot),
-- including explicit escalations, owner-only --blocked-by reasons, pending secrets, and the four
-- safety fallbacks (>12h wait, deleted bot, paused bot, or no active session that can answer it).
CREATE VIEW workflow_run_wait_status WITH (security_invoker = true) AS
WITH base AS (
    SELECT r.id AS run_id,
           r.account_id,
           r.status,
           r.owner_bot_id,
           r.owner_bot_slug,
           r.activity_waiting_on,
           COALESCE(NULLIF(btrim(b.name), ''), NULLIF(b.slug, ''), NULLIF(r.owner_bot_slug, ''), CASE WHEN r.owner_bot_id IS NOT NULL THEN 'bot' ELSE '' END) AS bot_name,
           (r.owner_bot_id IS NOT NULL OR r.owner_bot_slug <> '') AS has_bot_owner,
           (b.id IS NOT NULL AND b.deleted_at IS NULL AND b.status <> 'archived') AS bot_live,
           COALESCE(b.status, '') AS bot_status,
           (r.status IN ('waiting', 'parked_signoff')) AS is_waiting,
           (r.status = 'parked_signoff'
               OR COALESCE((v.definition->'steps'->r.step)->>'kind', '') = 'signoff'
               OR COALESCE(((v.definition->'steps'->r.step)->>'requireHumanSignoff')::boolean, false)) AS is_signoff,
           COALESCE((SELECT max(e.at) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), r.updated_at) AS waited_since,
           (r.escalated_to_owner
               OR lower(btrim(r.ask_blocked_by)) IN ('credential', 'money', 'destructive', 'security')
               OR EXISTS (SELECT 1 FROM workflow_run_secrets s WHERE s.run_id = r.id AND s.status = 'pending')) AS escalated,
           (r.owner_bot_id IS NOT NULL AND EXISTS (
               SELECT 1
               FROM agent_approval_tokens t
               WHERE t.bot_id = r.owner_bot_id
                 AND t.account_id = r.account_id
                 AND t.status = 'approved'
                 AND t.claimed_at IS NOT NULL
                 AND t.revoked_at IS NULL
                 AND t.expires_at > now()
                 AND (CASE
                     WHEN (r.status = 'parked_signoff'
                         OR COALESCE((v.definition->'steps'->r.step)->>'kind', '') = 'signoff'
                         OR COALESCE(((v.definition->'steps'->r.step)->>'requireHumanSignoff')::boolean, false))
                     THEN 'approve' = ANY(t.actions)
                     ELSE 'input' = ANY(t.actions)
                 END)
                 AND (
                     t.scope = 'all'
                     OR (t.scope = 'workflow' AND lower(t.scope_value) = lower(r.workflow_id::text))
                     OR (t.scope = 'workflows' AND r.workflow_id = ANY(t.workflow_ids))
                     OR (t.scope = 'run' AND lower(t.scope_value) = lower(r.id::text))
                     OR (t.scope = 'repo' AND lower(t.scope_value) = lower(COALESCE(NULLIF(btrim(r.repo_url), ''), btrim(r.repo))))
                 )
           )) AS bot_can_answer
    FROM workflow_runs r
    LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
    LEFT JOIN bots b ON b.id = r.owner_bot_id AND b.account_id = r.account_id
),
evaluated AS (
    SELECT *,
           CASE
               WHEN NOT has_bot_owner OR escalated THEN ''
               WHEN NOT bot_live THEN 'deleted'
               WHEN bot_status = 'paused' THEN 'paused'
               WHEN NOT bot_can_answer THEN 'no_session'
               WHEN is_waiting AND now() - waited_since > interval '12 hours' THEN 'timeout'
               ELSE ''
           END AS fallback_reason
    FROM base
)
SELECT run_id,
       account_id,
       owner_bot_id,
       owner_bot_slug,
       bot_name,
       waited_since,
       escalated,
       CASE WHEN is_waiting THEN fallback_reason ELSE '' END AS fallback_reason,
       CASE CASE WHEN is_waiting THEN fallback_reason ELSE '' END
           WHEN 'deleted' THEN bot_name || ' has not answered (bot is deleted)'
           WHEN 'paused' THEN bot_name || ' has not answered (bot is paused)'
           WHEN 'no_session' THEN bot_name || ' has not answered (no active session that can answer this run)'
           WHEN 'timeout' THEN bot_name || ' has not answered in over 12 hours'
           ELSE ''
       END AS fallback_notice,
       (is_waiting AND (NOT has_bot_owner OR escalated OR fallback_reason <> '')) AS needs_owner,
       CASE
           WHEN is_waiting OR (status IN ('running', 'stalled') AND is_signoff AND activity_waiting_on <> 'model quota') THEN
               CASE
                   WHEN NOT has_bot_owner OR escalated OR fallback_reason <> '' THEN 'Zach'
                   ELSE bot_name
               END
           ELSE activity_waiting_on
       END AS waiting_on
FROM evaluated;

COMMENT ON VIEW workflow_run_wait_status IS 'Effective waiting-on and needs-owner state for every workflow run, including bot ownership, escalations, and safety fallbacks (>12h wait, deleted/paused bot, or no active session).';

-- Display-safe activity projection: reflects workflow_run_wait_status.waiting_on so read-only SQL
-- immediately sees fallback to Zach even before a periodic sweep writes workflow_runs.
CREATE OR REPLACE VIEW workflow_run_activity WITH (security_invoker = true) AS
SELECT r.id AS run_id,
       r.account_id,
       ws.waiting_on AS activity_waiting_on,
       CASE WHEN ws.waiting_on <> '' OR
           (r.activity_eta_estimated AND r.activity_eta <= now())
           THEN NULL ELSE r.activity_eta END AS activity_eta,
       r.activity_eta_estimated AND ws.waiting_on = '' AND r.activity_eta > now()
           AS activity_eta_estimated
FROM workflow_runs r
JOIN workflow_run_wait_status ws ON ws.run_id = r.id;

COMMENT ON VIEW workflow_run_activity IS 'Display-safe activity ETA and effective waiting-on target: reflects bot ownership and safety fallbacks; hides waits and expired server estimates.';

-- Workflow map nodes: bot-handled waiting runs get state = waiting_bot (excluded from Needs you
-- counts) while owner-needed and fallback runs keep ask/signoff/secret.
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
                      WHERE sec.run_id = r.id AND sec.status = 'pending'::text AND sec.ask_event_id = (( SELECT COALESCE(max(e.id), 0::bigint) AS "coalesce"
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

ALTER TABLE host_silence_alerts
    ADD COLUMN bot_waiting_runs integer NOT NULL DEFAULT 0;

COMMENT ON COLUMN host_silence_alerts.bot_waiting_runs IS 'Count of affected waiting or parked_signoff runs currently handled by their owning bot (not waiting on the account owner)';
