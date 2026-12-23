-- Channels (README, Bots: Channels): where an account's bots and their owner talk in topics.
--
-- It lands doing nothing: every account starts with its bots' wakes paused
-- (bot_comms_settings.bot_comms_paused) and every bot with its own switch off
-- (bots.comms_wakes_enabled), so no prompt changes and no turn is queued until the owner says so.
--
-- A bot mentioned in a topic answers in a turn of kind 'comms' (bot_turns.topic_id): a lane of its
-- own (lane_id is the topic's id), posting to the topic and never to the bot's chat. thread_id, which
-- every turn must have, is a hidden thread kept for it (bot_threads.topic_id), archived from the start.
--
-- A server from before this keeps working. It knows neither the kind nor the pause, so a queued topic
-- turn is parked where its dispatcher never looks: the trigger below keeps start_retry_at of each at
-- the year 9999 and the time it is really due in topic_due_at, which only a newer server reads.

CREATE TABLE comms_channels (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    slug        text NOT NULL CHECK (slug ~ '^[a-z0-9][a-z0-9-]{0,47}$'),
    name        text NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
    description text NOT NULL DEFAULT '' CHECK (length(description) <= 2000),
    created_by  text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    archived_at timestamptz
);
CREATE UNIQUE INDEX comms_channels_account_slug ON comms_channels (account_id, slug);
COMMENT ON TABLE comms_channels IS 'Channels an account''s bots and owner talk in; each holds topics (comms_topics). The defaults are made when Channels is first used';
COMMENT ON COLUMN comms_channels.slug IS 'Its address: /bots/channels/<slug>';

CREATE TABLE comms_topics (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id       bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    channel_id       uuid NOT NULL REFERENCES comms_channels(id) ON DELETE CASCADE,
    title            text NOT NULL CHECK (length(btrim(title)) > 0 AND length(title) <= 200),
    status           text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'waiting_owner', 'resolved')),
    owner_bot_id     uuid REFERENCES bots(id) ON DELETE SET NULL,
    decision_summary text NOT NULL DEFAULT '' CHECK (octet_length(decision_summary) <= 8192),
    bot_turns_used   integer NOT NULL DEFAULT 0 CHECK (bot_turns_used >= 0),
    max_bot_turns    integer NOT NULL DEFAULT 12 CHECK (max_bot_turns >= 0),
    created_by       text NOT NULL DEFAULT '',
    created_at       timestamptz NOT NULL DEFAULT now(),
    last_message_at  timestamptz NOT NULL DEFAULT now(),
    waiting_since    timestamptz,
    resolved_at      timestamptz,
    CHECK (bot_turns_used <= max_bot_turns)
);
CREATE INDEX comms_topics_channel ON comms_topics (channel_id, last_message_at DESC);
CREATE INDEX comms_topics_account ON comms_topics (account_id, status, last_message_at DESC);
COMMENT ON TABLE comms_topics IS 'A topic of a channel: one thing being worked out, with its messages (comms_messages), its state and how many more turns bots may start in it';
COMMENT ON COLUMN comms_topics.status IS 'open, waiting_owner (it is in needs_you until the owner posts or it is resolved) or resolved';
COMMENT ON COLUMN comms_topics.owner_bot_id IS 'The bot that carries it: woken by the owner''s post that mentions no one; NULL for none';
COMMENT ON COLUMN comms_topics.decision_summary IS 'What was decided, as said when it was resolved';
COMMENT ON COLUMN comms_topics.bot_turns_used IS 'Turns that a bot''s post has started here; never more than max_bot_turns. The owner''s posts count for none';
COMMENT ON COLUMN comms_topics.max_bot_turns IS 'How many turns bots'' posts may start here; the owner''s post makes room for 12 more';
COMMENT ON COLUMN comms_topics.waiting_since IS 'Since when it waits on the owner; NULL while it does not';

