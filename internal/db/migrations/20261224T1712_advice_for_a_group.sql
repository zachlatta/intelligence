-- The primary bot is asked once about a group of bot changes (bot_update_proposal_groups), and what it
-- says of one goes for the others: each has an entry of its own, which names the one it was given on.
-- Advice given on one bot's change by itself names none, and so is never replaced by the group's.
--
-- A server from before this keeps working on this schema: it leaves given_on NULL, as for any advice
-- it records, and reads every entry as before.

ALTER TABLE workflow_prefill_entries
    ADD COLUMN given_on uuid REFERENCES workflow_proposals(id) ON DELETE SET NULL;
COMMENT ON COLUMN workflow_prefill_entries.given_on IS 'Of primary-bot advice that goes for a whole group of bot changes: the proposal of the group it was given on. NULL for that one itself, and for advice on one request alone';
CREATE INDEX workflow_prefill_entries_given_on ON workflow_prefill_entries (given_on) WHERE given_on IS NOT NULL;

-- bot_update_proposal_groups has only what waits. The asker is told of a group once it is decided.
CREATE FUNCTION bot_update_group_key(proposal uuid) RETURNS text
LANGUAGE sql STABLE AS $$
SELECT pa.asker_key || '|' || md5(bot_update_diff(p.before_state, p.proposed_state)::text)
FROM workflow_proposals p
CROSS JOIN LATERAL proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id) pa
WHERE p.id = bot_update_group_key.proposal AND p.operation = 'bot_update'
$$;
COMMENT ON FUNCTION bot_update_group_key(uuid) IS 'bot_update_proposal_groups.group_key of a bot_update proposal, also once it is decided; NULL for any other';
