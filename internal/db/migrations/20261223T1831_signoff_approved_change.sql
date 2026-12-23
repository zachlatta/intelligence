-- A sign-off approves a change, not the commit of the base branch it sat on (README, Workflows,
-- Approved changes and holds).
--
-- 1. signoff_changes keeps, for each ask at a sign-off step, the change it showed (commit, base and
--    patch), its approval, and the hold an approval may have: land after another run lands, or after
--    its watch ends.
-- 2. land_checks keeps how each commit about to land stood against the approved change, what was
--    decided (land, review again, or back to the sign-off) and why, and the review's verdict.
-- 3. A run held for another waits on that run, never on the owner (workflow_run_waits).

CREATE TABLE signoff_changes (
    id                bigserial PRIMARY KEY,
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id            uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    step              integer NOT NULL CHECK (step >= 0),
    ask_event_id      bigint,
    sha               text NOT NULL DEFAULT '' CHECK (sha = '' OR sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    base              text NOT NULL DEFAULT '' CHECK (base = '' OR base ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    patch             text[] NOT NULL DEFAULT '{}',
    created_at        timestamptz NOT NULL,
    approved_at       timestamptz,
    approved_event_id bigint,
    hold_kind         text NOT NULL DEFAULT '' CHECK (hold_kind IN ('', 'lands', 'watch')),
    hold_run_id       uuid REFERENCES workflow_runs(id) ON DELETE SET NULL,
    hold_state        text NOT NULL DEFAULT '' CHECK (hold_state IN ('', 'waiting', 'released', 'broken', 'withdrawn')),
    hold_prompt       text NOT NULL DEFAULT '',
    hold_ended_at     timestamptz,
    hold_ended_why    text NOT NULL DEFAULT '',
    CHECK ((hold_kind = '') = (hold_state = '')),
    CHECK (hold_state <> 'waiting' OR approved_at IS NOT NULL)
);
CREATE INDEX signoff_changes_run ON signoff_changes (run_id, id DESC);
CREATE UNIQUE INDEX signoff_changes_ask ON signoff_changes (ask_event_id) WHERE ask_event_id IS NOT NULL;
CREATE UNIQUE INDEX signoff_changes_held ON signoff_changes (run_id) WHERE hold_state = 'waiting';
CREATE INDEX signoff_changes_held_for ON signoff_changes (hold_run_id) WHERE hold_state = 'waiting';

COMMENT ON TABLE signoff_changes IS 'One row for each ask at a sign-off step: the change it showed, whether that change was approved, and the hold the approval has. A run lands on its approval as long as the change is this one (land_checks)';
COMMENT ON COLUMN signoff_changes.ask_event_id IS 'The ask (workflow_run_events.id); NULL when a V2 run''s sign-off policy approved the change with no ask';
COMMENT ON COLUMN signoff_changes.sha IS 'The commit the run asked to have approved; '''' when the ask was not made in its checkout, and then a land compares nothing';
COMMENT ON COLUMN signoff_changes.base IS 'The base branch''s commit that sha was on';
COMMENT ON COLUMN signoff_changes.patch IS 'The patch''s identity: "<id> <path>" for each file base..sha changes, the id a hash of its added and removed lines, whatever the base; built files are left out and a migration it adds is named without its time';
COMMENT ON COLUMN signoff_changes.approved_at IS 'When the change was approved; NULL when it was not';
COMMENT ON COLUMN signoff_changes.approved_event_id IS 'The approval''s signoff_approved event (or signoff_auto, by a V2 run''s policy)';
COMMENT ON COLUMN signoff_changes.hold_kind IS 'What the approval waits for: lands (hold_run_id lands) or watch (its watch ends: that run succeeds); '''' when it has no hold';
COMMENT ON COLUMN signoff_changes.hold_state IS 'waiting; released (the run went on); broken (the other run failed, was canceled or was steered into another without landing: the approval no longer stands, and the run asked again); withdrawn (a later answer to the ask replaced it, or the run ended)';
COMMENT ON COLUMN signoff_changes.hold_prompt IS 'What the run''s orchestrator is told of the approval once the hold ends';

ALTER TABLE signoff_changes ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON signoff_changes FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE land_checks (
    id             bigserial PRIMARY KEY,
    account_id     bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    run_id         uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    change_id      bigint NOT NULL REFERENCES signoff_changes(id) ON DELETE CASCADE,
    step           integer NOT NULL CHECK (step >= 0),
    head           text NOT NULL CHECK (head = '' OR head ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    base           text NOT NULL CHECK (base = '' OR base ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    outcome        text NOT NULL CHECK (outcome IN ('land', 'review', 'signoff')),
    why            text NOT NULL,
    detail         jsonb NOT NULL CHECK (jsonb_typeof(detail) = 'object'),
    agent_id       text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL,
    review         text CHECK (review IN ('pending', 'pass', 'fail')),
    reviewed_sha   text NOT NULL DEFAULT '' CHECK (reviewed_sha = '' OR reviewed_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    review_summary text NOT NULL DEFAULT '',
    reviewer_id    text NOT NULL DEFAULT '',
    reviewed_at    timestamptz,
    CHECK ((outcome = 'review') = (review IS NOT NULL)),
    CHECK ((review IN ('pass', 'fail')) = (reviewed_sha <> ''))
);
CREATE INDEX land_checks_run ON land_checks (run_id, id DESC);

COMMENT ON TABLE land_checks IS 'Each time a run''s commit, rebased on its base branch, was compared with the change its sign-off approved, before it was pushed: what was decided and why';
COMMENT ON COLUMN land_checks.head IS 'The rebased commit ('''' when the rebase conflicted)';
COMMENT ON COLUMN land_checks.base IS 'The base branch''s commit it is on';
COMMENT ON COLUMN land_checks.outcome IS 'land (on the sign-off it has), review (the review gate runs again at the land step, and the sign-off stays) or signoff (back to the sign-off step)';
COMMENT ON COLUMN land_checks.detail IS 'What Git and the checks said: from (the base branch''s commit compared from), moved, conflict, changed, failed, shared (the run''s files that the base branch changed), riskMain and riskRun (files on the risk list each changed), always, tested (its checks passed on head: never land or review without), checks';
COMMENT ON COLUMN land_checks.agent_id IS 'The agent that asked to land';
COMMENT ON COLUMN land_checks.review IS 'The repeated review: pending, pass (it lands on the sign-off it has) or fail (back to the sign-off step); NULL when none was needed';

ALTER TABLE land_checks ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON land_checks FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE VIEW land_approvals WITH (security_invoker = true) AS
SELECT c.run_id,
       c.account_id,
       c.id AS change_id,
       c.step,
       c.sha,
       c.base,
       c.patch,
       c.approved_at,
       coalesce((SELECT k.reviewed_sha FROM land_checks k WHERE k.change_id = c.id AND k.review = 'pass' ORDER BY k.id DESC LIMIT 1), '') AS reviewed_sha
FROM (SELECT DISTINCT ON (run_id) * FROM signoff_changes ORDER BY run_id, id DESC) c
WHERE c.approved_at IS NOT NULL
  AND c.hold_state IN ('', 'released')
  AND c.approved_event_id > coalesce((SELECT max(e.id) FROM workflow_run_events e
        WHERE e.run_id = c.run_id AND e.to_step = c.step AND e.kind IN ('next', 'skip', 'back')), 0);
COMMENT ON VIEW land_approvals IS 'The sign-off approval each run lands on: of its latest ask, since it last entered the step, with no hold that still waits. No row: the run has no approval that stands. sha is '''' when the ask recorded no commit; reviewed_sha is the commit whose repeated review at the land step passed last ('''' none)';

ALTER TABLE repo_land_requests DROP CONSTRAINT IF EXISTS repo_land_requests_status_check;
ALTER TABLE repo_land_requests ADD CONSTRAINT repo_land_requests_status_check CHECK (status IN
    ('waiting', 'landing', 'landed', 'conflict', 'checks_failed', 'public_failed', 'failed', 'canceled', 'uncertain', 'equivalent',
     'review_needed', 'patch_changed'));
COMMENT ON COLUMN repo_land_requests.status IS 'waiting (for the lease), landing (holds it), landed, conflict, checks_failed, public_failed (sent back to Build unless asked too often), review_needed (the base branch moved under the approved change: the review runs again, land_checks says why), patch_changed (the rebased change is not the approved one: back to the sign-off), failed (nothing was pushed: run land again), equivalent (the base branch already has every change, from other commits: nothing was pushed; the run resets its checkout to the base branch), uncertain (the push may have happened and nothing proves it: check the base branch) or canceled (the run left its land step)';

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
