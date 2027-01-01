package db_test

import (
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// needsYouSeed has, for account ACCT with host HOST, every kind of row that needs_you lists and what each
// can look like, with some of each that it leaves out. {name} is a uuid of the account's own.
const needsYouSeed = `
INSERT INTO hosts (name, last_seen, ephemeral) VALUES ('HOST-burst', now(), true);
INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('HOST-burst', ACCT, 'HOST-burst-hash', now());

INSERT INTO bots (id, account_id, slug, name, emoji, provider, model, bg_provider, bg_model, is_primary, owner_main, status, deleted_at) VALUES
	({chief}, ACCT, 'chief', 'Chief', '', 'claude', 'm', 'claude', 'm', true, true, 'active', NULL),
	({fern}, ACCT, 'fern', 'Fern', '🌿', 'claude', 'm', 'claude', 'm', false, true, 'active', NULL),
	({moss}, ACCT, 'moss', 'Moss', '', 'claude', 'm', 'claude', 'm', false, false, 'active', NULL),
	({reed}, ACCT, 'reed', 'reed', '', 'claude', 'm', 'claude', 'm', false, true, 'paused', NULL),
	({gone}, ACCT, 'gone', 'Gone', '', 'claude', 'm', 'claude', 'm', false, true, 'archived', now() - interval '1 day');
INSERT INTO bots (id, account_id, slug, name, provider, model, bg_provider, bg_model)
SELECT md5('ACCT/unit' || n)::uuid, ACCT, 'unit-' || n, CASE WHEN n % 2 = 0 THEN 'Unit ' ELSE 'unit ' END || n, 'claude', 'm', 'claude', 'm' FROM generate_series(1, 8) n;
INSERT INTO bot_threads (id, account_id, bot_id, title, is_default) SELECT md5('ACCT/main ' || slug)::uuid, ACCT, id, '', true FROM bots WHERE account_id = ACCT;
INSERT INTO bot_threads (id, account_id, bot_id, title, archived_at) VALUES
	({side}, ACCT, {fern}, 'Side', NULL),
	({archived}, ACCT, {moss}, 'Old', now());

-- goals: one whose question is a row, one that a decision stands for, one told that its request was settled, one that goes on
INSERT INTO bot_goals (id, account_id, bot_id, thread_id, title, objective, status, blocked_reason, created_by, updated_at) VALUES
	({goal asks}, ACCT, {moss}, {main moss}, 'Plan the garden', 'Plan it', 'needs_input', 'Which day?', 'owner', now() - interval '3 minutes'),
	({goal asks long ago}, ACCT, {moss}, {main moss}, 'Paint the shed', 'Paint it', 'needs_input', 'Which colour?', 'owner', now() - interval '9 days'),
	({goal with a decision}, ACCT, {fern}, {side}, 'Order seeds', 'Order them', 'needs_input', 'Which seeds?', 'owner', now() - interval '4 minutes'),
	({goal settled}, ACCT, {fern}, {side}, 'Start a run', 'Start it', 'needs_input', 'May I?', 'owner', now() - interval '5 minutes'),
	({goal of an archived bot}, ACCT, {gone}, {main gone}, 'Nothing', 'Nothing', 'needs_input', 'Hello?', 'owner', now()),
	({goal at work}, ACCT, {moss}, {main moss}, 'Water it', 'Water it', 'active', '', 'owner', now());

INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ({flow}, ACCT, 'Example task', 1, now(), now()), ({nameless flow}, ACCT, ' ', 1, now(), now());
INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
SELECT id, ACCT, 1, '{"host":"HOST","steps":[{"id":"a","title":"Do it","prompt":"Do it"},{"id":"b","kind":"signoff","title":"Look"},{"id":"c","title":"Land","requireHumanSignoff":true}]}', now() FROM workflows WHERE account_id = ACCT;

-- runs: that wait for an answer, at a sign-off, for a secret, on their bot, on an agent, on another run, and that do not
INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, task_summary, input, status, step, note, orchestrator_id, project_agent_id, workspace_id, owner_bot_id, owner_bot_slug, ask_blocked_by, escalated_to_owner, created_at, updated_at) VALUES
	({run asks}, ACCT, {flow}, 1, 'HOST', 'Run one', '', 'in', 'waiting', 0, 'Which colour?', 'orch-1', '', '', NULL, '', '', false, now() - interval '50 minutes', now() - interval '10 minutes'),
	({run asks long ago}, ACCT, {flow}, 1, 'HOST', 'Run two', 'The second run', 'in', 'waiting', 0, 'Which size?', '', 'proj-2', '', NULL, '', '', false, now() - interval '20 days', now() - interval '19 days'),
	({run signs off}, ACCT, {flow}, 1, 'HOST', 'Run three', '', 'in', 'waiting', 1, 'Look at it', '', '', 'space-3', NULL, '', '', false, now() - interval '49 minutes', now() - interval '12 minutes'),
	({run parked}, ACCT, {flow}, 1, 'HOST', 'Run four', '', 'in', 'parked_signoff', 2, 'Land it?', '', '', '', NULL, '', '', false, now() - interval '48 minutes', now() - interval '13 minutes'),
	({run needs a secret}, ACCT, {flow}, 1, 'HOST', 'Run five', '', 'in', 'waiting', 0, 'A login, please', '', '', '', NULL, '', 'credential', false, now() - interval '47 minutes', now() - interval '14 minutes'),
	({run of a bot}, ACCT, {flow}, 1, 'HOST', 'Run six', '', 'in', 'waiting', 0, 'Mine to answer', '', '', '', {fern}, 'fern', '', false, now() - interval '46 minutes', now() - interval '15 minutes'),
	({run escalated}, ACCT, {flow}, 1, 'HOST', 'Run seven', '', 'in', 'waiting', 0, 'Too big for me', '', '', '', {fern}, 'fern', '', true, now() - interval '45 minutes', now() - interval '16 minutes'),
	({run of a paused bot}, ACCT, {flow}, 1, 'HOST', 'Run eight', '', 'in', 'waiting', 0, 'Anyone?', '', '', '', {reed}, 'reed', '', false, now() - interval '44 minutes', now() - interval '17 minutes'),
	({run of a bot by name}, ACCT, {flow}, 1, 'HOST', 'Run nine', '', 'in', 'waiting', 0, 'Still there?', '', '', '', NULL, 'gone', '', false, now() - interval '43 minutes', now() - interval '18 minutes'),
	({run a bot shows}, ACCT, {flow}, 1, 'HOST', 'Run ten', '', 'in', 'waiting', 1, 'Sign it off?', '', '', '', {fern}, 'fern', '', false, now() - interval '42 minutes', now() - interval '19 minutes'),
	({run held}, ACCT, {flow}, 1, 'HOST', 'Run eleven', '', 'in', 'waiting', 1, 'After the other', '', '', '', NULL, '', '', false, now() - interval '41 minutes', now() - interval '20 minutes'),
	({run at work}, ACCT, {flow}, 1, 'HOST', 'Run twelve', '', 'in', 'running', 0, 'Busy', 'orch-1', '', '', NULL, '', '', false, now() - interval '40 minutes', now()),
	({run done}, ACCT, {flow}, 1, 'HOST', 'Run thirteen', '', 'in', 'succeeded', 0, 'Done', '', '', '', NULL, '', '', false, now() - interval '39 minutes', now());
INSERT INTO workflow_run_events (run_id, account_id, at, kind, text)
SELECT id, ACCT, updated_at, 'ask', note FROM workflow_runs WHERE account_id = ACCT AND status IN ('waiting', 'parked_signoff') AND title <> 'Run two';
INSERT INTO run_secrets (run_id, account_id, name) VALUES ({run needs a secret}, ACCT, 'login');
INSERT INTO signoff_changes (account_id, run_id, step, created_at, approved_at, hold_kind, hold_state, hold_run_id) VALUES (ACCT, {run held}, 1, now(), now(), 'lands', 'waiting', {run at work});
INSERT INTO workflow_run_step_agents (run_id, account_id, step, agent_id) VALUES ({run done}, ACCT, 0, 'step-agent');

INSERT INTO workspaces (host, id, name, kind, status, directory) VALUES ('HOST', 'space-3', 'W3', 'directory', 'done', '/w3');
INSERT INTO agents (host, id, workspace_id, title, parent_id) VALUES
	('HOST', 'titled', 'w', ' Gardener ', ''),
	('HOST', 'untitled', 'w', '', ''),
	('HOST', 'child', 'w', 'Helper', 'orch-1'),
	('HOST', 'neighbour', 'space-3', 'Neighbour', ''),
	('HOST', 'step-agent', 'w', 'Step', '');

-- turns: those agents asked from, and failed ones that are rows, or were settled in each way
INSERT INTO bot_turns (id, account_id, bot_id, thread_id, lane_id, kind, status, host, agent_id, error, created_at, started_at, finished_at, dismissed_at) VALUES
	({turn of fern}, ACCT, {fern}, {main fern}, {main fern}, 'message', 'succeeded', 'HOST', 'fern-agent', '', now() - interval '30 days', now() - interval '30 days', now() - interval '29 days', NULL),
	({turn of chief}, ACCT, {chief}, {main chief}, {main chief}, 'message', 'succeeded', 'HOST', 'chief-agent', '', now() - interval '30 days', now() - interval '30 days', now() - interval '29 days', NULL),
	({failed}, ACCT, {moss}, {main moss}, {main moss}, 'message', 'failed', 'HOST', '', 'Example error', now() - interval '31 minutes', NULL, now() - interval '30 minutes', NULL),
	({failed long ago}, ACCT, {chief}, {main chief}, {main chief}, 'message', 'failed', '', '', 'Example error', now() - interval '12 days', NULL, now() - interval '11 days', NULL),
	({failed and dismissed}, ACCT, {moss}, {main moss}, {main moss}, 'message', 'failed', '', '', 'Example error', now() - interval '33 minutes', NULL, now() - interval '32 minutes', now()),
	({failed in an archived chat}, ACCT, {moss}, {archived}, {archived}, 'message', 'failed', '', '', 'Example error', now() - interval '29 minutes', NULL, now() - interval '28 minutes', NULL),
	({failed then written to}, ACCT, {fern}, {side}, {side}, 'message', 'failed', '', '', 'Example error', now() - interval '35 minutes', NULL, now() - interval '34 minutes', NULL),
	({failed after an ack}, ACCT, {reed}, {main reed}, {main reed}, 'message', 'failed', '', '', 'Example error', now() - interval '37 minutes', NULL, now() - interval '36 minutes', NULL),
	({failed after an answer}, ACCT, {unit1}, {main unit-1}, {main unit-1}, 'message', 'failed', '', '', 'Example error', now() - interval '37 minutes', NULL, now() - interval '36 minutes', NULL);
INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body, created_at, turn_id, ack) VALUES
	(ACCT, {chief}, {main chief}, 'user', 'owner', 'Long ago', now() - interval '12 days', {failed long ago}, false),
	(ACCT, {moss}, {archived}, 'user', 'owner', 'In a closed chat', now() - interval '29 minutes', {failed in an archived chat}, false),
	(ACCT, {moss}, {main moss}, 'user', 'owner', 'Never mind this', now() - interval '33 minutes', {failed and dismissed}, false),
	(ACCT, {moss}, {main moss}, 'user', 'owner', 'Can you water it?', now() - interval '31 minutes', {failed}, false),
	(ACCT, {fern}, {side}, 'user', 'owner', 'First try', now() - interval '35 minutes', {failed then written to}, false),
	(ACCT, {fern}, {side}, 'user', 'owner', 'Second try', now() - interval '20 minutes', NULL, false),
	(ACCT, {reed}, {main reed}, 'user', 'owner', 'Look it up', now() - interval '37 minutes', {failed after an ack}, false),
	(ACCT, {reed}, {main reed}, 'bot', 'bot', 'Looking', now() - interval '36 minutes', {failed after an ack}, true),
	(ACCT, {unit1}, {main unit-1}, 'user', 'owner', 'And this?', now() - interval '37 minutes', {failed after an answer}, false),
	(ACCT, {unit1}, {main unit-1}, 'bot', 'bot', 'It is so', now() - interval '36 minutes', {failed after an answer}, false);

-- proposals alone: each operation, and each way to know who asks
INSERT INTO workflow_proposals (id, account_id, proposer, operation, workflow_id, bot_id, summary, input, host, repo, reason, proposed_by, filed_by_agent_id, run_id, owner_bot_id, secret_slots, revision, before_state, created_at, expires_at)
SELECT v.id, ACCT, 'host:HOST', v.operation, CASE WHEN v.operation IN ('run', 'update', 'delete') THEN v.flow END, v.bot, v.summary, v.input, v.host, v.repo, v.reason, v.by, v.agent, v.run, v.owner, v.slots::jsonb, v.revision,
	CASE WHEN v.operation IN ('run', 'update', 'delete') THEN (SELECT jsonb_build_object('name', w.name, 'description', w.description, 'version', w.version, 'isDefault', w.is_default, 'deleted', false, 'definition', d.definition)
		FROM workflows w JOIN workflow_versions d ON d.workflow_id = w.id WHERE w.id = v.flow) ELSE '{}'::jsonb END,
	now() - v.age, now() + interval '7 days'
FROM (VALUES
	({p agent}, 'run', {flow}, NULL::uuid, 'Weed it', 'in', '', '', '', '', 'titled', '', NULL::uuid, '[]', 1, interval '60 minutes'),
	({p old}, 'run', {flow}, NULL, 'Weed it again', 'in', '', '', 'You asked', '', 'untitled', '', NULL, '[]', 1, interval '8 days'),
	({p old with a new post}, 'run', {flow}, NULL, 'Weed all', 'in', '', '', '', '', 'untitled', '', NULL, '[]', 1, interval '10 days'),
	({p bot}, 'run', {flow}, NULL, 'Dig', repeat('Long prompt. ', 40), '', '', '', '', 'fern-agent', '', NULL, '[]', 2, interval '61 minutes'),
	({p primary}, 'run', {flow}, NULL, 'Dig deeper', 'Dig deeper', '', '', '', '', 'chief-agent', '', NULL, '[]', 1, interval '62 minutes'),
	({p burst}, 'run', {flow}, NULL, 'Far away', 'in', 'HOST-burst', '', '', '', 'orch-1', '', NULL, '[]', 1, interval '63 minutes'),
	({p secret}, 'run', {flow}, NULL, 'With a login', 'in', '', '', '', '', 'proj-2', '', NULL, '[{"name":"login"}]', 1, interval '64 minutes'),
	({p repo}, 'run', {flow}, NULL, 'In a repo', 'in', '', 'example/repo', '', '', 'neighbour', '', NULL, '[]', 1, interval '65 minutes'),
	({p waits}, 'run', {flow}, NULL, 'After it', 'in', '', '', '', '', 'child', '', NULL, '[]', 1, interval '66 minutes'),
	({p step}, 'run', {nameless flow}, NULL, 'By a step', 'in', '', '', '', '', 'step-agent', '', NULL, '[]', 1, interval '67 minutes'),
	({p claims a run}, 'run', {flow}, NULL, 'Claimed', 'in', '', '', '', '', '', {run asks}::text, NULL, '[]', 1, interval '68 minutes'),
	({p claims a name}, 'run', {flow}, NULL, 'Named', 'in', '', '', '', 'Some Helper', '', '', NULL, '[]', 1, interval '69 minutes'),
	({p claims a path}, 'run', {flow}, NULL, 'Path', 'in', '', '', '', '/made/up/path', '', '', NULL, '[]', 1, interval '70 minutes'),
	({p names a bot}, 'run', {flow}, NULL, 'Bot words', 'in', '', '', '', 'bot:moss', '', '', NULL, '[]', 1, interval '71 minutes'),
	({p names a turn}, 'run', {flow}, NULL, 'Turn words', 'in', '', '', '', 'bot/fern turn ' || {turn of fern}, '', '', NULL, '[]', 1, interval '72 minutes'),
	({p owned}, 'run', {flow}, NULL, 'Owned', 'in', '', '', '', '', '', '', {reed}, '[]', 1, interval '73 minutes'),
	({p unknown}, 'run', {flow}, NULL, 'Unknown', 'in', '', '', '', '', '', '', NULL, '[]', 1, interval '74 minutes'),
	({p posted}, 'run', {flow}, NULL, 'Posted', 'in', '', '', '', '', '', '', NULL, '[]', 1, interval '75 minutes'),
	({p stale}, 'run', {flow}, NULL, 'Stale', 'in', '', '', '', '', '', '', NULL, '[]', 1, interval '76 minutes'),
	({p expired}, 'run', {flow}, NULL, 'Expired', 'in', '', '', '', '', '', '', NULL, '[]', 1, interval '77 minutes'),
	({p rejected}, 'run', {flow}, NULL, 'Rejected', 'in', '', '', '', '', 'titled', '', NULL, '[]', 1, interval '78 minutes'),
	({p create}, 'create', NULL, NULL, 'New flow', '', '', '', '', '', 'titled', '', NULL, '[]', 1, interval '79 minutes'),
	({p update}, 'update', {flow}, NULL, 'Other flow', '', '', '', '', '', 'titled', '', NULL, '[]', 1, interval '80 minutes'),
	({p delete}, 'delete', {flow}, NULL, 'No flow', '', '', '', '', '', 'titled', '', NULL, '[]', 1, interval '81 minutes'),
	({p bot create}, 'bot_create', NULL, NULL, 'New bot', '', '', '', '', '', 'titled', '', NULL, '[]', 1, interval '82 minutes'),
	({p bot delete}, 'bot_delete', NULL, {chief}, 'No bot', '', '', '', '', '', 'titled', '', NULL, '[]', 1, interval '83 minutes'),
	({p bot back}, 'bot_unarchive', NULL, {gone}, 'Bot again', '', '', '', '', '', 'titled', '', NULL, '[]', 1, interval '84 minutes')
) v(id, operation, flow, bot, summary, input, host, repo, reason, by, agent, run, owner, slots, revision, age);
UPDATE workflow_proposals SET before_state = before_state || '{"version": 0}' WHERE id = {p stale};
UPDATE workflow_proposals SET expires_at = now() - interval '1 minute' WHERE id = {p expired};
UPDATE workflow_proposals SET status = 'rejected', decided_at = now() WHERE id = {p rejected};
INSERT INTO workflow_proposal_dependencies (account_id, proposal_id, depends_on_run_id) VALUES (ACCT, {p waits}, {run at work});

-- changes to bots: a group of 8 whose reasons differ, two filed at one time; one of 3 with the same change and
-- another asker, and the same reason; and some alone, one of them the same in every account, its asker too
INSERT INTO workflow_proposals (id, account_id, proposer, operation, bot_id, summary, reason, proposed_by, filed_by_agent_id, before_state, proposed_state, created_at, expires_at)
SELECT md5('ACCT/eight' || n)::uuid, ACCT, 'host:HOST', 'bot_update', md5('ACCT/unit' || n)::uuid, 'Change unit ' || n, 'Reason ' || n % 2, '', 'fern-agent',
	jsonb_build_object('slug', 'unit-' || n, 'maxTurns', 1), jsonb_build_object('slug', 'unit-' || n, 'maxTurns', 3), now() - interval '2 hours' - n / 2 * interval '1 minute', now() + interval '7 days'
FROM generate_series(1, 8) n;
INSERT INTO workflow_proposals (id, account_id, proposer, operation, bot_id, summary, reason, proposed_by, filed_by_agent_id, before_state, proposed_state, created_at, expires_at)
SELECT md5('ACCT/three' || n)::uuid, ACCT, 'host:HOST', 'bot_update', md5('ACCT/unit' || n)::uuid, 'Change unit ' || n, 'One reason', '', 'titled',
	'{"maxTurns": 1}', '{"maxTurns": 3}', now() - interval '8 days' - n * interval '1 minute', now() + interval '7 days'
FROM generate_series(1, 3) n;
INSERT INTO workflow_proposals (id, account_id, proposer, operation, bot_id, summary, reason, proposed_by, filed_by_agent_id, before_state, proposed_state, revision, created_at, expires_at) VALUES
	({alone}, ACCT, 'host:HOST', 'bot_update', {moss}, 'Change Moss', 'You asked', 'Some Helper', '', '{"allowEmergencyNotices": false}', '{"allowEmergencyNotices": true}', 1, now() - interval '3 hours', now() + interval '7 days'),
	({alone and unknown}, ACCT, 'host:HOST', 'bot_update', {moss}, 'Change Moss again', '', '', '', '{"files": {"a.md": "one"}}', '{"files": {"a.md": "two"}}', 1, now() - interval '4 hours', now() + interval '7 days'),
	({alone and changes nothing}, ACCT, 'host:HOST', 'bot_update', {reed}, 'Change nothing', '', '', 'orch-1', '{}', '{}', 1, now() - interval '5 hours', now() + interval '7 days'),
	({alone by its bot}, ACCT, 'host:HOST', 'bot_update', {chief}, 'Change myself', '', '', 'chief-agent', '{"role": "a"}', '{"role": "b"}', 3, now() - interval '6 hours', now() + interval '7 days'),
	({alone in each account}, ACCT, 'mcp:example', 'bot_update', {moss}, 'Change Moss there', '', '', '', '{"role": "a"}', '{"role": "c"}', 1, now() - interval '5 hours', now() + interval '7 days'),
	({alone and stale}, ACCT, 'host:HOST', 'bot_update', {gone}, 'Change an archived one', '', '', '', '{"role": "a"}', '{"role": "b"}', 1, now() - interval '7 hours', now() + interval '7 days');

-- permissions
INSERT INTO agent_approval_tokens (id, account_id, requested_host, requested_agent_id, bot_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at) VALUES
	({t run}, ACCT, 'HOST', 'titled', NULL, 'To answer it', 'run', {run asks}::text, ARRAY['input'], 3600, 'ACCT-1', now() + interval '1 day', now() - interval '90 minutes'),
	({t long}, ACCT, 'HOST', 'untitled', NULL, repeat('Why. ', 60), 'run', 'none', ARRAY['approve', 'deny'], 90, 'ACCT-2', now() + interval '1 day', now() - interval '9 days'),
	({t all}, ACCT, 'HOST', 'fern-agent', NULL, 'For all', 'all', '', ARRAY['approve', 'bot_unarchive', 'proposal-approve'], 172800, 'ACCT-3', now() + interval '1 day', now() - interval '91 minutes'),
	({t flow}, ACCT, 'HOST', '', {moss}, 'For one flow', 'workflow', {flow}::text, ARRAY['launch'], 7200, 'ACCT-4', now() + interval '1 day', now() - interval '92 minutes'),
	({t repo}, ACCT, 'HOST', 'nobody', NULL, 'For a repo', 'repo', 'example/repo', ARRAY['input'], 7201, 'ACCT-5', now() + interval '1 day', now() - interval '93 minutes'),
	({t over}, ACCT, 'HOST', 'titled', NULL, 'Too late', 'all', '', ARRAY['input'], 60, 'ACCT-6', now() - interval '1 minute', now() - interval '94 minutes');

-- Fern's session can answer its runs, so none of them waits on the owner but by its own post
INSERT INTO agent_approval_tokens (account_id, requested_host, bot_id, reason, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, status, scope, scope_value, actions, ttl_seconds, decided_at, expires_at, claimed_at, token_hash) VALUES
	(ACCT, 'HOST', {fern}, 'Session', 'all', ARRAY['approve', 'input'], 3600, 'ACCT-7', now(), 'approved', 'all', '', ARRAY['approve', 'input'], 3600, now(), now() + interval '1 day', now(), 'ACCT-token');

-- advice of the primary bot: on a group, on one of it alone, on others, and of each sort that no row shows
INSERT INTO workflow_prefill_entries (account_id, target_kind, proposal_id, token_id, revision, recommendation, note, created_by, bot_id, status, created_at)
SELECT ACCT, CASE WHEN v.token THEN 'permission' ELSE 'proposal' END, CASE WHEN NOT v.token THEN v.id END, CASE WHEN v.token THEN v.id END, v.revision, v.says, v.note, 'bot', v.bot, v.status, now() - v.age
FROM (VALUES
	({eight1}, false, 1, 'approve', 'All good', {chief}, 'pending', interval '9 minutes'),
	({eight2}, false, 1, 'look_first', 'Not this one', {chief}, 'pending', interval '9 minutes'),
	({three1}, false, 1, 'not_now', 'Later', {chief}, 'pending', interval '9 minutes'),
	({alone by its bot}, false, 3, 'approve', 'My own', {chief}, 'pending', interval '9 minutes'),
	({p bot delete}, false, 1, 'not_now', 'Not me', {chief}, 'pending', interval '9 minutes'),
	({p agent}, false, 1, 'approve', 'Fine', {chief}, 'pending', interval '9 minutes'),
	({p agent}, false, 1, 'not_now', 'Taken back', {chief}, 'withdrawn', interval '8 minutes'),
	({p bot}, false, 1, 'approve', 'Of the one before', {chief}, 'pending', interval '9 minutes'),
	({p burst}, false, 1, 'approve', 'Not the primary bot', {fern}, 'pending', interval '9 minutes'),
	({p secret}, false, 1, 'approve', 'No bot at all', NULL, 'pending', interval '9 minutes'),
	({t run}, true, 0, 'look_first', 'Only this run', {chief}, 'pending', interval '9 minutes')
) v(id, token, revision, says, note, bot, status, age);

-- decisions: open, behind it, of a bot without the switch, and about each kind of request
INSERT INTO bot_owner_posts (id, account_id, bot_id, goal_id, reason, status, title, body, request_kind, request_id, request_ask_id, request_outcome, created_at, posted_at, closed_at) VALUES
	({d open}, ACCT, {fern}, {goal with a decision}, 'decision', 'posted', 'Which seeds?', 'These or those', '', NULL, 0, '', now() - interval '21 minutes', now() - interval '20 minutes', NULL),
	({d behind}, ACCT, {fern}, NULL, 'decision', 'waiting', 'And the soil?', 'Later', '', NULL, 0, '', now() - interval '19 minutes', NULL, NULL),
	({d old}, ACCT, {reed}, NULL, 'decision', 'posted', 'Still?', 'Long ago', '', NULL, 0, '', now() - interval '15 days', now() - interval '14 days', NULL),
	({d of moss}, ACCT, {moss}, NULL, 'decision', 'posted', 'No switch', 'No row', '', NULL, 0, '', now() - interval '18 minutes', now(), NULL),
	({d settled}, ACCT, {fern}, {goal settled}, 'decision', 'answered', 'May I?', 'Start it', 'proposal', {p rejected}, 0, 'not_now', now() - interval '17 minutes', now(), now()),
	({d proposal}, ACCT, {reed}, NULL, 'decision', 'waiting', 'Start it?', 'It is time', 'proposal', {p posted}, 0, '', now() - interval '16 minutes', NULL, NULL),
	({d proposal taken back}, ACCT, {fern}, NULL, 'decision', 'withdrawn', 'Start it now?', 'No', 'proposal', {p posted}, 0, '', now() - interval '6 minutes', NULL, now()),
	({d old proposal}, ACCT, {chief}, NULL, 'decision', 'posted', 'Weed all?', 'All', 'proposal', {p old with a new post}, 0, '', now() - interval '15 minutes', now(), NULL),
	({d of eight}, ACCT, {fern}, NULL, 'decision', 'waiting', 'These eight?', 'All of them', 'proposal', {eight5}, 0, '', now() - interval '14 minutes', NULL, NULL),
	({d of eight, later}, ACCT, {moss}, NULL, 'decision', 'waiting', 'And this one?', 'One', 'proposal', {eight3}, 0, '', now() - interval '13 minutes', NULL, NULL),
	({d token}, ACCT, {moss}, NULL, 'decision', 'waiting', 'May I answer?', 'It asks', 'permission', {t repo}, 0, '', now() - interval '12 minutes', NULL, NULL),
	({d run}, ACCT, {reed}, NULL, 'decision', 'waiting', 'Sign it?', 'It is ready', 'run', {run a bot shows}, (SELECT max(id) FROM workflow_run_events WHERE run_id = {run a bot shows}), '', now() - interval '11 minutes', NULL, NULL),
	({d of an earlier ask}, ACCT, {chief}, NULL, 'decision', 'waiting', 'Which one?', 'Earlier', 'run', {run asks}, 0, '', now() - interval '10 minutes', NULL, NULL);

-- topics
INSERT INTO comms_channels (id, account_id, slug, name) VALUES ({channel}, ACCT, 'general', 'General');
INSERT INTO comms_topics (id, account_id, channel_id, title, status, waiting_since, last_message_at) VALUES
	({topic of a bot}, ACCT, {channel}, 'The fence', 'waiting_owner', now() - interval '2 minutes', now()),
	({topic of nobody}, ACCT, {channel}, 'The gate', 'waiting_owner', now() - interval '8 days', now() - interval '8 days'),
	({topic open}, ACCT, {channel}, 'The path', 'open', NULL, now());
INSERT INTO comms_messages (account_id, topic_id, sender_type, sender_bot_id, body) VALUES
	(ACCT, {topic of a bot}, 'bot', {moss}, 'First'), (ACCT, {topic of a bot}, 'bot', {fern}, '@owner which wood?'), (ACCT, {topic of nobody}, 'owner', NULL, 'Hello');
UPDATE comms_topics t SET asking_message_ids = ARRAY(SELECT max(m.id) FROM comms_messages m WHERE m.topic_id = t.id AND m.sender_type = 'bot' HAVING count(*) > 0) WHERE t.status = 'waiting_owner';
`

var seedID = regexp.MustCompile(`\{([a-z][a-z0-9 ,-]*)\}`)

// seededID is the uuid that {name} is for account in needsYouSeed.
func seededID(account int, name string) string {
	return fmt.Sprintf("%x", md5.Sum(fmt.Appendf(nil, "%d/%s", account, name)))
}

func seedNeedsYou(t *testing.T, d dbtest.DB, account int, host string) {
	t.Helper()
	sql := seedID.ReplaceAllStringFunc(needsYouSeed, func(name string) string {
		return "'" + seededID(account, name[1:len(name)-1]) + "'::uuid"
	})
	sql = strings.NewReplacer("ACCT", fmt.Sprint(account), "HOST", host).Replace(sql)
	if _, err := d.Owner.Exec(ctx, sql); err != nil {
		t.Fatal(err)
	}
}

// earlierNeedsYou makes needs_you, bot_update_proposal_groups and proposal_asker as they were before
// 20261225T0641_needs_you_planned_once, from the migrations that defined them, each by its name with "earlier_"
// before it. What else they read is not changed since, but for the name of one table, run_secrets now.
func earlierNeedsYou(t *testing.T, d dbtest.DB) {
	t.Helper()
	rename := regexp.MustCompile(`\b(proposal_asker|bot_update_proposal_groups|needs_you)\b`)
	for _, def := range []struct{ file, from, to string }{
		{"20261224T1507_bot_proposal_groups_and_askers.sql", "CREATE OR REPLACE FUNCTION proposal_asker(", "\n$$;\n"},
		{"20261224T1507_bot_proposal_groups_and_askers.sql", "CREATE OR REPLACE VIEW bot_update_proposal_groups ", ";\n"},
		{"20261224T1602_bot_message_ack.sql", "CREATE OR REPLACE VIEW needs_you ", ";\n"},
	} {
		b, err := fs.ReadFile(db.MigrationDir(), def.file)
		if err != nil {
			t.Fatal(err)
		}
		_, sql, found := strings.Cut(string(b), def.from)
		sql, _, ends := strings.Cut(sql, def.to)
		if !found || !ends {
			t.Fatalf("%s does not have %q", def.file, def.from)
		}
		sql = strings.ReplaceAll(rename.ReplaceAllString(def.from+sql+def.to, "earlier_$1"), " workflow_run_secrets ", " run_secrets ")
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", def.from, err)
		}
	}
}

