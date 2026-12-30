ALTER TABLE bot_routines ADD COLUMN notice_firing_id bigint;
COMMENT ON COLUMN bot_routines.notice_firing_id IS 'Firing that triggered the current gate error or auto-pause notice. Later slots cannot move a deferred notice.';

ALTER TABLE bot_routine_firings
    ADD COLUMN notice_recorded_at timestamptz,
    ADD COLUMN notice_state text,
    ADD COLUMN notice_kind text,
    ADD COLUMN notice_event_id bigint,
    ADD COLUMN notice_sent_at timestamptz;

COMMENT ON COLUMN bot_routine_firings.notice_recorded_at IS 'When the bot first had a durable disposition for this failure, including quiet hours or intentional suppression';
COMMENT ON COLUMN bot_routine_firings.notice_state IS 'sent, deferred during quiet hours, suppressed by policy or bot status, covered by an earlier notice, or recovered before delivery';
COMMENT ON COLUMN bot_routine_firings.notice_kind IS 'pause, gate_error, outage or expiry';
COMMENT ON COLUMN bot_routine_firings.notice_event_id IS 'Owner notification event for this failure, absent when none was sent';
COMMENT ON COLUMN bot_routine_firings.notice_sent_at IS 'When the notification event was recorded, independent of device delivery';

ALTER TABLE bot_turns ADD COLUMN failure_event_id bigint, ADD COLUMN start_event_id bigint;
COMMENT ON COLUMN bot_turns.start_event_id IS 'Notification of a delayed start, possibly shared across several jobs or before terminal failure';
COMMENT ON COLUMN bot_turns.failure_event_id IS 'Notification event for a terminal turn failure, excluding policy markers and retry bookkeeping';
