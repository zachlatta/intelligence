-- Throwaway rows for the Agent tokens page: requests, live tokens, ended ones and what they did, for
-- TestAgentTokensPageBrowser and for its What's New screenshot (make whatsnew-shot SEED=this file).
-- Every name and word here is made up. It runs on an account whose host-1 has reported.

INSERT INTO workflows (id, account_id, name, version, created_at, updated_at, deleted_at)
SELECT ('b0000000-0000-4000-8000-00000000000' || n)::uuid, a.id, name, 1, now(), now(), CASE WHEN n = 8 THEN now() END
FROM (SELECT min(id) AS id FROM accounts) a, (VALUES (1, 'Docs task'), (2, 'Greenhouse watering'), (3, 'Seed catalog'), (4, 'Trellis repair'),
	(5, 'Compost report'), (6, 'Rain gauge'), (7, 'Weekly harvest'), (8, 'Old pond survey')) v(n, name);

INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
SELECT w.id, 1, w.account_id, CASE WHEN w.name IN ('Docs task', 'Compost report', 'Old pond survey')
		THEN '{"project": {"mode": "fixed", "directory": "/srv/garden"}}' ELSE '{"project": {"mode": "match"}}' END::jsonb, now()
FROM workflows w WHERE w.id::text LIKE 'b0000000-%';

INSERT INTO agents (host, id, workspace_id, title, status)
SELECT 'host-1', id, (SELECT min(id) FROM workspaces WHERE host = 'host-1'), title, 'idle'
FROM (VALUES ('demo-1', 'Water the seedlings'), ('demo-2', 'Plan the trellis season'), ('demo-3', 'Sort the seed catalog'), ('demo-4', 'Compost figures')) v(id, title);

INSERT INTO bots (id, account_id, slug, name, provider, model, bg_provider, bg_model, is_primary)
SELECT id::uuid, (SELECT min(id) FROM accounts), slug, name, 'example', 'example', 'example', 'example', slug = 'head-gardener'
FROM (VALUES ('c0000000-0000-4000-8000-000000000001', 'head-gardener', 'Head Gardener'), ('c0000000-0000-4000-8000-000000000002', 'rain-keeper', 'Rain Keeper')) v(id, slug, name);

INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, task_summary, input, status, created_at, updated_at, finished_at)
SELECT ('d0000000-0000-4000-8000-00000000000' || n)::uuid, (SELECT min(id) FROM accounts), ('b0000000-0000-4000-8000-00000000000' || wf)::uuid, 1, 'host-1',
	title, title, 'Made up', 'succeeded', now() - interval '1 day', now(), now()
FROM (VALUES (1, 1, 'Rewrite the pump notes'), (2, 2, 'Water the north beds'), (3, 3, 'Add spring seeds to the catalog'), (4, 6, 'Check the rain gauge')) v(n, wf, title);

INSERT INTO workflow_proposals (id, account_id, proposer, operation, workflow_id, summary, status, created_at, expires_at)
SELECT ('e0000000-0000-4000-8000-00000000000' || n)::uuid, (SELECT min(id) FROM accounts), 'host-1', 'run', ('b0000000-0000-4000-8000-00000000000' || wf)::uuid,
	summary, 'withdrawn', now() - interval '1 day', now()
FROM (VALUES (1, 4, 'Mend the east trellis before the wind'), (2, 7, 'Count the harvest crates')) v(n, wf, summary);

-- Requests. 1 is an ordinary one, 2 the heaviest, 3 the primary bot's own, 4 names a deleted workflow.
INSERT INTO agent_approval_tokens (id, account_id, requested_host, requested_agent_id, bot_id, reason, requested_scope, requested_scope_value, requested_workflow_ids,
	requested_actions, requested_launch_repos, requested_ttl_seconds, claim_hash, created_at, request_expires_at)
SELECT ('a0000000-0000-4000-8000-00000000000' || n)::uuid, (SELECT min(id) FROM accounts), 'host-1', agent, bot::uuid, reason, scope, value, wfs::uuid[], actions::text[], repos::text[], ttl,
	'demo-ask-' || n, now() - n * interval '4 minutes', now() + interval '23 hours 30 minutes'
