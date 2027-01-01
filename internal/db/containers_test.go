package db_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const containersMigration = "20270101T1154_containers.sql"

// oldContainers are rows of every kind in the tables from before containers. Run n is 00000000-0000-4000-8000-00000000000n,
// a try 1n, a making 2n, a command 3n.
const oldContainers = `
SET timezone = 'America/New_York';
CREATE FUNCTION pg_temp.u(n int) RETURNS uuid LANGUAGE sql AS $$ SELECT ('00000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid $$;
CREATE FUNCTION pg_temp.at(n int) RETURNS timestamptz LANGUAGE sql AS $$ SELECT '2026-12-31 10:00:00.123456Z'::timestamptz + n * interval '1 minute' $$;
INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'ann_reader'), (2, 'bob', 'x', 'bob_reader');
INSERT INTO hosts (name, last_seen) VALUES ('a', now()), ('b', now());
INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES (pg_temp.u(99), 1, 'Task', 1, now(), now());
INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES (pg_temp.u(99), 1, 1, '{}', now());
INSERT INTO workflow_runs (id, account_id, workflow_id, version, host, runtime, title, input, status, created_at, updated_at)
	SELECT pg_temp.u(n), 1, pg_temp.u(99), 1, 'a', 'container', 'Run', 'Go', 'running', now(), now() FROM generate_series(1, 4) n;
INSERT INTO commands (id, host, kind, args, status, created_at, expires_at) VALUES
	(pg_temp.u(31), 'a', 'run_container_remove', jsonb_build_object('runId', pg_temp.u(1)), 'sent', now(), now()),
	(pg_temp.u(32), 'a', 'stop_run_agents', jsonb_build_object('runId', pg_temp.u(2), 'agentIds', '["x"]'::jsonb), 'sent', now(), now()),
	(pg_temp.u(33), 'a', 'send_message', '{"agentId": "x"}', 'sent', now(), now()), (pg_temp.u(34), 'a', 'continue_email', '{"agentId": "x"}', 'sent', now(), now());
INSERT INTO run_containers (run_id, account_id, host, container_id, generation, image, phase, detail, head, restored, created_at, updated_at, ready_at, removed_at,
		cpu_usage_usec, cpu_sampled_at, cpu_rate, cpu_busy_at, running, daemon_restarts, daemon_gone, transcripts_unread_since, transcripts_omitted) VALUES
	(pg_temp.u(1), 1, 'a', 'c1', 2, 'img', 'ready', 'up', repeat('a', 40), repeat('b', 40), pg_temp.at(0), pg_temp.at(1), pg_temp.at(2), NULL, 9007199254740993, pg_temp.at(3), 1.25, pg_temp.at(4), true, 2, true, pg_temp.at(5), 4),
	(pg_temp.u(2), 1, 'a', 'c2', 0, '', 'removed', '', '', '', pg_temp.at(0), pg_temp.at(1), NULL, pg_temp.at(9), 0, NULL, NULL, NULL, NULL, 0, false, NULL, 0),
	(pg_temp.u(3), 1, 'a', 'c3', 0, '', 'creating', '', '', '', pg_temp.at(0), pg_temp.at(1), NULL, NULL, NULL, NULL, NULL, NULL, NULL, 0, false, NULL, 0);
INSERT INTO run_environment_tries (id, run_id, account_id, host, container_id, generation, commit_sha, fingerprint, source, mem, started_at, expires_at, finished_at, result, error, phases, purpose) VALUES
	(pg_temp.u(11), pg_temp.u(1), 1, 'a', 'c1', 2, repeat('c', 40), repeat('d', 64), 'setup: x', 7, pg_temp.at(0), pg_temp.at(9), NULL, 'running', '', '[]', 'try'),
	(pg_temp.u(12), pg_temp.u(1), 1, 'a', 'c1', 1, repeat('c', 40), repeat('d', 64), 'setup: x', 7, pg_temp.at(0), pg_temp.at(9), pg_temp.at(3), 'failed', 'why', '[{"phase": "setup", "seconds": 1.5}]', 'gate');
INSERT INTO saved_setup_builds (id, account_id, host, pool, run_id, repo, commit_sha, fingerprint, mem, credential_id, started_at, expires_at, finished_at, removed_at, result, error, bytes, phases) VALUES
	(pg_temp.u(21), 1, 'a', 'default', pg_temp.u(1), 'acme/app', repeat('e', 40), repeat('f', 64), 5, pg_temp.u(77), pg_temp.at(0), pg_temp.at(9), NULL, NULL, 'running', '', 0, '[]'),
	(pg_temp.u(22), 1, 'b', 'default', NULL, 'acme/app', repeat('e', 40), repeat('f', 64), 5, NULL, pg_temp.at(0), pg_temp.at(9), pg_temp.at(4), pg_temp.at(5), 'saved', '', 90, '[]');
INSERT INTO saved_setup_build_minutes (build_id, account_id, minute, mem) SELECT pg_temp.u(21), 1, date_trunc('minute', pg_temp.at(n)), n * 10 FROM generate_series(1, 3) n;
INSERT INTO run_environments (run_id, account_id, found, commit_sha, pinned_at, setup_build_id) VALUES (pg_temp.u(1), 1, true, repeat('e', 40), now(), pg_temp.u(21));
INSERT INTO run_container_cleanups (account_id, run_id, host, container_id, generation, reason, status, attempts, command_id, last_error, recovery_kept, recovery_dir, recovery_head, recovery_uncommitted, recovery_detail,
		transcript_count, created_at, updated_at, next_attempt_at, completed_at) VALUES
	(1, pg_temp.u(1), 'a', 'c1', 2, 'moved', 'queued', 1, pg_temp.u(31), '', false, '', '', false, '', 0, pg_temp.at(0), pg_temp.at(1), pg_temp.at(2), NULL),
	(1, pg_temp.u(2), 'b', 'gone', 0, 'terminal_loss', 'succeeded', 2, NULL, '', true, 'rec/1', repeat('a', 40), true, 'kept it', 3, pg_temp.at(0), pg_temp.at(1), pg_temp.at(2), pg_temp.at(3)),
	(1, pg_temp.u(2), 'b', 'late', 1, 'moved', 'failed', 5, NULL, 'no room', false, '', '', false, '', 0, pg_temp.at(0), pg_temp.at(1), pg_temp.at(2), pg_temp.at(3));
INSERT INTO gateway_run_activity (instance, run_id, account_id, in_flight, last_request_at, updated_at) VALUES ('g1', pg_temp.u(1), 1, 2, pg_temp.at(1), pg_temp.at(2)), ('g2', pg_temp.u(1), 1, 0, pg_temp.at(3), pg_temp.at(4));
RESET timezone`

