-- What a plain reply to the owner asks for, as its words and the state of what they name say (README, Bots: Check before
-- asking, In a plain reply). Ids, times and rules alone: never a reply's words. A server from before this uses none of it.
CREATE TABLE bot_reply_asks (
    id          bigserial PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id      uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    turn_id     uuid NOT NULL REFERENCES bot_turns(id) ON DELETE CASCADE,
    message_id  bigint REFERENCES bot_messages(id) ON DELETE CASCADE,
    path        text NOT NULL CHECK (path IN ('reply', 'final', 'held')),
    rule        text NOT NULL CHECK (rule IN ('link', 'id', 'title', 'queue', 'wording')),
    verdict     text NOT NULL CHECK (verdict IN ('sent_back', 'missed', 'unread', 'looks_like_an_ask')),
    target_kind text NOT NULL DEFAULT '' CHECK (target_kind IN ('', 'proposal', 'permission', 'run', 'queue')),
    target_id   text NOT NULL DEFAULT '',
    at          timestamptz NOT NULL
);
CREATE INDEX bot_reply_asks_bot ON bot_reply_asks (bot_id, id DESC);
CREATE INDEX bot_reply_asks_turn ON bot_reply_asks (turn_id);
COMMENT ON TABLE bot_reply_asks IS 'Replies to the owner that ask something, one row for each thing that a rule found: which rule, what became of the reply, and ids. Never a reply''s words';
COMMENT ON COLUMN bot_reply_asks.path IS 'reply (intelligence bot reply), final (the last text of a turn) or held (one that was sent back, posted as no second try came)';
COMMENT ON COLUMN bot_reply_asks.rule IS 'How what it asks about was found: link, id (whole, or 8 characters that fit exactly one), title (the exact title of exactly one), queue (the merge queue''s page) or wording (it only sounds like an ask)';
COMMENT ON COLUMN bot_reply_asks.verdict IS 'sent_back (its target is settled; once a turn), missed (posted though it is), unread (posted: the target could not be read or told apart) or looks_like_an_ask (posted: no settled target in it)';
COMMENT ON COLUMN bot_reply_asks.message_id IS 'The reply as it was posted; NULL for one that was sent back';
ALTER TABLE bot_reply_asks ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_reply_asks FOR SELECT USING (account_id = (SELECT current_account_id()));

ALTER TABLE bot_turns ADD COLUMN held_command_id uuid;
COMMENT ON COLUMN bot_turns.held_command_id IS 'The message to the agent that sent its final text back (held_reply is that text); NULL when what was sent back came from intelligence bot reply';

-- A reply that was sent back for what it asks and is posted as the turn ends (bot_turn_post_held_reply, which runs before
-- this one, by name) went out with it.
CREATE FUNCTION bot_turn_record_held_ask() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO bot_reply_asks (account_id, bot_id, turn_id, message_id, path, rule, verdict, target_kind, target_id, at)
    SELECT a.account_id, a.bot_id, a.turn_id, (SELECT max(m.id) FROM bot_messages m WHERE m.turn_id = NEW.id AND m.role = 'bot' AND m.body = NEW.held_reply),
        'held', a.rule, 'missed', a.target_kind, a.target_id, coalesce(NEW.finished_at, now())
    FROM bot_reply_asks a WHERE a.turn_id = NEW.id AND a.verdict = 'sent_back';
    RETURN NULL;
END
$$;
CREATE TRIGGER bot_turn_record_held_ask AFTER UPDATE OF status ON bot_turns
    FOR EACH ROW WHEN (NEW.reply_held_at IS NOT NULL AND NOT NEW.replied AND NEW.status IN ('succeeded', 'failed', 'canceled')
        AND OLD.status NOT IN ('succeeded', 'failed', 'canceled'))
    EXECUTE FUNCTION bot_turn_record_held_ask();