FROM (VALUES
	(1, 'demo-1', NULL, 'The pump notes need two small answers this afternoon.', 'workflow', 'b0000000-0000-4000-8000-000000000001', '{}', '{input}', '{}', 28800),
	(2, 'demo-2', NULL, 'Keep the trellis season moving while you are away.', 'workflows', '',
		'{b0000000-0000-4000-8000-000000000001,b0000000-0000-4000-8000-000000000002,b0000000-0000-4000-8000-000000000003,b0000000-0000-4000-8000-000000000004,b0000000-0000-4000-8000-000000000005,b0000000-0000-4000-8000-000000000006}',
		'{approve,input,launch,proposal-approve,proposal-approve-privileged}', '{}', 2592000),
	(3, '', 'c0000000-0000-4000-8000-000000000001', 'Clear the small questions each morning.', 'all', '', '{}', '{input,deny}', '{}', 604800),
	(4, 'demo-3', NULL, 'Finish the catalog.', 'workflows', '', '{b0000000-0000-4000-8000-000000000001,b0000000-0000-4000-8000-000000000008}', '{approve,launch}', '{/srv/garden}', 3600)
) v(n, agent, bot, reason, scope, value, wfs, actions, repos, ttl);

INSERT INTO workflow_prefill_entries (account_id, target_kind, token_id, status, bot_id, created_by, recommendation, note, revision)
SELECT (SELECT min(id) FROM accounts), 'permission', id::uuid, 'pending', 'c0000000-0000-4000-8000-000000000001', 'bot:head-gardener', verdict, note, 0
FROM (VALUES ('a0000000-0000-4000-8000-000000000001', 'approve', 'One workflow, for an afternoon.'),
	('a0000000-0000-4000-8000-000000000002', 'look_first', 'It could start runs anywhere, for a month.')) v(id, verdict, note);

-- Live tokens: 11 to 25, of which 11 was not picked up yet.
INSERT INTO agent_approval_tokens (id, account_id, status, requested_host, requested_agent_id, bot_id, reason, requested_scope, requested_scope_value, requested_workflow_ids,
	requested_actions, requested_launch_repos, requested_ttl_seconds, claim_hash, created_at, request_expires_at, scope, scope_value, workflow_ids, actions, launch_repos, ttl_seconds,
	decided_at, decided_by, expires_at, claimed_at, token_hash, last_used_at, use_count, asker_told_at)
SELECT ('a0000000-0000-4000-8000-0000000000' || n)::uuid, (SELECT min(id) FROM accounts), 'approved', 'host-1', agent, bot::uuid, 'Made up for the garden.', scope, value, wfs::uuid[],
	actions::text[], repos::text[], 604800, 'demo-live-' || n, now() - n * interval '1 hour', now(), scope, value, wfs::uuid[], actions::text[], repos::text[], 604800,
	now() - n * interval '1 hour', 'account:1', now() + mins * interval '1 minute', CASE WHEN n > 11 THEN now() END, CASE WHEN n > 11 THEN 'demo-hash-' || n END,
	CASE WHEN uses > 0 THEN now() - uses * interval '7 minutes' END, uses, now()
FROM (VALUES
	(11, 'demo-1', NULL, 'workflow', 'b0000000-0000-4000-8000-000000000001', '{}', '{approve,input}', '{}', 500, 0),
	(12, 'demo-2', NULL, 'workflows', '', '{b0000000-0000-4000-8000-000000000002,b0000000-0000-4000-8000-000000000003,b0000000-0000-4000-8000-000000000004,b0000000-0000-4000-8000-000000000005,b0000000-0000-4000-8000-000000000006,b0000000-0000-4000-8000-000000000007}', '{launch,approve}', '{}', 8700, 12),
	(13, '', 'c0000000-0000-4000-8000-000000000002', 'workflow', 'b0000000-0000-4000-8000-000000000006', '{}', '{launch,input}', '{github.com/example/garden}', 7300, 4),
	(14, 'demo-3', NULL, 'all', '', '{}', '{bot_edit,input}', '{}', 55, 2),
	(15, 'demo-4', NULL, 'repo', '/srv/garden', '{}', '{approve,deny,input}', '{}', 900, 7),
	(16, '', 'c0000000-0000-4000-8000-000000000001', 'all', '', '{}', '{approve,deny,input,proposal-reject,proposal-edit}', '{}', 30000, 31),
	(17, 'demo-1', NULL, 'run', 'd0000000-0000-4000-8000-000000000001', '{}', '{input}', '{}', 25, 1),
	(18, 'demo-2', NULL, 'all', '', '{}', '{create}', '{}', 1300, 0),
	(19, 'demo-3', NULL, 'workflow', 'b0000000-0000-4000-8000-000000000003', '{}', '{proposal-approve,proposal-reject}', '{}', 2000, 3),
	(20, 'demo-4', NULL, 'workflow', 'b0000000-0000-4000-8000-000000000005', '{}', '{input}', '{}', 410, 5),
	(21, 'demo-1', NULL, 'repo', 'github.com/example/garden', '{}', '{deny}', '{}', 3100, 0),
	(22, 'demo-2', NULL, 'workflow', 'b0000000-0000-4000-8000-000000000004', '{}', '{approve}', '{}', 640, 2),
	(23, '', 'c0000000-0000-4000-8000-000000000002', 'all', '', '{}', '{proposal-withdraw,proposal-edit}', '{}', 9000, 6),
	(24, 'demo-3', NULL, 'workflow', 'b0000000-0000-4000-8000-000000000007', '{}', '{launch}', '{}', 5000, 9),
	(25, 'demo-4', NULL, 'all', '', '{}', '{bot_delete}', '{}', 120, 0)
) v(n, agent, bot, scope, value, wfs, actions, repos, mins, uses);

