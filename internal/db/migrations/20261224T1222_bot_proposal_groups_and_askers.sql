-- Bot update proposal grouping, verified vs claimed asker provenance, filing reason, and
-- server-authored plain-word setting effects.
--
-- 1. workflow_proposals.reason stores a short plain reason from the filer saying which request of
--    the owner's the proposal belongs to (optional so older filings keep working).
-- 2. bot_update_diff(before_state, proposed_state) computes the canonical sorted list of changed
--    settings and file edits for a bot_update proposal, ignoring per-bot identity/timestamp fields.
-- 3. bot_setting_effect(key, old_val, new_val) and bot_setting_effects(diff) produce the server's
--    own plain-word sentence and old/new value text for every changed setting (and name + values
--    for any setting without a sentence).
-- 4. proposal_asker(...) distinguishes server-verified askers (the bot, workflow run or titled
--    session of the agent that filed) from claimed ones (a run named by run_id, or proposed_by:
--    never shown as proof) and unknown askers (host + time only), and yields a canonical asker_key
--    for grouping. A claimed run never shares the run's own key. A bot whose own decision post asks
--    for the request (bot_owner_posts.request_id) is its asker, as in asking_bot.
-- 5. bot_update_proposal_groups groups pending bot_update proposals of the same asker with
--    identical changed settings and values, and needs_you collapses each group into one row and
--    one count. The words a bot posted about any request of the group are that row's (post_*).

ALTER TABLE workflow_proposals
    ADD COLUMN reason text NOT NULL DEFAULT '' CHECK (length(reason) <= 500);

COMMENT ON COLUMN workflow_proposals.reason IS 'Short plain reason from the filer saying which request of the owner''s this proposal belongs to; empty when not given';

-- Canonical diff of changed settings and files for a bot_update proposal.
-- Returns a deterministic JSONB array sorted by key: [{"key": "...", "old": ..., "new": ...}].
CREATE OR REPLACE FUNCTION bot_update_diff(before_state jsonb, proposed_state jsonb)
RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
WITH b AS (
    SELECT CASE WHEN before_state IS NOT NULL AND jsonb_typeof(before_state) = 'object' THEN before_state ELSE '{}'::jsonb END AS j
), p AS (
    SELECT CASE WHEN proposed_state IS NOT NULL AND jsonb_typeof(proposed_state) = 'object' THEN proposed_state ELSE '{}'::jsonb END AS j
), scalar_keys AS (
    SELECT k FROM (
        SELECT jsonb_object_keys(b.j) AS k FROM b
        UNION
        SELECT jsonb_object_keys(p.j) AS k FROM p
    ) ks
    WHERE k NOT IN ('id', 'updatedAt', 'previousPrimaryBotId', 'endedRoutines', 'files')
), scalar_diffs AS (
    SELECT sk.k AS key,
           CASE
               WHEN sk.k IN ('primary', 'deleted', 'preferModel', 'bgPreferModel', 'ownerMain', 'allowEmergencyNotices') THEN
                   to_jsonb(coalesce((b.j->>sk.k)::boolean, false))
               WHEN sk.k = 'legacyPrompt' THEN
                   CASE WHEN (b.j ? 'legacyPrompt') OR (p.j ? 'legacyPrompt')
                        THEN to_jsonb(coalesce((b.j->>'legacyPrompt')::boolean, false))
                        ELSE 'null'::jsonb END
               WHEN sk.k = 'maxTurns' THEN
                   to_jsonb(coalesce((b.j->>'maxTurns')::int, 0))
               WHEN sk.k IN ('slug', 'name', 'emoji', 'role', 'template', 'status', 'provider', 'model', 'thinking',
                             'bgProvider', 'bgModel', 'bgThinking', 'modelGroupId', 'modelGroup',
                             'bgModelGroupId', 'bgModelGroup', 'runtime', 'host', 'repo', 'repoUrl', 'notifyPolicy') THEN
                   to_jsonb(coalesce(b.j->>sk.k, ''))
               WHEN sk.k = 'quietHours' THEN
                   CASE WHEN b.j->'quietHours' IS NULL OR b.j->'quietHours' = 'null'::jsonb OR b.j->'quietHours' = '{}'::jsonb
                        THEN 'null'::jsonb ELSE b.j->'quietHours' END
               ELSE coalesce(b.j->sk.k, 'null'::jsonb)
           END AS old_val,
           CASE
               WHEN sk.k IN ('primary', 'deleted', 'preferModel', 'bgPreferModel', 'ownerMain', 'allowEmergencyNotices') THEN
                   to_jsonb(coalesce((p.j->>sk.k)::boolean, false))
               WHEN sk.k = 'legacyPrompt' THEN
                   CASE WHEN (b.j ? 'legacyPrompt') OR (p.j ? 'legacyPrompt')
                        THEN to_jsonb(coalesce((p.j->>'legacyPrompt')::boolean, false))
                        ELSE 'null'::jsonb END
               WHEN sk.k = 'maxTurns' THEN
                   to_jsonb(coalesce((p.j->>'maxTurns')::int, 0))
               WHEN sk.k IN ('slug', 'name', 'emoji', 'role', 'template', 'status', 'provider', 'model', 'thinking',
                             'bgProvider', 'bgModel', 'bgThinking', 'modelGroupId', 'modelGroup',
                             'bgModelGroupId', 'bgModelGroup', 'runtime', 'host', 'repo', 'repoUrl', 'notifyPolicy') THEN
                   to_jsonb(coalesce(p.j->>sk.k, ''))
               WHEN sk.k = 'quietHours' THEN
                   CASE WHEN p.j->'quietHours' IS NULL OR p.j->'quietHours' = 'null'::jsonb OR p.j->'quietHours' = '{}'::jsonb
                        THEN 'null'::jsonb ELSE p.j->'quietHours' END
               ELSE coalesce(p.j->sk.k, 'null'::jsonb)
           END AS new_val
    FROM scalar_keys sk, b, p
), bf AS (
    SELECT CASE WHEN (b.j->'files') IS NOT NULL AND jsonb_typeof(b.j->'files') = 'object' THEN b.j->'files' ELSE '{}'::jsonb END AS j FROM b
), pf AS (
    SELECT CASE WHEN (p.j->'files') IS NOT NULL AND jsonb_typeof(p.j->'files') = 'object' THEN p.j->'files' ELSE '{}'::jsonb END AS j FROM p
), file_keys AS (
    SELECT jsonb_object_keys(bf.j) AS fp FROM bf
    UNION
    SELECT jsonb_object_keys(pf.j) AS fp FROM pf
), file_diffs AS (
    SELECT 'file:' || fk.fp AS key,
           coalesce(bf.j->fk.fp, 'null'::jsonb) AS old_val,
           coalesce(pf.j->fk.fp, 'null'::jsonb) AS new_val
    FROM file_keys fk, bf, pf
), all_diffs AS (
    SELECT key, old_val, new_val FROM scalar_diffs WHERE old_val IS DISTINCT FROM new_val
    UNION ALL
    SELECT key, old_val, new_val FROM file_diffs WHERE old_val IS DISTINCT FROM new_val
)
SELECT coalesce(
    jsonb_agg(jsonb_build_object('key', key, 'old', old_val, 'new', new_val) ORDER BY key),
    '[]'::jsonb
)
FROM all_diffs
$$;

