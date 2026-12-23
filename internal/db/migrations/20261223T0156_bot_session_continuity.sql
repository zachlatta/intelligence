-- Bot session continuity: record why a turn did not continue its warm session,
-- whether its new-session prompt carried a transcript handoff, the shared-rules
-- fingerprint its session started with, and the bot files it ended with (for
-- detecting instruction/file changes on the next turn).

ALTER TABLE bot_turns
    ADD COLUMN session_break_reason text NOT NULL DEFAULT '',
    ADD COLUMN handoff_included boolean NOT NULL DEFAULT false,
    ADD COLUMN prompt_rules_hash text NOT NULL DEFAULT '',
    ADD COLUMN end_files jsonb;

COMMENT ON COLUMN bot_turns.session_break_reason IS
    'Why this turn started a new session instead of continuing its lane''s warm agent (e.g. no_prior_session, isolated_session, model_changed, host_moved, rules_changed, prev_turn_failed, agent_missing, agent_errored, env_changed, refresh_failed, send_refused); empty when reused_agent is true or on older rows';

COMMENT ON COLUMN bot_turns.handoff_included IS
    'True when this turn started a new session with a transcript handoff from the lane''s previous session';

COMMENT ON COLUMN bot_turns.prompt_rules_hash IS
    'Short SHA-256 fingerprint of the static shared rules and bot identity/mode flags in the session''s first prompt; a mismatch after a deploy starts a new session with a handoff';

COMMENT ON COLUMN bot_turns.end_files IS
    'JSON {path: sha256} of the bot files as this turn left them after workspace sync (NULL before sync or on older rows), used to tell a continued session which bot files changed since its last turn';
