-- A bot turn that cannot start is retried for a while instead of lost (README, Bots: a turn that
-- cannot start). A turn waiting for its next try is queued with start_retry_at set; one given up
-- on is failed with start_failed set, and the owner may retry it.

ALTER TABLE bot_turns
    ADD COLUMN start_failures    integer NOT NULL DEFAULT 0 CHECK (start_failures >= 0),
    ADD COLUMN start_retry_at    timestamptz,
    ADD COLUMN start_retry_until timestamptz,
    ADD COLUMN start_failed      boolean NOT NULL DEFAULT false,
    ADD COLUMN start_uncertain   boolean NOT NULL DEFAULT false,
    ADD COLUMN start_delayed_since timestamptz;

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

COMMENT ON COLUMN bot_turns.start_delayed_since IS
    'Since when the turn has been unable to start (its start failed, or no host was connected); null once it has an agent';

CREATE INDEX bot_turns_start_failures ON bot_turns (thread_id, created_at DESC) WHERE start_failures > 0;
CREATE INDEX bot_turns_start_delayed ON bot_turns (start_delayed_since) WHERE start_delayed_since IS NOT NULL;

ALTER TABLE bot_routines
    ADD COLUMN gate_failing_since timestamptz,
    ADD COLUMN gate_alerted_at    timestamptz;

COMMENT ON COLUMN bot_routines.gate_failing_since IS
    'Since when no host could run the routine''s gate command; null once one did';
COMMENT ON COLUMN bot_routines.gate_alerted_at IS
    'When the owner was told of gate_failing_since: once until the gate runs again';

-- A retry replaces the turn's start command. If a replaced one turns out to have started an agent
-- after all, that agent is stopped, so only one does the turn's work.
CREATE TABLE bot_turn_replaced_starts (
    command_id  uuid PRIMARY KEY,
    account_id  bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    turn_id     uuid NOT NULL REFERENCES bot_turns(id) ON DELETE CASCADE,
    replaced_at timestamptz NOT NULL,
    settled_at  timestamptz
);
CREATE INDEX bot_turn_replaced_starts_turn ON bot_turn_replaced_starts (turn_id);
CREATE INDEX bot_turn_replaced_starts_open ON bot_turn_replaced_starts (command_id) WHERE settled_at IS NULL;
COMMENT ON TABLE bot_turn_replaced_starts IS
    'Start commands of bot turns that a retry replaced (bot_turns.start_command_id is the newest)';
COMMENT ON COLUMN bot_turn_replaced_starts.settled_at IS
    'When the command was found to have worked after all, and the agent it started was stopped';
ALTER TABLE bot_turn_replaced_starts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_turn_replaced_starts FOR SELECT
    USING (account_id = nullif(current_setting('app.account_id', true), '')::bigint);

-- The delayed-start alert is sent once per outage: a bot's row holds back its next one.
CREATE TABLE bot_start_outages (
    bot_id     uuid PRIMARY KEY REFERENCES bots(id) ON DELETE CASCADE,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    told_at    timestamptz,
    passed_at  timestamptz,
    seen_at    timestamptz NOT NULL
);
CREATE INDEX bot_start_outages_account ON bot_start_outages (account_id);
COMMENT ON TABLE bot_start_outages IS
    'Bots that have been unable to start for 10 minutes, so that the owner is alerted once per outage';
COMMENT ON COLUMN bot_start_outages.told_at IS
    'When an alert named the bot; null: another bot''s alert covers it, or it has started since';
COMMENT ON COLUMN bot_start_outages.passed_at IS
    'When a turn of the account first started, or a gate that had been failing ran, after that: the account''s outage is over. Null: it goes on';
COMMENT ON COLUMN bot_start_outages.seen_at IS
    'When the bot was last found unable to start (kept to the hour); a row two days stale is removed';
ALTER TABLE bot_start_outages ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_start_outages FOR SELECT
    USING (account_id = nullif(current_setting('app.account_id', true), '')::bigint);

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
