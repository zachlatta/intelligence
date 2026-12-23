-- A bot's main chat can be only the owner and the bot (bots.owner_main). The rest of its work then
-- goes to one background thread (bot_threads.is_background) and reaches the main chat only as a post
-- that says why it needs the owner (bot_owner_posts), or from a routine they want to read
-- (bot_routines.posts_to_main).
--
-- It lands off for every bot. Nothing is moved, changed or dropped, and each view gives a bot with
-- the switch off what it gave before. A server from before this keeps working on this schema: turn
-- the bots off first, as it knows only one side.

ALTER TABLE bots
    ADD COLUMN owner_main     boolean NOT NULL DEFAULT false,
    ADD COLUMN stall_told_at  timestamptz;
COMMENT ON COLUMN bots.owner_main IS 'Its main chat is only the owner and the bot: other work goes to its background thread, and reaches the main chat as posts (bot_owner_posts)';
COMMENT ON COLUMN bots.stall_told_at IS 'When the owner was told that messages wait too long behind the bot''s background work; NULL once none does';

ALTER TABLE bot_threads ADD COLUMN is_background boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT bot_threads_one_side CHECK (NOT (is_default AND is_background));
CREATE UNIQUE INDEX bot_threads_one_background ON bot_threads (bot_id) WHERE is_background;
COMMENT ON COLUMN bot_threads.is_background IS 'The bot''s one background thread, made when bots.owner_main is first turned on and kept as an ordinary thread when it is off';

ALTER TABLE bot_routines
    ADD COLUMN posts_to_main    boolean NOT NULL DEFAULT false,
    ADD COLUMN asked_message_id bigint REFERENCES bot_messages(id) ON DELETE SET NULL;
COMMENT ON COLUMN bot_routines.posts_to_main IS 'With bots.owner_main: its posts go to the main chat, for the owner to read; false: to the background thread';
COMMENT ON COLUMN bot_routines.asked_message_id IS 'The owner''s message whose turn made this one-time routine (bot_messages.id): what it finds is for them';

ALTER TABLE bot_goals ADD COLUMN asked_message_id bigint REFERENCES bot_messages(id) ON DELETE SET NULL;
COMMENT ON COLUMN bot_goals.asked_message_id IS 'The owner''s message this goal is for (bot_messages.id, in the chat of the bot they asked): its outcome goes back to them';

ALTER TABLE bot_turns
    ADD COLUMN from_owner       boolean NOT NULL DEFAULT false,
    ADD COLUMN urgent           boolean NOT NULL DEFAULT false,
    ADD COLUMN asked_message_id bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    ADD COLUMN reports          boolean NOT NULL DEFAULT false,
    ADD COLUMN main_seen_id     bigint,
    ADD COLUMN note_command_id  uuid,
    ADD COLUMN note_from_id     bigint,
    ADD COLUMN noted_at         timestamptz;
CREATE INDEX bot_turns_note_command ON bot_turns (note_command_id) WHERE note_command_id IS NOT NULL;
COMMENT ON COLUMN bot_turns.from_owner IS 'It has, or had, a message of the owner''s: one that waits keeps them waiting. A queued message turn without it is other bots'' and agents'' work';
COMMENT ON COLUMN bot_turns.urgent IS 'It has a message sent as urgent: with bots.owner_main it goes before other background work';
COMMENT ON COLUMN bot_turns.asked_message_id IS 'The owner''s message it answers or works for (bot_messages.id): what it hands on carries it along';
COMMENT ON COLUMN bot_turns.reports IS 'It hears the outcome of something the owner asked for: with no post of its own to them, its answer is posted to the main chat';
COMMENT ON COLUMN bot_turns.main_seen_id IS 'The newest message of the main chat its agent was told of, for the next turn to go on from; NULL when bots.owner_main was off as it started';
COMMENT ON COLUMN bot_turns.note_command_id IS 'commands.id of the send_message that told the running agent what the owner just said in the main chat; note_from_id is main_seen_id before it, and noted_at when the agent had it';

ALTER TABLE bot_messages
    ADD COLUMN asked_message_id     bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    ADD COLUMN answer_to_message_id bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    ADD COLUMN copy_of_message_id   bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    ADD COLUMN from_turn_id         uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    ADD COLUMN no_answer            boolean NOT NULL DEFAULT false,
    ADD COLUMN urgent               boolean NOT NULL DEFAULT false;
