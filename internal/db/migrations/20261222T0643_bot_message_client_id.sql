-- Bots: a message a client may safely send again (README, Bots: Messages). A browser that sends a
-- message gives it an id of its own (client_message_id); when the answer is lost and it tries
-- again with the same id, the server answers with the message it already has, and queues nothing.

ALTER TABLE bot_messages
    ADD COLUMN client_message_id text CHECK (client_message_id ~ '^[A-Za-z0-9_-]{1,64}$');

CREATE UNIQUE INDEX bot_messages_client_id ON bot_messages (bot_id, client_message_id)
    WHERE client_message_id IS NOT NULL;

COMMENT ON COLUMN bot_messages.client_message_id IS
    'The id the sending client gave the message, unique per bot: sending it again returns this message instead of posting a second one; NULL when the client gave none';
