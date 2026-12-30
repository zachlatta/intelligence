-- A bot that runs in containers goes on with its lane's session from one turn's container to the next (docs/bots.md, V2
-- container turns): the host keeps the provider's session files of a turn that succeeded, and the server knows which
-- turn's, where, how full its context is, and what became of them (internal/bot, container_sessions.go).

ALTER TABLE hosts
    ADD COLUMN bot_sessions boolean NOT NULL DEFAULT false;

COMMENT ON COLUMN hosts.bot_sessions IS
    'Its host client, as it last reported, keeps the provider session of a container bot''s turn for the next turn of its lane; false for an older one, where each container turn starts a new session';

ALTER TABLE bot_turns
    ADD COLUMN session_id text NOT NULL DEFAULT '',
    ADD COLUMN session_kept_at timestamptz,
    ADD COLUMN session_not_kept text NOT NULL DEFAULT '',
    ADD COLUMN session_dropped_at timestamptz;

CREATE INDEX bot_turns_kept_session ON bot_turns (session_kept_at)
    WHERE session_kept_at IS NOT NULL AND session_dropped_at IS NULL;

COMMENT ON COLUMN bot_turns.session_id IS
    'For a turn in a container: the provider''s id of the session its agent ended with, which stays the same as later turns go on with it; empty for one that failed, that is isolated or that its host did not say it of, and for turns on a host''s own Paseo';
COMMENT ON COLUMN bot_turns.session_kept_at IS
    'When its host had kept that session, as the turn''s container went, for the next turn of its lane; NULL when it is not kept';
COMMENT ON COLUMN bot_turns.session_not_kept IS
    'Why the session of a container turn that succeeded is not kept: not_reported (its host did not say which it is), context_unknown (nor how many tokens its context has), host_too_old, bot_archived, provider_unknown, collect_failed, or the host''s: too_large, file_missing, not_kept; empty otherwise';
COMMENT ON COLUMN bot_turns.session_dropped_at IS
    'When a kept session was given to a later turn, or its host was told to delete it, or it was a day old, after which its host deletes it by itself; NULL while it is kept';
COMMENT ON COLUMN bot_turns.reused_agent IS
    'It continued the bot''s warm agent, or in a container its lane''s session, rather than starting a new one';
COMMENT ON COLUMN bot_turns.context_tokens IS
    'Tokens in its agent''s context at the turn''s end (while it runs: now), from agents.context_tokens or, for a turn in a container, as its host said at its end; NULL when its host or provider does not say, and on older rows';

COMMENT ON COLUMN bot_turns.session_break_reason IS
    'Why this turn started a new session instead of continuing its lane''s last (the server''s: no_prior_session, prev_turn_failed, isolated_session, provider_error_retry, rules_untracked, rules_changed, host_moved, model_changed, agent_closed, agent_stopped, high_context_idle (its context was large and it had been idle for 30 minutes), high_context_sustained (its context had been large for 3 hours), new_session; for a turn in a container also: runtime_changed (its lane''s last session was on a host''s own Paseo; a turn there says prev_turn_failed after one in a container), main_chat_changed (its last session was from before the main chat became the owner''s alone, or stopped being so), start_failed (this turn''s first start failed), routine_idle (a routine''s was idle for an hour), context_unknown, session_not_kept (see session_not_kept of the lane''s last turn), session_expired (kept for a day), and on older rows container_runtime; the host''s: agent_missing, agent_errored, agent_closed, cwd_changed, provider_changed, model_changed, env_untracked, env_changed, refresh_failed, note_turn_failed, send_refused, and in a container session_missing, session_not_put, session_import_failed, session_wrong, session_settings_failed, session_failed (its provider would not go on with it, so a new agent did the turn)); empty when reused_agent is true or on older rows';
