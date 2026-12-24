-- A one-time routine may say when it is too late to run it (too_late_after). Past that time the
-- scheduler starts nothing for it: the routine ends, its firing is expired, and its bot is woken once
-- to decide whether anything still needs doing. The server before this neither reads nor writes any
-- of it: the columns are nullable, and both checks only take more than they did.

ALTER TABLE bot_routines ADD COLUMN too_late_after timestamptz;
COMMENT ON COLUMN bot_routines.too_late_after IS 'When a one-time routine is too late to run: at or past it the scheduler starts no run or gate of it, the routine ends and its bot is told (Run now still works); NULL for no deadline. Always after run_at';

ALTER TABLE bot_routine_firings DROP CONSTRAINT bot_routine_firings_status_check;
ALTER TABLE bot_routine_firings ADD CONSTRAINT bot_routine_firings_status_check
    CHECK (status IN ('fired', 'skipped', 'gating', 'gate_skipped', 'gate_failed', 'expired'));

-- An expired firing keeps the turn it had queued, which never started.
ALTER TABLE bot_routine_firings DROP CONSTRAINT bot_routine_firings_check1;
ALTER TABLE bot_routine_firings ADD CONSTRAINT bot_routine_firings_check1
    CHECK (status IN ('fired', 'expired') OR turn_id IS NULL);

ALTER TABLE bot_routine_firings
    ADD COLUMN expiry_message_id bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    ADD COLUMN expiry_alerted_at timestamptz;
CREATE INDEX bot_routine_firings_expiry_message ON bot_routine_firings (expiry_message_id) WHERE expiry_message_id IS NOT NULL;

COMMENT ON COLUMN bot_routine_firings.status IS 'fired (queued turn_id), skipped (reason says why: an earlier turn unfinished, bot paused), gating (its gate command is running), gate_skipped (the gate said not to wake the agent: no model cost), gate_failed (the gate could not run) or expired (a one-time routine passed its too_late_after before it could run; turn_id is the turn that was canceled, if one waited)';
COMMENT ON COLUMN bot_routine_firings.expiry_message_id IS 'bot_messages.id of the message that told the bot this one expired; NULL unless expired, and for a bot that was paused';
COMMENT ON COLUMN bot_routine_firings.expiry_alerted_at IS 'When the owner was told of this expired one, as the turn that was to tell the bot could not start; NULL if they were not';

-- The start or gate of such a routine goes to no host from its too_late_after on. One a host has by then
-- keeps its expires_at.
ALTER TABLE commands ADD COLUMN deliver_by timestamptz;
COMMENT ON COLUMN commands.deliver_by IS 'From when on it is sent to no host that has not said it runs it; still queued then, it is expired. NULL for no such time: until expires_at';