COMMENT ON FUNCTION bot_update_diff(jsonb, jsonb) IS 'Canonical sorted JSON array of changed settings and files in a bot_update proposal: [{"key", "old", "new"}]. Equal arrays mean identical settings and values changed';

-- Format one JSONB setting value as plain text for display.
CREATE OR REPLACE FUNCTION bot_setting_value_text(key text, val jsonb)
RETURNS text LANGUAGE sql IMMUTABLE AS $$
SELECT CASE
    WHEN val IS NULL OR val = 'null'::jsonb THEN
        CASE
            WHEN key LIKE 'file:%' THEN '(not present)'
            WHEN key IN ('quietHours', 'modelGroup', 'bgModelGroup', 'host', 'repo', 'repoUrl', 'emoji') THEN '(none)'
            ELSE '(empty)'
        END
    WHEN key = 'quietHours' AND jsonb_typeof(val) = 'object' THEN
        CASE
            WHEN coalesce(val->>'start', '') = '' AND coalesce(val->>'end', '') = '' THEN '(none)'
            WHEN coalesce(val->>'tz', '') <> '' THEN (val->>'start') || '–' || (val->>'end') || ' (' || (val->>'tz') || ')'
            ELSE (val->>'start') || '–' || (val->>'end')
        END
    WHEN key = 'maxTurns' AND jsonb_typeof(val) = 'number' THEN
        CASE WHEN (val::text)::int <= 1 THEN '1 (default)' ELSE val::text END
    WHEN jsonb_typeof(val) = 'string' THEN
        CASE
            WHEN (val #>> '{}') = '' THEN
                CASE
                    WHEN key IN ('thinking', 'bgThinking') THEN '(default)'
                    WHEN key = 'bgModelGroup' THEN '(same as chat)'
                    ELSE '(none)'
                END
            ELSE val #>> '{}'
        END
    ELSE val::text
END
$$;

COMMENT ON FUNCTION bot_setting_value_text(text, jsonb) IS 'Plain-text display of one bot setting value in a bot_update proposal';

-- Server-authored plain-word sentence of effect for one changed bot setting.
-- Unknown settings return an empty effect so the card shows their name and values.
CREATE OR REPLACE FUNCTION bot_setting_effect(key text, old_val jsonb, new_val jsonb)
RETURNS TABLE (label text, effect text, old_text text, new_text text, owner_only boolean)
LANGUAGE sql IMMUTABLE AS $$
SELECT
    CASE
        WHEN key = 'legacyPrompt' THEN 'Legacy prompt'
        WHEN key = 'ownerMain' THEN 'Main chat'
        WHEN key = 'maxTurns' THEN 'Turns at once'
        WHEN key = 'primary' THEN 'Primary bot'
        WHEN key = 'status' THEN 'Status'
        WHEN key = 'modelGroup' THEN 'Model group'
        WHEN key = 'preferModel' THEN 'Prefer fixed model'
        WHEN key = 'provider' THEN 'Provider'
        WHEN key = 'model' THEN 'Model'
        WHEN key = 'thinking' THEN 'Thinking'
        WHEN key = 'bgModelGroup' THEN 'Background model group'
        WHEN key = 'bgPreferModel' THEN 'Background prefer fixed model'
        WHEN key = 'bgProvider' THEN 'Background provider'
        WHEN key = 'bgModel' THEN 'Background model'
        WHEN key = 'bgThinking' THEN 'Background thinking'
        WHEN key = 'runtime' THEN 'Runtime'
        WHEN key = 'host' THEN 'Host'
        WHEN key = 'repo' THEN 'Repository'
        WHEN key = 'repoUrl' THEN 'Repository URL'
        WHEN key = 'notifyPolicy' THEN 'Notifications'
        WHEN key = 'quietHours' THEN 'Quiet hours'
        WHEN key = 'allowEmergencyNotices' THEN 'Emergency notices'
        WHEN key = 'name' THEN 'Bot name'
        WHEN key = 'emoji' THEN 'Emoji'
        WHEN key = 'role' THEN 'Role'
        WHEN key = 'slug' THEN 'Bot slug'
        WHEN key = 'template' THEN 'Template'
        WHEN key LIKE 'file:%' THEN 'File "' || substr(key, 6) || '"'
        ELSE key
    END AS label,
    CASE
        WHEN key = 'legacyPrompt' THEN
            CASE WHEN coalesce((new_val::text)::boolean, false)
                 THEN 'Keeps the older prompt format and leaves out your standing rules.'
                 ELSE 'Uses the new instructions about skills, and your standing rules.' END
        WHEN key = 'ownerMain' THEN
            CASE WHEN coalesce((new_val::text)::boolean, false)
                 THEN 'Keeps the main chat to just you and the bot; background work stays in its own thread.'
                 ELSE 'Shows all messages, goals, and routines in the main chat again.' END
        WHEN key = 'maxTurns' THEN
            CASE WHEN jsonb_typeof(new_val) = 'number' AND (new_val::text)::int > 1
                 THEN 'Lets the bot run up to ' || new_val::text || ' turns at once so it can chat while background work runs.'
                 ELSE 'Runs one turn at a time (the default).' END
        WHEN key = 'primary' THEN
            CASE WHEN coalesce((new_val::text)::boolean, false)
                 THEN 'Makes this your primary bot, which advises on requests and can delegate to other bots.'
                 ELSE 'Stops this bot from being your primary bot.' END
        WHEN key = 'status' THEN
            CASE coalesce(new_val #>> '{}', '')
                 WHEN 'paused' THEN 'Pauses the bot so it stops taking turns and running routines.'
                 WHEN 'active' THEN 'Resumes the bot so it takes turns and runs routines again.'
                 WHEN 'archived' THEN 'Archives the bot so it no longer runs.'
                 ELSE '' END
        WHEN key = 'modelGroup' THEN
            CASE WHEN coalesce(new_val #>> '{}', '') <> ''
                 THEN 'Picks the best available model from this group for new chat sessions.'
                 ELSE 'Stops using a model group for chat sessions.' END
        WHEN key = 'preferModel' THEN
            CASE WHEN coalesce((new_val::text)::boolean, false)
                 THEN 'Runs the fixed model first and uses the model group only as backup.'
                 ELSE 'Picks from the model group first and uses the fixed model only as fallback.' END
        WHEN key = 'provider' THEN 'Changes which AI provider runs this bot''s chat turns.'
        WHEN key = 'model' THEN 'Changes which AI model runs this bot''s chat turns.'
        WHEN key = 'thinking' THEN 'Changes how much thinking effort the model uses for chat turns.'
        WHEN key = 'bgModelGroup' THEN
            CASE WHEN coalesce(new_val #>> '{}', '') <> ''
                 THEN 'Picks the best available model from this group for routines and background work.'
                 ELSE 'Has background work follow the chat model settings.' END
        WHEN key = 'bgPreferModel' THEN
            CASE WHEN coalesce((new_val::text)::boolean, false)
                 THEN 'Runs the fixed background model first and uses the background group only as backup.'
                 ELSE 'Picks from the background model group first.' END
        WHEN key = 'bgProvider' THEN 'Changes which AI provider runs this bot''s routines and background turns.'
        WHEN key = 'bgModel' THEN 'Changes which AI model runs this bot''s routines and background turns.'
        WHEN key = 'bgThinking' THEN 'Changes how much thinking effort the model uses for background turns.'
        WHEN key = 'runtime' THEN
            CASE coalesce(new_val #>> '{}', '')
                 WHEN 'container' THEN 'Runs the bot''s turns inside an isolated container instead of directly on the host.'
                 WHEN 'paseo' THEN 'Runs the bot''s turns directly on the host''s Paseo daemon.'
                 ELSE '' END
        WHEN key = 'host' THEN 'Changes which computer runs this bot''s turns.'
        WHEN key = 'repo' THEN 'Changes the checkout directory this bot works in.'
        WHEN key = 'repoUrl' THEN 'Changes the Git repository this bot clones in container turns.'
        WHEN key = 'notifyPolicy' THEN
            CASE coalesce(new_val #>> '{}', '')
                 WHEN 'all' THEN 'Sends notifications for all bot messages.'
                 WHEN 'important' THEN 'Sends notifications only for important messages and asks.'
                 WHEN 'urgent_only' THEN 'Sends notifications only for urgent messages.'
                 WHEN 'none' THEN 'Turns off notifications from this bot.'
                 ELSE '' END
        WHEN key = 'quietHours' THEN
            CASE WHEN new_val IS NULL OR new_val = 'null'::jsonb OR new_val = '{}'::jsonb
                 THEN 'Removes quiet hours so notifications are no longer held overnight.'
                 ELSE 'Holds non-urgent notifications during quiet hours.' END
        WHEN key = 'allowEmergencyNotices' THEN
            CASE WHEN new_val = 'true'::jsonb
                 THEN 'Lets the bot send emergency notices, which sound an alarm on your phone day and night, even in quiet hours.'
                 ELSE 'Stops the bot from sending emergency notices, which sound an alarm on your phone day and night.' END
        WHEN key = 'name' THEN 'Renames how this bot appears across Intelligence.'
        WHEN key = 'emoji' THEN 'Changes this bot''s picture emoji.'
        WHEN key = 'role' THEN 'Changes the role description that tells the bot and you what it is responsible for.'
        WHEN key LIKE 'file:%' THEN
            CASE
                WHEN old_val IS NULL OR old_val = 'null'::jsonb THEN 'Adds a file to the bot''s own workspace.'
                WHEN new_val IS NULL OR new_val = 'null'::jsonb THEN 'Deletes a file from the bot''s own workspace.'
                ELSE 'Changes a file in the bot''s own workspace.'
            END
        ELSE ''
    END AS effect,
    bot_setting_value_text(key, old_val) AS old_text,
    bot_setting_value_text(key, new_val) AS new_text,
    -- What no agent approval token may approve (approveBotProposalWithAgentTokenTx): either way for the
    -- prompt with your standing rules; for emergency notices, only allowing them. A token may take them away.
    (key = 'legacyPrompt' OR (key = 'allowEmergencyNotices' AND coalesce(new_val = 'true'::jsonb, false))) AS owner_only
$$;

COMMENT ON FUNCTION bot_setting_effect(text, jsonb, jsonb) IS 'Server-authored plain-word sentence of effect and formatted values for one changed bot setting, and whether only the owner may approve it (owner_only); unknown settings return an empty effect';

-- Expand a bot_update_diff array into display-ready setting effect objects, hiding redundant
-- modelGroupId/bgModelGroupId UUID rows when the human-readable group name also changed.
CREATE OR REPLACE FUNCTION bot_setting_effects(diff jsonb)
RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
WITH items AS (
    SELECT e->>'key' AS key, e->'old' AS old_val, e->'new' AS new_val, ord
    FROM jsonb_array_elements(coalesce(diff, '[]'::jsonb)) WITH ORDINALITY AS x(e, ord)
), filtered AS (
    SELECT i.*
    FROM items i
    WHERE NOT (i.key = 'modelGroupId' AND EXISTS (SELECT 1 FROM items j WHERE j.key = 'modelGroup'))
      AND NOT (i.key = 'bgModelGroupId' AND EXISTS (SELECT 1 FROM items j WHERE j.key = 'bgModelGroup'))
)
SELECT coalesce(
    jsonb_agg(
        jsonb_build_object(
            'key', f.key,
            'label', eff.label,
            'effect', eff.effect,
            'old', eff.old_text,
            'new', eff.new_text,
            'ownerOnly', eff.owner_only
        )
        ORDER BY f.ord
    ),
    '[]'::jsonb
)
FROM filtered f
CROSS JOIN LATERAL bot_setting_effect(f.key, f.old_val, f.new_val) eff
$$;

COMMENT ON FUNCTION bot_setting_effects(jsonb) IS 'Server-authored plain-word effects for every changed setting in a bot_update_diff array';

-- proposal_asker finds the runs an agent works for by these.
CREATE INDEX workflow_runs_orchestrator ON workflow_runs (host, orchestrator_id) WHERE orchestrator_id <> '';
CREATE INDEX workflow_runs_project_agent ON workflow_runs (host, project_agent_id) WHERE project_agent_id <> '';
CREATE INDEX workflow_runs_workspace ON workflow_runs (host, workspace_id) WHERE workspace_id <> '';
CREATE INDEX workflow_run_step_agents_agent ON workflow_run_step_agents (agent_id);

-- Resolve who asked for a proposal as well as the server can verify it, without treating a
-- self-claimed proposed_by label as proof.
CREATE OR REPLACE FUNCTION proposal_asker(
    account bigint,
    proposer text,
    filed_by_agent text,
    proposed_by text,
    run_ref text,
    asked_at timestamptz,
    request uuid
)
RETURNS TABLE (
    asker_kind text,
    asker_name text,
    asker_verified boolean,
    asker_bot_id uuid,
    asker_run_id uuid,
    asker_host text,
    asker_key text
) LANGUAGE sql STABLE AS $$
WITH ctx AS MATERIALIZED (
    SELECT CASE WHEN proposal_asker.proposer LIKE 'host:%' THEN substr(proposal_asker.proposer, 6) ELSE '' END AS host_name,
           btrim(coalesce(proposal_asker.filed_by_agent, '')) AS agent_id,
           btrim(coalesce(proposal_asker.proposed_by, '')) AS claimed_name,
           CASE WHEN btrim(coalesce(proposal_asker.run_ref, '')) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
                THEN lower(btrim(proposal_asker.run_ref))::uuid END AS parsed_run_id
), filer_runs AS (
    -- The runs the filing agent works for. Each arm is one index lookup: a page of proposals asks
    -- this for each, and one condition with ORs reads every run of the host each time.
    SELECT r.id FROM ctx JOIN workflow_runs r ON r.host = ctx.host_name AND r.orchestrator_id = ctx.agent_id
    WHERE ctx.host_name <> '' AND r.orchestrator_id <> ''
    UNION
    SELECT r.id FROM ctx JOIN workflow_runs r ON r.host = ctx.host_name AND r.project_agent_id = ctx.agent_id
    WHERE ctx.host_name <> '' AND r.project_agent_id <> ''
    UNION
    SELECT sa.run_id FROM ctx JOIN workflow_run_step_agents sa ON sa.agent_id = ctx.agent_id
    WHERE ctx.host_name <> ''
    UNION
    SELECT r.id FROM ctx JOIN agents a ON a.host = ctx.host_name AND a.id = ctx.agent_id
    JOIN workflow_runs r ON r.host = a.host AND r.orchestrator_id = a.parent_id
    WHERE ctx.agent_id <> '' AND r.orchestrator_id <> ''
    UNION
    SELECT r.id FROM ctx JOIN agents a ON a.host = ctx.host_name AND a.id = ctx.agent_id
    JOIN workflow_runs r ON r.host = a.host AND r.workspace_id = a.workspace_id
    WHERE ctx.agent_id <> '' AND r.workspace_id <> ''
), candidates AS (
    -- 1. Verified bot turn via server-observed X-Paseo-Agent-Id on the filing host.
    (SELECT 1 AS prio, 'bot'::text AS kind, b.name AS name, true AS verified, b.id AS bot_id, NULL::uuid AS run_id,
            'bot:' || b.id::text AS akey
     FROM ctx
     JOIN bot_turns bt ON bt.account_id = proposal_asker.account
         AND ctx.host_name <> '' AND bt.host = ctx.host_name
         AND bt.agent_id <> '' AND bt.agent_id = ctx.agent_id
         AND bt.created_at <= proposal_asker.asked_at
     JOIN bots b ON b.id = bt.bot_id AND b.account_id = proposal_asker.account
     ORDER BY bt.created_at DESC
     LIMIT 1)
    UNION ALL
    -- 2. The bot whose own decision post asks for this request (bot_owner_posts), by the rules of
    --    asking_bot with a request: not one that a known bot or agent filed, nor one it only advised on.
    (SELECT 2, 'bot', b.name, true, b.id, NULL::uuid, 'bot:' || b.id::text
     FROM ctx
     JOIN bot_owner_posts o ON o.request_id = proposal_asker.request AND o.request_kind = 'proposal' AND o.account_id = proposal_asker.account
     JOIN workflow_proposals p ON p.id = o.request_id
     CROSS JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id, nullif(ctx.host_name, ''), p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k
     JOIN bots b ON b.id = k.bot_id AND b.account_id = proposal_asker.account
     WHERE k.bot_id = o.bot_id
     LIMIT 1)
    UNION ALL
    -- 3. Verified workflow run via server-observed X-Paseo-Agent-Id on the filing host.
    (SELECT 3, 'run', coalesce(nullif(btrim(r.task_summary), ''), r.title), true, NULL::uuid, r.id,
            'run:' || r.id::text
     FROM ctx
     JOIN filer_runs f ON true
     JOIN workflow_runs r ON r.id = f.id AND r.host = ctx.host_name AND r.account_id = proposal_asker.account
     ORDER BY r.created_at DESC
     LIMIT 1)
    UNION ALL
    -- 4. Host-reported Paseo agent session title for X-Paseo-Agent-Id on the filing host.
    (SELECT 4, 'agent', btrim(a.title), true, NULL::uuid, NULL::uuid,
            'agent:' || proposal_asker.proposer || ':' || ctx.agent_id
     FROM ctx
     JOIN agents a ON a.host = ctx.host_name AND a.id = ctx.agent_id
     WHERE ctx.host_name <> '' AND ctx.agent_id <> '' AND btrim(a.title) <> ''
     LIMIT 1)
    UNION ALL
    -- 5. Workflow run in this account that the filer only names by run_id: anyone can write any
    --    run's id, so it is a claim, on the run's own host too.
    (SELECT 5, 'claimed', 'Run: ' || coalesce(nullif(btrim(r.task_summary), ''), r.title), false, NULL::uuid, r.id,
            'claimed-run:' || proposal_asker.proposer || ':' || ctx.agent_id || ':' || r.id::text
     FROM ctx
     JOIN workflow_runs r ON r.id = ctx.parsed_run_id AND r.account_id = proposal_asker.account
     LIMIT 1)
    UNION ALL
    -- 6. Self-claimed name (proposed_by): never presented as proof.
    (SELECT 6, 'claimed', ctx.claimed_name, false, NULL::uuid, NULL::uuid,
            'claimed:' || proposal_asker.proposer || ':' || ctx.agent_id || ':' || lower(ctx.claimed_name)
     FROM ctx
     WHERE ctx.claimed_name <> '')
    UNION ALL
    -- 7. Unknown asker: host (or proposer) and time only.
    (SELECT 7, 'unknown', '', false, NULL::uuid, NULL::uuid,
            'unknown:' || proposal_asker.proposer || ':' || ctx.agent_id
     FROM ctx)
)
SELECT c.kind, c.name, c.verified, c.bot_id, c.run_id, ctx.host_name, c.akey
FROM candidates c, ctx
ORDER BY c.prio
LIMIT 1
$$;

COMMENT ON FUNCTION proposal_asker(bigint, text, text, text, text, timestamptz, uuid) IS 'Resolves who asked for a proposal: verified bot (that filed it, or whose own decision post asks for it), workflow run, or host-reported agent session title of the agent that filed; otherwise claimed (a run it names by run_id, or proposed_by, never as proof) or unknown (host + time only), plus canonical asker_key for grouping';

-- Append reason to workflow_proposal_status (preserving all existing columns in exact order).
CREATE OR REPLACE VIEW workflow_proposal_status WITH (security_invoker = true) AS
SELECT p.id, p.account_id, p.proposer, p.operation, p.workflow_id, p.summary, p.proposed_by, p.run_id,
    p.withdraw_reason, p.replaces_id, p.before_state, p.proposed_state, p.after_state, p.status,
    p.created_at, p.expires_at, p.decided_at, p.undone_at, p.undo_state, p.input, p.started_run_id,
    CASE
    WHEN p.status <> 'pending' THEN p.status
    WHEN p.expires_at <= now() THEN 'expired'
    WHEN p.operation IN ('update', 'delete', 'run') AND p.before_state IS DISTINCT FROM
        jsonb_build_object('name', w.name, 'description', w.description,
          'version', w.version, 'isDefault', w.is_default,
          'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition) THEN 'stale'
    WHEN p.operation IN ('bot_update', 'bot_delete') AND (
        b.id IS NULL
        OR b.deleted_at IS NOT NULL
        OR (p.before_state ? 'updatedAt' AND (p.before_state->>'updatedAt')::timestamptz IS DISTINCT FROM b.updated_at)
    ) THEN 'stale'
    ELSE 'pending'
END AS effective_status,
    p.host,
    p.reject_reason,
    p.repo,
    p.secret_slots,
    p.revision,
    p.approved_at,
    p.approved_by,
    p.decided_by,
    p.decided_agent_token_id,
    p.decided_agent_id,
    p.filed_by_agent_id,
    p.bot_id,
    coalesce(b.slug, p.proposed_state->>'slug', p.before_state->>'slug', '') AS bot_slug,
    coalesce(b.name, p.proposed_state->>'name', p.before_state->>'name', '') AS bot_name,
    p.reason
FROM workflow_proposals p
LEFT JOIN workflows w ON w.id = p.workflow_id
LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
LEFT JOIN bots b ON b.id = p.bot_id;

-- Pending bot_update proposals grouped by (account_id, asker_key, identical bot_update_diff).
-- Readable directly via read-only /api/sql by Needs you, proposal pages, and chat cards.
CREATE OR REPLACE VIEW bot_update_proposal_groups WITH (security_invoker = true) AS
WITH pending_updates AS (
    SELECT p.id AS proposal_id,
           p.account_id,
           p.revision,
           p.bot_id,
           coalesce(b.slug, p.proposed_state->>'slug', p.before_state->>'slug', '') AS bot_slug,
           coalesce(b.name, p.proposed_state->>'name', p.before_state->>'name', '') AS bot_name,
           coalesce(b.emoji, p.proposed_state->>'emoji', p.before_state->>'emoji', '') AS bot_emoji,
           p.summary,
           p.reason,
           p.created_at,
           p.expires_at,
           p.proposer,
           p.proposed_by,
           p.run_id,
           p.filed_by_agent_id,
           pa.asker_kind,
           pa.asker_name,
           pa.asker_verified,
           pa.asker_bot_id,
           pa.asker_run_id,
           pa.asker_host,
           pa.asker_key,
           kb.bot_id AS asking_bot_id,
           diff.val AS bot_changes,
           pa.asker_key || '|' || md5(diff.val::text) AS group_key,
           coalesce(adv.bot_name, '') AS advice_bot_name,
           coalesce(adv.recommendation, '') AS advice_verdict,
           coalesce(adv.note, '') AS advice_reason,
           coalesce(adv.revision, 0) AS advice_revision,
           adv.updated_at AS advice_at,
           coalesce(adv.about_self, false) AS advice_about_self,
           coalesce((SELECT o.is_primary FROM bots o WHERE o.id = coalesce(pa.asker_bot_id, kb.bot_id) AND o.deleted_at IS NULL), false) AS from_primary_bot
    FROM workflow_proposals p
    JOIN workflow_proposal_status e ON e.id = p.id
    LEFT JOIN bots b ON b.id = p.bot_id
    CROSS JOIN LATERAL proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id) pa
    LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id, CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) kb ON true
    CROSS JOIN LATERAL (SELECT bot_update_diff(p.before_state, p.proposed_state) AS val) diff
    LEFT JOIN LATERAL (
        SELECT pf.bot_name, pf.recommendation, pf.note, pf.revision, pf.updated_at, pf.about_self
        FROM workflow_prefills pf
        WHERE pf.active AND pf.source = 'primary_bot' AND pf.target_kind = 'proposal'
          AND pf.proposal_id = p.id AND pf.revision = p.revision
        ORDER BY pf.created_at DESC, pf.id DESC
        LIMIT 1
    ) adv ON true
    WHERE p.status = 'pending' AND p.operation = 'bot_update' AND e.effective_status = 'pending'
)
SELECT u.group_key,
       first_value(u.proposal_id) OVER (PARTITION BY u.account_id, u.group_key ORDER BY u.created_at DESC, u.proposal_id DESC) AS group_lead_id,
       count(*) OVER (PARTITION BY u.account_id, u.group_key)::int AS group_count,
       max(u.created_at) OVER (PARTITION BY u.account_id, u.group_key) AS group_asked_at,
       u.proposal_id,
       u.account_id,
       u.revision,
       u.bot_id,
       u.bot_slug,
       u.bot_name,
       u.bot_emoji,
       u.summary,
       u.reason,
       u.created_at,
       u.expires_at,
       u.proposer,
       u.proposed_by,
       u.run_id,
       u.filed_by_agent_id,
       u.asker_kind,
       u.asker_name,
       u.asker_verified,
       u.asker_bot_id,
       u.asker_run_id,
       u.asker_host,
       u.asker_key,
       u.asking_bot_id,
       u.bot_changes,
       fx.val AS bot_effects,
       EXISTS (SELECT 1 FROM jsonb_array_elements(fx.val) e WHERE (e->>'ownerOnly')::boolean) AS owner_only,
       u.advice_bot_name,
       u.advice_verdict,
       u.advice_reason,
       u.advice_revision,
       u.advice_at,
       u.advice_about_self,
       u.from_primary_bot
FROM pending_updates u
CROSS JOIN LATERAL (SELECT bot_setting_effects(u.bot_changes) AS val) fx;

COMMENT ON VIEW bot_update_proposal_groups IS 'Pending bot_update proposals grouped by asker and identical changed settings/values, with server-authored plain-word effects and per-bot primary-bot advice';

-- needs_you, as 20261224T0853_bot_post_about_a_request has it, all its columns in their order, with
-- equal pending bot_update proposals as one row and one count, and at its end who asks, why, and
-- the group.
CREATE OR REPLACE VIEW needs_you WITH (security_invoker = true) AS
SELECT x.kind, x.id, x.account_id, x.bot_id, x.thread_id, x.asker, x.title, x.detail, x.action, x.revision, x.asked_at,
       -- one that a bot asks about now is no old one
       greatest(x.asked_at, w.created_at) < now() - interval '7 days' AS older,
       coalesce(a.bot_name, '') AS advice_bot_name,
       coalesce(a.recommendation, '') AS advice_verdict,
       coalesce(a.note, '') AS advice_reason,
       coalesce(a.revision, 0) AS advice_revision,
       a.updated_at AS advice_at,
       coalesce((SELECT b.is_primary FROM bots b WHERE b.id = x.bot_id AND b.deleted_at IS NULL), false) AS from_primary_bot,
       coalesce(a.about_self, false) AS advice_about_self,
       -- a decision about a request has that one's row, and is not one that no row shows
       (SELECT count(*) FROM bot_owner_posts m
        WHERE m.bot_id = CASE WHEN x.kind = 'decision' THEN x.bot_id WHEN w.status = 'posted' THEN w.bot_id END
          AND m.status = 'waiting' AND m.request_id IS NULL)::int AS more_waiting,
       CASE WHEN x.kind = 'topic' THEN coalesce((SELECT '/bots/channels/' || tc.slug || '/' || tt.id FROM comms_topics tt JOIN comms_channels tc ON tc.id = tt.channel_id
                                                 WHERE tt.id = x.id), '') ELSE '' END AS link,
       w.id AS post_id,
       w.bot_id AS post_bot_id,
       coalesce(w.bot_name, '') AS post_bot_name,
       coalesce(w.title, '') AS post_title,
       coalesce(w.body, '') AS post_body,
       x.asker_kind,
       x.asker_verified,
       x.asker_run_id,
       x.asker_host,
       x.asker_claimed,
       x.reason,
       x.operation,
       x.group_key,
       x.group_count,
       x.group_ids,
       w.request_id AS post_request_id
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
           g.updated_at AS asked_at,
           'bot'::text AS asker_kind,
           true AS asker_verified,
           NULL::uuid AS asker_run_id,
           ''::text AS asker_host,
           ''::text AS asker_claimed,
           ''::text AS reason,
           ''::text AS operation,
           ''::text AS group_key,
           1 AS group_count,
           ARRAY[g.id]::uuid[] AS group_ids
    FROM bot_goals g
    JOIN bots b ON b.id = g.bot_id
    WHERE g.status = 'needs_input' AND b.deleted_at IS NULL
      -- with the switch on its question is a decision, below, or waits behind one
      AND NOT (b.owner_main AND EXISTS (SELECT 1 FROM bot_owner_posts o WHERE o.goal_id = g.id AND o.reason = 'decision' AND o.status IN ('waiting', 'posted')))
      -- nor is it one while the goal is told that the request it asked about was settled
      AND NOT EXISTS (SELECT 1 FROM bot_owner_posts o WHERE o.goal_id = g.id AND o.reason = 'decision' AND o.request_outcome <> '' AND o.closed_at > now() - interval '1 hour'
                      AND NOT EXISTS (SELECT 1 FROM bot_owner_posts l WHERE l.goal_id = g.id AND l.reason = 'decision' AND l.created_at > o.created_at))
    UNION ALL
    -- The decision open in the main chat, a goal's or not; those behind it are its more_waiting. One about
    -- a request that waits by itself is that request's row, below.
    SELECT 'decision',
           o.id,
           o.account_id,
           o.bot_id,
           (SELECT h.id FROM bot_threads h WHERE h.bot_id = b.id AND h.is_default),
           b.name,
           o.title,
           o.body,
           'answer_post',
           0,
           coalesce(o.posted_at, o.created_at),
           'bot',
           true,
           NULL::uuid,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           1,
           ARRAY[o.id]::uuid[]
    FROM bot_owner_posts o
    JOIN bots b ON b.id = o.bot_id
    WHERE o.reason = 'decision' AND o.status = 'posted' AND o.request_id IS NULL AND b.owner_main AND b.deleted_at IS NULL
    UNION ALL
    -- A plain run is settled on the row. One with secret slots or on a burst devbox, which its page
    -- warns of, and a change to a workflow, or a bot made or archived, are not.
    SELECT 'proposal',
           p.id,
           p.account_id,
           k.bot_id,
           NULL::uuid,
           coalesce(
               CASE WHEN pa.asker_verified AND pa.asker_name <> '' THEN pa.asker_name END,
               (SELECT o.name FROM bots o WHERE o.id = k.bot_id),
               -- a name, not an id or a path that the asker identified itself with
               substring(btrim(p.proposed_by) FROM '^[[:alpha:]][[:alpha:] .''-]{0,39}$'),
               'An agent'),
           CASE p.operation
               WHEN 'run' THEN 'Start ' || coalesce((SELECT nullif(btrim(f.name), '') FROM workflows f WHERE f.id = p.workflow_id), 'a run') || ': '
               WHEN 'create' THEN 'Make a workflow: '
               WHEN 'update' THEN 'Change a workflow: '
               WHEN 'delete' THEN 'Delete a workflow: '
               WHEN 'bot_create' THEN 'Make a bot: '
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
           p.created_at,
           pa.asker_kind,
           pa.asker_verified,
           pa.asker_run_id,
           pa.asker_host,
           CASE WHEN pa.asker_kind = 'claimed' THEN pa.asker_name ELSE '' END,
           p.reason,
           p.operation,
           ''::text,
           1,
           ARRAY[p.id]::uuid[]
    FROM workflow_proposals p
    JOIN workflow_proposal_status e ON e.id = p.id
    CROSS JOIN LATERAL proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id) pa
    LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id, CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END, p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k ON true
    WHERE p.status = 'pending' AND p.operation <> 'bot_update' AND e.effective_status = 'pending'
    UNION ALL
    -- Pending bot_update proposals: one row per (account_id, asker_key, identical bot_update_diff).
    SELECT 'proposal',
           g.group_lead_id AS id,
           g.account_id,
           coalesce(g.asker_bot_id, g.asking_bot_id) AS bot_id,
           NULL::uuid,
           CASE
               WHEN g.asker_kind IN ('bot', 'run', 'agent') AND g.asker_name <> '' THEN g.asker_name
               WHEN g.asker_kind = 'claimed' AND g.asker_name <> '' THEN g.asker_name
               ELSE 'Unknown asker'
           END AS asker,
           CASE
               WHEN g.group_count > 1 THEN 'Change ' || g.group_count || ' bots'
               ELSE 'Change ' || coalesce(nullif(g.bot_name, ''), nullif(g.bot_slug, ''), 'a bot')
           END AS title,
           coalesce((SELECT string_agg(
               CASE WHEN coalesce(eff->>'effect', '') <> '' THEN eff->>'effect'
                    ELSE (eff->>'label') || ': ' || (eff->>'old') || ' → ' || (eff->>'new') END,
               ' ' ORDER BY ord)
               FROM jsonb_array_elements(g.bot_effects) WITH ORDINALITY AS t(eff, ord)), g.summary) AS detail,
           'preview'::text AS action,
           g.revision,
           g.group_asked_at AS asked_at,
           g.asker_kind,
           g.asker_verified,
           g.asker_run_id,
           g.asker_host,
           CASE WHEN g.asker_kind = 'claimed' THEN g.asker_name ELSE '' END AS asker_claimed,
           CASE WHEN EXISTS (SELECT 1 FROM bot_update_proposal_groups m WHERE m.account_id = g.account_id AND m.group_key = g.group_key AND m.reason <> g.reason)
                THEN '' ELSE g.reason END AS reason,
           'bot_update'::text AS operation,
           g.group_key,
           g.group_count,
           (SELECT array_agg(m.proposal_id ORDER BY lower(m.bot_name), m.created_at DESC, m.proposal_id)
            FROM bot_update_proposal_groups m
            WHERE m.account_id = g.account_id AND m.group_key = g.group_key) AS group_ids
    FROM bot_update_proposal_groups g
    WHERE g.proposal_id = g.group_lead_id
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
           t.created_at,
           CASE WHEN k.bot_id IS NOT NULL THEN 'bot' WHEN EXISTS (SELECT 1 FROM agents a WHERE a.host = t.requested_host AND a.id = t.requested_agent_id AND btrim(a.title) <> '') THEN 'agent' ELSE 'unknown' END,
           (k.bot_id IS NOT NULL OR EXISTS (SELECT 1 FROM agents a WHERE a.host = t.requested_host AND a.id = t.requested_agent_id AND btrim(a.title) <> '')),
           NULL::uuid,
           t.requested_host,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           1,
           ARRAY[t.id]::uuid[]
    FROM agent_approval_tokens t
    LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at, t.id) k ON true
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
           w.waited_since,
           'run',
           true,
           r.id,
           r.host,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           1,
           ARRAY[r.id]::uuid[]
    FROM (
        SELECT s.run_id, s.owner_bot_id, s.owner_bot_slug, s.bot_name, s.waited_since
        FROM workflow_run_wait_status s
        WHERE s.needs_owner
        UNION ALL
        -- or its bot, or another, brought its sign-off to the owner. By id: every run there ever was has
        -- a wait status.
        SELECT s.run_id, s.owner_bot_id, s.owner_bot_slug, s.bot_name, s.waited_since
        FROM workflow_run_wait_status s
        WHERE s.needs_owner IS NOT TRUE
          AND s.run_id = ANY (ARRAY(
              SELECT o.request_id FROM bot_owner_posts o JOIN bots b ON b.id = o.bot_id
              WHERE o.request_kind = 'run' AND o.reason = 'decision' AND o.status IN ('waiting', 'posted')
                AND b.owner_main AND b.deleted_at IS NULL AND owner_request_outcome('run', o.request_id, o.request_ask_id) = ''))
    ) w
    JOIN workflow_runs r ON r.id = w.run_id
    JOIN workflows f ON f.id = r.workflow_id
    LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
    WHERE r.status IN ('waiting', 'parked_signoff')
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
           coalesce(t.finished_at, t.created_at),
           'bot',
           true,
           NULL::uuid,
           t.host,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           1,
           ARRAY[t.id]::uuid[]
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
    UNION ALL
    SELECT 'topic',
           t.id,
           t.account_id,
           k.id,
           NULL,
           coalesce(k.name, 'Channels'),
           t.title,
           coalesce(k.body, ''),
           'review',
           0,
           coalesce(t.waiting_since, t.last_message_at),
           CASE WHEN k.id IS NOT NULL THEN 'bot' ELSE 'unknown' END,
           k.id IS NOT NULL,
           NULL::uuid,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           ''::text,
           1,
           ARRAY[t.id]::uuid[]
    FROM comms_topics t
    LEFT JOIN LATERAL (
        SELECT b.id, b.name, m.body FROM comms_messages m JOIN bots b ON b.id = m.sender_bot_id
        WHERE m.topic_id = t.id AND m.sender_type = 'bot' ORDER BY m.id DESC LIMIT 1
    ) k ON true
    WHERE t.status = 'waiting_owner'
) x
-- the primary bot's advice on a request, as 20261223T1236_request_advice gives it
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
) a ON true
-- the newest decision a bot posted about the request: its words are why. One it took back says nothing
-- more, nor does one about an earlier ask of a run. Of a group it can be about any of the requests
-- (post_request_id), and the one that is open goes before those that wait behind it.
LEFT JOIN LATERAL (
    SELECT o.id, o.bot_id, o.status, o.title, o.body, o.created_at, o.request_id, b.name AS bot_name
    FROM bot_owner_posts o
    JOIN bots b ON b.id = o.bot_id AND b.deleted_at IS NULL
    WHERE x.kind IN ('proposal', 'permission', 'run')
      AND o.request_id = ANY (x.group_ids) AND o.request_kind = x.kind AND o.reason = 'decision'
      AND (o.status <> 'withdrawn' OR o.request_outcome <> '')
      AND (x.kind <> 'run' OR NOT EXISTS (SELECT 1 FROM workflow_run_events e WHERE e.run_id = x.id AND e.kind = 'ask' AND e.id > o.request_ask_id))
    ORDER BY (x.group_count > 1 AND o.status = 'posted') DESC, o.created_at DESC, o.id
    LIMIT 1
) w ON true;

COMMENT ON VIEW needs_you IS 'One row for each thing that waits on the owner: a bot''s goal that asks (goal), the decision open in a bot''s main chat (decision; bots.owner_main), a pending proposal (proposal; equal pending bot_update proposals of the same asker are one row and one count) or request for an agent approval token (permission), a workflow run that waits for their answer (run; workflow_run_wait_status.needs_owner, or a bot''s decision about its sign-off), a message of theirs that a bot failed to answer (failed, its turn) and a topic in Channels that waits on them (topic). A decision about a proposal, permission or sign-off has no row of its own: that one''s has its words (post_*). The Bots page''s Needs you list and the menu''s badge read it';
COMMENT ON COLUMN needs_you.asker_kind IS 'How the server knows the asker: bot, run, agent (verified), claimed (a run named by run_id, or proposed_by; never proof), or unknown';
COMMENT ON COLUMN needs_you.asker_verified IS 'True when the server verified the asker (bot turn, run, or host-reported agent session); false for claimed or unknown';
COMMENT ON COLUMN needs_you.asker_run_id IS 'Workflow run UUID when the asker is a run, or only claims to be one (asker_kind claimed); NULL otherwise';
COMMENT ON COLUMN needs_you.asker_host IS 'Filing host name when known; empty otherwise';
COMMENT ON COLUMN needs_you.asker_claimed IS 'What the filer claims to be when not verified: "Run: " and the title of the run it names, or its proposed_by; empty otherwise';
COMMENT ON COLUMN needs_you.reason IS 'Short plain reason from the filer saying which owner request this belongs to; empty when not given, or when the proposals of a group do not all give the same one (bot_update_proposal_groups.reason has each)';
COMMENT ON COLUMN needs_you.operation IS 'Proposal operation when kind = proposal; empty otherwise';
COMMENT ON COLUMN needs_you.group_key IS 'Grouping key for pending bot_update proposals of the same asker and identical changes; empty otherwise';
COMMENT ON COLUMN needs_you.group_count IS 'Number of pending proposals represented by this row (1 for ungrouped rows)';
COMMENT ON COLUMN needs_you.group_ids IS 'Pending proposal IDs in this group (or single row ID for ungrouped rows)';
COMMENT ON COLUMN needs_you.post_id IS 'bot_owner_posts.id of the newest decision a bot posted about this proposal, permission or run, or in a group about any of its proposals, the open one first; NULL when none';
COMMENT ON COLUMN needs_you.post_request_id IS 'The proposal, permission or run that the post is about: in a group, which of group_ids; NULL when none';
