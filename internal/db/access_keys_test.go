package db_test

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const accessKeysMigration = "_access_keys.sql"

// movedKeys compares what the release put aside with what it became. Each old row that is missing, or differs in what no later use changes, is an
// answer. It can be asked of a server that goes on: a token that was used, ended or thrown away since is none.
const movedKeys = `SELECT what, id FROM (
	SELECT 'session' AS what, o.id FROM old_sessions o LEFT JOIN credentials n ON n.id = o.id AND n.kind = 'session'
		AND (n.account_id, encode(n.token_hash, 'hex'), n.created_at, n.expires_at, n.state->>'user_agent', n.state->>'path', n.state->>'ip') = (o.account_id, o.token_hash, o.created_at, o.expires_at, o.user_agent, o.created_from_path, o.client_ip)
		WHERE o.kind = 'browser' AND o.expires_at > now() AND n.id IS NULL AND NOT EXISTS (SELECT 1 FROM audit a WHERE a.account_id = o.account_id AND (a.action IN ('session.sign_out', 'session.revoke') AND a.object_id = o.id::text OR a.action = 'session.revoke_all' AND a.at > o.created_at))
	UNION ALL SELECT 'mcp', o.id FROM old_mcp_tokens o LEFT JOIN credentials n ON n.id = o.id AND n.kind = 'mcp'
		AND (n.account_id, encode(n.token_hash, 'hex'), n.created_at, n.expires_at) = (o.account_id, o.token_hash, o.created_at, o.expires_at)
		WHERE n.id IS NULL AND NOT EXISTS (SELECT 1 FROM audit a WHERE a.account_id = o.account_id AND (a.action = 'mcp_token.revoke' AND a.object_id = o.id::text OR a.action = 'account.password_change' AND a.at > o.created_at))
	UNION ALL SELECT 'sql', o.id FROM old_sql_read_tokens o LEFT JOIN credentials n ON n.id = o.id AND n.kind = 'sql'
		AND (n.account_id, encode(n.token_hash, 'hex'), n.name, n.prefix, n.created_at, n.expires_at) = (o.account_id, o.token_hash, o.name, o.token_prefix, o.created_at, o.expires_at)
		AND n.last_used_at IS NOT DISTINCT FROM greatest(n.last_used_at, o.last_used_at) AND (o.revoked_at IS NULL OR n.revoked_at = o.revoked_at) WHERE n.id IS NULL
	UNION ALL SELECT 'workflow', o.id FROM old_workflow_api_keys o LEFT JOIN credentials n ON n.id = o.id AND n.kind = 'workflow'
		AND (n.account_id, encode(n.token_hash, 'hex'), n.owner_kind, n.owner_id, n.name, n.prefix, n.created_at) = (o.account_id, o.key_hash, 'workflow', o.workflow_id, o.name, o.key_prefix, o.created_at)
		AND n.last_used_at IS NOT DISTINCT FROM greatest(n.last_used_at, o.last_used_at) AND (o.revoked_at IS NULL OR n.revoked_at = o.revoked_at) WHERE n.id IS NULL
	UNION ALL SELECT 'bot_alert', o.id FROM old_bot_alert_keys o LEFT JOIN credentials n ON n.id = o.id AND n.kind = 'bot_alert'
		AND (n.account_id, encode(n.token_hash, 'hex'), n.owner_kind, n.owner_id, n.name, n.prefix, n.created_at, n.expires_at) = (o.account_id, o.key_hash, 'bot', o.bot_id, o.device_name, o.key_prefix, o.created_at, o.expires_at)
		AND n.last_used_at IS NOT DISTINCT FROM greatest(n.last_used_at, o.last_used_at) AND (o.revoked_at IS NULL OR n.revoked_at = o.revoked_at) WHERE n.id IS NULL
	UNION ALL SELECT 'enrollment', o.id FROM old_host_enrollments o LEFT JOIN credentials n ON n.id = o.id AND n.kind = 'enrollment'
		AND (encode(n.token_hash, 'hex'), n.host, n.state->>'secret', n.created_at, n.expires_at) = (o.code_hash, o.host, o.secret_hash, o.created_at, o.expires_at)
		WHERE o.expires_at > now() AND n.id IS NULL
	UNION ALL SELECT 'host_pdw', o.id FROM old_host_pdw_tokens o LEFT JOIN credentials n ON n.id = o.id AND n.kind = 'host_pdw'
		AND (n.account_id, n.host, n.name, n.sealed, n.created_at, n.expires_at, coalesce(extract(epoch FROM n.idle_timeout), 0), n.state->>'token_id') = (o.account_id, o.host, o.client_name, o.sealed, o.issued_at, o.expires_at, o.idle_timeout_s, o.token_id)
		AND n.token_hash IS NOT DISTINCT FROM o.access_hash AND (o.revoked_at IS NULL OR n.revoked_at = o.revoked_at) AND (o.remote_revoked_at IS NULL OR (n.state->>'remote_revoked_at')::timestamptz = o.remote_revoked_at) WHERE n.id IS NULL
	UNION ALL SELECT 'run_secret', o.id FROM old_workflow_run_secrets o LEFT JOIN run_secrets n ON n.id = o.id
		AND (n.account_id, n.run_id, n.position, n.name, n.note, n.username, n.multiline, n.created_at, n.ask_event_id IS NULL) = (o.account_id, o.run_id, o.position, o.name, o.purpose, o.username, o.multiline, o.created_at, o.source = 'launch')
		AND (o.status = 'pending' OR (n.created_by, n.stored_at, n.expires_at) IS NOT DISTINCT FROM (o.stored_by, o.stored_at, o.expires_at))
		AND (o.status IN ('pending', 'stored') OR (n.status, n.purged_at, n.purge_reason) IS NOT DISTINCT FROM (o.status, o.purged_at, o.purge_reason)) WHERE n.id IS NULL) x`

