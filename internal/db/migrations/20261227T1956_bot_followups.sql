-- Kept promises (README, Bots: Kept promises): `intelligence bot reply --later <time>` has the server hold a bot to
-- its word that it will come back to the owner. It only adds a table that nothing before it reads or writes: a server
-- from before this runs on beside it, and leaves the promises that are open where they are.
CREATE TABLE bot_followups (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id         bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    bot_id             uuid NOT NULL REFERENCES bots(id) ON DELETE CASCADE,
    asked_message_id   bigint NOT NULL REFERENCES bot_messages(id) ON DELETE CASCADE,
    promise_message_id bigint NOT NULL REFERENCES bot_messages(id) ON DELETE CASCADE,
    turn_id            uuid REFERENCES bot_turns(id) ON DELETE SET NULL,
    due_at             timestamptz NOT NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    woken_at           timestamptz,
    alerted_at         timestamptz,
    closed_at          timestamptz,
    closed_by          text NOT NULL DEFAULT '' CHECK (closed_by IN ('', 'answer', 'run', 'goal', 'replaced', 'alerted', 'dropped')),
    CHECK ((closed_at IS NULL) = (closed_by = '')),
    CHECK (alerted_at IS NULL OR woken_at IS NOT NULL)
);
CREATE UNIQUE INDEX bot_followups_one_open ON bot_followups (asked_message_id) WHERE closed_at IS NULL;
CREATE INDEX bot_followups_due ON bot_followups (due_at) WHERE closed_at IS NULL;
CREATE INDEX bot_followups_bot ON bot_followups (bot_id, created_at DESC);
COMMENT ON TABLE bot_followups IS 'A bot''s promises to come back to the owner (intelligence bot reply --later): kept by the server, one open for each message of theirs';
COMMENT ON COLUMN bot_followups.asked_message_id IS 'The owner''s message it is about (bot_messages.id)';
COMMENT ON COLUMN bot_followups.promise_message_id IS 'The reply that made the promise: only what is sent after it keeps it';
COMMENT ON COLUMN bot_followups.woken_at IS 'When its bot was woken, once, as it was due and nothing had been sent';
COMMENT ON COLUMN bot_followups.alerted_at IS 'When the owner was told, once, that nothing came 10 minutes after that either';
COMMENT ON COLUMN bot_followups.closed_by IS 'What closed it: an answer to the owner about that message (answer), or what they were told of a run or a goal for it (run, goal), a newer promise about it (replaced), or the notice to the owner (alerted); dropped: its bot was archived, or its notify policy lets no ordinary notice through; empty while it is open';
ALTER TABLE bot_followups ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON bot_followups FOR SELECT USING (account_id = (SELECT current_account_id()));
