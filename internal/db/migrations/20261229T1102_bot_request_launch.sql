-- The launches of a run and those of a turn, for the requests they
-- worked for. Alone here so that building them waits for no other lock.
CREATE INDEX bot_request_launch ON agent_approval_token_uses (run_id)
    WHERE allowed AND action='launch';
CREATE INDEX bot_request_launcher ON agent_approval_token_uses (bot_turn_id)
    WHERE allowed AND action='launch';
