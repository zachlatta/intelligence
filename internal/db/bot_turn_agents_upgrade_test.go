package db_test

import (
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// botTurnAgentsMigration made bot_turn_agents and shows its agents in the recorded views.
const botTurnAgentsMigration = "20261224T0309_bot_turn_agents.sql"

// A server from before the kept bot agents reads the upgraded database as it did: the recorded views keep every
// column, with its type and place, and the rows they had are the same.
func TestKeptBotAgentsLeaveTheRecordedViewsAsTheyWere(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	if _, err := d.Owner.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, botTurnAgentsMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	conn, err := d.Owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	for _, q := range []string{
		`SET session_replication_role = replica`, // captures without their runs
		`INSERT INTO hosts (name, last_seen) VALUES ('host-1', now())`,
		`INSERT INTO workspaces (host, id, name, kind, status, directory) VALUES ('host-1', 'w1', 'Live', 'worktree', 'running', '/w/live')`,
		`INSERT INTO agents (host, id, workspace_id, title, provider, status) VALUES ('host-1', 'a1', 'w1', 'Live agent', 'claude', 'running')`,
		`INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at, archived)
			SELECT gen_random_uuid(), 'host-1', 'old-' || i, jsonb_build_object('host', 'host-1', 'id', 'old-' || i, 'workspace_id', 'ow-' || i % 2, 'title', 'Old ' || i, 'status', 'idle'),
				jsonb_build_object('host', 'host-1', 'id', 'ow-' || i % 2, 'name', 'Old', 'status', 'running', 'listed', true), now(), i < 4 FROM generate_series(1, 5) i`,
		`RESET session_replication_role`,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	views := []string{"recorded_agents", "recorded_workspaces", "recorded_workspace_status", "archived_workflow_agents"}
	read := func() (out []string) {
		t.Helper()
		for _, v := range views {
			rows, err := conn.Query(ctx, `SELECT attname || ' ' || format_type(atttypid, atttypmod) FROM pg_attribute
				WHERE attrelid = $1::regclass AND attnum > 0 AND NOT attisdropped ORDER BY attnum`, v)
			if err != nil {
				t.Fatal(err)
			}
			cols, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil || len(cols) == 0 {
				t.Fatalf("%s: %v %v", v, cols, err)
			}
			var data string
			if err := conn.QueryRow(ctx, `SELECT jsonb_agg(to_jsonb(v) ORDER BY to_jsonb(v)::text)::text FROM `+v+` v`).Scan(&data); err != nil {
				t.Fatal(err)
			}
			out = append(out, v+": "+strings.Join(cols, ", "), v+": "+data)
		}
		return out
	}
	before := read()
	b, err := fs.ReadFile(db.MigrationDir(), botTurnAgentsMigration)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, string(b)); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if after := read(); !slices.Equal(after, before) {
		t.Errorf("the views changed:\n%s\nwere:\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
}
