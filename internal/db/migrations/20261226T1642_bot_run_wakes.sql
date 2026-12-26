-- What a bot was woken for by the workflow runs it owns (internal/bot/run_wakes.go): each ask or sign-off
-- that waited on it, each stall and each end, once.
CREATE TABLE bot_run_wakes (
    run_id     uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    kind       text NOT NULL CHECK (kind IN ('ask', 'stalled', 'ended')),
    event_id   bigint NOT NULL,
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id     uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    run_status text NOT NULL,
    message_id bigint REFERENCES bot_messages(id) ON DELETE SET NULL,
    told_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (run_id, kind, event_id)
);
CREATE INDEX bot_run_wakes_account ON bot_run_wakes (account_id);
CREATE INDEX bot_run_wakes_bot ON bot_run_wakes (bot_id, told_at DESC);
CREATE INDEX bot_run_wakes_message ON bot_run_wakes (message_id) WHERE message_id IS NOT NULL;

COMMENT ON TABLE bot_run_wakes IS 'What the workflow runs a bot owns woke it for, once each: an ask or sign-off that waited on it, a stall, an end. Changes that came together share one message. The end of a run it started for something its owner asked is in bot_run_outcomes instead';
COMMENT ON COLUMN bot_run_wakes.event_id IS 'What it was of that kind: the ask or stalled event (workflow_run_events.id), or for an end the run''s finished_at in microseconds since 1970';
COMMENT ON COLUMN bot_run_wakes.run_status IS 'The run''s status as the bot was told';
COMMENT ON COLUMN bot_run_wakes.message_id IS 'The message that told the bot; NULL for a run that had ended before this table was made, of which it is not told';

ALTER TABLE bot_run_wakes ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_run_wakes FOR SELECT
    USING (account_id = (SELECT current_account_id()));

-- Ends from before this are no news: only the last hours' would count (runTold).
INSERT INTO bot_run_wakes (run_id, kind, event_id, account_id, bot_id, run_status)
SELECT id, 'ended', (extract(epoch FROM finished_at) * 1000000)::bigint, account_id, owner_bot_id, status
FROM workflow_runs
WHERE owner_bot_id IS NOT NULL AND status IN ('succeeded', 'failed', 'canceled') AND finished_at > now() - interval '1 day';