// oldKeys are rows of every kind and state in the tables as they were, with what is odd in them: an empty text, a quote, a key that nobody used,
// a PDW token from before its key's hash was kept, an idle time of zero, a session of the kind that the server no longer takes.
const oldKeys = `
INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'ann_reader'), (2, 'bob', 'x', 'bob_reader');
INSERT INTO hosts (name, last_seen) VALUES ('host-1', now());
INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('host-1', 1, 'x', now());
INSERT INTO bots (id, account_id, slug, name, provider, model, bg_provider, bg_model) VALUES (md5('bot')::uuid, 1, 'helper', 'Helper', 'claude', 'm', 'claude', 'm');
INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES (md5('flow')::uuid, 1, 'Task', 1, now(), now());
INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES (md5('flow')::uuid, 1, 1, '{"steps": [{"id": "a", "title": "A"}]}', now());
INSERT INTO workflow_api_keys (id, account_id, workflow_id, name, key_prefix, key_hash, created_at, last_used_at, revoked_at)
	SELECT md5('key' || i)::uuid, 1, md5('flow')::uuid, CASE i WHEN 1 THEN '' ELSE 'key ' || i END, 'iwfk_', encode(sha256(('w' || i)::bytea), 'hex'), now() - i * interval '1 day', CASE WHEN i > 1 THEN now() END, CASE i WHEN 3 THEN now() END FROM generate_series(1, 3) i;
INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, title, input, status, note, created_at, updated_at, api_key_id)
	SELECT md5('run' || s)::uuid, 1, md5('flow')::uuid, 1, 'host-1', s, 'Go', s, 'Which?', now() - interval '1 hour', now(), md5('key2')::uuid FROM unnest('{running,waiting,succeeded}'::text[]) s;
INSERT INTO workflow_run_events (run_id, account_id, at, kind, text, api_key_id) SELECT id, 1, now(), 'ask', 'Which?', md5('key2')::uuid FROM workflow_runs;
INSERT INTO workflow_run_secrets (id, run_id, account_id, ask_event_id, source, position, name, purpose, username, multiline, inferred, status, ciphertext, stored_by, stored_at, expires_at, purged_at, purge_reason)
	SELECT md5(r.status || s)::uuid, r.id, 1, CASE WHEN s <> 'launch' THEN e.id END, CASE s WHEN 'launch' THEN 'launch' ELSE 'ask' END, length(s), s || ' "key"', CASE s WHEN 'launch' THEN '' ELSE 'to sign in' END, '', s = 'stored', s = 'pending',
		CASE s WHEN 'launch' THEN 'dismissed' ELSE s END, CASE s WHEN 'stored' THEN '\x0102'::bytea END, CASE WHEN s IN ('stored', 'purged') THEN 'ann' ELSE '' END,
		CASE WHEN s IN ('stored', 'purged') THEN now() END, CASE WHEN s IN ('stored', 'purged') THEN now() + interval '7 days' END, CASE s WHEN 'purged' THEN now() END, CASE s WHEN 'purged' THEN 'deleted' ELSE '' END
	FROM workflow_runs r JOIN workflow_run_events e ON e.run_id = r.id, unnest('{pending,stored,dismissed,purged,launch}'::text[]) s WHERE r.status <> 'succeeded';
INSERT INTO audit (account_id, action, actor_kind, object_kind, object_id, run_id, host) SELECT 1, 'run.secret_fetched', 'host_key', 'run_secret', id, run_id, 'host-1' FROM workflow_run_secrets WHERE status = 'stored';
INSERT INTO sessions (token_hash, account_id, created_at, expires_at, last_seen_at, user_agent, created_from_path, kind, client_ip)
	SELECT encode(sha256(('s' || i)::bytea), 'hex'), 1 + i % 2, now() - interval '5 days', now() + (i - 2) * interval '1 day', now() - i * interval '1 hour', CASE i WHEN 3 THEN '' ELSE 'Mozilla "ü" \ ' || i END, CASE i WHEN 3 THEN '' ELSE '/bots' END,
		CASE i WHEN 5 THEN 'embed' ELSE 'browser' END, CASE i WHEN 3 THEN '' ELSE '::1' END FROM generate_series(1, 5) i;
INSERT INTO mcp_tokens (token_hash, account_id, created_at, expires_at) SELECT encode(sha256(('m' || i)::bytea), 'hex'), i, now(), now() + (i - 1) * interval '1 day' FROM generate_series(1, 2) i;
INSERT INTO sql_read_tokens (account_id, name, token_prefix, token_hash, expires_at, last_used_at, revoked_at)
	SELECT 1, 'warehouse ' || i, 'isql_', encode(sha256(('q' || i)::bytea), 'hex'), now() + interval '90 days', CASE WHEN i > 1 THEN now() END, CASE i WHEN 3 THEN now() END FROM generate_series(1, 3) i;
INSERT INTO bot_alert_keys (id, account_id, bot_id, device_name, key_prefix, key_hash, expires_at, last_used_at, revoked_at)
	SELECT md5('alert' || i)::uuid, 1, md5('bot')::uuid, 'doorbell ' || i, 'ibak_', encode(sha256(('a' || i)::bytea), 'hex'), now() + interval '1 year', CASE i WHEN 1 THEN now() END, CASE i WHEN 2 THEN now() END FROM generate_series(1, 2) i;
INSERT INTO notices (account_id, kind, bot_id, title, urgency, status, sent_at, dedupe_key) VALUES (1, 'bot_alert', md5('bot')::uuid, 'Ring', 'urgent', 'sent', now(), 'device:' || md5('alert1')::uuid || ':evt-1');
INSERT INTO host_enrollments (host, code_hash, secret_hash, created_at, expires_at, account_id, claimed_at)
	VALUES ('new-1', encode(sha256('c1'), 'hex'), encode(sha256('x1'), 'hex'), now(), now() + interval '1 hour', NULL, NULL), ('new-2', encode(sha256('c2'), 'hex'), encode(sha256('x2'), 'hex'), now(), now() + interval '1 hour', 1, now());
INSERT INTO host_pdw_tokens (account_id, host, token_id, client_name, sealed, issued_at, expires_at, idle_timeout_s, last_synced_at, syncs, revoked_at, revoke_reason, remote_revoked_at, remote_error, access_hash, last_used_at) VALUES
	(1, 'host-1', 'tok1', 'run-1', '\x01', now() - interval '2 hours', now() + interval '1 day', 3600, now(), 7, NULL, '', NULL, '', sha256('p1'), now()),
	(1, 'host-1', 'tok2', 'run-1', '\x02', now() - interval '3 hours', now() + interval '1 day', 0, NULL, 0, now(), 'rotated', NULL, 'PDW: "down"', NULL, NULL),
	(1, 'gone', 'tok3', 'run-2', '\x03', now() - interval '2 days', now() - interval '1 day', 300, now() - interval '2 days', 1, now() - interval '1 day', 'expired', now() - interval '1 day', '', sha256('p3'), NULL);
`

