-- A bot turn that cannot start is retried for a while instead of lost (README, Bots: a turn that
-- cannot start). A turn waiting for its next try is queued with start_retry_at set; one given up
-- on is failed with start_failed set, and the owner may retry it.

ALTER TABLE bot_turns
    ADD COLUMN start_failures    integer NOT NULL DEFAULT 0 CHECK (start_failures >= 0),
    ADD COLUMN start_retry_at    timestamptz,
    ADD COLUMN start_retry_until timestamptz,
    ADD COLUMN start_failed      boolean NOT NULL DEFAULT false,
    ADD COLUMN start_uncertain   boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN bot_turns.start_failures IS
    'How many times the turn''s start has failed before its agent got it. A queued turn with any is waiting for another try, and error says why the last one failed';
COMMENT ON COLUMN bot_turns.start_retry_at IS
    'When a queued turn whose start failed is tried again; null: as soon as its bot is free';
COMMENT ON COLUMN bot_turns.start_retry_until IS
    'Until when the turn''s start is retried; a start that fails after it fails the turn';
COMMENT ON COLUMN bot_turns.start_failed IS
    'The turn failed because no agent of it could be started: its message or job was not done. POST /api/bots/{id}/turns/{tid}/retry tries again';
COMMENT ON COLUMN bot_turns.start_uncertain IS
    'With start_failed: the host never said whether an agent started, so the turn was not retried by itself, lest its work be done twice';

CREATE INDEX bot_turns_start_failures ON bot_turns (thread_id, created_at DESC) WHERE start_failures > 0;

-- Turns that failed to start before this: the owner sees them and may retry them.
UPDATE bot_turns SET start_failures = 1, start_failed = true,
       start_uncertain = error ~* '(expired with no result|timed out|deadline exceeded|connection closed|no agent)'
 WHERE status = 'failed' AND agent_id = '' AND NOT replied AND error LIKE 'could not start: %';

-- A recurring routine that paused itself only because its last turns could not start was never at
-- fault: it is active again. The next pass counts its next slot from then (next_at is null), so
-- no missed slot runs.
UPDATE bot_routines r SET status = 'active', status_reason = '', consecutive_failures = 0, next_at = NULL, updated_at = now()
 WHERE r.status = 'auto_paused' AND r.run_at IS NULL AND r.consecutive_failures > 0
   AND r.consecutive_failures = (SELECT count(*) FROM (
         SELECT t.start_failed FROM bot_turns t WHERE t.routine_id = r.id AND t.status = 'failed'
          ORDER BY t.finished_at DESC LIMIT r.consecutive_failures) last WHERE last.start_failed);

-- A one-time routine whose turn never started did not run. It is not run now, so late: it says so.
UPDATE bot_routines r SET status = 'paused', updated_at = now(),
       status_reason = 'its run could not start, so its job was not done: retry it in the chat, or use Run now'
 WHERE r.status = 'ended' AND r.run_at IS NOT NULL
   AND (SELECT t.start_failed FROM bot_turns t WHERE t.routine_id = r.id ORDER BY t.created_at DESC LIMIT 1);
