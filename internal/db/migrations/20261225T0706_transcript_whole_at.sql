-- The host's word that an agent's transcript is here whole. A host sends an agent's text chunk by chunk
-- as it is written and again whole, so what is stored may be only a beginning, and nothing in it says so
-- (README, Bots: Reconciling). An older host never sets it. Zero-downtime: one nullable column.
ALTER TABLE transcripts ADD COLUMN whole_at timestamptz;
COMMENT ON COLUMN transcripts.whole_at IS
    'The agent''s status time (agents.updated_at, the host''s clock) at which its host had read the whole transcript, the agent no longer running, and sent all of it. The transcript is whole for the agent''s status now when it is not before agents.updated_at. NULL: its host has not said so';

-- An answer that was posted cut off and put right since is marked in a column that is there already.
COMMENT ON COLUMN bot_messages.client_message_id IS
    'The id the sending client gave the message, unique per bot: sending it again returns this message instead of posting a second one; NULL when the client gave none. On a bot''s own message, whole- and its id: it was posted cut off, and its body was put right since';
