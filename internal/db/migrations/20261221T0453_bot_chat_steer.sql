-- Bots: a follow-up message steered into the running chat turn (README, Bots: execution). A
-- message posted to a thread whose message turn is running, with its Paseo agent still working
-- and no reply yet, joins that turn: the engine sends it to the agent (send_message, steer)
-- instead of queuing a second turn. steer_command_id is that command; steered_at is when the
-- host delivered it. A steer that fails or expires moves the message to a queued turn (and clears
-- steer_command_id).
--
-- Routines are isolated from chat by default from now on (CreateRoutine); existing routines keep
-- what they were made with.

ALTER TABLE bot_messages
    ADD COLUMN steer_command_id uuid,
    ADD COLUMN steered_at       timestamptz;

CREATE INDEX bot_messages_steer_pending ON bot_messages (steer_command_id)
    WHERE steer_command_id IS NOT NULL AND steered_at IS NULL;

COMMENT ON COLUMN bot_messages.steer_command_id IS
    'The send_message host command that steered this message into its running turn''s agent; NULL when it queued a turn (or its steer failed and it was queued)';
COMMENT ON COLUMN bot_messages.steered_at IS
    'When the host delivered the steered message to the running turn''s agent; NULL while the steer is pending or never happened';

ALTER TABLE bot_routines ALTER COLUMN isolated_session SET DEFAULT true;
