-- How long a bot's turn may run. A chat, routine or topic turn is told at 10 minutes to wrap up and is
-- stopped at 20 (internal/bot/time_limit.go), since the lane's next messages wait behind it. A bot, or one
-- turn, that has a longer job to do gets a limit of its own here.
ALTER TABLE bots
    ADD COLUMN turn_limit_minutes integer CHECK (turn_limit_minutes BETWEEN 15 AND 240);
ALTER TABLE bot_turns
    ADD COLUMN turn_limit_minutes integer CHECK (turn_limit_minutes BETWEEN 15 AND 240),
    ADD COLUMN wrap_up_command_id uuid,
    ADD COLUMN wrap_up_tried_at timestamptz,
    ADD COLUMN wrap_up_at timestamptz,
    ADD COLUMN timed_out boolean NOT NULL DEFAULT false;
CREATE INDEX bot_turns_wrap_up_command ON bot_turns (wrap_up_command_id) WHERE wrap_up_command_id IS NOT NULL;

COMMENT ON COLUMN bots.turn_limit_minutes IS 'How many minutes one of its chat, routine or topic turns may run (15 to 240) before it is stopped; NULL for the default (20). A goal''s round and a reflection have 2 hours, whatever this says';
COMMENT ON COLUMN bot_turns.turn_limit_minutes IS 'The owner''s own limit for this turn, in minutes, before its bot''s (bots.turn_limit_minutes); NULL for none';
COMMENT ON COLUMN bot_turns.wrap_up_command_id IS 'commands.id of the send_message, on its way, that tells its agent to wrap up; NULL once it was delivered or was not';
COMMENT ON COLUMN bot_turns.wrap_up_tried_at IS 'When that send_message was last queued: one that does not arrive is tried again';
COMMENT ON COLUMN bot_turns.wrap_up_at IS 'When its agent was told that the turn runs long and to wrap up; NULL when it was not';
COMMENT ON COLUMN bot_turns.timed_out IS 'It ran past its time limit and was stopped, which the owner is told';
