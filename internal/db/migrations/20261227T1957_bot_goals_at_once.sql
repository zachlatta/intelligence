-- A bot works on several goals at once: bots.max_goals (1 to 5, NULL for 2), and one while its turns
-- share a checkout (bot_goal_limit). The database holds the limit. A goal that starts to run takes one of
-- its bot's places (bot_goals.running_slot) under the bot's row lock, so of two servers that promote at the
-- same moment the second sees what the first did; and no two running goals have one place, whatever a
-- transaction could see (bot_goals_running_slot).
--
-- bot_goals_one_running goes, as it allows no second running goal. It guarded against a second one only:
-- an image from before this takes the bot's row lock and looks for a running goal before each start, so it goes on
-- starting none beside another, and works off two that run already. It neither reads nor writes the new columns.
--
-- A lower limit stops no goal here: those that run keep their places, and the engine puts those past the
-- limit back in the queue between two of their rounds.

ALTER TABLE bots ADD COLUMN max_goals integer CHECK (max_goals BETWEEN 1 AND 5);
COMMENT ON COLUMN bots.max_goals IS 'How many of its goals are active or auditing at once (1 to 5), the others wait, oldest first; NULL for the default (2). bot_goal_limit(bots) is what holds: 1 while its turns share one checkout';

CREATE FUNCTION bot_goal_limit(b bots) RETURNS integer LANGUAGE sql IMMUTABLE AS $$
SELECT CASE WHEN b.runtime = 'paseo' AND (b.repo <> '' OR b.repo_url <> '') THEN 1 ELSE coalesce(b.max_goals, 2) END
$$;
COMMENT ON FUNCTION bot_goal_limit(bots) IS 'How many goals of the bot may run (active or auditing) at once: 1 while its turns share one checkout, else max_goals, 2 by default';

ALTER TABLE bot_goals ADD COLUMN running_slot integer;
COMMENT ON COLUMN bot_goals.running_slot IS 'Which of its bot''s places the goal has while it is active or auditing (1 to 5); NULL otherwise. The database sets it (bot_goals_take_slot)';
UPDATE bot_goals SET running_slot = 1 WHERE status IN ('active', 'auditing');

DROP INDEX bot_goals_one_running;
CREATE UNIQUE INDEX bot_goals_running_slot ON bot_goals (bot_id, running_slot) WHERE running_slot IS NOT NULL;
ALTER TABLE bot_goals ADD CONSTRAINT bot_goals_running_has_slot
    CHECK (CASE WHEN status IN ('active', 'auditing') THEN running_slot IS NOT NULL AND running_slot BETWEEN 1 AND 5 ELSE running_slot IS NULL END);

CREATE FUNCTION bot_goals_take_slot() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    places integer;
    taken integer[];
BEGIN
    IF NEW.status NOT IN ('active', 'auditing') THEN
        NEW.running_slot := NULL;
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.status IN ('active', 'auditing') AND OLD.bot_id = NEW.bot_id THEN
        NEW.running_slot := OLD.running_slot; -- it runs already
        RETURN NEW;
    END IF;
    -- The lock first: the next statement then sees what whoever had it committed.
    SELECT bot_goal_limit(b) INTO places FROM bots b WHERE b.id = NEW.bot_id FOR NO KEY UPDATE;
    SELECT coalesce(array_agg(g.running_slot), '{}') INTO taken FROM bot_goals g WHERE g.bot_id = NEW.bot_id AND g.running_slot IS NOT NULL AND g.id <> NEW.id;
    IF cardinality(taken) >= places THEN
        RAISE EXCEPTION 'bot % runs % of at most % goals at once', NEW.bot_id, cardinality(taken), places
            USING ERRCODE = 'unique_violation', CONSTRAINT = 'bot_goals_running_limit', TABLE = 'bot_goals';
    END IF;
    SELECT min(n) INTO NEW.running_slot FROM generate_series(1, 5) n WHERE n <> ALL (taken);
    RETURN NEW;
END
$$;
COMMENT ON FUNCTION bot_goals_take_slot() IS 'Gives a goal that starts to run a free place of its bot, and refuses one past bot_goal_limit (bot_goals_running_limit)';

CREATE TRIGGER bot_goals_take_slot BEFORE INSERT OR UPDATE OF status, bot_id, running_slot ON bot_goals
    FOR EACH ROW EXECUTE FUNCTION bot_goals_take_slot();

-- What a proposal's card says of the setting: both functions are 20261226T1438's (bot_characters), the newest that
-- make them, with maxGoals.
CREATE OR REPLACE FUNCTION bot_setting_value_text(key text, val jsonb)
RETURNS text LANGUAGE sql IMMUTABLE AS $$
SELECT CASE
    WHEN val IS NULL OR val = 'null'::jsonb THEN
        CASE
            WHEN key LIKE 'file:%' THEN '(not present)'
            WHEN key = 'maxGoals' THEN '2 (default)'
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
    WHEN key = 'maxGoals' AND jsonb_typeof(val) = 'number' THEN
        CASE WHEN (val::text)::int = 0 THEN '2 (default)' ELSE val::text END
    WHEN jsonb_typeof(val) = 'string' THEN
        CASE
            WHEN (val #>> '{}') = '' THEN
                CASE
                    WHEN key IN ('thinking', 'bgThinking') THEN '(default)'
                    WHEN key = 'bgModelGroup' THEN '(same as chat)'
                    WHEN key IN ('avatarShape', 'avatarColor') THEN '(from its slug)'
                    ELSE '(none)'
                END
            ELSE val #>> '{}'
        END
    ELSE val::text
END
$$;

CREATE OR REPLACE FUNCTION bot_setting_effect(key text, old_val jsonb, new_val jsonb)
RETURNS TABLE (label text, effect text, old_text text, new_text text, owner_only boolean)
LANGUAGE sql IMMUTABLE AS $$
SELECT
    CASE
        WHEN key = 'legacyPrompt' THEN 'Legacy prompt'
        WHEN key = 'ownerMain' THEN 'Main chat'
        WHEN key = 'maxTurns' THEN 'Turns at once'
        WHEN key = 'maxGoals' THEN 'Goals at once'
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
        WHEN key = 'avatarShape' THEN 'Shape'
        WHEN key = 'avatarColor' THEN 'Colour'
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
        WHEN key = 'maxGoals' THEN
            CASE WHEN jsonb_typeof(new_val) = 'number' AND (new_val::text)::int = 1
                 THEN 'Works on one goal at a time; the others wait, oldest first.'
                 ELSE 'Works on up to ' || CASE WHEN jsonb_typeof(new_val) = 'number' AND (new_val::text)::int > 0 THEN new_val::text ELSE '2' END
                      || ' goals at once; the others wait, oldest first. One whose turns share a checkout still keeps to one.' END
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
        WHEN key = 'emoji' THEN 'Changes this bot''s emoji.'
        WHEN key = 'avatarShape' THEN 'Changes the shape of this bot''s character.'
        WHEN key = 'avatarColor' THEN 'Changes the colour of this bot''s character.'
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
