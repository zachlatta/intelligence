package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// auditMigration puts nine trails in one table, audit.
const auditMigration = "20270101T1021_audit.sql"

// auditTrailRows are rows of each of them as the servers before it wrote them, with what is rare in them: no account, no
// actor, no caller, a name that is not one, a bot's session, a key of a refused launch, a proposal rejected twice.
const auditTrailRows = `
INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_ann'), (2, 'bob', 'x', 'role_bob');
INSERT INTO workflows (id, account_id, name, description, version, created_at, updated_at) VALUES ('10000000-0000-4000-8000-000000000001', 1, 'Task', '', 1, now(), now());
INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at) VALUES (1, '10000000-0000-4000-8000-000000000001', 1, '{"steps":[{"kind":"signoff"}]}', now());
INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, input, step, status, created_at, updated_at)
	VALUES ('20000000-0000-4000-8000-000000000001', 1, '10000000-0000-4000-8000-000000000001', 1, 'host-1', 'Dig', 'x', 0, 'running', now(), now());
INSERT INTO bots (id, account_id, slug, name, provider, model, bg_provider, bg_model) VALUES ('30000000-0000-4000-8000-000000000001', 1, 'fern', 'Fern', 'claude', 'm', 'claude', 'm');
INSERT INTO bot_threads (account_id, bot_id, is_default) VALUES (1, '30000000-0000-4000-8000-000000000001', true);
INSERT INTO bot_turns (id, account_id, bot_id, thread_id, kind, status, host, created_at, finished_at, settled_at)
	SELECT '40000000-0000-4000-8000-000000000001', 1, bot_id, id, 'message', 'succeeded', 'host-1', now(), now(), now() FROM bot_threads;
INSERT INTO agent_approval_tokens (id, account_id, requested_host, requested_agent_id, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at)
	VALUES ('50000000-0000-4000-8000-000000000001', 1, 'host-1', 'agent', 'all', '{launch}', 3600, 'one', now() + interval '1 hour');
INSERT INTO workflow_proposals (id, account_id, proposer, operation, summary, created_at, expires_at, status, reject_reason, withdraw_reason, pre_approval, decided_at) VALUES
	('60000000-0000-4000-8000-000000000001', 1, 'host:host-1', 'run', 'Dig', now(), now() + interval '1 day', 'rejected', 'Still no', '', '', now()),
	('60000000-0000-4000-8000-000000000002', 1, 'host:host-1', 'run', 'Dig', now(), now() + interval '1 day', 'withdrawn', '', 'Not needed', '', now()),
	('60000000-0000-4000-8000-000000000003', 1, 'host:host-1', 'bot_routine_create', 'Water', now(), now() + interval '1 day', 'applied', '', '', 'own_routine', now()),
	('60000000-0000-4000-8000-000000000004', 1, 'host:host-1', 'update', 'Water', now(), now() + interval '1 day', 'undone', '', '', '', now());
INSERT INTO workflow_proposal_reopens (proposal_id, actor, rejected_at, reopened_at) VALUES ('60000000-0000-4000-8000-000000000001', 'reviewer', '2026-12-20 10:00Z', '2026-12-20 11:00Z');
INSERT INTO workflow_run_secrets (id, run_id, account_id, name, source) VALUES ('70000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000001', 1, 'API_KEY', 'launch');
INSERT INTO secret_catalog (account_id, name, engine, vault_item_id, sensitivity) VALUES (1, 'pdw', 'pdw', '', 'low');
INSERT INTO secret_broker_roots (account_id, name, sealed, updated_at) VALUES (1, 'pdw_issuer', '\x01', '2026-12-19 10:00Z');

INSERT INTO audit_events (created_at, account_id, actor_kind, actor_id, action, object_type, object_id, result, summary, deleted_counts, session_id, device, client_addr) VALUES
	('2026-12-20 10:00Z', 1, 'browser', 'ann', 'host.remove', 'host', 'host-9', 'done', '{"name": "Nine", "before": {"n": 1.50}, "none": null}', '{"transcripts": 3}', '80000000-0000-4000-8000-000000000001', 'Chrome on Mac', '192.0.2.1'),
	('2026-12-20 10:00Z', 1, 'agent_token', 't', 'bot.update', 'bot', 'b', 'done', '{"agent_id": "agent-1", "name": "B"}', '{}', NULL, '', '192.0.2.2'),
	('2026-12-20 10:01Z', 1, 'agent_token', 't', 'host.command', 'host', 'host-1', 'done', '{"agent_id": "the-agent-it-is-for", "kind": "send_message"}', '{}', NULL, '', ''),
	('2026-12-20 10:02Z', 1, 'agent_token', 't', 'bot.update', 'bot', 'b', 'done', '{"agent_id": null}', '{}', NULL, 'Phone', ''),
	('2026-12-20 10:03Z', NULL, 'anonymous', '', 'session.sign_in', 'session', '', 'refused', '{"reason": "bad_credentials"}', '{}', NULL, '', '192.0.2.3'),
	('2026-12-20 10:04Z', NULL, 'server', '', 'server_cleanup.prune_request_timings', 'server_cleanup', 'prune_request_timings', 'done', '{}', '{"http_requests": 7}', NULL, '', ''),
	('infinity', 1, 'browser', 'ann', 'spending_limit.clear', 'spending_limit', 'devbox_max_active', 'done', '{"limit": "active", "before": {"count": 3, "in_force_count": 3}, "after": {"count": null, "in_force_count": 1}, "server_count": 1}', '{}', NULL, '', ''),
	('2026-12-20 10:05Z', 1, 'browser', 'ann', 'agent_token.approve', 'agent_token', '50000000-0000-4000-8000-000000000001', 'done', '{"via": "mcp_card"}', '{}', NULL, '', ''),
	('2026-12-20 10:06Z', 2, 'browser', 'bob', 'bot.create', 'bot', 'c', 'done', '{}', '{}', NULL, '', '');

INSERT INTO agent_approval_token_uses (token_id, account_id, run_id, action, agent_id, at, allowed, refusal, workflow_id, idempotency_key, request_hash, bot_id, bot_turn_id, proposal_id) VALUES
	('50000000-0000-4000-8000-000000000001', 1, '20000000-0000-4000-8000-000000000001', 'launch', 'agent', '2026-12-20 10:00Z', true, '', '10000000-0000-4000-8000-000000000001', 'k:1', 'ab12', NULL, '40000000-0000-4000-8000-000000000001', '60000000-0000-4000-8000-000000000001'),
	('50000000-0000-4000-8000-000000000001', 1, NULL, 'launch', '', '2026-12-20 10:00Z', false, 'no such workflow in this account', NULL, 'k:1', '', NULL, NULL, NULL),
	('50000000-0000-4000-8000-000000000001', 1, NULL, 'launch', '', '2026-12-20 10:00Z', false, 'no such workflow in this account', NULL, 'k:1', '', NULL, NULL, NULL),
	('50000000-0000-4000-8000-000000000001', 1, NULL, 'bot_update', 'agent', '2026-12-20 10:01Z', true, '', NULL, '', '', '30000000-0000-4000-8000-000000000001', NULL, NULL),
	('50000000-0000-4000-8000-000000000001', 1, NULL, 'proposal-reject', 'agent', '2026-12-20 10:02Z', true, '', '10000000-0000-4000-8000-000000000001', '', '', NULL, NULL, '60000000-0000-4000-8000-000000000001'),
	('50000000-0000-4000-8000-000000000001', 1, NULL, 'create', 'agent', '2026-12-20 10:03Z', true, '', '10000000-0000-4000-8000-000000000001', 'k:1', 'cd34', NULL, NULL, NULL);

INSERT INTO agent_token_inline_attempts (token_id, account_id, action, outcome, detail, at) VALUES
	('50000000-0000-4000-8000-000000000001', 1, 'approve', 'bad_password', '', now()), ('50000000-0000-4000-8000-000000000001', 1, 'deny', 'denied', '', now()),
	('50000000-0000-4000-8000-000000000001', 1, 'approve', 'refused', 'it changed', now());
INSERT INTO signoff_inline_attempts (run_id, account_id, ask_event_id, action, outcome, detail, at) VALUES
	('20000000-0000-4000-8000-000000000001', 1, 7, 'approve', 'bad_password', '', now()), ('20000000-0000-4000-8000-000000000001', 1, NULL, 'reply', 'replied', '', now()),
	('20000000-0000-4000-8000-000000000001', 1, 7, 'approve', 'locked', 'too many wrong passwords', now() - interval '1 day');

INSERT INTO devbox_spend_limit_changes (account_id, limit_name, old_usd, new_usd, server_usd, changed_by, changed_at, caller) VALUES
	(1, 'monthly', NULL, 25, 75.1, 'ann', '2026-12-20 10:00Z', NULL), (1, 'box', 0.1, NULL, 5, 'ann', '2026-12-20 10:01Z', '{"kind": "browser", "id": "", "device": "Chrome on Mac"}'),
	(1, 'monthly', 25, 1e-7, 75.1, 'ann', '2026-12-20 10:02Z', '{"kind": "host_key", "id": "host-1"}');

INSERT INTO secret_events (account_id, at, kind, run_id, run_credential_id, derived_credential_id, host, container_id, secret_name, delivery, destination, use_count, first_use_at, last_use_at, detail, caller) VALUES
	(1, '2026-12-20 10:00Z', 'mint', '20000000-0000-4000-8000-000000000001', '90000000-0000-4000-8000-000000000001', '90000000-0000-4000-8000-000000000002', 'host-1', 'c1', 'pdw', 'proxy', '', 1, NULL, NULL, 'no principal (the issuer may not assert it)', NULL),
	(1, '2026-12-20 10:01Z', 'mint', NULL, '90000000-0000-4000-8000-000000000001', NULL, 'host-1', '', '', '', '', 1, NULL, NULL, 'run credential', '{"kind": "host_key", "id": "host-1", "client_addr": "192.0.2.1"}'),
	(1, '2026-12-20 10:02Z', 'proxy_use', NULL, NULL, NULL, '', '', 'acme/KEY', 'proxy', 'api.example.com', 12, '2026-12-20 09:00Z', 'infinity', '', NULL),
	(1, '2026-12-20 10:03Z', 'revoke', NULL, NULL, '90000000-0000-4000-8000-000000000002', 'host-1', '', '', '', '', 1, NULL, NULL, 'gateway token: run gateway revoke', NULL),
	(1, '2026-12-20 10:04Z', 'revoke', NULL, NULL, NULL, 'host-1', '', '', '', '', 1, NULL, NULL, 'lease expired', NULL),
	(1, '2026-12-20 10:05Z', 'deny', NULL, NULL, NULL, 'host-1', 'c1', 'acme/KEY', 'proxy', '', 1, NULL, NULL, 'not granted', NULL);

INSERT INTO secret_policy_events (account_id, at, actor, action, grant_id, scope, detail, caller)
	SELECT 1, '2026-12-20 10:00Z', a.actor, a.action, '90000000-0000-4000-8000-000000000003', 'every V2 workflow', a.detail::jsonb, a.caller::jsonb FROM (VALUES
	('ann', 'standing_read_enabled', '{"kept": [], "transitioned": ["x"]}', '{"kind": "browser", "id": "ann", "session_id": "80000000-0000-4000-8000-000000000001"}'), ('account:ann', 'grant_superseded', '{}', NULL),
	('ann', 'grant_restored', '{}', NULL), ('ann', 'standing_full_revoked', '{}', NULL)) a(actor, action, detail, caller);

INSERT INTO workflow_proposal_events (proposal_id, account_id, kind, actor, actor_agent_id, agent_token_id, bot_id, bot_turn_id, revision, reason, on_behalf_of, at, caller) VALUES
	('60000000-0000-4000-8000-000000000001', 1, 'rejected', 'account:ann', '', NULL, NULL, NULL, NULL, 'Not now', false, '2026-12-20 10:00Z', '{"kind": "browser", "id": "ann", "via": "bots_chat", "bot_group": {"members": ["a"], "selected": {"a": 1}}}'),
	('60000000-0000-4000-8000-000000000001', 1, 'reopened', 'reviewer', '', NULL, NULL, NULL, NULL, '', false, '2026-12-20 11:00Z', NULL),
	('60000000-0000-4000-8000-000000000001', 1, 'rejected', '', 'agent', '50000000-0000-4000-8000-000000000001', NULL, NULL, 1, 'Still no', true, '2026-12-20 12:00Z', NULL),
	('60000000-0000-4000-8000-000000000002', 1, 'edited', 'mcp:m1', '', NULL, NULL, NULL, 2, '', false, '2026-12-20 10:00Z', NULL),
	('60000000-0000-4000-8000-000000000002', 1, 'withdrawn', 'host:host-1', '', NULL, NULL, NULL, 2, 'Not needed', false, '2026-12-20 10:00Z', '{"kind": "host_key", "id": "host-1"}'),
	('60000000-0000-4000-8000-000000000003', 1, 'approved', 'bot:fern', 'agent', NULL, '30000000-0000-4000-8000-000000000001', '40000000-0000-4000-8000-000000000001', 1, 'Approved in advance: a bot may change its own routines', true, '2026-12-20 10:00Z', NULL),
	('60000000-0000-4000-8000-000000000004', 1, 'approved', '', '', NULL, NULL, NULL, NULL, '', false, '2026-12-20 10:00Z', '{"kind": "browser", "id": "ann"}'),
	('60000000-0000-4000-8000-000000000004', 1, 'undone', 'account:ann', '', NULL, NULL, NULL, NULL, '', false, '2026-12-20 10:01Z', '{"kind": "browser", "id": "ann", "via": "mcp_card"}');

INSERT INTO workflow_run_secret_fetches (secret_id, run_id, account_id, host, at) VALUES ('70000000-0000-4000-8000-000000000001', '20000000-0000-4000-8000-000000000001', 1, 'host-1', '2026-12-20 10:00Z');
`