// moveAccessKeys makes a database from before the release what the release leaves, and nothing that comes later.
func moveAccessKeys(t *testing.T, d dbtest.DB) error {
	t.Helper()
	return db.MigrateAlone(ctx, d.Owner, accessKeysMigrations(t))
}

func accessKeysMigrations(t *testing.T) fstest.MapFS {
	t.Helper()
	files := shippedMigrations(t, "")
	names := slices.Sorted(maps.Keys(files))
	i := slices.IndexFunc(names, func(n string) bool { return strings.HasSuffix(n, accessKeysMigration) })
	for _, later := range names[i+1:] {
		delete(files, later)
	}
	return files
}

func query[T any](t *testing.T, p *pgxpool.Pool, q string, args ...any) []T {
	t.Helper()
	rows, err := p.Query(ctx, q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[T])
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

func TestAccessKeysMoveAsTheyAre(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, accessKeysMigration)
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%.120s: %v", sql, err)
		}
	}
	exec(oldKeys)
	// What a page reads of them through a view or a function is the same before and after.
	const shown = `SELECT to_jsonb(v)::text FROM needs_you_candidates v
		UNION ALL SELECT to_jsonb(v)::text FROM workflow_runs_in_flight v
		UNION ALL SELECT to_jsonb(v)::text FROM workflow_graph_nodes v
		UNION ALL SELECT to_jsonb(v)::text FROM workflow_run_waits(NULL) v ORDER BY 1`
	exec(`ALTER DATABASE ` + pgx.Identifier{d.Name}.Sanitize() + ` SET timezone = 'UTC'`)
	before := query[string](t, d.Owner, shown)
	if !strings.Contains(strings.Join(before, "\n"), `key 2`) {
		t.Fatalf("no view shows a key: %v", before)
	}

	if err := moveAccessKeys(t, d); err != nil {
		t.Fatal(err)
	}

	if wrong := query[string](t, d.Owner, `SELECT what || ' ' || id FROM (`+movedKeys+`) y`); len(wrong) != 0 {
		t.Errorf("not copied as they were: %v", wrong)
	}
	if got := query[string](t, d.Owner, `SELECT kind || ' ' || count(*) FROM credentials GROUP BY kind ORDER BY kind`); !slices.Equal(got,
		[]string{"bot_alert 2", "enrollment 2", "host_pdw 3", "mcp 2", "session 4", "sql 3", "workflow 3"}) {
		t.Errorf("credentials holds %v", got)
	}
	if after := query[string](t, d.Owner, shown); !slices.Equal(after, before) {
		t.Errorf("the views show\n%s\nwant\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
	// A query by an old name fails, and /api/sql answers it with this. The three migrations before this one put theirs aside the same way.
	if got := query[string](t, d.Owner, `SELECT relname || ': ' || split_part(obj_description(oid, 'pg_class'), '. ', 1) FROM pg_class WHERE relkind = 'r' AND relname LIKE 'old\_%' ORDER BY relname`); !slices.Equal(got, []string{
		"old_bot_alert_keys: Its rows are in credentials, with kind = 'bot_alert'",
		"old_devbox_images: Its rows are in images, with kind = 'devbox'",
		"old_host_admission_overrides: Its rows are in hosts.limits",
		"old_host_enrollments: Its rows are in credentials, with kind = 'enrollment'",
		"old_host_filesystems: Its rows are in hosts.filesystems, and their minute in hosts.filesystems_at",
		"old_host_gpus: Its rows are in hosts.gpus",
		"old_host_pdw_tokens: Its rows are in credentials, with kind = 'host_pdw'",
		"old_host_probes: Its rows are in hosts.state, under probe",
		"old_host_provider_refusals: Its rows are in hosts.state, under provider_refusals",
		"old_mcp_tokens: Its rows are in credentials, with kind = 'mcp'",
		"old_run_container_cleanups: Its rows are in containers, in cleanup and the columns that start with cleanup_",
		"old_run_containers: Its rows are in containers, with kind = 'run' and current",
		"old_run_environment_tries: Its rows are in containers, with kind = 'try', 'gate' or 'land'",
		"old_runtime_images: Its rows are in images, with kind = 'runtime'",
		"old_saved_setup_build_minutes: Its rows are in containers.state, under mem_minutes, with kind = 'build'",
		"old_saved_setup_builds: Its rows are in containers, with kind = 'build'",
		"old_sessions: Its rows are in credentials, with kind = 'session'",
		"old_sql_read_tokens: Its rows are in credentials, with kind = 'sql'",
		"old_workflow_api_keys: Its rows are in credentials, with kind = 'workflow'",
		"old_workflow_run_secrets: Its rows are in run_secrets",
	}) {
		t.Errorf("the tables put aside say\n%s", strings.Join(got, "\n"))
	}
	for what, q := range map[string]string{
		"values in the copy put aside":             `SELECT count(*) FROM old_workflow_run_secrets WHERE ciphertext IS NOT NULL`,
		"old tables that something can still fill": `SELECT count(*) FROM pg_class WHERE relname IN ('sessions', 'mcp_tokens', 'sql_read_tokens', 'workflow_api_keys', 'bot_alert_keys', 'host_enrollments', 'host_pdw_tokens', 'workflow_run_secrets')`,
		"foreign keys from or to an old table": `SELECT count(*) FROM pg_constraint, unnest('{old_sessions,old_mcp_tokens,old_sql_read_tokens,old_workflow_api_keys,old_bot_alert_keys,old_host_enrollments,old_host_pdw_tokens,old_workflow_run_secrets}'::regclass[]) o
			WHERE contype = 'f' AND o IN (conrelid, confrelid) AND conrelid <> 'bot_alert_deliveries'::regclass`, // a copy itself
		"runs that lost their key": `SELECT count(*) FROM workflow_runs WHERE api_key_id IS NULL`,
		"fetches or alerts that lost theirs": `SELECT 2 - (SELECT count(*) FROM audit f JOIN run_secrets s ON s.id::text = f.object_id WHERE f.action = 'run.secret_fetched')
			+ 1 - (SELECT count(*) FROM notices a JOIN credentials k ON a.dedupe_key = 'device:' || k.id || ':evt-1')`,
	} {
		if n := query[int](t, d.Owner, q); n[0] != 0 {
			t.Errorf("%d %s", n[0], what)
		}
	}
	// A run that ends wipes the value it holds and asks for no more.
	exec(`UPDATE workflow_runs SET status = 'succeeded' WHERE status = 'running'`)
	if got := query[string](t, d.Owner, `SELECT s.name || ': ' || s.status || ' ' || s.purge_reason FROM run_secrets s JOIN workflow_runs r ON r.id = s.run_id WHERE r.title = 'running' ORDER BY 1`); !slices.Equal(got,
		[]string{`dismissed "key": dismissed `, `launch "key": dismissed `, `pending "key": dismissed `, `purged "key": purged deleted`, `stored "key": purged run_ended`}) {
		t.Errorf("the ended run's secrets are %v", got)
	}
	// The comparison sees a difference, and not what the use of a token changes.
	exec(`UPDATE credentials SET last_used_at = now(); UPDATE credentials SET revoked_at = now() WHERE name = 'warehouse 1'; DELETE FROM credentials WHERE kind = 'session' AND expires_at < now()`)
	if wrong := query[string](t, d.Owner, `SELECT what FROM (`+movedKeys+`) y`); len(wrong) != 0 {
		t.Errorf("after some tokens were used and ended, the comparison finds %v", wrong)
	}
	exec(`UPDATE credentials SET name = 'another' WHERE name = 'doorbell 1'; DELETE FROM run_secrets WHERE status = 'stored'`)
	if wrong := query[string](t, d.Owner, `SELECT what FROM (`+movedKeys+`) y ORDER BY 1`); !slices.Equal(wrong, []string{"bot_alert", "run_secret"}) {
		t.Errorf("after a name and a secret changed, the comparison finds %v", wrong)
	}
}

// A row that cannot be copied, or a view that would go on with the rows of the past, stops the release. Nothing has changed then, and the server before goes on.
func TestAccessKeysStayWhereTheyAreWhenTheMoveFails(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, accessKeysMigration)
	for _, c := range []struct{ make, gone, want string }{
		{`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'ann_reader');
			INSERT INTO mcp_tokens (token_hash, account_id, created_at, expires_at) VALUES ('not a hash', 1, now(), now())`, `DELETE FROM mcp_tokens`, "hexadecimal"},
		{`CREATE VIEW who_is_here WITH (security_invoker = true) AS SELECT account_id FROM sessions`, `DROP VIEW who_is_here`, "view who_is_here"},
		{`CREATE FUNCTION how_many() RETURNS bigint LANGUAGE sql AS 'SELECT count(*) FROM host_pdw_tokens'`, `DROP FUNCTION how_many`, "function how_many"},
	} {
		if _, err := d.Owner.Exec(ctx, c.make); err != nil {
			t.Fatal(err)
		}
		if err := moveAccessKeys(t, d); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("with %s: %v, want %q", c.make, err, c.want)
		}
		if n := query[int](t, d.Owner, `SELECT count(*) FROM pg_class WHERE relname IN ('sessions', 'host_pdw_tokens', 'credentials')`); n[0] != 2 {
			t.Fatalf("a release that failed left %d of the three tables, want the two old ones", n[0])
		}
		if _, err := d.Owner.Exec(ctx, c.gone); err != nil {
			t.Fatal(err)
		}
	}
	if err := moveAccessKeys(t, d); err != nil {
		t.Fatal(err)
	}
}