CREATE TABLE comms_messages (
    id              bigserial PRIMARY KEY,
    account_id      bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    topic_id        uuid NOT NULL REFERENCES comms_topics(id) ON DELETE CASCADE,
    sender_type     text NOT NULL CHECK (sender_type IN ('owner', 'bot', 'system')),
    sender_bot_id   uuid REFERENCES bots(id) ON DELETE SET NULL,
    turn_id         uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    body            text NOT NULL CHECK (body <> '' AND octet_length(body) <= 65536),
    mentions        uuid[] NOT NULL DEFAULT '{}',
    silent_mentions uuid[] NOT NULL DEFAULT '{}',
    refs            jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(refs) = 'array'),
    created_at      timestamptz NOT NULL DEFAULT now(),
    CHECK (sender_type = 'bot' OR sender_bot_id IS NULL)
);
CREATE INDEX comms_messages_topic ON comms_messages (topic_id, id DESC);
CREATE INDEX comms_messages_account ON comms_messages (account_id);
CREATE INDEX comms_messages_turn ON comms_messages (turn_id) WHERE turn_id IS NOT NULL;
CREATE INDEX comms_messages_silent ON comms_messages USING gin (silent_mentions) WHERE silent_mentions <> '{}';
COMMENT ON TABLE comms_messages IS 'Messages of a topic. A bot''s is information for the other bots, never the owner''s word or approval; system is Intelligence''s own, such as a wake that was refused and why';
COMMENT ON COLUMN comms_messages.turn_id IS 'The turn that posted it; NULL for the owner''s';
COMMENT ON COLUMN comms_messages.mentions IS 'bots.id of those it asks to answer (@slug)';
COMMENT ON COLUMN comms_messages.silent_mentions IS 'bots.id of those it only tells (@_slug): they are not woken, and see it in their next topic turn';
COMMENT ON COLUMN comms_messages.refs IS 'What it points at, as its sender gave it and so unproven: comms_message_refs has each one checked';

