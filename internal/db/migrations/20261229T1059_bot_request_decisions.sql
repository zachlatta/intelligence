-- Attach the explanation to the next answer without changing the bot's
-- actual words (used for deduplication, cards and mending cut answers).
-- A carrier may never speak in the owner's chat. Keep the explanation
-- available until the owner reads the answer or acknowledges it directly.
CREATE VIEW bot_unseen_request_drops WITH (security_invoker = true) AS
SELECT r.account_id, r.asked_message_id, r.bot_id, r.carrier_bot_id, c.name AS carrier,
       r.asked_at, now() - r.asked_at AS age, m.thread_id, left(m.body,160) AS preview, r.why
FROM bot_requests r JOIN bot_messages m ON m.id=r.asked_message_id
JOIN bots c ON c.id=r.carrier_bot_id
LEFT JOIN bot_reads rd ON rd.account_id=r.account_id AND rd.bot_id=r.bot_id
WHERE r.show_drop AND r.drop_seen_at IS NULL
  AND (r.shown_message_id IS NULL OR r.shown_message_id>coalesce(rd.last_read_message_id,0));

CREATE FUNCTION bot_request_show_drop() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.author IN ('owner-post','goal-command') OR EXISTS (
        SELECT 1 FROM bot_turns t JOIN bot_messages original ON original.id = t.asked_message_id
        WHERE t.id = NEW.turn_id AND original.thread_id = NEW.thread_id AND original.bot_id = NEW.bot_id
    ) OR EXISTS (
        SELECT 1 FROM bot_messages q WHERE q.turn_id = NEW.turn_id AND q.role = 'user'
          AND q.origin_class = 'owner' AND q.thread_id = NEW.thread_id
    ) THEN
        UPDATE bot_requests SET shown_message_id = NEW.id
        WHERE asked_message_id IN (SELECT asked_message_id FROM bot_requests
            WHERE bot_id = NEW.bot_id AND show_drop AND shown_message_id IS NULL FOR UPDATE SKIP LOCKED);
    END IF;
    RETURN NULL;
END
$$;
CREATE TRIGGER bot_request_show_drop AFTER INSERT ON bot_messages
FOR EACH ROW WHEN (NEW.role = 'bot' AND NOT NEW.ack) EXECUTE FUNCTION bot_request_show_drop();