// auditReads are what reads the trails, in the order that the pages have them.
var auditReads = map[string]string{
	"audit_log":                  `SELECT jsonb_agg(to_jsonb(x) ORDER BY created_at DESC, event_id DESC) FROM audit_log x`,
	"approval_decisions":         `SELECT jsonb_agg(to_jsonb(x) ORDER BY decided_at, kind, decision) FROM approval_decisions x`,
	"devbox_spend_limit_history": `SELECT jsonb_agg(to_jsonb(x) ORDER BY changed_at DESC) FROM devbox_spend_limit_history x`,
	"pdw_standing_full":          `SELECT jsonb_agg(to_jsonb(x) || to_jsonb(f)) FROM pdw_standing_read x JOIN pdw_standing_full f USING (account_id)`,
}

// Every row of the nine trails is in audit when the server is upgraded, and everything that read them reads the same.
func TestTheOldTrailsAreInAudit(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, auditMigration)
	text := func(q string) string {
		t.Helper()
		var s *string
		if err := d.Owner.QueryRow(ctx, q).Scan(&s); err != nil {
			t.Fatalf("%.80s: %v", q, err)
		}
		if s == nil {
			return ""
		}
		return *s
	}
	if _, err := d.Owner.Exec(ctx, auditTrailRows); err != nil {
		t.Fatal(err)
	}
	before := map[string]string{}
	for name, q := range auditReads {
		if before[name] = text(`SELECT (` + q + `)::text`); before[name] == "" {
			t.Fatalf("%s is empty, so it shows nothing", name)
		}
	}
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	for name, q := range auditReads {
		if got := text(`SELECT (` + q + `)::text`); got != before[name] {
			t.Errorf("%s was\n%s\nand is\n%s", name, before[name], got)
		}
	}
	if got := text(`SELECT concat_ws(' ', count(*) FILTER (WHERE data->>'outcome' = 'bad_password'), count(*)) FROM audit WHERE action = 'request.password_try'`); got != "2 6" {
		t.Errorf("wrong passwords and tries: %s, want 2 6 of the two trails", got)
	}
	if got := text(`SELECT concat_ws(' ', action, object_id, run_id, host, actor_kind) FROM audit WHERE action = 'run.secret_fetched'`); got != "run.secret_fetched 70000000-0000-4000-8000-000000000001 20000000-0000-4000-8000-000000000001 host-1 host_key" {
		t.Errorf("the fetched secret is %s", got)
	}
	// An allowed launch keeps its key, by its SHA-256, and a refused one never had it.
	const key = "3263756b4d55dcaf00c0a58fbfd5e9b5ff78267c6dc3cd9445fb3a9fbd9bab10" // k:1
	if got := text(`SELECT string_agg(dedupe_key, ' ' ORDER BY id) FROM audit`); got != "50000000-0000-4000-8000-000000000001:launch:"+key+" 50000000-0000-4000-8000-000000000001:create:"+key {
		t.Errorf("the keys are %s", got)
	}
	// Words that a person or an agent wrote stay where they can be hidden.
	if got := text(`SELECT concat_ws('|', (SELECT count(*) FROM audit WHERE audit::text ~ 'Not now|Still no|Not needed'),
		(SELECT string_agg(reject_reason, ',') FROM workflow_proposal_reopens))`); got != "0|Not now" {
		t.Errorf("the reasons: %s", got)
	}
	// What is written next comes after all of them, and no id of a trail is taken twice.
	if got := text(`INSERT INTO audit (account_id, action, actor_kind, object_kind) VALUES (1, 'bot.create', 'browser', 'bot') RETURNING (id > 1000000)::text`); got != "true" {
		t.Error("the next id is not past the old ones")
	}
	// A copy that changes is none: what the trails were about may go without them.
	if _, err := d.Owner.Exec(ctx, `DELETE FROM workflow_runs; DELETE FROM agent_approval_tokens`); err != nil {
		t.Fatal(err)
	}
	if got := text(`SELECT concat_ws(' ', (SELECT count(run_id) FROM agent_approval_token_uses), (SELECT count(*) FROM signoff_inline_attempts), (SELECT count(*) FROM workflow_run_secret_fetches))`); got != "1 3 1" {
		t.Errorf("the frozen trails have %s rows, want 1 3 1", got)
	}
}

