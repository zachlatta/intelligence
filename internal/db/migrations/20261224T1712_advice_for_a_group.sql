-- The primary bot is asked once about a group of bot changes (bot_update_proposal_groups), and what it
-- says of one goes for the others: each has an entry of its own, which names the one it was given on, that
-- one's too. Advice given on one bot's change apart names none: the group's never replaces it, and it is
-- never given to another bot.
--
-- And a bot has one post about a group. A goal whose notice that post took in waits for its answer.
--
-- A server from before this keeps working on this schema: it leaves the new columns NULL, as for any
-- advice or post it records, and reads every row as before.

ALTER TABLE workflow_prefill_entries
    ADD COLUMN given_on uuid REFERENCES workflow_proposals(id) ON DELETE SET NULL;
COMMENT ON COLUMN workflow_prefill_entries.given_on IS 'Of primary-bot advice that goes for a whole group of bot changes: the proposal of the group it was given on, which is the entry''s own for that one. NULL for advice on one request apart';
CREATE INDEX workflow_prefill_entries_given_on ON workflow_prefill_entries (given_on) WHERE given_on IS NOT NULL;

ALTER TABLE bot_owner_posts
    ADD COLUMN goal_turn_id uuid REFERENCES bot_turns(id) ON DELETE SET NULL;
COMMENT ON COLUMN bot_owner_posts.goal_turn_id IS 'The last turn of a goal that asked about the group of bot changes this post was open about already, and so made none of its own: goal_id is that goal once it waits for the owner. NULL when there was none';
CREATE INDEX bot_owner_posts_goal_turn ON bot_owner_posts (goal_turn_id) WHERE goal_turn_id IS NOT NULL;

-- bot_update_proposal_groups has only what waits. The asker is told of a group once it is decided.
CREATE FUNCTION bot_update_group_key(proposal uuid) RETURNS text
LANGUAGE sql STABLE AS $$
SELECT pa.asker_key || '|' || md5(bot_update_diff(p.before_state, p.proposed_state)::text)
FROM workflow_proposals p
CROSS JOIN LATERAL proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id) pa
WHERE p.id = bot_update_group_key.proposal AND p.operation = 'bot_update'
$$;
COMMENT ON FUNCTION bot_update_group_key(uuid) IS 'bot_update_proposal_groups.group_key of a bot_update proposal, also once it is decided; NULL for any other';
