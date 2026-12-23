-- Primary bot advice on open approval requests (proposals and agent approval token permissions):
--
-- 1. request_advice holds the primary bot's latest one-line opinion (approve, not_now, look_first)
--    and plain-text reason (at most 120 characters) pinned to a request's revision.
-- 2. request_advice_current exposes only advice from the account's live primary bot that still
--    matches an open request's current revision; edited, expired or decided requests never match.
-- 3. workflow_proposals.advisor_woken_revision and agent_approval_tokens.advisor_woken_at track
--    which open requests the primary bot has already been woken to advise on, so a burst is
--    coalesced into one wake and a new revision wakes it again.
-- 4. needs_you adds the current advice columns and from_primary_bot at the end.

CREATE TABLE request_advice (
    request_kind text NOT NULL CHECK (request_kind IN ('proposal', 'permission')),
    request_id   uuid NOT NULL,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    revision     integer NOT NULL DEFAULT 0 CHECK (revision >= 0),
    bot_id       uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    turn_id      uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    verdict      text NOT NULL CHECK (verdict IN ('approve', 'not_now', 'look_first')),
    reason       text NOT NULL CHECK (char_length(reason) BETWEEN 1 AND 120),
    advised_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (request_kind, request_id)
);

CREATE INDEX request_advice_account ON request_advice (account_id, advised_at DESC);

COMMENT ON TABLE request_advice IS 'The primary bot''s one-line opinion on an open proposal or permission request, pinned to the revision it read';
COMMENT ON COLUMN request_advice.request_kind IS 'Kind of request advised on: proposal (workflow_proposals) or permission (agent_approval_tokens)';
COMMENT ON COLUMN request_advice.request_id IS 'workflow_proposals.id or agent_approval_tokens.id';
COMMENT ON COLUMN request_advice.account_id IS 'Account that owns the request and bot';
COMMENT ON COLUMN request_advice.revision IS 'workflow_proposals.revision the advice was given on; 0 for permission requests';
COMMENT ON COLUMN request_advice.bot_id IS 'Primary bot that gave this advice';
COMMENT ON COLUMN request_advice.turn_id IS 'Bot turn during which the advice was given';
COMMENT ON COLUMN request_advice.verdict IS 'Suggested action: approve, not_now or look_first';
COMMENT ON COLUMN request_advice.reason IS 'Plain-text one-line reason, at most 120 characters';
COMMENT ON COLUMN request_advice.advised_at IS 'When the primary bot recorded this advice';

ALTER TABLE request_advice ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON request_advice FOR SELECT
    USING (account_id = (SELECT current_account_id()));

ALTER TABLE workflow_proposals
    ADD COLUMN advisor_woken_revision integer NOT NULL DEFAULT 0 CHECK (advisor_woken_revision >= 0);
COMMENT ON COLUMN workflow_proposals.advisor_woken_revision IS 'Highest workflow_proposals.revision for which the primary bot was woken to give advice; 0 until woken';
UPDATE workflow_proposals SET advisor_woken_revision = revision WHERE status <> 'pending';
CREATE INDEX workflow_proposals_unwoken_advisor ON workflow_proposals (created_at)
    WHERE status = 'pending' AND advisor_woken_revision < revision;

ALTER TABLE agent_approval_tokens
    ADD COLUMN advisor_woken_at timestamptz;
COMMENT ON COLUMN agent_approval_tokens.advisor_woken_at IS 'When the primary bot was woken to give advice on this pending permission request; NULL until then';
UPDATE agent_approval_tokens SET advisor_woken_at = coalesce(decided_at, now()) WHERE status <> 'pending';
CREATE INDEX agent_approval_tokens_unwoken_advisor ON agent_approval_tokens (created_at)
    WHERE status = 'pending' AND advisor_woken_at IS NULL;

CREATE VIEW request_advice_current WITH (security_invoker = true) AS
SELECT a.request_kind,
       a.request_id,
       a.account_id,
       a.revision,
       a.bot_id,
       b.name AS bot_name,
       b.slug AS bot_slug,
       a.turn_id,
       a.verdict,
       a.reason,
       a.advised_at
