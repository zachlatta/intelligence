-- One definition of what waits on the owner, for the Bots page's list, the menu's badge and the
-- alerts:
--
-- 1. workflow_run_waits(as_of) says who each run waits on. workflow_run_wait_status is it as of now,
--    and the server asks it with its own clock. A run that an agent started with an agent approval
--    token now waits on that agent first, for 30 minutes, while the token can still answer it.
-- 2. needs_you has one row for each thing that waits on the owner.
-- 3. Whoever asked for a proposal or a permission is told of the decision (asker_told_at), and the
--    owner is alerted once of an ask their agent did not answer (ask_alerted_at). asking_bot says
--    which bot asked.
-- 4. A failed message that the owner does not want answered any more is dismissed (dismissed_at).

ALTER TABLE workflow_runs ADD COLUMN ask_alerted_at timestamptz;
COMMENT ON COLUMN workflow_runs.ask_alerted_at IS 'When the owner was last alerted that this run waits for their answer; NULL when never, or before this was recorded';
UPDATE workflow_runs SET ask_alerted_at = now() WHERE status = 'waiting' AND agent_token_id IS NOT NULL;

ALTER TABLE workflow_proposals ADD COLUMN asker_told_at timestamptz;
COMMENT ON COLUMN workflow_proposals.asker_told_at IS 'When the bot or agent that filed it was told that it was approved or rejected (by the owner, or by another bot or agent for them), or it was settled that no one is to be told; NULL until then, and before decided_at when it was reopened and decided again';
UPDATE workflow_proposals SET asker_told_at = coalesce(decided_at, now()) WHERE status <> 'pending';
CREATE INDEX workflow_proposals_untold ON workflow_proposals (decided_at)
    WHERE status IN ('applied', 'rejected') AND (asker_told_at IS NULL OR asker_told_at < decided_at);

ALTER TABLE agent_approval_tokens
    ADD COLUMN asker_told_at timestamptz,
    ADD COLUMN requested_bot_turn_id uuid REFERENCES bot_turns(id) ON DELETE SET NULL;
COMMENT ON COLUMN agent_approval_tokens.asker_told_at IS 'When the bot or agent that asked was told that the owner approved or denied it, or it was settled that no one is to be told; NULL until then';
COMMENT ON COLUMN agent_approval_tokens.requested_bot_turn_id IS 'The bot turn that asked for this session, whose thread hears the decision; NULL for an agent''s token';
UPDATE agent_approval_tokens SET asker_told_at = coalesce(decided_at, now()) WHERE status <> 'pending';
CREATE INDEX agent_approval_tokens_untold ON agent_approval_tokens (decided_at) WHERE asker_told_at IS NULL AND status IN ('approved', 'denied');

ALTER TABLE bot_turns ADD COLUMN dismissed_at timestamptz;
COMMENT ON COLUMN bot_turns.dismissed_at IS 'When the owner said Never mind to this failed turn''s unanswered message (POST /api/bots/{id}/turns/{tid}/dismiss), which takes it off needs_you; NULL when not';

CREATE INDEX workflow_runs_waiting ON workflow_runs (account_id) WHERE status IN ('waiting', 'parked_signoff');
CREATE INDEX bot_turns_failed_messages ON bot_turns (account_id) WHERE kind = 'message' AND status = 'failed' AND dismissed_at IS NULL;

-- The repository a checkout path or remote names, as canonicalAgentTokenRepo writes a repo scope.
CREATE FUNCTION agent_token_repo(raw text) RETURNS text LANGUAGE sql IMMUTABLE AS $$
SELECT CASE
    WHEN btrim(raw) LIKE 'file:///%' THEN rtrim(substr(btrim(raw), 8), '/')
    WHEN btrim(raw) LIKE '/%' THEN rtrim(btrim(raw), '/')
    ELSE regexp_replace(regexp_replace(lower(rtrim(btrim(raw), '/')), '\.git$', ''),
        '^(?:(?:https?|ssh|git)://)?(?:[^@/]*@)?([^/:]+)(?::[0-9]+/|[:/])/*([^/]+)/([^/]+)$', '\1/\2/\3')
