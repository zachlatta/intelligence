-- Bot routines start active immediately without manual owner approval (including routines created
-- through an agent approval token or by a bot during its own turn). Activate any existing
-- pending_approval routines (FireDue fills in next_at on the next tick) and drop pending_approval
-- from the status check constraint.

UPDATE bot_routines
SET status = 'active', status_reason = '', updated_at = now()
WHERE status = 'pending_approval';

ALTER TABLE bot_routines DROP CONSTRAINT bot_routines_status_check;
ALTER TABLE bot_routines ADD CONSTRAINT bot_routines_status_check
    CHECK (status IN ('active', 'paused', 'auto_paused', 'ended'));

COMMENT ON TABLE bot_routines IS 'A bot''s routines: instructions it runs on a cadence (cron in tz, every N seconds, or once at run_at), optionally gated by a command. Routines start active at once.';
COMMENT ON COLUMN bot_routines.status IS 'active, paused, auto_paused (it failed max_consecutive_failures times in a row; status_reason says so) or ended (a one-time routine that fired)';
