-- A bot that pauses a goal another bot gave it, and names the run, routine or time it waits for, does not wake that
-- bot (the giver, bot_goals.created_by_bot_id). The notice waits here for the giver's next turn.
ALTER TABLE bot_goals
    ADD COLUMN giver_notice_event bigint,
    ADD COLUMN giver_notice_since timestamptz,
    ADD COLUMN giver_notice_told uuid;

COMMENT ON COLUMN bot_goals.giver_notice_event IS 'The pause (bot_goal_events.id, whose decision says what the goal waits for) that last woke nobody; NULL when none did';
COMMENT ON COLUMN bot_goals.giver_notice_since IS 'When it paused with the first notice that the giver had not been told. After a day it wakes the giver. NULL when there is none, or when the giver was woken with that or with newer word';
COMMENT ON COLUMN bot_goals.giver_notice_told IS 'The giver''s turn (bot_turns.id) that was told of that pause as it started; it is told again if that turn failed or was canceled. NULL while the notice waits';
COMMENT ON COLUMN bot_goal_events.decision IS 'Checkpoint decision: continue, needs_input, audit or complete. Of a pause, what the goal waits for when its bot named it: waits_for run <id>, waits_for routine <id> or waits_for <time>. Else empty';
