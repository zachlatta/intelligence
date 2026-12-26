-- Which silent open topics of its own a bot was shown, and in which turn (internal/bot/comms_idle.go): once a day,
-- in a turn it had anyway.
ALTER TABLE bot_turns ADD COLUMN idle_topic_ids uuid[] NOT NULL DEFAULT '{}';
CREATE INDEX bot_turns_idle_topics ON bot_turns (bot_id, started_at DESC) WHERE idle_topic_ids <> '{}';
COMMENT ON COLUMN bot_turns.idle_topic_ids IS 'comms_topics.id of the bot''s own open topics, silent for a day, that this turn''s prompt listed for it to resolve, oldest first; empty for nearly every turn, as a bot is shown them once a day';
