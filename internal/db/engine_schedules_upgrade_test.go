package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Upgrading a server whose hosts reported schedules keeps what the next report would say of each, and
// nothing else of it.
func TestEngineSchedulesAreCopiedToTheirHost(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "20270101T0610_host_engine_schedules.sql")
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, last_seen) VALUES ('north', now()), ('south', now());
		INSERT INTO schedules (host, id, name, prompt, status, provider, cwd, next_run_at, received_at) VALUES
			('north', 'b', 'Nightly', 'Water the trees', 'active', 'claude', '/w/orchard', '2026-11-09 12:00+00', now()),
			('north', 'a', '', 'Look', 'paused', '', '', NULL, now());
		INSERT INTO schedule_runs (host, schedule_id, id, status, received_at) VALUES ('north', 'b', 'r1', 'succeeded', now())`); err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	for host, want := range map[string]string{
		"north": "a,,paused,, 5 | b,Nightly,active,claude,2026-11-09 12:00 5",
		"south": "",
	} {
		var got string
		if err := d.Owner.QueryRow(ctx, `SELECT coalesce(string_agg(concat_ws(',', s->>'id', s->>'name', s->>'status', s->>'provider',
				coalesce(to_char((s->>'next_run_at')::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI'), '')) || ' ' || (SELECT count(*) FROM jsonb_object_keys(s)), ' | ' ORDER BY n), '')
			FROM hosts, jsonb_array_elements(engine_schedules) WITH ORDINALITY AS e (s, n) WHERE name = $1`, host).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: %q, want %q", host, got, want)
		}
	}
}