// The gateway and the secret broker go on while the server migrates. One of their transactions that has one of these tables and comes to ask for
// another gets it: the release takes all it needs at once, or waits with nothing. So it does as part of a release, where the migrations before it
// have locks already.
func TestAccessKeysMoveBesideTheGateway(t *testing.T) {
	t.Parallel()
	for name, from := range map[string]string{"alone": accessKeysMigration, "with its release": imagesMigration} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := dbtest.NewBeforeMigration(t, from)
			tx, err := d.Owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background()) //nolint:errcheck
			if _, err := tx.Exec(ctx, `SELECT 1 FROM accounts FOR KEY SHARE`); err != nil {
				t.Fatal(err)
			}
			moved, files := make(chan error, 1), accessKeysMigrations(t)
			go func() { moved <- db.MigrateTogether(ctx, d.Owner, files) }()
			for deadline := time.Now().Add(time.Minute); query[int](t, d.Owner, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event = 'PgSleep'`)[0] == 0; {
				if time.Now().After(deadline) {
					t.Fatal("the release does not wait for its locks")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'; SELECT 1 FROM workflow_runs FOR KEY SHARE; SELECT 1 FROM bots FOR KEY SHARE; SELECT 1 FROM hosts FOR KEY SHARE; SELECT 1 FROM commands`); err != nil {
				t.Errorf("a transaction that was under way could not go on: %v", err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Error(err)
			}
			if err := <-moved; err != nil {
				t.Errorf("the release did not get its locks after that: %v", err)
			}
		})
	}
}