CREATE TABLE comms_reactions (
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    message_id   bigint NOT NULL REFERENCES comms_messages(id) ON DELETE CASCADE,
    actor_type   text NOT NULL CHECK (actor_type IN ('owner', 'bot')),
    actor_bot_id uuid REFERENCES bots(id) ON DELETE SET NULL,
    emoji        text NOT NULL CHECK (length(emoji) BETWEEN 1 AND 16),
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX comms_reactions_one ON comms_reactions
    (message_id, actor_type, coalesce(actor_bot_id, '00000000-0000-0000-0000-000000000000'::uuid), emoji);
COMMENT ON TABLE comms_reactions IS 'Reactions to a topic''s messages. One posts no message and wakes no bot';

CREATE TABLE comms_reads (
    account_id           bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    topic_id             uuid NOT NULL REFERENCES comms_topics(id) ON DELETE CASCADE,
    reader_type          text NOT NULL CHECK (reader_type IN ('owner', 'bot')),
    reader_bot_id        uuid REFERENCES bots(id) ON DELETE CASCADE,
    last_read_message_id bigint NOT NULL DEFAULT 0,
    updated_at           timestamptz NOT NULL DEFAULT now(),
    CHECK ((reader_type = 'bot') = (reader_bot_id IS NOT NULL))
);
CREATE UNIQUE INDEX comms_reads_one ON comms_reads
    (topic_id, reader_type, coalesce(reader_bot_id, '00000000-0000-0000-0000-000000000000'::uuid));
COMMENT ON TABLE comms_reads IS 'How far the owner, and each bot, has read a topic: comms_messages.id of the last message read';

CREATE TABLE bot_comms_settings (
    account_id       bigint PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    bot_comms_paused boolean NOT NULL DEFAULT true,
    updated_by       text NOT NULL DEFAULT '',
    updated_at       timestamptz NOT NULL DEFAULT now()
);
COMMENT ON TABLE bot_comms_settings IS 'An account''s Channels settings. No row is the same as the defaults: paused';
COMMENT ON COLUMN bot_comms_settings.bot_comms_paused IS 'True, the default: a bot''s post in a topic wakes no other bot (the post is kept, and says so). The owner''s post still wakes the bots whose own switch is on';

ALTER TABLE bots ADD COLUMN comms_wakes_enabled boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN bots.comms_wakes_enabled IS 'Whether topics may wake it, and it may use Channels and read other bots'' pages. False, the default: nothing wakes it from a topic, not even the owner, and its prompt is what it was before Channels';

ALTER TABLE bot_threads ADD COLUMN topic_id uuid REFERENCES comms_topics(id) ON DELETE SET NULL;
CREATE UNIQUE INDEX bot_threads_one_per_topic ON bot_threads (bot_id, topic_id) WHERE topic_id IS NOT NULL;
COMMENT ON COLUMN bot_threads.topic_id IS 'Set on the hidden (archived) thread that a bot''s turns in a topic hang on: what they say is in comms_messages, not here; NULL for a real thread';

ALTER TABLE bot_turns
    ADD COLUMN topic_id uuid REFERENCES comms_topics(id) ON DELETE SET NULL,
    ADD COLUMN topic_due_at timestamptz;
ALTER TABLE bot_turns DROP CONSTRAINT bot_turns_kind_check;
ALTER TABLE bot_turns ADD CONSTRAINT bot_turns_kind_check CHECK (kind IN ('message', 'routine', 'heartbeat', 'goal', 'comms'));
CREATE INDEX bot_turns_topic ON bot_turns (topic_id, created_at DESC) WHERE topic_id IS NOT NULL;
CREATE INDEX bot_turns_topic_wakes ON bot_turns (bot_id, created_at DESC) WHERE kind = 'comms';
COMMENT ON COLUMN bot_turns.topic_id IS 'The topic a comms turn answers in; NULL for any other turn';
COMMENT ON COLUMN bot_turns.topic_due_at IS 'For a queued comms turn, when its next start is due (NULL: as soon as its bot is free); start_retry_at is the year 9999 then, so that a server from before Channels never starts it';
COMMENT ON COLUMN bot_turns.lane_id IS 'What the turn is serialized with: its thread (thread_id) for a chat or goal turn, its routine (routine_id) for a routine''s, its topic (topic_id) for a comms turn';

CREATE FUNCTION bot_turns_topic() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    parked CONSTANT timestamptz := '9999-01-01 00:00:00+00';
BEGIN
    -- a retry queued by a server from before Channels names only the turn it retries
    IF NEW.topic_id IS NULL AND TG_OP = 'INSERT' AND NEW.retry_of_turn_id IS NOT NULL THEN
        SELECT t.topic_id INTO NEW.topic_id FROM bot_turns t WHERE t.id = NEW.retry_of_turn_id;
    END IF;
    IF NEW.status = 'queued' THEN
        IF NEW.start_retry_at IS DISTINCT FROM parked THEN
            NEW.topic_due_at := NEW.start_retry_at;
            NEW.start_retry_at := parked;
        END IF;
    ELSE
        NEW.topic_due_at := NULL;
        IF NEW.start_retry_at = parked THEN
            NEW.start_retry_at := NULL;
        END IF;
    END IF;
    RETURN NEW;
END
$$;
COMMENT ON FUNCTION bot_turns_topic() IS 'Keeps a queued comms turn parked (start_retry_at) for a server from before Channels, with the time it is due in topic_due_at';

CREATE TRIGGER bot_turns_topic BEFORE INSERT OR UPDATE ON bot_turns
    FOR EACH ROW WHEN (NEW.kind = 'comms') EXECUTE FUNCTION bot_turns_topic();

ALTER TABLE comms_channels ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON comms_channels FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE comms_topics ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON comms_topics FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE comms_messages ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON comms_messages FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE comms_reactions ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON comms_reactions FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE comms_reads ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON comms_reads FOR SELECT USING (account_id = (SELECT current_account_id()));
ALTER TABLE bot_comms_settings ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_comms_settings FOR SELECT USING (account_id = (SELECT current_account_id()));

-- Every reference, checked against what is really there. What a bot says an owner's message says is
-- never shown: only the message itself, and only when the owner wrote it in this account.
CREATE VIEW comms_message_refs WITH (security_invoker = true) AS
SELECT m.id AS message_id,
       m.account_id,
       m.topic_id,
       r.n::integer AS position,
       r.kind,
       r.ref_id,
       r.bot_slug,
       r.path,
       CASE r.kind
           WHEN 'owner_message' THEN bm.id IS NOT NULL OR cm.id IS NOT NULL
           WHEN 'run' THEN wr.id IS NOT NULL
           WHEN 'proposal' THEN wp.id IS NOT NULL
           WHEN 'page' THEN pg.id IS NOT NULL
           ELSE false END AS verified,
       coalesce(CASE r.kind
           WHEN 'owner_message' THEN CASE WHEN bm.id IS NOT NULL THEN 'To ' || bm.bot_name WHEN cm.id IS NOT NULL THEN 'In ' || cm.topic_title END
           WHEN 'run' THEN coalesce(nullif(wr.task_summary, ''), wr.title)
           WHEN 'proposal' THEN wp.summary
           WHEN 'page' THEN pg.bot_name || ': ' || r.path END, '') AS title,
       coalesce(bm.body, cm.body, '') AS body,
       coalesce(bm.created_at, cm.created_at) AS said_at,
       coalesce(CASE
           WHEN bm.id IS NOT NULL THEN '/bots/' || bm.bot_slug || '?thread=' || bm.thread_id || '&message=' || bm.id
           WHEN cm.id IS NOT NULL THEN '/bots/channels/' || cm.channel_slug || '/' || cm.topic_id
           WHEN wr.id IS NOT NULL THEN '/workflow-runs/' || wr.id
           WHEN wp.id IS NOT NULL THEN '/workflow-proposals/' || wp.id
           WHEN pg.id IS NOT NULL AND r.path ~ '^pages/[^/]+\.md$' THEN '/bots/' || pg.bot_slug || '/pages/' || substring(r.path FROM '^pages/(.*)\.md$')
           WHEN pg.id IS NOT NULL THEN '/bots/' || pg.bot_slug END, '') AS link
FROM comms_messages m
CROSS JOIN LATERAL (
    SELECT e.n, coalesce(e.ref->>'kind', '') AS kind, coalesce(e.ref->>'id', '') AS ref_id,
           coalesce(e.ref->>'bot', '') AS bot_slug, coalesce(e.ref->>'path', '') AS path
    FROM jsonb_array_elements(m.refs) WITH ORDINALITY AS e(ref, n)
) r
LEFT JOIN LATERAL (
    SELECT x.id, x.body, x.created_at, x.thread_id, b.name AS bot_name, b.slug AS bot_slug
    FROM bot_messages x JOIN bots b ON b.id = x.bot_id
    WHERE r.kind = 'owner_message' AND x.id = CASE WHEN r.ref_id ~ '^[0-9]{1,18}$' THEN r.ref_id::bigint END
      AND x.account_id = m.account_id AND x.role = 'user' AND x.origin_class = 'owner' AND x.author LIKE 'account:%'
) bm ON true
LEFT JOIN LATERAL (
    SELECT x.id, x.body, x.created_at, x.topic_id, t.title AS topic_title, c.slug AS channel_slug
    FROM comms_messages x JOIN comms_topics t ON t.id = x.topic_id JOIN comms_channels c ON c.id = t.channel_id
    WHERE r.kind = 'owner_message' AND x.id = CASE WHEN r.ref_id ~ '^m[0-9]{1,18}$' THEN substr(r.ref_id, 2)::bigint END
      AND x.account_id = m.account_id AND x.sender_type = 'owner'
) cm ON true
LEFT JOIN workflow_runs wr ON r.kind = 'run' AND wr.account_id = m.account_id
    AND wr.id = CASE WHEN r.ref_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' THEN r.ref_id::uuid END
LEFT JOIN workflow_proposals wp ON r.kind = 'proposal' AND wp.account_id = m.account_id
    AND wp.id = CASE WHEN r.ref_id ~ '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' THEN r.ref_id::uuid END
LEFT JOIN LATERAL (
    SELECT f.id, b.name AS bot_name, b.slug AS bot_slug
    FROM bots b JOIN bot_files f ON f.bot_id = b.id AND f.path = r.path
    WHERE r.kind = 'page' AND r.path LIKE 'pages/%.md' AND b.account_id = m.account_id AND b.slug = r.bot_slug AND b.deleted_at IS NULL
) pg ON true;
COMMENT ON VIEW comms_message_refs IS 'Each reference of a topic''s message, checked: verified is true only when it names something of this account, and for an owner_message only when the owner really wrote it, with the message''s own words in body';
COMMENT ON COLUMN comms_message_refs.ref_id IS 'For owner_message, bot_messages.id, or m and comms_messages.id for one the owner posted in a topic; for run and proposal, its id';

CREATE VIEW comms_topic_status WITH (security_invoker = true) AS
SELECT t.*,
       c.slug AS channel_slug,
       c.name AS channel_name,
       coalesce(ob.slug, '') AS owner_bot_slug,
       (SELECT count(*) FROM comms_messages m WHERE m.topic_id = t.id AND m.sender_type <> 'system') AS message_count,
       coalesce(l.id, 0) AS last_message_id,
       coalesce(l.sender_type, '') AS last_sender_type,
       l.sender_bot_id AS last_sender_bot_id,
       left(coalesce(l.body, ''), 300) AS last_message_preview,
       ARRAY(SELECT m.sender_bot_id FROM comms_messages m WHERE m.topic_id = t.id AND m.sender_bot_id IS NOT NULL
             GROUP BY m.sender_bot_id ORDER BY min(m.id)) AS bot_ids,
       (SELECT count(*) FROM comms_messages m WHERE m.topic_id = t.id AND m.sender_type = 'bot'
          AND m.id > coalesce((SELECT rd.last_read_message_id FROM comms_reads rd WHERE rd.topic_id = t.id AND rd.reader_type = 'owner'), 0)) AS unread_count,
       ARRAY(SELECT q.bot_id FROM bot_turns q WHERE q.topic_id = t.id AND q.status = 'queued' GROUP BY q.bot_id ORDER BY min(q.created_at), q.bot_id) AS queued_bot_ids,
       ARRAY(SELECT q.bot_id FROM bot_turns q WHERE q.topic_id = t.id AND q.status IN ('starting', 'running') GROUP BY q.bot_id ORDER BY min(q.created_at), q.bot_id) AS working_bot_ids
FROM comms_topics t
JOIN comms_channels c ON c.id = t.channel_id
LEFT JOIN bots ob ON ob.id = t.owner_bot_id
LEFT JOIN LATERAL (
    SELECT m.id, m.sender_type, m.sender_bot_id, m.body FROM comms_messages m
    WHERE m.topic_id = t.id ORDER BY m.sender_type = 'system', m.id DESC LIMIT 1
) l ON true;
COMMENT ON VIEW comms_topic_status IS 'Each topic with its channel, its newest message, the bots that have posted in it (bot_ids), those whose turn waits or runs, and unread_count: bots'' messages past the owner''s read cursor (comms_reads)';

CREATE VIEW comms_channel_status WITH (security_invoker = true) AS
SELECT c.*,
       (SELECT count(*) FROM comms_topics t WHERE t.channel_id = c.id AND t.status <> 'resolved') AS open_topics,
       (SELECT count(*) FROM comms_topics t WHERE t.channel_id = c.id AND t.status = 'waiting_owner') AS waiting_topics,
       (SELECT max(t.last_message_at) FROM comms_topics t WHERE t.channel_id = c.id) AS last_message_at
FROM comms_channels c;
COMMENT ON VIEW comms_channel_status IS 'Each channel with how many of its topics are not resolved (open_topics) and how many of those wait on the owner';

-- bot_status, as 20261223T2000 has it, but for the bot's turns in topics and their hidden threads:
-- they are not its chat's activity, so they show in comms_topic_status instead.
CREATE OR REPLACE VIEW bot_status WITH (security_invoker = true) AS
SELECT b.id,
       b.account_id,
       b.slug,
       b.name,
       b.role,
       b.is_primary,
       b.template,
       b.status,
       b.provider,
       b.model,
       b.thinking,
       b.bg_provider,
       b.bg_model,
       b.bg_thinking,
       b.runtime,
       b.host,
       b.repo,
       b.repo_url,
       b.notify_policy,
       b.quiet_hours,
       b.created_by,
       b.created_by_agent_token_id,
       b.created_at,
       b.updated_at,
       b.deleted_at,
       (SELECT count(*) FROM bot_files f WHERE f.bot_id = b.id) AS files,
       (SELECT count(*) FROM bot_threads th WHERE th.bot_id = b.id AND th.archived_at IS NULL) AS threads,
       (SELECT max(th.last_message_at) FROM bot_threads th WHERE th.bot_id = b.id AND (th.is_default OR NOT b.owner_main) AND th.topic_id IS NULL) AS last_message_at,
       (SELECT count(*) FROM bot_turns t WHERE t.bot_id = b.id AND t.status = 'queued' AND t.kind <> 'comms') AS queued_turns,
       a.id AS active_turn_id,
       a.status AS active_turn_status,
       a.host AS active_turn_host,
       (SELECT max(t.finished_at) FROM bot_turns t WHERE t.bot_id = b.id) AS last_turn_finished_at,
       (SELECT count(*) FROM bot_routines r WHERE r.bot_id = b.id AND r.status = 'active') AS active_routines,
       (SELECT count(*) FROM bot_routines r WHERE r.bot_id = b.id AND r.status = 'pending_approval') AS pending_routines,
       b.emoji,
       (SELECT count(*) FROM bot_files f WHERE f.bot_id = b.id AND f.path LIKE 'pages/%.md') AS pages,
       m.role AS last_message_role,
       m.preview AS last_message_preview,
       a.agent_id AS active_turn_agent_id,
       b.model_group_id,
       fg.name AS model_group,
       fg.token AS model_group_token,
       b.bg_model_group_id,
       bg.name AS bg_model_group,
       bg.token AS bg_model_group_token,
       (SELECT count(*) FROM bot_unread_messages x WHERE x.bot_id = b.id) AS unread_count,
       g.id AS active_goal_id,
       g.title AS active_goal_title,
       g.status AS active_goal_status,
       g.round_count AS active_goal_round,
       g.max_rounds AS active_goal_max_rounds,
       (SELECT count(*) FROM bot_goals og
        WHERE og.bot_id = b.id AND og.status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')) AS open_goals,
       (SELECT count(*) FROM bot_turns t WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND t.kind <> 'comms') AS active_turns,
       g.thread_id AS active_goal_thread_id,
       b.max_turns,
       m.from_owner AS last_message_from_owner,
       m.sender AS last_message_sender,
       (SELECT count(*) FROM bot_goals wg WHERE wg.bot_id = b.id AND wg.status = 'needs_input') AS waiting_goals,
       w.id AS waiting_goal_id,
       w.title AS waiting_goal_title,
       w.thread_id AS waiting_goal_thread_id,
       w.blocked_reason AS waiting_goal_question,
       b.prefer_model,
       b.bg_prefer_model,
       b.owner_main,
       (SELECT th.id FROM bot_threads th WHERE th.bot_id = b.id AND th.is_background) AS background_thread_id,
       (SELECT count(*) FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
        WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND NOT (th.is_default AND t.lane_id = th.id) AND t.kind <> 'comms') AS background_turns,
       (SELECT count(*) FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
        WHERE t.bot_id = b.id AND t.status = 'queued' AND th.is_default AND t.lane_id = th.id) AS main_queued_turns,
       (SELECT t.status FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
        WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND th.is_default AND t.lane_id = th.id LIMIT 1) AS main_turn_status,
       b.legacy_prompt
FROM bots b
LEFT JOIN LATERAL (
    SELECT t.id, t.status, t.host, t.agent_id FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
    WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND t.kind <> 'comms'
    ORDER BY (th.is_default AND t.lane_id = th.id) DESC, t.kind = 'message' DESC, t.created_at, t.id
    LIMIT 1
) a ON true
LEFT JOIN LATERAL (
    SELECT x.role, s.from_owner, s.sender,
           (SELECT left(l.t, 1000)
            FROM regexp_split_to_table(x.body, E'\n') WITH ORDINALITY AS r(line, n),
                 LATERAL (SELECT btrim(r.line, E' \t\r') AS t, r.n) l
            WHERE l.t <> ''
              AND l.t !~ '^(```|~~~)'
              AND l.t !~ '^([-*_][ \t]*){3,}$'
              AND l.t !~ '^(([#>]+|[-*+]|[0-9]+[.)])[ \t]*)+$'
              AND NOT (l.t ~ '\|' AND l.t ~ '^[-|: \t]+$')
            ORDER BY l.n LIMIT 1) AS preview
    FROM (SELECT * FROM bot_messages n WHERE n.id = CASE
              WHEN b.owner_main THEN (SELECT max(o.id) FROM bot_messages o WHERE o.thread_id = (SELECT th.id FROM bot_threads th WHERE th.bot_id = b.id AND th.is_default))
              ELSE (SELECT o.id FROM bot_messages o WHERE o.bot_id = b.id
                        AND NOT EXISTS (SELECT 1 FROM bot_threads h WHERE h.id = o.thread_id AND h.topic_id IS NOT NULL)
                    ORDER BY o.id DESC LIMIT 1) END) x
    JOIN bot_message_senders s ON s.message_id = x.id
) m ON true
LEFT JOIN model_groups fg ON fg.id = b.model_group_id
LEFT JOIN model_groups bg ON bg.id = b.bg_model_group_id
LEFT JOIN LATERAL (
    SELECT bg.id, bg.title, bg.status, bg.round_count, bg.max_rounds, bg.thread_id
    FROM bot_goals bg
    WHERE bg.bot_id = b.id AND bg.status IN ('active', 'auditing', 'needs_input')
    ORDER BY CASE WHEN bg.status IN ('active', 'auditing') THEN 0 ELSE 1 END, bg.updated_at DESC
    LIMIT 1
) g ON true
LEFT JOIN LATERAL (
    SELECT q.id, q.title, q.thread_id, q.blocked_reason
    FROM bot_goals q
    WHERE q.bot_id = b.id AND q.status = 'needs_input'
    ORDER BY q.updated_at DESC, q.id
    LIMIT 1
) w ON true;

-- needs_you, as 20261223T1706 has it, and the topics that wait on the owner: one row each, however
-- often its bots post. link is where a row of kind topic goes.
CREATE OR REPLACE VIEW needs_you WITH (security_invoker = true) AS
SELECT x.kind, x.id, x.account_id, x.bot_id, x.thread_id, x.asker, x.title, x.detail, x.action, x.revision, x.asked_at,
       x.asked_at < now() - interval '7 days' AS older,
       coalesce(a.bot_name, '') AS advice_bot_name,
       coalesce(a.recommendation, '') AS advice_verdict,
       coalesce(a.note, '') AS advice_reason,
       coalesce(a.revision, 0) AS advice_revision,
       a.updated_at AS advice_at,
       coalesce((SELECT b.is_primary FROM bots b WHERE b.id = x.bot_id AND b.deleted_at IS NULL), false) AS from_primary_bot,
       coalesce(a.about_self, false) AS advice_about_self,
       CASE WHEN x.kind = 'decision' THEN (SELECT count(*) FROM bot_owner_posts w WHERE w.bot_id = x.bot_id AND w.status = 'waiting')::int ELSE 0 END AS more_waiting,
       CASE WHEN x.kind = 'topic' THEN coalesce((SELECT '/bots/channels/' || tc.slug || '/' || tt.id FROM comms_topics tt JOIN comms_channels tc ON tc.id = tt.channel_id
                                                 WHERE tt.id = x.id), '') ELSE '' END AS link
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
      -- with the switch on its question is a decision, below, or waits behind one
      AND NOT (b.owner_main AND EXISTS (SELECT 1 FROM bot_owner_posts o WHERE o.goal_id = g.id AND o.reason = 'decision' AND o.status IN ('waiting', 'posted')))
    UNION ALL
    -- The decision open in the main chat, a goal's or not; those behind it are its more_waiting.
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
           coalesce(o.posted_at, o.created_at)
    FROM bot_owner_posts o
    JOIN bots b ON b.id = o.bot_id
    WHERE o.reason = 'decision' AND o.status = 'posted' AND b.owner_main AND b.deleted_at IS NULL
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
           coalesce(t.waiting_since, t.last_message_at)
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
) a ON true;
COMMENT ON VIEW needs_you IS 'One row for each thing that waits on the owner: a bot''s goal that asks (goal), the decision open in a bot''s main chat (decision; bots.owner_main), a pending proposal (proposal) or request for an agent approval token (permission), a workflow run that waits for their answer (run; workflow_run_wait_status.needs_owner) a message of theirs that a bot failed to answer (failed, its turn) and a topic in Channels that waits on them (topic). The Bots page''s Needs you list and the menu''s badge read it';
COMMENT ON COLUMN needs_you.id IS 'bot_goals.id, bot_owner_posts.id, workflow_proposals.id, agent_approval_tokens.id, workflow_runs.id, bot_turns.id or comms_topics.id, by kind';
COMMENT ON COLUMN needs_you.link IS 'The page of a topic that waits (kind topic): /bots/channels/<channel>/<topic id>; empty for the other kinds, whose page follows from kind and id';
