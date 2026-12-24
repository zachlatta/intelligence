package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Upgrading a server: a schedule made when a run without a host stayed on its workflow's keeps that
// host by name. One set to a host, or whose workflow has none to name, runs in a container or is set
// to a burst devbox (which no schedule may name), is as it was, and so is one made later.
func TestExistingSchedulesArePinnedToTheirWorkflowsHost(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	must := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	text := func(sql string, args ...any) (v string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	must(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, schedulePinMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	must(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING`)
	must(`INSERT INTO hosts (name, last_seen, ephemeral) VALUES ('host-1', now(), false), ('devbox-1', now(), true)`)
	// schedule is one of a workflow whose newest version is def, and an older one on another host.
	schedule := func(name, def, host, status string) string {
		wf := text(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, $1, 2, now(), now()) RETURNING id::text`, name)
		must(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, 1, '{"host":"host-old"}', now()), ($1, 2, 1, $2, now())`, wf, def)
		return text(`INSERT INTO workflow_schedules (account_id, name, workflow_id, input, every_seconds, host, status, updated_at, updated_by)
			VALUES (1, $1, $2, 'Go', 86400, $3, $4, now() - interval '1 day', 'browser:owner') RETURNING id::text`, name, wf, host, status)
	}
	rows := map[string]struct{ id, want string }{}
	for name, tc := range map[string]struct{ def, host, status, want string }{
		"no host":                    {`{"host":"host-1"}`, "", "active", "host-1"},
		"no host, V1 by name":        {`{"host":"host-1","runtime":"paseo"}`, "", "active", "host-1"},
		"no host, paused":            {`{"host":"host-1"}`, "", "paused", "host-1"},
		"no host, not yet approved":  {`{"host":"host-1"}`, "", "pending_approval", "host-1"},
		"its own host":               {`{"host":"host-1"}`, "host-2", "active", "host-2"},
		"on auto":                    {`{"host":"host-1"}`, "auto", "active", "auto"},
		"a workflow on auto":         {`{"host":"auto"}`, "", "active", ""},
		"a workflow with no host":    {`{}`, "", "active", ""},
		"a workflow with empty host": {`{"host":""}`, "", "active", ""},
		"a V2 workflow":              {`{"host":"host-1","runtime":"v2"}`, "", "active", ""},
		"a container workflow":       {`{"host":"host-1","runtime":"container"}`, "", "active", ""},
		"a workflow on a devbox":     {`{"host":"devbox-1"}`, "", "active", ""},
	} {
		rows[name] = struct{ id, want string }{schedule(name, tc.def, tc.host, tc.status), tc.want}
	}

	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	for name, r := range rows {
		if got := text(`SELECT host FROM workflow_schedules WHERE id = $1`, r.id); got != r.want {
			t.Errorf("%s: host = %q, want %q", name, got, r.want)
		}
	}
	// A pinned row changed, so an approval of it as it was shown before is refused; nothing else did.
	if got := text(`SELECT coalesce(string_agg(name, '; ' ORDER BY name COLLATE "C"), '') FROM workflow_schedules WHERE updated_at > now() - interval '1 hour'`); got != "no host; no host, V1 by name; no host, not yet approved; no host, paused" {
		t.Errorf("updated: %s", got)
	}
	if got := text(`SELECT string_agg(DISTINCT updated_by || ' ' || status, ', ' ORDER BY updated_by || ' ' || status) FROM workflow_schedules`); got != "browser:owner active, browser:owner paused, browser:owner pending_approval" {
		t.Errorf("updated_by and status changed: %s", got)
	}

	later := schedule("made later", `{"host":"host-1"}`, "", "active")
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("start again: %v", err)
	}
	if got := text(`SELECT host FROM workflow_schedules WHERE id = $1`, later); got != "" {
		t.Errorf("a schedule made later is pinned to %q", got)
	}
}

const schedulePinMigration = "20261224T0502_pin_existing_schedules_host.sql"