// needs_you and bot_update_proposal_groups have the rows, columns, types and values they had before they were
// made quick to plan, for each kind of row, two accounts, and whoever reads: the tables' owner, each
// account's role, and the shared read-only role, which reads no account's. A later migration that means to change
// what they give changes the earlier side here too.
func TestNeedsYouHasTheRowsItHad(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	seedNeedsYou(t, d, 1, "ann-host")
	seedNeedsYou(t, d, 2, "bob-host")
	earlierNeedsYou(t, d)

	for _, view := range []string{"needs_you", "bot_update_proposal_groups"} {
		columns := func(rel string) []string {
			return strings1(t, d.Owner, `SELECT attname || ' ' || format_type(atttypid, atttypmod) || ' ' || attcollation FROM pg_attribute
				WHERE attrelid = '`+rel+`'::regclass AND attnum > 0 ORDER BY attnum`)
		}
		if now, before := columns(view), columns("earlier_"+view); !slices.Equal(now, before) {
			t.Errorf("%s has the columns\n%v\nwant\n%v", view, now, before)
		}
	}

	rows := map[string]int{}
	for _, as := range []struct {
		who      string
		pool     *pgxpool.Pool
		accounts []int64
	}{{"owner", d.Owner, []int64{1, 2}}, {"ann", ann, []int64{1}}, {"bob", bob, []int64{2}}, {"nobody", d.Readonly, []int64{}}} {
		tx, err := as.pool.BeginTx(ctx, pgx.TxOptions{}) // one time for all: now() decides much
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		list := func(sql string) []string {
			t.Helper()
			r, err := tx.Query(ctx, sql)
			if err != nil {
				t.Fatalf("%s: %s: %v", as.who, sql, err)
			}
			out, err := pgx.CollectRows(r, pgx.RowTo[string])
			if err != nil {
				t.Fatalf("%s: %s: %v", as.who, sql, err)
			}
			return out
		}
		for _, view := range []string{"needs_you", "bot_update_proposal_groups"} {
			for _, pair := range [][2]string{{view, "earlier_" + view}, {"earlier_" + view, view}} {
				if only := list(`SELECT to_jsonb(x)::text FROM (SELECT * FROM ` + pair[0] + ` EXCEPT ALL SELECT * FROM ` + pair[1] + `) x`); len(only) > 0 {
					t.Errorf("%s reads %d rows of %s that %s has not:\n%s", as.who, len(only), pair[0], pair[1], strings.Join(only, "\n"))
				}
			}
			var accounts []int64
			if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(DISTINCT account_id ORDER BY account_id), '{}') FROM `+view).Scan(&accounts); err != nil || !slices.Equal(accounts, as.accounts) {
				t.Errorf("%s reads rows of accounts %v in %s (%v), want %v", as.who, accounts, view, err, as.accounts)
			}
		}
		// the order its readers ask for, and their counts
		const order = ` ORDER BY older, asked_at DESC, id LIMIT 200`
		if now, before := list(`SELECT id::text FROM needs_you`+order), list(`SELECT id::text FROM earlier_needs_you`+order); !slices.Equal(now, before) {
			t.Errorf("%s reads them in the order\n%v\nwant\n%v", as.who, now, before)
		}
		for _, where := range []string{"NOT older", "kind = 'proposal'"} {
			if now, before := list(`SELECT count(*)::text FROM needs_you WHERE `+where), list(`SELECT count(*)::text FROM earlier_needs_you WHERE `+where); !slices.Equal(now, before) {
				t.Errorf("%s counts %s where %s, want %s", as.who, now, where, before)
			}
		}
		// who asks, of every proposal, also of a decided one
		const asker = `SELECT p.id::text || to_jsonb(a)::text FROM workflow_proposals p CROSS JOIN LATERAL %sproposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id) a ORDER BY p.id`
		if now, before := list(fmt.Sprintf(asker, "")), list(fmt.Sprintf(asker, "earlier_")); !slices.Equal(now, before) {
			t.Errorf("%s: the askers are\n%s\nwant\n%s", as.who, strings.Join(now, "\n"), strings.Join(before, "\n"))
		}
		if as.who == "ann" {
			for _, sort := range list(`SELECT s FROM needs_you, unnest(ARRAY[kind, CASE WHEN older THEN 'older ' ELSE 'new ' END || kind, 'by ' || asker_kind, 'group of ' || group_count, kind || ': ' || operation || ' ' || action,
				CASE WHEN advice_verdict <> '' THEN 'advice on a ' || kind || ', group of ' || group_count END, CASE WHEN post_id IS NOT NULL THEN 'post about a ' || kind || ', group of ' || group_count END,
				CASE WHEN advice_about_self THEN 'advice about itself' END, CASE WHEN from_primary_bot THEN 'from the primary bot' END, CASE WHEN more_waiting > 0 THEN 'more waiting' END,
				CASE WHEN group_count > 1 AND reason = '' THEN 'reasons differ' WHEN group_count > 1 THEN 'one reason' END]) s WHERE s IS NOT NULL`) {
				rows[sort]++
			}
		}
	}
	// a run that waits on its bot is a row only while that bot has brought it to the owner
	for run, want := range map[string]int{"run a bot shows": 1, "run of a bot": 0} {
		var n int
		if err := ann.QueryRow(ctx, `SELECT count(*) FROM needs_you n JOIN workflow_run_wait_status s ON s.run_id = n.id WHERE n.id = $1::uuid AND NOT s.needs_owner`, seededID(1, run)).Scan(&n); err != nil || n != want {
			t.Errorf("%s has %d rows (%v), want %d", run, n, err, want)
		}
	}
	for _, sort := range []string{
		"new goal", "older goal", "new decision", "older decision", "new proposal", "older proposal", "new permission", "older permission", "new run", "older run",
		"new failed", "older failed", "new topic", "older topic", "by bot", "by run", "by agent", "by claimed", "by unknown", "group of 1", "group of 3", "group of 8",
		"proposal: run decide", "proposal: run preview", "proposal: run review", "proposal: create review", "proposal: update review", "proposal: delete review",
		"proposal: bot_create review", "proposal: bot_delete review", "proposal: bot_unarchive review", "proposal: bot_update preview", "run:  answer", "run:  review",
		"permission:  decide", "permission:  preview", "permission:  review",
		"advice on a proposal, group of 1", "advice on a proposal, group of 3", "advice on a proposal, group of 8", "advice on a permission, group of 1",
		"post about a proposal, group of 1", "post about a proposal, group of 8", "post about a permission, group of 1", "post about a run, group of 1",
		"advice about itself", "from the primary bot", "more waiting", "reasons differ", "one reason",
	} {
		if rows[sort] == 0 {
			t.Errorf("the test has no row of the sort %q: %v", sort, rows)
		}
	}
}

// planNode is a node of EXPLAIN (FORMAT JSON).
type planNode struct {
	Type     string     `json:"Node Type"`
	Function string     `json:"Function Name"`
	Plans    []planNode `json:"Plans"`
}

func (n planNode) each(f func(planNode)) {
	f(n)
	for _, p := range n.Plans {
		p.each(f)
	}
}

// explain is the plan of sql, which it does not run.
func explain(t *testing.T, p *pgxpool.Pool, sql string) planNode {
	t.Helper()
	var raw []byte
	if err := p.QueryRow(ctx, "EXPLAIN (COSTS OFF, FORMAT JSON) "+sql).Scan(&raw); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	var plan []struct{ Plan planNode }
	if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
		t.Fatalf("%s: %v", raw, err)
	}
	return plan[0].Plan
}

// asNew writes d's tables and indexes anew with the rows they have, and measures them. A test's database may be one
// that others had before it: dbtest deletes their rows, but the pages those took stay (no autovacuum runs there),
// and so do the statistics of a table that is empty now. Postgres plans by both, so the same view and rows
// had a plan of up to 25 nodes more after some tests than after others.
func asNew(t *testing.T, d dbtest.DB) {
	t.Helper()
	var tables string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(format('public.%I', relname), ', ' ORDER BY relname) FROM pg_class
		WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{"DELETE FROM pg_statistic", "VACUUM (FULL, ANALYZE) " + tables} {
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
}

// How long Postgres plans needs_you grows with the size of its plan, on every new connection and for every
// page's menu, and on a busy computer it was most of a read that ended in a statement timeout. The limits are a
// tenth (the list) to a fifth over what the plans have now; the view had over three times as many nodes when it
// read bot_update_proposal_groups four times over. Before you raise one, see what is read twice.
func TestNeedsYouIsQuickToPlan(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	// A database that another test has used keeps the pages of the rows it deleted, and Postgres plans for tables of
	// that size, with more nodes. VACUUM cannot take them while a transaction is open in any database of the server
	if _, err := d.Owner.Exec(ctx, `DO $$
		DECLARE t regclass; is_empty boolean; empty text[] := '{}';
		BEGIN
			DELETE FROM settings; -- what the migrations put there would keep accounts, which it refers to, from being emptied
			FOR t IN SELECT oid::regclass FROM pg_class WHERE relkind = 'r' AND relnamespace = 'public'::regnamespace LOOP
				EXECUTE format('SELECT NOT EXISTS (SELECT 1 FROM %s)', t) INTO is_empty;
				IF is_empty THEN empty := empty || t::text; END IF;
			END LOOP;
			PERFORM set_config('session_replication_role', 'replica', true); -- past the triggers of append-only tables, for this statement
			EXECUTE 'TRUNCATE ' || array_to_string(empty, ', ');
		END $$`); err != nil {
		t.Fatal(err)
	}
	_, ann, _ := twoAccounts(t, d)
	seedNeedsYou(t, d, 1, "ann-host")
	asNew(t, d)
	for _, c := range []struct {
		what, sql string
		most      int
	}{
		{"the list", `SELECT * FROM needs_you ORDER BY older, asked_at DESC, id LIMIT 200`, 470},
		{"the menu's count", `SELECT count(*) FROM needs_you WHERE NOT older`, 360},
		{"the menu's count of proposals", `SELECT count(*) FROM needs_you WHERE kind = 'proposal'`, 210},
		{"the groups of bot changes", `SELECT * FROM bot_update_proposal_groups`, 235},
	} {
		nodes := 0
		explain(t, ann, c.sql).each(func(n planNode) {
			nodes++
			// one that Postgres does not take into the plan is planned out of sight, when it runs
			if n.Type == "Function Scan" && slices.Contains([]string{"proposal_asker", "asking_bot", "workflow_run_waits"}, n.Function) {
				t.Errorf("%s: %s is planned apart from the query, so its nodes are not counted", c.what, n.Function)
			}
		})
		t.Logf("%s: %d nodes", c.what, nodes)
		if nodes > c.most {
			t.Errorf("%s has a plan of %d nodes, want at most %d", c.what, nodes, c.most)
		}
	}
}

// Who asks for a proposal is looked up by the ids of the runs its filer works for. It read every run of the
// account for each proposal.
func TestProposalAskerReadsOnlyTheFilersRuns(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, _ := twoAccounts(t, d)
	seedNeedsYou(t, d, 1, "ann-host")
	const runs = 3000
	if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, orchestrator_id, project_agent_id, workspace_id, created_at, updated_at)
		SELECT 1, w.id, 1, 'ann-host', 'Old run ' || n, 'in', 'succeeded', 'old-' || n % 300, 'old-' || n % 300, 'old-' || n % 300, now(), now() FROM (SELECT id FROM workflows LIMIT 1) w, generate_series(1, $1::int) n`, runs); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, "ANALYZE"); err != nil {
		t.Fatal(err)
	}
	const asker = `proposal_asker(p.account_id, p.proposer, p.filed_by_agent_id, p.proposed_by, p.run_id, p.created_at, p.id)`
	for _, sql := range []string{
		`SELECT a.* FROM workflow_proposals p CROSS JOIN LATERAL ` + asker + ` a`,
		`SELECT a.* FROM (SELECT * FROM workflow_proposals ORDER BY created_at DESC LIMIT 200) p CROSS JOIN LATERAL ` + asker + ` a`,
		`SELECT * FROM workflow_proposals_pending`,
	} {
		if read, scans := rowsRead(t, ann, "workflow_runs", sql); read >= runs {
			t.Errorf("%s read %.0f runs, want under %d:\n%s", sql, read, runs, scans)
		}
	}
}