FROM request_advice a
JOIN bots b ON b.id = a.bot_id AND b.deleted_at IS NULL AND b.is_primary
WHERE (
    a.request_kind = 'proposal'
    AND EXISTS (
        SELECT 1
        FROM workflow_proposals p
        JOIN workflow_proposal_status e ON e.id = p.id
        WHERE p.id = a.request_id
          AND p.account_id = a.account_id
          AND p.status = 'pending'
          AND e.effective_status = 'pending'
          AND p.revision = a.revision
    )
) OR (
    a.request_kind = 'permission'
    AND a.revision = 0
    AND EXISTS (
        SELECT 1
        FROM agent_approval_tokens t
        WHERE t.id = a.request_id
          AND t.account_id = a.account_id
          AND t.status = 'pending'
          AND t.request_expires_at > now()
    )
);

COMMENT ON VIEW request_advice_current IS 'Active advice from the account''s live primary bot on currently open proposals (matching revision) and pending permission requests; stale or decided advice is never returned';

CREATE OR REPLACE VIEW needs_you WITH (security_invoker = true) AS
SELECT x.*,
       x.asked_at < now() - interval '7 days' AS older,
       coalesce(a.bot_name, '') AS advice_bot_name,
       coalesce(a.verdict, '') AS advice_verdict,
       coalesce(a.reason, '') AS advice_reason,
       coalesce(a.revision, 0) AS advice_revision,
       a.advised_at AS advice_at,
       coalesce((SELECT b.is_primary FROM bots b WHERE b.id = x.bot_id AND b.deleted_at IS NULL), false) AS from_primary_bot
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
LEFT JOIN request_advice_current a ON a.request_kind = x.kind AND a.request_id = x.id AND a.revision = x.revision;

COMMENT ON COLUMN needs_you.advice_bot_name IS 'Name of the primary bot that gave current advice on this request; empty when none';
COMMENT ON COLUMN needs_you.advice_verdict IS 'Primary bot''s current advice verdict (approve, not_now or look_first); empty when none';
COMMENT ON COLUMN needs_you.advice_reason IS 'Primary bot''s plain-text reason for its advice (at most 120 characters); empty when none';
COMMENT ON COLUMN needs_you.advice_revision IS 'Request revision the current advice was given on; 0 when none or for a permission request';
COMMENT ON COLUMN needs_you.advice_at IS 'When the primary bot recorded its current advice; NULL when none';
COMMENT ON COLUMN needs_you.from_primary_bot IS 'True when this row was asked by the account''s live primary bot itself (which cannot advise on its own requests)';

CREATE FUNCTION clear_proposal_request_advice() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM request_advice WHERE request_kind = 'proposal' AND request_id = NEW.id;
    RETURN NULL;
END;
$$;
COMMENT ON FUNCTION clear_proposal_request_advice() IS 'Drops request_advice when a workflow proposal is edited to a new revision or leaves pending status';

CREATE TRIGGER workflow_proposals_clear_advice
    AFTER UPDATE OF status, revision ON workflow_proposals
    FOR EACH ROW
    WHEN (NEW.status <> 'pending' OR NEW.revision IS DISTINCT FROM OLD.revision)
    EXECUTE FUNCTION clear_proposal_request_advice();

CREATE FUNCTION clear_permission_request_advice() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM request_advice WHERE request_kind = 'permission' AND request_id = NEW.id;
    RETURN NULL;
END;
$$;
COMMENT ON FUNCTION clear_permission_request_advice() IS 'Drops request_advice when an agent approval token request leaves pending status';

CREATE TRIGGER agent_approval_tokens_clear_advice
    AFTER UPDATE OF status ON agent_approval_tokens
    FOR EACH ROW
    WHEN (NEW.status <> 'pending')
    EXECUTE FUNCTION clear_permission_request_advice();

