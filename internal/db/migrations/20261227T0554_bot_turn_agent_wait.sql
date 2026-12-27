-- A bot's turn waits for its lane's last agent to stop on another host, but not for ever.

ALTER TABLE bot_turns ADD COLUMN agent_wait_since timestamptz;
COMMENT ON COLUMN bot_turns.agent_wait_since IS
    'Since when the queued turn has waited for an agent of its lane, still at work on another host, to stop; NULL when it waits for none. After 10 minutes it starts on that host, if it may, or fails';
