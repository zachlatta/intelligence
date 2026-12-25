-- The host's word that an agent's transcript is here whole. A host sends an agent's text chunk by chunk
-- as it is written and again whole, so what is stored may be only a beginning, and nothing in it says so
-- (README, Bots: Reconciling). An older host never sets it. Zero-downtime: one nullable column.
ALTER TABLE transcripts ADD COLUMN whole_at timestamptz;
COMMENT ON COLUMN transcripts.whole_at IS
    'The agent''s status time (agents.updated_at, the host''s clock) at which its host had read the whole transcript, the agent no longer running, and sent all of it. The transcript is whole for the agent''s status now when it is not before agents.updated_at. NULL: its host has not said so';