END
$$;
COMMENT ON FUNCTION agent_token_repo(text) IS 'The one repository a checkout path or remote URL names, as a repo-scoped agent approval token writes it: the path, or host/owner/name in lower case';

CREATE FUNCTION asking_bot(account bigint, owner_bot uuid, at_host text, agent text, named text, asked_at timestamptz)
RETURNS TABLE (bot_id uuid, turn_id uuid) LANGUAGE sql STABLE AS $$
-- Read from the words once and first: inside a condition on a table with a row policy, a pattern
-- match keeps its index from being used.
WITH said AS MATERIALIZED (
    SELECT substring(lower(asking_bot.named) FROM '^\s*bot[/:].*?([0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12})')::uuid AS turn_id,
           substring(lower(asking_bot.named) FROM '^\s*bot[/:]\s*([a-z0-9][a-z0-9_-]*)') AS slug
)
SELECT c.bot_id, c.turn_id
FROM (
    (SELECT 1 AS n, bt.bot_id, bt.id AS turn_id
     FROM bot_turns bt
     WHERE bt.host = asking_bot.at_host AND bt.agent_id <> '' AND bt.agent_id IN (asking_bot.agent, asking_bot.named)
       AND bt.account_id = asking_bot.account AND bt.created_at <= asking_bot.asked_at
     ORDER BY bt.created_at DESC LIMIT 1)
    UNION ALL
    SELECT 2, bt.bot_id, bt.id
    FROM said JOIN bot_turns bt ON bt.id = said.turn_id
    WHERE bt.account_id = asking_bot.account AND bt.bot_id = coalesce(asking_bot.owner_bot, bt.bot_id)
    UNION ALL
    SELECT 3, asking_bot.owner_bot, NULL WHERE asking_bot.owner_bot IS NOT NULL
    UNION ALL
    SELECT 4, b.id, NULL
    FROM said JOIN bots b ON b.slug = said.slug
    WHERE b.account_id = asking_bot.account AND b.deleted_at IS NULL
) c
ORDER BY c.n
LIMIT 1
$$;
COMMENT ON FUNCTION asking_bot(bigint, uuid, text, text, text, timestamptz) IS 'The bot that filed an ask, and the turn it did so from when known: by the agent that filed it, or what the asker wrote of itself (bot/<slug> turn <id>, bot:<slug>), or the bot recorded as its owner. No row for any other asker';

