-- Bots (phase 2 of 4): the execution engine (internal/bot/engine.go, scheduler.go). A queued turn
-- starts on a host (bot_turn_start), runs as a Paseo agent in the bot's own directory, is
-- reconciled against agents and transcript_entries when that agent goes idle, and its workspace's
-- changed files sync back into bot_files (bot_workspace_collect). A routine with a gate command
-- runs it first (bot_gate_run) and wakes an agent only when the gate asks. A routine whose turns
-- fail too often pauses itself (auto_paused).

ALTER TABLE bot_turns
    ADD COLUMN runtime            text NOT NULL DEFAULT '',
    ADD COLUMN provider           text NOT NULL DEFAULT '',
    ADD COLUMN model              text NOT NULL DEFAULT '',
    ADD COLUMN thinking           text NOT NULL DEFAULT '',
    ADD COLUMN isolated_session   boolean NOT NULL DEFAULT false,
    ADD COLUMN start_command_id   uuid,
    ADD COLUMN workspace_id       text NOT NULL DEFAULT '',
    ADD COLUMN reused_agent       boolean NOT NULL DEFAULT false,
    ADD COLUMN transcript_seq     integer NOT NULL DEFAULT -1,
    ADD COLUMN base_files         jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(base_files) = 'object'),
    ADD COLUMN idle_since         timestamptz,
    ADD COLUMN collect_command_id uuid,
    ADD COLUMN collected_at       timestamptz,
    ADD COLUMN settled_at         timestamptz,
    ADD COLUMN gate_summary       text NOT NULL DEFAULT '' CHECK (octet_length(gate_summary) <= 8192),
    ADD COLUMN gate_data          jsonb;

-- A turn that fails before it reaches a host (the container runtime is not wired yet) has none.
ALTER TABLE bot_turns DROP CONSTRAINT bot_turns_check1;
ALTER TABLE bot_turns ADD CONSTRAINT bot_turns_host_check CHECK (status IN ('queued', 'canceled', 'failed') OR host <> '');

CREATE INDEX bot_turns_start_command ON bot_turns (start_command_id) WHERE start_command_id IS NOT NULL;
CREATE INDEX bot_turns_collect_command ON bot_turns (collect_command_id) WHERE collect_command_id IS NOT NULL;
CREATE INDEX bot_turns_unsettled ON bot_turns (finished_at) WHERE settled_at IS NULL AND status IN ('succeeded', 'failed');

COMMENT ON COLUMN bot_turns.runtime IS 'Runtime it was dispatched to: paseo (V1, an agent on an enrolled host) or container (V2); empty while queued';
COMMENT ON COLUMN bot_turns.provider IS 'Model provider it runs on, resolved from the bot''s foreground or background model when it starts';
COMMENT ON COLUMN bot_turns.model IS 'Model it runs on';
COMMENT ON COLUMN bot_turns.thinking IS 'Thinking level it runs on; empty for the model''s default';
COMMENT ON COLUMN bot_turns.isolated_session IS 'It runs in a fresh agent of its own instead of continuing the bot''s warm one (its routine''s isolated_session)';
COMMENT ON COLUMN bot_turns.start_command_id IS 'commands.id of the bot_turn_start that started it';
COMMENT ON COLUMN bot_turns.workspace_id IS 'Paseo workspace (the bot''s own directory on its host) its agent runs in';
COMMENT ON COLUMN bot_turns.reused_agent IS 'It continued the bot''s warm agent rather than starting a new one';
COMMENT ON COLUMN bot_turns.transcript_seq IS 'Newest transcript_entries.seq_end of its agent when it started (-1: a new agent), so its reply is read from what came after';
COMMENT ON COLUMN bot_turns.base_files IS 'JSON {path: sha256} of the bot files written into its workspace when it started; bot_workspace_collect returns what changed since';
COMMENT ON COLUMN bot_turns.idle_since IS 'When the engine first saw its agent idle after it worked; it is reconciled once the agent stays idle';
COMMENT ON COLUMN bot_turns.collect_command_id IS 'commands.id of the bot_workspace_collect that syncs its workspace''s changed files back into bot_files';
COMMENT ON COLUMN bot_turns.collected_at IS 'When its workspace''s changes were written to bot_files';
COMMENT ON COLUMN bot_turns.settled_at IS 'When the engine finished its follow-up (workspace sync queued, reply notice sent) after it ended';
COMMENT ON COLUMN bot_turns.gate_summary IS 'Summary its routine''s gate command gave when it woke the agent';
COMMENT ON COLUMN bot_turns.gate_data IS 'Data its routine''s gate command gave when it woke the agent (JSON); NULL for none';

ALTER TABLE bot_routines DROP CONSTRAINT bot_routines_status_check;
ALTER TABLE bot_routines ADD CONSTRAINT bot_routines_status_check
    CHECK (status IN ('pending_approval', 'active', 'paused', 'auto_paused', 'ended'));
COMMENT ON COLUMN bot_routines.status IS 'pending_approval (made by an agent, waiting on the owner), active, paused, auto_paused (it failed max_consecutive_failures times in a row; status_reason says so) or ended (a one-time routine that fired)';
COMMENT ON COLUMN bot_routines.gate_command IS 'Shell command (sh -c, in the bot''s directory on its host, 30s, 1 MiB of output) run before a scheduled slot wakes an agent, at no model cost. Its last stdout line {"wakeAgent": false, "summary": ..., "data": ...} skips the slot (gate_skipped); wakeAgent true, or a zero exit without that line, wakes it with the summary and data; a nonzero exit skips it. Empty for none';

ALTER TABLE bot_routine_firings DROP CONSTRAINT bot_routine_firings_status_check;
ALTER TABLE bot_routine_firings ADD CONSTRAINT bot_routine_firings_status_check
    CHECK (status IN ('fired', 'skipped', 'gating', 'gate_skipped', 'gate_failed'));
ALTER TABLE bot_routine_firings
    ADD COLUMN gate_command_id uuid,
    ADD COLUMN gate_summary    text NOT NULL DEFAULT '' CHECK (octet_length(gate_summary) <= 8192);

CREATE INDEX bot_routine_firings_gate_command ON bot_routine_firings (gate_command_id) WHERE gate_command_id IS NOT NULL;

COMMENT ON COLUMN bot_routine_firings.status IS 'fired (queued turn_id), skipped (reason says why: an earlier turn unfinished, bot paused), gating (its gate command is running), gate_skipped (the gate said not to wake the agent: no model cost) or gate_failed (the gate could not run)';
COMMENT ON COLUMN bot_routine_firings.gate_command_id IS 'commands.id of the bot_gate_run that ran its routine''s gate command; NULL without one';
COMMENT ON COLUMN bot_routine_firings.gate_summary IS 'Summary the gate command gave';
