-- One synthetic device per account for its ephemeral devboxes: every box the account provisions
-- presents the same "burst workstation" to each provider, instead of a new machine per box that
-- shares the account's leased plan credentials. The reconciler makes the row (random values) the
-- first time the account provisions a box, and writes the IDs into each box's enrollment overlay
-- before its first boot:
--
--   claude_machine_id, claude_user_id   ~/.claude.json machineID and userID (64 hex)
--   codex_installation_id               ~/.codex/installation_id (UUID v4)
--   antigravity_installation_id         ~/.gemini/antigravity-cli/installation_id (UUID v4)
--
-- They identify a client installation to its provider; they are not credentials.
CREATE TABLE ephemeral_host_device_ids (
    account_id                  bigint PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    claude_machine_id           text NOT NULL CHECK (claude_machine_id ~ '^[0-9a-f]{64}$'),
    claude_user_id              text NOT NULL CHECK (claude_user_id ~ '^[0-9a-f]{64}$'),
    codex_installation_id       text NOT NULL
        CHECK (codex_installation_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    antigravity_installation_id text NOT NULL
        CHECK (antigravity_installation_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
    created_at                  timestamptz NOT NULL
);

ALTER TABLE ephemeral_host_device_ids ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON ephemeral_host_device_ids FOR SELECT
    USING (account_id = (SELECT current_account_id()));
