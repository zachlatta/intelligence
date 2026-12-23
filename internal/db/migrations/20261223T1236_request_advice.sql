-- Primary bot advice on open approval requests (proposals and agent approval token permissions),
-- built directly on workflow_prefill_entries / workflow_prefills so one request never has two
-- competing opinions:
--
-- 1. workflow_prefill_entries gains token_id (for permission requests), revision (pinned to
--    workflow_proposals.revision; 0 for permissions), bot_id, turn_id, and asker_told_at (for
--    telling the asker when primary-bot advice is not_now). target_kind gains 'permission',
--    recommendation gains 'not_now' and 'look_first', and status gains 'withdrawn'.
-- 2. workflow_prefills exposes active advice/prefills with source = 'primary_bot' for the live
--    primary bot's advice (pinned to current revision and open status), plus about_self when the
--    request changes the primary bot itself.
-- 3. Triggers supersede pending primary-bot advice whenever a proposal is edited to a new revision
--    or leaves pending status, or when a permission request leaves pending status.
-- 4. advisor_woken_at and advisor_wake_attempts on workflow_proposals (with advisor_woken_revision)
--    and agent_approval_tokens track which open requests the primary bot has been woken to advise
--    on, coalescing bursts into one wake, retrying a wake that gave none, and re-waking on new revisions.
-- 5. needs_you adds the current primary-bot advice columns (including advice_about_self) and
--    from_primary_bot at the end.

ALTER TABLE workflow_prefill_entries
    ADD COLUMN token_id      uuid REFERENCES agent_approval_tokens(id) ON DELETE CASCADE,
    ADD COLUMN revision      integer NOT NULL DEFAULT 0 CHECK (revision >= 0),
    ADD COLUMN bot_id        uuid REFERENCES bots(id) ON DELETE CASCADE,
    ADD COLUMN turn_id       uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    ADD COLUMN asker_told_at timestamptz;

COMMENT ON COLUMN workflow_prefill_entries.token_id IS 'Agent approval token request targeted by a permission prefill or advice';
COMMENT ON COLUMN workflow_prefill_entries.revision IS 'workflow_proposals.revision the advice was given on; 0 for permission requests or non-pinned prefills';
COMMENT ON COLUMN workflow_prefill_entries.bot_id IS 'Primary bot that gave advice; NULL for MCP client or account prefills';
COMMENT ON COLUMN workflow_prefill_entries.turn_id IS 'Bot turn during which primary-bot advice was recorded; NULL otherwise';
COMMENT ON COLUMN workflow_prefill_entries.asker_told_at IS 'When the asker was told of not_now primary-bot advice, or settled that no one is to be told; NULL until then';

ALTER TABLE workflow_prefill_entries DROP CONSTRAINT workflow_prefill_entries_target_kind_check;
ALTER TABLE workflow_prefill_entries ADD CONSTRAINT workflow_prefill_entries_target_kind_check
    CHECK (target_kind IN ('proposal', 'ask', 'permission'));

ALTER TABLE workflow_prefill_entries DROP CONSTRAINT workflow_prefill_entries_target_check;
ALTER TABLE workflow_prefill_entries ADD CONSTRAINT workflow_prefill_entries_target_check
    CHECK (
        (target_kind = 'proposal' AND proposal_id IS NOT NULL)
        OR (target_kind = 'ask' AND (run_id IS NOT NULL OR proposal_id IS NOT NULL))
        OR (target_kind = 'permission' AND token_id IS NOT NULL)
    );

ALTER TABLE workflow_prefill_entries DROP CONSTRAINT workflow_prefill_entries_recommendation_check;
ALTER TABLE workflow_prefill_entries ADD CONSTRAINT workflow_prefill_entries_recommendation_check
    CHECK (recommendation IN ('', 'approve', 'send_back', 'deny', 'answer', 'not_now', 'look_first'));

ALTER TABLE workflow_prefill_entries DROP CONSTRAINT workflow_prefill_entries_status_check;
ALTER TABLE workflow_prefill_entries ADD CONSTRAINT workflow_prefill_entries_status_check
    CHECK (status IN ('pending', 'accepted', 'dismissed', 'superseded', 'withdrawn'));

CREATE INDEX workflow_prefill_entries_token_lookup
    ON workflow_prefill_entries (token_id, status, created_at DESC)
    WHERE token_id IS NOT NULL;

CREATE INDEX workflow_prefill_entries_untold_not_now
    ON workflow_prefill_entries (created_at)
    WHERE status = 'pending' AND bot_id IS NOT NULL AND recommendation = 'not_now' AND asker_told_at IS NULL;

-- The policy called current_account_id() for every row; in a scalar subquery it runs once a query.
DROP POLICY IF EXISTS own_rows ON workflow_prefill_entries;
CREATE POLICY own_rows ON workflow_prefill_entries FOR SELECT
    USING (account_id = (SELECT current_account_id()));

