ALTER TABLE bot_turns
    ADD COLUMN handoff_at timestamptz,
    ADD COLUMN handoff_seq integer,
    ADD COLUMN stall_command_id uuid;

COMMENT ON COLUMN bot_turns.handoff_at IS 'When the engine first checkpointed a long ordinary chat or routine, while keeping its messages, actions and lane on this turn';
COMMENT ON COLUMN bot_turns.handoff_seq IS 'Last transcript sequence at handoff, or zero if no entry was available. Later work still belongs to this turn';
COMMENT ON COLUMN bot_turns.stall_command_id IS 'The single conditional stop request for a silent turn. Only a confirmed stop with a complete, unchanged transcript permits recovery';