// Upgrading a server: every row of the five old tables is there, what its host knows a container by stays, and a run
// is as alive as it was.
func TestContainersTakeInTheOldTables(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, containersMigration)
	conn, err := d.Owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, oldContainers); err != nil {
		t.Fatal(err)
	}
	const alive = `SELECT coalesce(string_agg(right(r.id::text, 1) || ' ' || m || ' ' || concat_ws(' ', (l).state, (l).in_flight > 0, (l).last_request_at, (l).phase, (l).container_running, (l).cpu_rate), E'\n' ORDER BY r.id, m), '')
		FROM workflow_runs r, unnest('{1,12,30}'::int[]) m, LATERAL run_liveness_at(r.id, '2026-12-31 10:00Z'::timestamptz + m * interval '1 minute') l`
	text := func(sql string) (s string) {
		t.Helper()
		if err := conn.QueryRow(ctx, sql).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return s
	}
	before := text(alive)
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if after := text(alive); after != before {
		t.Errorf("the runs are\n%s\nand were\n%s", after, before)
	}

	// What is a column by itself is compared in the migration. This is how the rest arrived.
	got := strings.Split(text(`SELECT string_agg(concat_ws(' ', kind, coalesce(nullif(container_id, ''), right(id::text, 2)), status, current, state || jsonb_build_object('cleanup', cleanup_status)), E'\n'
		ORDER BY kind, container_id, id) FROM containers`), "\n")
	if want := []string{
		`build 21 running f {"cleanup": "", "mem_minutes": [["2026-12-31T10:03:00+00:00", 30], ["2026-12-31T10:02:00+00:00", 20], ["2026-12-31T10:01:00+00:00", 10]]}`,
		`build 22 saved f {"cleanup": ""}`,
		`gate c1 failed f {"cleanup": ""}`,
		`run c1 ready t {"cleanup": "queued", "daemon_gone": true, "cpu_usage_usec": 9007199254740993, "daemon_restarts": 2, "transcripts_omitted": 4, "transcripts_unread_since": "2026-12-31T10:05:00.123456+00:00"}`,
		`run c2 removed t {"cleanup": "", "cpu_usage_usec": 0}`,
		`run c3 creating t {"cleanup": ""}`,
		`run gone removed f {"cleanup": "succeeded"}`,
		`run late creating f {"cleanup": "failed"}`,
		`try c1 running f {"cleanup": ""}`,
	}; !slices.Equal(got, want) {
		t.Errorf("containers:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got, want := text(`SELECT string_agg(container_id || ' ' || cleanup || ' ' || coalesce(right(cleanup_command_id::text, 2), ''), E'\n' ORDER BY container_id) FROM containers WHERE cleanup_status <> ''`), strings.Join([]string{
		`c1 {"reason": "moved", "attempts": 1, "created_at": "2026-12-31T10:00:00.123456+00:00", "updated_at": "2026-12-31T10:01:00.123456+00:00", "max_attempts": 5} 31`,
		`gone {"reason": "terminal_loss", "attempts": 2, "recovery": {"dir": "rec/1", "head": "` + strings.Repeat("a", 40) + `", "kept": true, "detail": "kept it", "uncommitted": true}, "created_at": "2026-12-31T10:00:00.123456+00:00", "updated_at": "2026-12-31T10:01:00.123456+00:00", "transcripts": 3, "completed_at": "2026-12-31T10:03:00.123456+00:00", "max_attempts": 5} `,
		`late {"error": "no room", "reason": "moved", "attempts": 5, "created_at": "2026-12-31T10:00:00.123456+00:00", "updated_at": "2026-12-31T10:01:00.123456+00:00", "completed_at": "2026-12-31T10:03:00.123456+00:00", "max_attempts": 5} `,
	}, "\n"); got != want {
		t.Errorf("cleanups:\n%s\nwant\n%s", got, want)
	}
	if got := text(`SELECT string_agg(right(id::text, 2) || ' ' || coalesce(right(run_id::text, 1), '-'), ', ' ORDER BY id) FROM commands`); got != "31 1, 32 2, 33 -, 34 -" {
		t.Errorf("the runs of the commands: %s", got)
	}
	// A making that ends says why on the run that asked for it.
	if got := text(`WITH over AS (UPDATE containers SET status = 'yielded', finished_at = now() WHERE kind = 'build' AND status = 'running' RETURNING 1) SELECT count(*)::text FROM over`); got != "1" {
		t.Errorf("%s makings ran", got)
	}
	if got := text(`SELECT concat_ws(' ', setup_build_id, setup_build_reason) FROM run_environments`); got != "a run needed the room" {
		t.Errorf("the run says %q of its setup", got)
	}
}