// What ended stays ended, no end moves later and nothing becomes another's, whoever writes it. An owner that is deleted ends its keys.
func TestCredentialsStayEndedAndTheirOwners(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(sql string) error { _, err := d.Owner.Exec(ctx, sql); return err }
	if err := exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'ann_reader'), (2, 'bob', 'x', 'bob_reader');
		INSERT INTO bots (id, account_id, slug, name, provider, model, bg_provider, bg_model) SELECT md5('bot' || i)::uuid, 1, 'bot-' || i, 'Bot', 'claude', 'm', 'claude', 'm' FROM generate_series(1, 2) i;
		INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES (md5('flow')::uuid, 1, 'Task', 1, now(), now());
		INSERT INTO credentials (kind, name, account_id, token_hash, expires_at) SELECT k, k, 1, sha256(k::bytea), now() + interval '1 day' FROM unnest('{session,mcp,sql}'::text[]) k;
		INSERT INTO credentials (kind, name, host, token_hash, expires_at) VALUES ('enrollment', 'enrollment', 'host-1', sha256('e'), now() + interval '1 hour');
		INSERT INTO credentials (kind, name, account_id, owner_kind, owner_id, token_hash) VALUES ('workflow', 'workflow', 1, 'workflow', md5('flow')::uuid, sha256('w'));
		INSERT INTO credentials (kind, name, account_id, owner_kind, owner_id, token_hash, expires_at) SELECT 'bot_alert', 'alert ' || i, 1, 'bot', md5('bot' || i)::uuid, sha256(('a' || i)::bytea), now() + interval '1 day' FROM generate_series(1, 2) i;
		INSERT INTO credentials (kind, name, account_id, host, sealed, expires_at, idle_timeout, revoked_at, revoke_reason) VALUES ('host_pdw', 'ended', 1, 'host-1', '\x01', now() + interval '1 day', interval '1 hour', now(), 'policy')`); err != nil {
		t.Fatal(err)
	}
	for what, q := range map[string]string{
		"an ended token comes back":                   `UPDATE credentials SET revoked_at = NULL, revoke_reason = '' WHERE name = 'ended'`,
		"a token lasts longer":                        `UPDATE credentials SET expires_at = expires_at + interval '1 second' WHERE name = 'sql'`,
		"a session lasts for good":                    `UPDATE credentials SET expires_at = NULL WHERE name = 'session'`,
		"a token may be idle for longer":              `UPDATE credentials SET idle_timeout = idle_timeout * 2 WHERE name = 'ended'`,
		"a key becomes a session":                     `UPDATE credentials SET kind = 'session' WHERE name = 'sql'`,
		"a session becomes another account's":         `UPDATE credentials SET account_id = 2 WHERE name = 'session'`,
		"an alert key becomes another bot's":          `UPDATE credentials SET owner_id = md5('bot2')::uuid WHERE name = 'alert 1'`,
		"a token moves to another host":               `UPDATE credentials SET host = 'host-2' WHERE name = 'ended'`,
		"two have one token":                          `INSERT INTO credentials (kind, account_id, token_hash, expires_at) SELECT 'mcp', 1, token_hash, now() + interval '1 day' FROM credentials WHERE name = 'session'`,
		"a session has no account":                    `INSERT INTO credentials (kind, token_hash, expires_at) VALUES ('session', sha256('z'), now() + interval '1 day')`,
		"a session has no end":                        `INSERT INTO credentials (kind, account_id, token_hash) VALUES ('session', 1, sha256('z'))`,
		"a key of a workflow names no workflow":       `INSERT INTO credentials (kind, account_id, token_hash) VALUES ('workflow', 1, sha256('z'))`,
		"a host has a second live PDW token":          `INSERT INTO credentials (kind, account_id, host, sealed, expires_at) SELECT 'host_pdw', 1, 'host-3', '\x01', now() + interval '1 day' FROM generate_series(1, 2)`,
		"a PDW token ends for no reason":              `INSERT INTO credentials (kind, account_id, host, sealed, expires_at, revoked_at) VALUES ('host_pdw', 1, 'host-4', '\x01', now() + interval '1 day', now())`,
		"a run's secret says stored and has no value": `INSERT INTO run_secrets (account_id, run_id, name, status, stored_at, expires_at) VALUES (1, md5('run')::uuid, 'x', 'stored', now(), now())`,
	} {
		if err := exec(q); err == nil {
			t.Errorf("%s", what)
		}
	}
	for what, q := range map[string]string{
		"somebody takes an enrollment": `UPDATE credentials SET account_id = 1 WHERE name = 'enrollment'`,
		"a token ends":                 `UPDATE credentials SET revoked_at = now() WHERE name = 'sql'`,
		"a token ends sooner":          `UPDATE credentials SET expires_at = expires_at - interval '1 hour', last_used_at = now() WHERE name = 'session'`,
		"a workflow and a bot go":      `DELETE FROM workflows; DELETE FROM bots WHERE slug = 'bot-1'`,
	} {
		if err := exec(q); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	if got := query[string](t, d.Owner, `SELECT name || ' ' || revoke_reason FROM credentials WHERE kind IN ('workflow', 'bot_alert') AND revoked_at IS NOT NULL ORDER BY 1`); !slices.Equal(got, []string{"alert 1 owner_deleted", "workflow owner_deleted"}) {
		t.Errorf("ended with their owners: %v", got)
	}
	if err := exec(`DELETE FROM accounts WHERE id = 1`); err != nil {
		t.Errorf("an account's delete: %v", err)
	}
	if n := query[int](t, d.Owner, `SELECT count(*) FROM credentials`); n[0] != 0 {
		t.Errorf("%d credentials are left of a deleted account", n[0])
	}
}

// A sign-out deletes its session, and Postgres then looks for its id wherever a row can name one. Each of those has an index: no table is read through.
func TestASignOutReadsNoTableThrough(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'ann_reader');
		INSERT INTO credentials (kind, account_id, token_hash, expires_at) VALUES ('session', 1, sha256('s'), now() + interval '1 day')`); err != nil {
		t.Fatal(err)
	}
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	// Postgres reads an empty table through even when it has an index, so it is told not to where it can help it.
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	through := func() []string { // by this connection, each table with how often
		t.Helper()
		rows, err := tx.Query(ctx, `SELECT relname || ' ' || seq_scan FROM pg_stat_xact_user_tables WHERE seq_scan > 0 ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := through()
	if tag, err := tx.Exec(ctx, `DELETE FROM credentials WHERE token_hash = sha256('s') AND kind = 'session'`); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("sign out: %v %v", tag, err)
	}
	if after := through(); !slices.Equal(after, before) {
		t.Errorf("tables read through: %v before a sign-out, %v after it", before, after)
	}
}