// What a trail quotes of a request, a note or a reason of the owner's is not copied, as no row of audit can be mended:
// the sentence around it is, and the pages that list it go on.
func TestTheAuditCopyLeavesOutWhatTheTrailsQuote(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, auditMigration)
	if _, err := d.Owner.Exec(ctx, auditTrailRows+`
UPDATE agent_approval_tokens SET decision_note = 'Secret note';
INSERT INTO agent_token_inline_attempts (token_id, account_id, action, outcome, detail, at) VALUES ('50000000-0000-4000-8000-000000000001', 1, 'approve', 'approved', 'Secret note', now());
INSERT INTO repo_queue_events (account_id, repo, at, kind, actor, text) VALUES
	(1, 'github.com/acme/app', now(), 'settings', 'account:ann', 'Owner confirmed senders stopped for lease 00000000-0000-4000-8000-000000000001 at abc123. Secret why (the branch had it)'),
	(1, 'github.com/acme/app', now(), 'settings', 'account:ann', 'resolved by owner: commit abc123 is on main (Secret why)');
INSERT INTO audit_events (account_id, actor_kind, actor_id, action, object_type, object_id, result, summary)
	SELECT 1, 'browser', 'ann', 'merge_queue.resolve_lease', 'merge_queue', repo, 'done', jsonb_build_object('by', actor, 'resolution', text) FROM repo_queue_events ORDER BY id;
INSERT INTO agent_approval_token_uses (token_id, account_id, at, action, allowed, refusal, idempotency_key)
	SELECT '50000000-0000-4000-8000-000000000001', 1, now(), u.action, false, u.refusal, 'the Secret key' FROM (VALUES
	('launch', 'this agent approval token launches only in /w/app, not https://deploy:Secret' || '@git.example.com/acme/app.git'),
	('launch', 'requested repository /w/Secret is not reported on host host-1; it reports: /w/app'),
	('reply', 'this run is not waiting for a reply (running)'),
	('approve', 'run 1234 (the Secret title) itself waits on this run, so neither would land: approve this one with no hold'),
	('approve', 'ERROR: invalid input syntax for type uuid: "Secret" (SQLSTATE 22P02)'),
	('launch', E'no run was launched: another turn of yours has this request.\n- you launched run 1234 ("Secret")'),
	('launch', 'a sentence that nobody knows, with a Secret'),
	('the Secret', 'a token alone files only changes to a bot''s routines, a model group or a provider''s plan, not "the Secret": propose it with the host''s key too (X-Intelligence-Agent-Token)'),
	('', 'a token alone files only changes to a bot''s routines, a model group or a provider''s plan, not "": propose it with the host''s key too (X-Intelligence-Agent-Token)')) u(action, refusal)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(l.action || ' ' || (summary->>'refusal'), E'\n' ORDER BY a.id) || E'\n' || (SELECT string_agg(summary->>'resolution', E'\n' ORDER BY event_id) FROM audit_log WHERE summary ? 'resolution')
		FROM audit_log l JOIN audit a ON a.data->>'old_id' = substr(l.event_id, 27) AND a.action = 'grant.use' WHERE source = 'agent_approval_token_uses' AND (a.data->>'old_id')::int > 6`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := `agent_token.use.launch this agent approval token launches only in …, not …
agent_token.use.launch requested repository … is not reported on host …
agent_token.use.reply this run is not waiting for a reply (running)
agent_token.use.approve run … itself waits on this run, so neither would land: approve this one with no hold
agent_token.use.approve the database refused it (SQLSTATE 22P02)
agent_token.use.launch no run was launched: another turn of yours has this request. …
agent_token.use.launch the answer said why: it may quote what was asked, so it is not kept
agent_token.use.propose a token alone files only changes to a bot's routines, a model group or a provider's plan, not "…"
agent_token.use.propose a token alone files only changes to a bot's routines, a model group or a provider's plan, not "…"
Owner confirmed senders stopped for lease 00000000-0000-4000-8000-000000000001 at abc123. …
resolved by owner: commit abc123 is on main …`; got != want {
		t.Errorf("the log has\n%s\nwant\n%s", got, want)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT concat_ws(' ', count(*) FILTER (WHERE strpos(a::text, 'Secret') > 0), count(*) FILTER (WHERE data ? 'detail' AND data->>'outcome' = 'approved')) FROM audit a`).Scan(&got); err != nil || got != "0 0" {
		t.Errorf("rows of audit with what someone wrote: %s (%v)", got, err)
	}
}

// A reason that the proposal does not have would be lost: the migration stops, and leaves all as it was.
func TestTheAuditCopyStopsRatherThanLose(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, auditMigration)
	if _, err := d.Owner.Exec(ctx, auditTrailRows+`UPDATE workflow_proposals SET withdraw_reason = 'Another' WHERE status = 'withdrawn'`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, d.Owner); err == nil || !strings.Contains(err.Error(), "1 of the reasons in workflow_proposal_events") {
		t.Fatalf("the migration: %v", err)
	}
	var made bool
	if err := d.Owner.QueryRow(ctx, `SELECT to_regclass('audit') IS NOT NULL`).Scan(&made); err != nil || made {
		t.Errorf("audit is there after all: %v %v", made, err)
	}
}

// The use of a token names one of Intelligence's permissions, whoever writes the row.
func TestAUseWithoutAPermissionIsNoRow(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	for _, permission := range []string{"NULL", "''", "'the password is hunter2'"} {
		if _, err := d.Owner.Exec(ctx, `INSERT INTO audit (action, actor_kind, permission) VALUES ('grant.use', 'agent_token', `+permission+`)`); err == nil || !strings.Contains(err.Error(), "audit_permission_check") {
			t.Errorf("a use with the permission %s: %v", permission, err)
		}
	}
}

// The secret broker that runs when the server is upgraded goes on writing secret_events, as its own role: each row is in
// audit at once, as its next release writes it itself.
func TestTheBrokersRowsComeOver(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	twoAccounts(t, d)
	b := brokerPool(t, d)
	if _, err := b.Exec(ctx, `INSERT INTO secret_events (account_id, at, kind, host, secret_name, delivery, detail) VALUES
		(1, '2026-12-20 10:00Z', 'fetch', 'host-1', 'acme/KEY', 'proxy', 'lease'), (1, '2026-12-20 10:01Z', 'revoke', 'host-1', 'acme/KEY', 'proxy', 'lease expired'),
		(1, '2026-12-20 10:02Z', 'deny', 'host-1', 'acme/KEY', 'proxy', 'not granted')`); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := d.Owner.QueryRow(ctx, `SELECT string_agg(concat_ws(' ', action, result, actor_kind, actor_id, object_kind, object_id, host, data - 'old_id'), E'\n' ORDER BY at) FROM audit`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := `secret.fetch done host_key host-1 secret acme/KEY host-1 {"detail": "lease", "delivery": "proxy"}
secret.revoke done server  secret acme/KEY host-1 {"detail": "lease expired", "delivery": "proxy"}
secret.deny refused host_key host-1 secret acme/KEY host-1 {"detail": "not granted", "delivery": "proxy"}`; got != want {
		t.Errorf("audit has\n%s\nwant\n%s", got, want)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FILTER (WHERE event_id = 'secret_events:' || e.id) || ' of ' || count(*) FROM audit_log JOIN secret_events e ON e.at = created_at`).Scan(&got); err != nil || got != "3 of 3" {
		t.Errorf("audit_log names %s by the ids of secret_events (%v)", got, err)
	}
}