CREATE FUNCTION workflow_run_waits(as_of timestamptz) RETURNS TABLE (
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
           coalesce(nullif(btrim(b.name), ''), nullif(b.slug, ''), nullif(r.owner_bot_slug, ''), CASE WHEN r.owner_bot_id IS NOT NULL THEN 'bot' ELSE '' END) AS bot_name,
           (r.owner_bot_id IS NOT NULL OR r.owner_bot_slug <> '') AS has_bot_owner,
           (b.id IS NOT NULL AND b.deleted_at IS NULL AND b.status <> 'archived') AS bot_live,
           coalesce(b.status, '') AS bot_status,
           r.status IN ('waiting', 'parked_signoff') AS is_waiting,
           s.is_signoff,
           coalesce((SELECT max(e.at) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), r.updated_at) AS waited_since,
           (r.escalated_to_owner
               OR lower(btrim(r.ask_blocked_by)) IN ('credential', 'money', 'destructive', 'security')
               OR EXISTS (SELECT 1 FROM workflow_run_secrets x WHERE x.run_id = r.id AND x.status = 'pending')) AS escalated,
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
    CROSS JOIN LATERAL (
        SELECT r.status = 'parked_signoff'
            OR coalesce((v.definition->'steps'->r.step)->>'kind', '') = 'signoff'
            OR coalesce(((v.definition->'steps'->r.step)->>'requireHumanSignoff')::boolean, false) AS is_signoff
    ) s
), fallback AS (
    SELECT base.*,
           CASE
               WHEN escalated THEN ''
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
           escalated OR reason <> '' OR NOT (has_bot_owner OR agent_can_answer) AS owner_answers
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
           WHEN is_waiting OR (status IN ('running', 'stalled') AND is_signoff AND activity_waiting_on <> 'model quota') THEN
               CASE WHEN owner_answers THEN 'Zach' WHEN has_bot_owner THEN bot_name ELSE 'the agent that started it' END
           ELSE activity_waiting_on
       END,
       owner_answers
FROM evaluated
$$;
COMMENT ON FUNCTION workflow_run_waits(timestamptz) IS 'Who each workflow run waits on at a time: the one rule behind workflow_run_wait_status (as of now), needs_you and the alerts. owner_answers: an ask of the run''s is for the owner, whether or not it waits yet';

CREATE OR REPLACE VIEW workflow_run_wait_status WITH (security_invoker = true) AS
SELECT run_id,
       account_id,
       owner_bot_id,
       owner_bot_slug,
       bot_name,
       waited_since,
       escalated,
       fallback_reason,
       fallback_notice,
       needs_owner,
       waiting_on
FROM workflow_run_waits(now());

COMMENT ON VIEW workflow_run_wait_status IS 'Effective waiting-on and needs-owner state for every workflow run (workflow_run_waits as of now): a bot''s run waits on its bot, and one that an agent started with a live agent approval token waits on that agent for its first 30 minutes. Escalations and safety fallbacks (>12h wait, deleted/paused bot, no session that can answer, the agent''s 30 minutes over) go to the owner';

CREATE VIEW needs_you WITH (security_invoker = true) AS
SELECT x.*, x.asked_at < now() - interval '7 days' AS older
FROM (
    SELECT 'goal'::text AS kind,
           g.id,
           g.account_id,
           g.bot_id,
           g.thread_id,
           b.name AS asker,
           g.title,
           g.blocked_reason AS detail,
           'answer'::text AS action,
           0 AS revision,
           g.updated_at AS asked_at
    FROM bot_goals g
    JOIN bots b ON b.id = g.bot_id
    WHERE g.status = 'needs_input' AND b.deleted_at IS NULL
    UNION ALL
    -- A plain run is settled on the row. One with secret slots or on a burst devbox, which its page
    -- warns of, and a change to a workflow or bot, are not.
    SELECT 'proposal',
           p.id,
           p.account_id,
           k.bot_id,
           NULL::uuid,
           coalesce(
               (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
               (SELECT nullif(btrim(a.title), '') FROM agents a WHERE p.filed_by_agent_id <> '' AND a.id = p.filed_by_agent_id AND 'host:' || a.host = p.proposer LIMIT 1),
               -- a name, not an id or a path that the asker identified itself with
               substring(btrim(p.proposed_by) FROM '^[[:alpha:]][[:alpha:] .''-]{0,39}$'),
               'An agent'),
           CASE p.operation
               WHEN 'run' THEN 'Start ' || coalesce((SELECT nullif(btrim(f.name), '') FROM workflows f WHERE f.id = p.workflow_id), 'a run') || ': '
               WHEN 'create' THEN 'Make a workflow: '
               WHEN 'update' THEN 'Change a workflow: '
               WHEN 'delete' THEN 'Delete a workflow: '
               WHEN 'bot_create' THEN 'Make a bot: '
               WHEN 'bot_update' THEN 'Change a bot: '
               WHEN 'bot_delete' THEN 'Archive a bot: '
               ELSE '' END || p.summary,
           CASE WHEN p.operation = 'run' AND octet_length(p.input) <= 200 AND btrim(p.input) <> btrim(p.summary) THEN p.input ELSE '' END,
           CASE WHEN p.operation <> 'run' OR jsonb_array_length(p.secret_slots) > 0
                     OR EXISTS (SELECT 1 FROM hosts h WHERE h.name = p.host AND h.ephemeral)
                THEN 'review'
                WHEN length(p.summary) <= 200 AND (octet_length(p.input) <= 200 OR btrim(p.input) = btrim(p.summary)) AND p.host = '' AND p.repo = ''
                     AND NOT EXISTS (SELECT 1 FROM workflow_proposal_dependencies n WHERE n.proposal_id = p.id)
                THEN 'decide' ELSE 'preview' END,
           p.revision,
           p.created_at
    FROM workflow_proposals p
    JOIN workflow_proposal_status e ON e.id = p.id
    LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id, CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at) k ON true
    WHERE p.status = 'pending' AND e.effective_status = 'pending'
    UNION ALL
    -- A permission is settled on the row only when it is to answer one run for at most a day.
    SELECT 'permission',
           t.id,
           t.account_id,
           k.bot_id,
           NULL,
           coalesce(
               (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
               (SELECT nullif(btrim(a.title), '') FROM agents a WHERE a.host = t.requested_host AND a.id = t.requested_agent_id),
               'An agent'),
           'May I ' || (SELECT string_agg(CASE w.action
                   WHEN 'approve' THEN 'approve sign-offs'
                   WHEN 'deny' THEN 'refuse asks'
                   WHEN 'input' THEN 'answer asks'
                   WHEN 'launch' THEN 'start runs'
                   WHEN 'create' THEN 'make workflows and bots'
                   WHEN 'bot_edit' THEN 'change any bot'
                   WHEN 'bot_delete' THEN 'archive bots'
                   WHEN 'proposal-approve' THEN 'approve proposals'
                   WHEN 'proposal-reject' THEN 'reject proposals'
                   WHEN 'proposal-edit' THEN 'edit proposals'
                   WHEN 'proposal-withdraw' THEN 'withdraw proposals'
                   WHEN 'proposal-approve-privileged' THEN 'approve changes to workflows and bots'
                   ELSE w.action END, ', ' ORDER BY w.n)
               FROM unnest(t.requested_actions) WITH ORDINALITY AS w(action, n))
           || CASE t.requested_scope
                  WHEN 'all' THEN ' for every run'
                  WHEN 'repo' THEN ' in ' || t.requested_scope_value
                  WHEN 'workflow' THEN ' for ' || coalesce((SELECT f.name FROM workflows f WHERE f.id::text = lower(t.requested_scope_value)), 'one workflow')
                  WHEN 'workflows' THEN ' for ' || cardinality(t.requested_workflow_ids) || ' workflows'
                  ELSE ' for ' || coalesce((SELECT coalesce(nullif(r.task_summary, ''), r.title) FROM workflow_runs r WHERE r.id::text = lower(t.requested_scope_value)), 'one run')
              END
           || ', for ' || CASE
                  WHEN t.requested_ttl_seconds >= 172800 AND t.requested_ttl_seconds % 86400 = 0 THEN t.requested_ttl_seconds / 86400 || ' days?'
                  WHEN t.requested_ttl_seconds >= 7200 AND t.requested_ttl_seconds % 3600 = 0 THEN t.requested_ttl_seconds / 3600 || ' hours?'
                  ELSE greatest(1, ceil(t.requested_ttl_seconds / 60.0)) || ' minutes?' END,
           t.reason,
           CASE WHEN t.requested_scope <> 'run' OR t.requested_ttl_seconds > 86400 OR NOT t.requested_actions <@ ARRAY['approve', 'deny', 'input']
                THEN 'review'
                WHEN length(t.reason) <= 200 THEN 'decide' ELSE 'preview' END,
           0,
           t.created_at
    FROM agent_approval_tokens t
    LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at) k ON true
    WHERE t.status = 'pending' AND t.request_expires_at > now()
    UNION ALL
    SELECT 'run',
           r.id,
           r.account_id,
           r.owner_bot_id,
           NULL,
           coalesce(
               (SELECT o.name FROM bots o WHERE w.owner_bot_id IS NULL AND w.owner_bot_slug <> '' AND o.account_id = r.account_id AND o.slug = w.owner_bot_slug
                ORDER BY o.deleted_at DESC NULLS FIRST LIMIT 1),
               nullif(w.bot_name, ''), f.name),
           coalesce(nullif(r.task_summary, ''), r.title),
           r.note,
           CASE WHEN r.status = 'parked_signoff'
                     OR coalesce((v.definition->'steps'->r.step)->>'kind', '') = 'signoff'
                     OR coalesce(((v.definition->'steps'->r.step)->>'requireHumanSignoff')::boolean, false)
                     OR EXISTS (SELECT 1 FROM workflow_run_secrets s WHERE s.run_id = r.id AND s.status = 'pending')
                THEN 'review' ELSE 'answer' END,
           0,
           w.waited_since
    FROM workflow_runs r
    JOIN workflow_run_wait_status w ON w.run_id = r.id
    JOIN workflows f ON f.id = r.workflow_id
    LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
    WHERE r.status IN ('waiting', 'parked_signoff') AND w.needs_owner
    UNION ALL
    -- A chat turn that failed with a message of the owner's unanswered, until they write to its bot
    -- again in any thread or say Never mind. In its own thread a message from before it failed counts
    -- too: the turn that takes it on is given the unanswered one as well. An answer to a goal that
    -- waits for another has no turn yet.
    SELECT 'failed',
           t.id,
           t.account_id,
           t.bot_id,
           t.thread_id,
           b.name,
           m.body,
           t.error,
           'retry',
           0,
           coalesce(t.finished_at, t.created_at)
    FROM bot_turns t
    JOIN bots b ON b.id = t.bot_id
    JOIN bot_threads th ON th.id = t.thread_id
    JOIN LATERAL (
        SELECT u.id, u.body FROM bot_messages u
        WHERE u.turn_id = t.id AND u.role = 'user' AND u.origin_class = 'owner'
        ORDER BY u.id DESC LIMIT 1
    ) m ON true
    WHERE t.kind = 'message' AND t.status = 'failed' AND t.dismissed_at IS NULL AND b.deleted_at IS NULL AND th.archived_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM bot_messages a WHERE a.role = 'bot' AND a.id > m.id AND a.turn_id IN (t.id, t.retry_of_turn_id))
      AND NOT EXISTS (SELECT 1 FROM bot_messages l LEFT JOIN bot_turns n ON n.id = l.turn_id
                      WHERE l.bot_id = t.bot_id AND l.id > m.id AND (l.thread_id = t.thread_id OR l.created_at > coalesce(t.finished_at, t.created_at)) AND l.role = 'user' AND l.origin_class = 'owner' AND n.status IS DISTINCT FROM 'canceled')
) x;

COMMENT ON VIEW needs_you IS 'One row for each thing that waits on the owner: a bot''s goal that asks (goal), a pending proposal (proposal) or request for an agent approval token (permission), a workflow run that waits for their answer (run; workflow_run_wait_status.needs_owner) and a message of theirs that a bot failed to answer (failed, its turn). The Bots page''s Needs you list and the menu''s badge read it';
COMMENT ON COLUMN needs_you.id IS 'bot_goals.id, workflow_proposals.id, agent_approval_tokens.id, workflow_runs.id or bot_turns.id, by kind';
COMMENT ON COLUMN needs_you.action IS 'What settles it: answer, decide (Approve or Not now, on the row, whose title and detail say all that it approves), preview (the same, once the row has been opened to show all of it), review (its own page has more to see first: secrets, a wide or costly permission, a change to a workflow or bot, a sign-off) or retry';
COMMENT ON COLUMN needs_you.revision IS 'workflow_proposals.revision that was read, which an approval names; 0 for any other kind';
COMMENT ON COLUMN needs_you.asked_at IS 'Since when it waits';
COMMENT ON COLUMN needs_you.older IS 'Waits for over 7 days: folded in the list and left out of the badge';