CREATE UNIQUE INDEX bot_messages_one_answer ON bot_messages (answer_to_message_id) WHERE answer_to_message_id IS NOT NULL;
CREATE INDEX bot_messages_asked ON bot_messages (asked_message_id) WHERE asked_message_id IS NOT NULL;
CREATE INDEX bot_messages_copy ON bot_messages (copy_of_message_id) WHERE copy_of_message_id IS NOT NULL;
CREATE INDEX bot_messages_from_turn ON bot_messages (from_turn_id) WHERE from_turn_id IS NOT NULL;
COMMENT ON COLUMN bot_messages.asked_message_id IS 'The owner''s message that led to this one (bot_messages.id), when another bot or a run works on what they asked for';
COMMENT ON COLUMN bot_messages.answer_to_message_id IS 'The message it brings another bot''s answer to (bot_messages.id): sent once, by Intelligence, and wanting no answer';
COMMENT ON COLUMN bot_messages.copy_of_message_id IS 'The owner''s message in the main chat it is a copy of: their answer to a post, passed on to the thread that asked';
COMMENT ON COLUMN bot_messages.from_turn_id IS 'The turn of the bot that sent it to this one, when known: the answer goes back to that turn''s thread';
COMMENT ON COLUMN bot_messages.no_answer IS 'Its sender wants no answer sent back';
COMMENT ON COLUMN bot_messages.urgent IS 'Its sender said it cannot wait behind the bot''s other background work';