-- Ended: 31 revoked (granted less than was asked), 32 expired, 33 turned down, 34 never decided.
INSERT INTO agent_approval_tokens (id, account_id, status, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds,
	claim_hash, created_at, request_expires_at, scope, scope_value, actions, ttl_seconds, decided_at, decided_by, decision_note, expires_at, claimed_at, token_hash,
	revoked_at, revoked_by, revoke_reason, use_count)
SELECT ('a0000000-0000-4000-8000-0000000000' || n)::uuid, (SELECT min(id) FROM accounts), status, 'host-1', agent, reason, 'workflow', 'b0000000-0000-4000-8000-000000000002', '{approve,input}', 86400,
	'demo-ended-' || n, now() - (n || ' hours')::interval - interval '2 days', now() - interval '2 days', CASE WHEN ok THEN 'workflow' END, CASE WHEN ok THEN 'b0000000-0000-4000-8000-000000000002' END,
	CASE WHEN ok THEN '{input}'::text[] END, CASE WHEN ok THEN 28800 END, CASE WHEN status <> 'pending' THEN now() - interval '3 days' END, CASE WHEN status <> 'pending' THEN 'account:1' ELSE '' END,
	note, CASE WHEN ok THEN now() - interval '1 day' END, CASE WHEN ok THEN now() - interval '3 days' END, CASE WHEN ok THEN 'demo-ended-hash-' || n END,
	CASE WHEN n = 31 THEN now() - interval '2 days' END, CASE WHEN n = 31 THEN 'account:1' ELSE '' END, CASE WHEN n = 31 THEN 'The beds are done for the season.' ELSE '' END, CASE WHEN n = 31 THEN 3 ELSE 0 END
FROM (VALUES (31, 'approved', true, 'demo-1', 'Answer the watering run overnight.', 'Answers are enough.'), (32, 'approved', true, 'demo-4', 'Watch the beds for a day.', ''),
	(33, 'denied', false, 'demo-2', 'Approve the watering runs for me.', 'I will do these myself.'), (34, 'pending', false, 'demo-3', 'Help with the beds.', '')) v(n, status, ok, agent, reason, note);

INSERT INTO agent_approval_token_uses (token_id, account_id, agent_id, action, allowed, refusal, run_id, workflow_id, proposal_id, bot_id, at)
SELECT ('a0000000-0000-4000-8000-0000000000' || tok)::uuid, (SELECT min(id) FROM accounts), agent, action, refusal = '', refusal, ('d0000000-0000-4000-8000-00000000000' || run)::uuid,
	('b0000000-0000-4000-8000-00000000000' || wf)::uuid, ('e0000000-0000-4000-8000-00000000000' || prop)::uuid, ('c0000000-0000-4000-8000-00000000000' || bot)::uuid, now() - mins * interval '1 minute'
FROM (VALUES
	(12, 'demo-2', 'launch', '', 2, 2, NULL, NULL, 6), (19, 'demo-3', 'proposal-approve', '', NULL, 4, 1, NULL, 14),
	(13, '', 'launch', 'this token may launch only in github.com/example/garden', NULL, 6, NULL, NULL, 21), (15, 'demo-4', 'reply', '', 1, 1, NULL, NULL, 35),
	(14, 'demo-3', 'bot_update', '', NULL, NULL, NULL, 2, 48), (16, '', 'approve', '', 3, 3, NULL, NULL, 70), (22, 'demo-2', 'approve', '', 4, 6, NULL, NULL, 95),
	(16, '', 'proposal-reject', '', NULL, 7, 2, NULL, 120), (20, 'demo-4', 'input', '', 1, 5, NULL, NULL, 150), (24, 'demo-3', 'launch', '', 4, 7, NULL, NULL, 190),
	(23, '', 'proposal-approve', 'this token does not allow proposal-approve', NULL, 7, 2, NULL, 220), (12, 'demo-2', 'cancel', '', 2, 2, NULL, NULL, 260), (15, 'demo-4', 'deny', '', 3, 3, NULL, NULL, 300),
	(31, 'demo-1', 'reply', '', 2, 2, NULL, NULL, 3000), (31, 'demo-1', 'input', '', 2, 2, NULL, NULL, 3100), (31, 'demo-1', 'approve', 'this token does not allow approve', 2, 2, NULL, NULL, 3200)
) v(tok, agent, action, refusal, run, wf, prop, bot, mins);