ALTER TABLE workflow_proposals
    ADD COLUMN advisor_woken_revision integer NOT NULL DEFAULT 0 CHECK (advisor_woken_revision >= 0),
    ADD COLUMN advisor_woken_at       timestamptz,
    ADD COLUMN advisor_wake_attempts  integer NOT NULL DEFAULT 0 CHECK (advisor_wake_attempts >= 0);
COMMENT ON COLUMN workflow_proposals.advisor_woken_revision IS 'Highest workflow_proposals.revision for which the primary bot was woken to give advice; 0 until woken';
COMMENT ON COLUMN workflow_proposals.advisor_woken_at IS 'When the primary bot was last woken to advise on this proposal''s current revision; NULL until woken';
COMMENT ON COLUMN workflow_proposals.advisor_wake_attempts IS 'Number of advice wake attempts sent for the current revision; resets to 1 on a new revision';
UPDATE workflow_proposals SET advisor_woken_revision = revision, advisor_woken_at = coalesce(decided_at, now()) WHERE status <> 'pending';
CREATE INDEX workflow_proposals_unwoken_advisor ON workflow_proposals (created_at)
    WHERE status = 'pending';

ALTER TABLE agent_approval_tokens
    ADD COLUMN advisor_woken_at      timestamptz,
    ADD COLUMN advisor_wake_attempts integer NOT NULL DEFAULT 0 CHECK (advisor_wake_attempts >= 0);
COMMENT ON COLUMN agent_approval_tokens.advisor_woken_at IS 'When the primary bot was last woken to give advice on this pending permission request; NULL until then';
COMMENT ON COLUMN agent_approval_tokens.advisor_wake_attempts IS 'Number of advice wake attempts sent for this pending permission request';
UPDATE agent_approval_tokens SET advisor_woken_at = coalesce(decided_at, now()) WHERE status <> 'pending';
CREATE INDEX agent_approval_tokens_unwoken_advisor ON agent_approval_tokens (created_at)
    WHERE status = 'pending';

CREATE OR REPLACE VIEW workflow_prefills WITH (security_invoker = true) AS
SELECT pf.id,
       pf.account_id,
       pf.target_kind,
       pf.proposal_id,
       coalesce(pf.run_id, p.started_run_id) AS run_id,
       pf.ask_event_id,
       pf.summary,
       pf.input,
       pf.repo,
       pf.host,
       pf.reply_text,
       pf.recommendation,
       pf.note,
       pf.created_by,
       CASE
           WHEN pf.bot_id IS NOT NULL THEN 'primary_bot'
           WHEN pf.created_by LIKE 'mcp:%' THEN 'mcp'
           ELSE 'account'
       END AS source,
       pf.status,
       pf.created_at,
       pf.updated_at,
       pf.status = 'pending'
           AND (pf.bot_id IS NULL OR (b.id IS NOT NULL AND b.deleted_at IS NULL AND b.is_primary))
           AND CASE pf.target_kind
               WHEN 'proposal' THEN coalesce(ps.effective_status = 'pending', false)
                   AND (pf.bot_id IS NULL OR pf.revision = p.revision)
               WHEN 'permission' THEN coalesce(t.status = 'pending' AND t.request_expires_at > now(), false)
                   AND (pf.bot_id IS NULL OR pf.revision = 0)
               ELSE coalesce(r.status IN ('waiting', 'parked_signoff')
                   AND pf.ask_event_id = coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'ask'), 0::bigint), false)
           END AS active,
       pf.token_id,
       pf.revision,
       pf.bot_id,
       coalesce(b.name, '') AS bot_name,
       pf.turn_id,
       pf.asker_told_at,
       coalesce(pf.bot_id IS NOT NULL AND pf.target_kind = 'proposal'
           AND p.operation IN ('bot_update', 'bot_delete') AND p.bot_id = pf.bot_id, false) AS about_self
FROM workflow_prefill_entries pf
LEFT JOIN workflow_proposals p ON p.id = pf.proposal_id
LEFT JOIN workflow_proposal_status ps ON ps.id = pf.proposal_id
LEFT JOIN agent_approval_tokens t ON t.id = pf.token_id
LEFT JOIN workflow_runs r ON r.id = coalesce(pf.run_id, p.started_run_id)
LEFT JOIN bots b ON b.id = pf.bot_id;