-- Which turns are the owner's, and which message of theirs a turn works for, follow its messages
-- wherever those are moved (a retry, a goal's next round), whatever server moves them.
CREATE FUNCTION bot_message_turn() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.role <> 'user' OR NEW.turn_id IS NULL OR NEW.origin_class <> 'owner' AND NEW.asked_message_id IS NULL AND NOT NEW.urgent THEN
        RETURN NULL;
    END IF;
    UPDATE bot_turns t
    SET from_owner = t.from_owner OR NEW.origin_class = 'owner',
        urgent = t.urgent OR NEW.urgent,
        asked_message_id = CASE WHEN NEW.origin_class = 'owner' AND t.goal_id IS NULL THEN greatest(NEW.id, t.asked_message_id)
                                ELSE coalesce(t.asked_message_id, NEW.asked_message_id) END
    WHERE t.id = NEW.turn_id;
    RETURN NULL;
END
$$;
CREATE TRIGGER bot_message_turn AFTER INSERT OR UPDATE OF turn_id ON bot_messages
    FOR EACH ROW EXECUTE FUNCTION bot_message_turn();

CREATE FUNCTION bot_turn_asked() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.asked_message_id := coalesce(NEW.asked_message_id,
        (SELECT g.asked_message_id FROM bot_goals g WHERE g.id = NEW.goal_id),
        (SELECT r.asked_message_id FROM bot_routines r WHERE r.id = NEW.routine_id));
    RETURN NEW;
END
$$;
CREATE TRIGGER bot_turn_asked BEFORE INSERT ON bot_turns
    FOR EACH ROW WHEN (NEW.goal_id IS NOT NULL OR NEW.routine_id IS NOT NULL) EXECUTE FUNCTION bot_turn_asked();

UPDATE bot_turns t SET from_owner = true
WHERE EXISTS (SELECT 1 FROM bot_messages m WHERE m.turn_id = t.id AND m.role = 'user' AND m.origin_class = 'owner');

CREATE TABLE bot_owner_posts (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id        bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id            uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    reason            text NOT NULL CHECK (reason IN ('decision', 'asked', 'urgent')),
    status            text NOT NULL CHECK (status IN ('waiting', 'posted', 'answered', 'dismissed', 'withdrawn', 'released')),
    title             text NOT NULL CHECK (title <> ''),
    body              text NOT NULL DEFAULT '',
    urgency           text NOT NULL DEFAULT 'normal' CHECK (urgency IN ('low', 'normal', 'urgent')),
    turn_id           uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    thread_id         uuid REFERENCES bot_threads(id) ON DELETE SET NULL,
    goal_id           uuid REFERENCES bot_goals(id) ON DELETE SET NULL,
    about_message_ids bigint[] NOT NULL DEFAULT '{}',
    asked_message_id  bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    message_id        bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    answer_message_id bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    posted_at         timestamptz,
    closed_at         timestamptz
);
CREATE UNIQUE INDEX bot_owner_posts_one_decision ON bot_owner_posts (bot_id) WHERE reason = 'decision' AND status = 'posted';
CREATE INDEX bot_owner_posts_bot ON bot_owner_posts (bot_id, created_at DESC);
CREATE INDEX bot_owner_posts_account ON bot_owner_posts (account_id, created_at DESC);
CREATE INDEX bot_owner_posts_message ON bot_owner_posts (message_id) WHERE message_id IS NOT NULL;
CREATE INDEX bot_owner_posts_answer ON bot_owner_posts (answer_message_id) WHERE answer_message_id IS NOT NULL;
CREATE INDEX bot_owner_posts_turn ON bot_owner_posts (turn_id) WHERE turn_id IS NOT NULL;

COMMENT ON TABLE bot_owner_posts IS 'What a bot''s background work brought to the owner in its main chat (bots.owner_main), and why: a decision only they can make, the outcome of something they asked for, or something urgent. A bot has one open decision at a time; the next waits';
COMMENT ON COLUMN bot_owner_posts.status IS 'waiting (a decision behind an open one), posted (open), answered, dismissed (by the owner), withdrawn (the bot or its goal needs it no more) or released (it waited as bots.owner_main was turned off, and was posted then)';
COMMENT ON COLUMN bot_owner_posts.turn_id IS 'The turn that asked, in thread_id: the owner''s answer goes there, or to goal_id while that waits for one';
COMMENT ON COLUMN bot_owner_posts.about_message_ids IS 'The background messages it is about (bot_messages.id), which it links to';
COMMENT ON COLUMN bot_owner_posts.asked_message_id IS 'The owner''s message it is the outcome of (bot_messages.id)';
COMMENT ON COLUMN bot_owner_posts.message_id IS 'The post in the main chat (bot_messages.id); NULL while it waits';
COMMENT ON COLUMN bot_owner_posts.answer_message_id IS 'The owner''s answer in the main chat (bot_messages.id); its copy in thread_id has it as copy_of_message_id';

ALTER TABLE bot_owner_posts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_owner_posts FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE TABLE bot_run_outcomes (
    run_id     uuid PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id     uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    message_id bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    told_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX bot_run_outcomes_account ON bot_run_outcomes (account_id);
CREATE INDEX bot_run_outcomes_bot ON bot_run_outcomes (bot_id);
COMMENT ON TABLE bot_run_outcomes IS 'The workflow runs that a bot started for something the owner asked, whose end it was told of (message_id, in the thread that started the run), once each';

ALTER TABLE bot_run_outcomes ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_run_outcomes FOR SELECT
    USING (account_id = (SELECT current_account_id()));

CREATE OR REPLACE VIEW bot_unread_messages WITH (security_invoker = true) AS
SELECT x.id AS message_id,
       x.account_id,
       x.bot_id,
       x.thread_id,
       x.created_at
FROM bots b
CROSS JOIN LATERAL (
    SELECT coalesce((SELECT rd.last_read_message_id FROM bot_reads rd
                     WHERE rd.account_id = b.account_id AND rd.bot_id = b.id), 0) AS read_to
) r
JOIN bot_messages x ON x.bot_id = b.id AND x.id > r.read_to
JOIN bot_threads h ON h.id = x.thread_id
WHERE x.role = 'bot'
  AND NOT h.is_background
  AND (h.is_default OR NOT b.owner_main)
  AND (x.turn_id IS NULL
         OR EXISTS (SELECT 1 FROM bot_turns t
                    WHERE t.id = x.turn_id
                      AND (t.kind = 'routine'
                           OR t.main_seen_id IS NOT NULL
                           OR t.asked_owner
                           OR t.notify_count > 0
                           OR EXISTS (SELECT 1 FROM bot_messages u
                                      WHERE u.turn_id = t.id AND u.role = 'user' AND u.origin_class = 'owner')
                           OR EXISTS (SELECT 1 FROM bot_messages u
                                      WHERE u.id = t.trigger_message_id AND u.role = 'user' AND u.origin_class = 'owner')
                           OR EXISTS (SELECT 1 FROM bot_turns r
                                      JOIN bot_messages u ON u.turn_id = r.id
                                      WHERE r.retry_of_turn_id = t.id AND u.role = 'user' AND u.origin_class = 'owner'))));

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
       (SELECT max(th.last_message_at) FROM bot_threads th WHERE th.bot_id = b.id AND (th.is_default OR NOT b.owner_main)) AS last_message_at,
       (SELECT count(*) FROM bot_turns t WHERE t.bot_id = b.id AND t.status = 'queued') AS queued_turns,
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
       (SELECT count(*) FROM bot_turns t WHERE t.bot_id = b.id AND t.status IN ('starting', 'running')) AS active_turns,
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
        WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND NOT (th.is_default AND t.lane_id = th.id)) AS background_turns,
       (SELECT count(*) FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
        WHERE t.bot_id = b.id AND t.status = 'queued' AND th.is_default AND t.lane_id = th.id) AS main_queued_turns,
       (SELECT t.status FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
        WHERE t.bot_id = b.id AND t.status IN ('starting', 'running') AND th.is_default AND t.lane_id = th.id LIMIT 1) AS main_turn_status
FROM bots b
LEFT JOIN LATERAL (
    SELECT t.id, t.status, t.host, t.agent_id FROM bot_turns t JOIN bot_threads th ON th.id = t.thread_id
    WHERE t.bot_id = b.id AND t.status IN ('starting', 'running')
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
              ELSE (SELECT max(o.id) FROM bot_messages o WHERE o.bot_id = b.id) END) x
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

CREATE OR REPLACE VIEW bot_routine_status WITH (security_invoker = true) AS
SELECT r.id,
       r.account_id,
       r.bot_id,
       b.slug AS bot_slug,
       r.name,
       r.instructions,
       r.cron,
       r.every_seconds,
       r.run_at,
       r.tz,
       r.gate_command,
       r.isolated_session,
       r.overlap_policy,
       r.model_class,
       r.max_consecutive_failures,
       r.consecutive_failures,
       r.status,
       r.status_reason,
       r.next_at,
       r.last_fired_at,
       r.created_by,
       r.created_by_agent_token_id,
       r.approved_by,
       r.approved_at,
       r.created_at,
       r.updated_at,
       f.at AS last_firing_at,
       f.status AS last_firing_status,
       f.reason AS last_firing_reason,
       f.turn_id AS last_turn_id,
       t.status AS last_turn_status,
       t.outcome AS last_turn_outcome,
       (SELECT count(*) FROM bot_routine_firings x WHERE x.routine_id = r.id AND x.status = 'fired') AS fired,
       (SELECT count(*) FROM bot_routine_firings x WHERE x.routine_id = r.id AND x.status = 'skipped') AS skipped,
       (SELECT count(*) FROM bot_routine_firings x WHERE x.routine_id = r.id AND x.status = 'gate_skipped') AS gate_skipped,
       (SELECT count(*) FROM bot_routine_firings x WHERE x.routine_id = r.id AND x.status = 'gate_failed') AS gate_errors,
       r.consecutive_gate_errors,
       g.at AS last_gate_at,
       coalesce(g.status, '') AS last_gate_status,
       CASE WHEN g.status = 'gate_failed' THEN coalesce(g.reason, '') ELSE '' END AS last_gate_error,
       r.posts_to_main
FROM bot_routines r
JOIN bots b ON b.id = r.bot_id
LEFT JOIN LATERAL (
    SELECT x.at, x.status, x.reason, x.turn_id FROM bot_routine_firings x
    WHERE x.routine_id = r.id ORDER BY x.at DESC, x.id DESC LIMIT 1
) f ON true
LEFT JOIN bot_turns t ON t.id = f.turn_id
LEFT JOIN LATERAL (
    SELECT x.at, x.status, x.reason FROM bot_routine_firings x
    WHERE x.routine_id = r.id
      AND (x.gate_command_id IS NOT NULL OR x.status IN ('gate_skipped', 'gate_failed', 'gating'))
    ORDER BY x.at DESC, x.id DESC LIMIT 1
) g ON true;

CREATE OR REPLACE VIEW bot_thread_status WITH (security_invoker = true) AS
SELECT th.id,
       th.account_id,
       th.bot_id,
       th.title,
       th.is_default,
       th.created_by,
       th.created_at,
       th.last_message_at,
       th.archived_at,
       a.id AS active_turn_id,
       a.kind AS active_turn_kind,
       a.status AS active_turn_status,
       a.host AS active_turn_host,
       a.agent_id AS active_turn_agent_id,
       a.started_at AS active_turn_started_at,
       (SELECT count(*) FROM bot_turns q WHERE q.bot_id = th.bot_id AND q.lane_id = th.id AND q.status = 'queued') AS queued_turns,
       (SELECT count(*) FROM bot_turns r WHERE r.bot_id = th.bot_id AND r.thread_id = th.id AND r.lane_id <> th.id
          AND r.status IN ('starting', 'running')) AS running_routines,
       g.id AS goal_id,
       g.title AS goal_title,
       g.status AS goal_status,
       g.round_count AS goal_round,
       g.max_rounds AS goal_max_rounds,
       g.blocked_reason AS goal_blocked_reason,
       th.is_background
FROM bot_threads th
LEFT JOIN bot_turns a ON a.bot_id = th.bot_id AND a.lane_id = th.id AND a.status IN ('starting', 'running')
LEFT JOIN LATERAL (
    SELECT x.id, x.title, x.status, x.round_count, x.max_rounds, x.blocked_reason FROM bot_goals x
    WHERE x.thread_id = th.id
    ORDER BY CASE x.status WHEN 'active' THEN 0 WHEN 'auditing' THEN 0 WHEN 'needs_input' THEN 1 WHEN 'queued' THEN 2 WHEN 'paused' THEN 3 ELSE 4 END,
             x.updated_at DESC
    LIMIT 1
) g ON true;

CREATE OR REPLACE VIEW bot_message_search WITH (security_invoker = true) AS
SELECT m.id,
       m.account_id,
       m.bot_id,
       m.thread_id,
       m.role,
       m.body,
       m.created_at,
       CASE m.role
           WHEN 'user' THEN m.origin_class <> 'owner'
           WHEN 'bot' THEN t.kind = 'message' AND NOT (t.main_seen_id IS NOT NULL AND t.lane_id = main.id) AND NOT t.asked_owner AND t.notify_count = 0
               AND (t.trigger_message_id IS NOT NULL OR t.retry_of_turn_id IS NOT NULL)
               AND NOT EXISTS (SELECT 1 FROM bot_messages u WHERE u.id = t.trigger_message_id AND u.role = 'user' AND u.origin_class = 'owner')
               AND NOT EXISTS (SELECT 1 FROM bot_messages u WHERE u.turn_id = t.id AND u.role = 'user' AND u.origin_class = 'owner')
               AND NOT EXISTS (SELECT 1 FROM bot_turns r JOIN bot_messages u ON u.turn_id = r.id AND u.role = 'user' AND u.origin_class = 'owner' WHERE r.retry_of_turn_id = t.id)
           ELSE false
       END IS TRUE AS between_bots
FROM bot_messages m
LEFT JOIN bot_turns t ON t.id = m.turn_id
LEFT JOIN bot_threads main ON main.id = m.thread_id AND main.is_default;

COMMENT ON VIEW bot_unread_messages IS 'The messages bot_status.unread_count counts: a bot''s replies past the account''s read cursor (bot_reads), from turns with an owner message, routines, explicit owner asks, or no turn; with bots.owner_main only its main chat''s, and never its background thread''s. A thread''s first unread message is min(message_id) of its rows';
COMMENT ON COLUMN bot_status.last_message_at IS 'When its newest message was posted; with owner_main, in its main chat, as last_message_role, _preview, _from_owner and _sender are';
COMMENT ON COLUMN bot_status.background_turns IS 'How many of its turns run now outside its main chat';
COMMENT ON COLUMN bot_status.main_turn_status IS 'starting or running while its main chat is being answered, else NULL';
COMMENT ON COLUMN bot_status.main_queued_turns IS 'How many turns of its main chat wait to start';
