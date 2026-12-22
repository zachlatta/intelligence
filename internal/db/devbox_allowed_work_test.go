package db_test

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Upgrading a server: Factory Task on Intelligence's repository is the only work listed, and a
// schedule's runs are marked, so deleting the schedule later does not let them onto a box.
func TestDevboxAllowedWorkMigrationListsOnlyFactoryTask(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	must := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	id := func(sql string, args ...any) (v string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	must(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, devboxAllowedWorkMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	must(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING`)
	must(`DELETE FROM workflows WHERE account_id = 1 AND name = 'Factory Task'`)
	workflow := func(name string, deleted bool) string {
		wf := id(`INSERT INTO workflows (account_id, name, version, created_at, updated_at, deleted_at)
			VALUES (1, $1, 1, now(), now(), CASE WHEN $2 THEN now() END) RETURNING id::text`, name, deleted)
		must(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at) VALUES ($1, 1, 1, '{}', now())`, wf)
		return wf
	}
	factory := workflow("Factory Task", false)
	workflow("Factory Task", true)
	other := workflow("Email briefing", false)
	run := func(schedule any) string {
		return id(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at, schedule_id)
			VALUES (1, $1, 1, 'host-1', 'Run', 'Go', 'queued', now(), now(), $2) RETURNING id::text`, other, schedule)
	}
	schedule := id(`INSERT INTO workflow_schedules (account_id, name, workflow_id, input, every_seconds)
		VALUES (1, 'Daily', $1, 'Go', 86400) RETURNING id::text`, other)
	scheduled, manual := run(schedule), run(nil)

	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if got := id(`SELECT string_agg(workflow_id::text || ' ' || repository, ',') FROM devbox_allowed_work`); got != factory+" zachlatta/intelligence" {
		t.Errorf("listed %q, want only Factory Task on Intelligence", got)
	}
	must(`DELETE FROM workflow_schedules`)
	for r, want := range map[string]string{scheduled: "scheduled", manual: ""} {
		if got := id(`SELECT burst_barred FROM workflow_runs WHERE id = $1`, r); got != want {
			t.Errorf("burst_barred = %q, want %q", got, want)
		}
	}
}

const devboxAllowedWorkMigration = "20261222T1620_devbox_allowed_work.sql"

func TestGithubRepositoryReadsOnlyGithubOrigins(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	for origin, want := range map[string]string{
		"https://github.com/Acme/App.git":             "acme/app",
		"https://github.com/acme/app":                 "acme/app",
		"https://token" + "@github.com/acme/app/":     "acme/app",
		"git" + "@github.com:acme/app.git":            "acme/app",
		"ssh://git" + "@github.com/acme/app.git":      "acme/app",
		"ssh://git" + "@github.com:22/acme/app":       "acme/app",
		"https://gitlab.com/acme/app":                 "",
		"https://github.com.example.com/acme/app":     "",
		"https://example.com/github.com/acme/app":     "",
		"https://example.com/?x=@github.com/acme/app": "",
		"https://github.com/acme/app/extra":           "",
		"/w/app":                                      "",
		"":                                            "",
	} {
		var got string
		if err := d.Owner.QueryRow(ctx, "SELECT github_repository($1)", origin).Scan(&got); err != nil || got != want {
			t.Errorf("github_repository(%q) = %q, %v; want %q", origin, got, err, want)
		}
	}
}

// Each account reads only its own list.
func TestDevboxAllowedWorkIsPerAccount(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, `WITH w AS (INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'Listed', 1, now(), now()) RETURNING id)
		INSERT INTO devbox_allowed_work (account_id, workflow_id, repository) SELECT 1, id, 'acme/listed' FROM w`); err != nil {
		t.Fatal(err)
	}
	const count = "SELECT count(*) FROM devbox_allowed_work WHERE repository = 'acme/listed'"
	var a, b int
	if err := ann.QueryRow(ctx, count).Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err := bob.QueryRow(ctx, count).Scan(&b); err != nil {
		t.Fatal(err)
	}
	if a != 1 || b != 0 {
		t.Fatalf("ann reads %d and bob %d, want 1 and 0", a, b)
	}
}