COMMENT ON VIEW workflow_prefills IS 'Suggested edits, drafted replies, and primary-bot one-line advice on pending proposals, permission requests, and waiting asks. source is primary_bot for the account''s live primary bot advice, mcp for MCP clients, or account. active is true only while pending and matching the open target (and current revision for primary-bot advice).';
COMMENT ON COLUMN workflow_prefills.token_id IS 'Agent approval token targeted by a permission prefill or advice';
COMMENT ON COLUMN workflow_prefills.revision IS 'Proposal revision the advice was given on; 0 for permissions or non-pinned prefills';
COMMENT ON COLUMN workflow_prefills.bot_id IS 'Primary bot that gave advice; NULL for MCP client or account prefills';
COMMENT ON COLUMN workflow_prefills.bot_name IS 'Display name of the primary bot that gave advice; empty otherwise';
COMMENT ON COLUMN workflow_prefills.turn_id IS 'Bot turn during which primary-bot advice was recorded';
COMMENT ON COLUMN workflow_prefills.asker_told_at IS 'When the asker was told of not_now primary-bot advice; NULL until then';
COMMENT ON COLUMN workflow_prefills.about_self IS 'True when primary-bot advice is on a proposal that changes or archives the primary bot itself';

CREATE OR REPLACE VIEW needs_you WITH (security_invoker = true) AS
SELECT x.*,
       x.asked_at < now() - interval '7 days' AS older,
       coalesce(a.bot_name, '') AS advice_bot_name,
       coalesce(a.recommendation, '') AS advice_verdict,
       coalesce(a.note, '') AS advice_reason,
       coalesce(a.revision, 0) AS advice_revision,
       a.updated_at AS advice_at,
       coalesce((SELECT b.is_primary FROM bots b WHERE b.id = x.bot_id AND b.deleted_at IS NULL), false) AS from_primary_bot,
       coalesce(a.about_self, false) AS advice_about_self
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
) x
LEFT JOIN LATERAL (
    SELECT pf.bot_name, pf.recommendation, pf.note, pf.revision, pf.updated_at, pf.about_self
    FROM workflow_prefills pf
    WHERE pf.active
      AND pf.source = 'primary_bot'
      AND pf.target_kind = x.kind
      AND ((x.kind = 'proposal' AND pf.proposal_id = x.id AND pf.revision = x.revision)
           OR (x.kind = 'permission' AND pf.token_id = x.id AND pf.revision = 0))
    ORDER BY pf.created_at DESC, pf.id DESC
    LIMIT 1
) a ON true;

COMMENT ON COLUMN needs_you.advice_bot_name IS 'Name of the primary bot that gave current advice on this request; empty when none';
COMMENT ON COLUMN needs_you.advice_verdict IS 'Primary bot''s current advice verdict (approve, not_now or look_first); empty when none';
COMMENT ON COLUMN needs_you.advice_reason IS 'Primary bot''s plain-text reason for its advice (at most 120 characters); empty when none';
COMMENT ON COLUMN needs_you.advice_revision IS 'Request revision the current advice was given on; 0 when none or for a permission request';
COMMENT ON COLUMN needs_you.advice_at IS 'When the primary bot recorded its current advice; NULL when none';
COMMENT ON COLUMN needs_you.from_primary_bot IS 'True when this row was asked by the account''s live primary bot itself (which cannot advise on its own requests)';
COMMENT ON COLUMN needs_you.advice_about_self IS 'True when the primary bot''s current advice is on a proposal that changes or archives the primary bot itself';

CREATE FUNCTION clear_proposal_request_advice() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE workflow_prefill_entries
       SET status = 'superseded', updated_at = now()
     WHERE target_kind = 'proposal' AND proposal_id = NEW.id AND status = 'pending' AND bot_id IS NOT NULL;
    RETURN NULL;
END;
$$;
COMMENT ON FUNCTION clear_proposal_request_advice() IS 'Supersedes pending primary-bot advice in workflow_prefill_entries when a workflow proposal is edited to a new revision or leaves pending status';

CREATE TRIGGER workflow_proposals_clear_advice
    AFTER UPDATE OF status, revision ON workflow_proposals
    FOR EACH ROW
    WHEN (NEW.status <> 'pending' OR NEW.revision IS DISTINCT FROM OLD.revision)
    EXECUTE FUNCTION clear_proposal_request_advice();

CREATE FUNCTION clear_permission_request_advice() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE workflow_prefill_entries
       SET status = 'superseded', updated_at = now()
     WHERE target_kind = 'permission' AND token_id = NEW.id AND status = 'pending' AND bot_id IS NOT NULL;
    RETURN NULL;
END;
$$;
COMMENT ON FUNCTION clear_permission_request_advice() IS 'Supersedes pending primary-bot advice in workflow_prefill_entries when an agent approval token request leaves pending status';

CREATE TRIGGER agent_approval_tokens_clear_advice
    AFTER UPDATE OF status ON agent_approval_tokens
    FOR EACH ROW
    WHEN (NEW.status <> 'pending')
    EXECUTE FUNCTION clear_permission_request_advice();
