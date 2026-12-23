-- A bot's notice is read once its own message is read, not once any of the bot's chats is: the phone
-- keeps the sound at the end of quiet hours for a notice in a chat that nobody opened.
--   - notification_events.turn_id and message_id say which message that is.
--   - notification_event_reads is the one rule for it, which the notification stream reads both to
--     tell phones what was read elsewhere and to show unread notices again after an update.

ALTER TABLE notification_events
    ADD COLUMN turn_id uuid,
    ADD COLUMN message_id bigint NOT NULL DEFAULT 0;

COMMENT ON COLUMN notification_events.turn_id IS 'The bot turn (bot_turns.id) that sent this notice while it ran, null for any other notice: the message to read is the one the turn posts after it';
COMMENT ON COLUMN notification_events.message_id IS 'The bot message (bot_messages.id) the notice is about, 0 when it has none yet';

-- Notices from before this link to their chat by URL: to the message itself for a reply, else to
-- a message of the turn that sent it, or the one that started that turn.
UPDATE notification_events e
SET message_id = CASE WHEN m.role = 'bot' AND (e.kind = 'bot_reply' OR m.created_at >= e.created_at) THEN m.id ELSE 0 END,
    turn_id = coalesce(m.turn_id, (SELECT t.id FROM bot_turns t WHERE t.trigger_message_id = m.id ORDER BY t.created_at DESC LIMIT 1))
FROM bot_messages m
WHERE e.conversation_id = 'bot-' || m.bot_id::text
  AND m.account_id = e.account_id
  AND m.id = substring(e.url FROM '[?&]message=([0-9]{1,18})(?:&|$)')::bigint;

-- The view looks up each notice's turn's messages, on every connect of a phone and every notice.
CREATE INDEX bot_messages_bot_turn ON bot_messages (turn_id) WHERE role = 'bot' AND turn_id IS NOT NULL;

CREATE VIEW notification_event_reads WITH (security_invoker = true) AS
SELECT e.id AS event_id,
       e.account_id,
       e.conversation_id,
       e.created_at
FROM bot_reads rd
JOIN notification_events e ON e.account_id = rd.account_id AND e.conversation_id = 'bot-' || rd.bot_id::text
WHERE EXISTS (SELECT 1 FROM bot_messages m
              WHERE m.id = e.message_id AND m.bot_id = rd.bot_id AND m.role = 'bot' AND m.id <= rd.last_read_message_id)
   OR EXISTS (SELECT 1 FROM bot_messages m
              WHERE m.turn_id = e.turn_id AND m.bot_id = rd.bot_id AND m.role = 'bot' AND m.created_at >= e.created_at
                AND m.id <= rd.last_read_message_id)
   OR (rd.updated_at >= e.created_at
       AND NOT EXISTS (SELECT 1 FROM bot_unread_messages x WHERE x.bot_id = rd.bot_id)
       -- its message may still be on the way
       AND NOT EXISTS (SELECT 1 FROM bot_turns t
                       WHERE t.bot_id = rd.bot_id AND t.status IN ('starting', 'running')
                         AND (t.id = e.turn_id OR (e.turn_id IS NULL AND t.created_at <= e.created_at))));

COMMENT ON VIEW notification_event_reads IS 'The bot notices (notification_events) that the account has read on any device: the notice''s own message is read (bot_reads), or the bot was read after the notice, has nothing unread and is not still writing. Workflow notices have no read state';
COMMENT ON COLUMN notification_event_reads.event_id IS 'notification_events.id';
COMMENT ON COLUMN notification_event_reads.created_at IS 'When the notice was sent';