// A row that would arrive changed, or not at all, stops the upgrade and leaves everything as it was.
func TestAWrongCopyIntoContainersStopsTheUpgrade(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, containersMigration)
	conn, err := d.Owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(ctx, oldContainers)
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	const run = "00000000-0000-4000-8000-00000000000"
	for _, tt := range []struct{ right, wrong, says string }{
		{"FROM run_containers;", "FROM run_containers WHERE removed_at IS NULL;", "run " + run + "2"},
		{"'daemon_restarts', nullif(daemon_restarts, 0)", "'daemon_restarts', NULL", "run " + run + "1"},
		{"result, error, started_at, coalesce(finished_at, started_at), expires_at, finished_at, commit_sha, fingerprint, source",
			"result, '', started_at, coalesce(finished_at, started_at), expires_at, finished_at, commit_sha, fingerprint, source", "try " + run[:len(run)-1] + "12"},
		{"b.mem, b.bytes, b.credential_id", "b.mem, 0, b.credential_id", "build " + run[:len(run)-1] + "22"},
		{"jsonb_build_array(m.minute, m.mem)", "jsonb_build_array(m.minute, m.mem / 2)", "minute " + run[:len(run)-1] + "21"},
		{"'dir', recovery_dir", "'dir', ''", "cleanup " + run + "2"},
		{"kind NOT IN ('bot_gate_run',", "kind NOT IN ('stop_run_agents', 'bot_gate_run',", "a command of a run lacks its run_id"},
	} {
		dir := shippedMigrations(t, "")
		sql := string(dir[containersMigration].Data)
		if strings.Count(sql, tt.right) != 1 {
			t.Fatalf("%q is not in the migration once", tt.right)
		}
		dir[containersMigration].Data = []byte(strings.Replace(sql, tt.right, tt.wrong, 1))
		if err := db.MigrateFrom(ctx, d.Owner, dir); err == nil || !strings.Contains(err.Error(), tt.says) {
			t.Errorf("with %s: %v, want it to say %s", tt.wrong, err, tt.says)
		}
		var there bool
		if err := d.Owner.QueryRow(ctx, `SELECT to_regclass('containers') IS NOT NULL`).Scan(&there); err != nil || there {
			t.Fatalf("with %s: containers is there (%t, %v)", tt.wrong, there, err)
		}
	}
}

// Each account reads the containers of its own runs and hosts, and changes none.
func TestContainersAreSiloed(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO containers (kind, status, account_id, host, expires_at) VALUES ('build', 'running', 1, 'ann-host', now()), ('build', 'running', 2, 'bob-host', now())`); err != nil {
		t.Fatal(err)
	}
	const read = `SELECT host FROM containers`
	if a, b := strings1(t, ann, read), strings1(t, bob, read); !slices.Equal(a, []string{"ann-host"}) || !slices.Equal(b, []string{"bob-host"}) {
		t.Errorf("ann reads %v and bob %v", a, b)
	}
	if _, err := ann.Exec(ctx, `UPDATE containers SET mem = 1`); err == nil {
		t.Error("an account's SQL changed a container")
	}
}
