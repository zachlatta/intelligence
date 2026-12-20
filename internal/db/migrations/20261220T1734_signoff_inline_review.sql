-- Inline sign-off in an MCP Apps chat (README, Inline review cards in MCP Apps hosts). The owner
-- approves a run's sign-off, or replies to it without approving, in Intelligence's own framed
-- panel by confirming the account password there; the presigned link the chat holds only shows
-- the ask. signoff_inline_attempts records every inline confirmation, decided or refused (and
-- why), for the exact ask it was shown (ask_event_id), which also bounds wrong passwords together
-- with agent_token_inline_attempts. Passwords are never stored, only that one was wrong.

CREATE TABLE signoff_inline_attempts (
    id           bigserial PRIMARY KEY,
    run_id       uuid NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    account_id   bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    ask_event_id bigint,
    action       text NOT NULL CHECK (action IN ('approve', 'reply')),
    outcome      text NOT NULL CHECK (outcome IN ('approved', 'replied', 'bad_password', 'locked', 'refused')),
    detail       text NOT NULL DEFAULT '',
    at           timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX signoff_inline_attempts_account ON signoff_inline_attempts (account_id, at DESC);
CREATE INDEX signoff_inline_attempts_run ON signoff_inline_attempts (run_id, at DESC);

COMMENT ON TABLE signoff_inline_attempts IS 'Every sign-off decision tried in the inline panel of an MCP Apps chat, for the ask it showed (ask_event_id, a workflow_run_events id): approved (Approve sign-off), replied (a reply that does not approve), or refused for a wrong password (bad_password), too many wrong passwords (locked) or another reason (refused, with detail: the ask changed, the run waits on secrets). No password or reply text is kept.';

ALTER TABLE signoff_inline_attempts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON signoff_inline_attempts FOR SELECT
    USING (account_id = (SELECT current_account_id()));
