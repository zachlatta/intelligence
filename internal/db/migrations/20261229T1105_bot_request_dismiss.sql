-- The existing Never mind on a failed turn also covers every owner
-- message that was waiting on that turn.
CREATE FUNCTION bot_request_dismiss_turn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE bot_requests SET state = 'dropped', ended_at = NEW.dismissed_at, ended_by_kind = 'owner',
        ended_by_id = NEW.id::text, why = 'Never mind'
    WHERE state = 'open' AND asked_message_id IN (
        SELECT r.asked_message_id FROM bot_messages m JOIN bot_requests r ON r.asked_message_id=m.id
        WHERE m.turn_id=NEW.id AND m.role='user' AND m.origin_class='owner' AND r.state='open'
        -- The API translates a busy row into a conflict. Never commit
        -- the dismissal with just part of the turn withdrawn.
        FOR UPDATE OF r NOWAIT
    );
    RETURN NULL;
END
$$;
CREATE TRIGGER bot_request_dismiss_turn AFTER UPDATE OF dismissed_at ON bot_turns
FOR EACH ROW WHEN (OLD.dismissed_at IS NULL AND NEW.dismissed_at IS NOT NULL) EXECUTE FUNCTION bot_request_dismiss_turn();
