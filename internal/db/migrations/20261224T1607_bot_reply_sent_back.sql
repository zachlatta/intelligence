-- A reply to the owner whose part in view is too long is sent back to the bot once (README, Bots: Length of a
-- reply). It is kept here, and posted if the turn ends before the bot's second try, whatever ends it and
-- whichever version of the server does.
ALTER TABLE bot_turns
    ADD COLUMN held_reply    text NOT NULL DEFAULT '',
    ADD COLUMN reply_held_at timestamptz;
COMMENT ON COLUMN bot_turns.held_reply IS 'The bot''s first reply to the owner, sent back to it as too long, as it was written. It is posted if the turn ends, or two minutes pass, with no second try; else the second try was';
COMMENT ON COLUMN bot_turns.reply_held_at IS 'When held_reply was sent back; NULL: none was';

CREATE FUNCTION bot_turn_post_held_reply() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    v_at timestamptz := coalesce(NEW.finished_at, now());
BEGIN
    INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id, created_at)
    VALUES (NEW.account_id, NEW.bot_id, NEW.thread_id, 'bot', CASE WHEN NEW.kind IN ('message', 'goal') THEN 'bot' ELSE 'routine' END,
        'turn:' || NEW.id, NEW.held_reply, NEW.id, v_at);
    UPDATE bot_threads SET last_message_at = v_at WHERE id = NEW.thread_id;
    UPDATE bot_turns SET replied = true, outcome = CASE WHEN status = 'succeeded' THEN 'replied' ELSE outcome END WHERE id = NEW.id;
    RETURN NULL;
END
$$;
CREATE TRIGGER bot_turn_post_held_reply AFTER UPDATE OF status ON bot_turns
    FOR EACH ROW WHEN (NEW.reply_held_at IS NOT NULL AND NOT NEW.replied AND NEW.status IN ('succeeded', 'failed', 'canceled')
        AND OLD.status NOT IN ('succeeded', 'failed', 'canceled'))
    EXECUTE FUNCTION bot_turn_post_held_reply();
