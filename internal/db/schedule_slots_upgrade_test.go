package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const scheduleSlotsMigration = "20261225T1615_workflow_schedule_slots.sql"

// Upgrading a server that has schedules: what nobody recorded before stays "not recorded", and what
// the schedule's own row proves (when it was paused, that it waits for approval) is said. The writes
// of the version that is live, which knows nothing of the record, are recorded from then on.
func TestSlotsFromBeforeTheRecordAreNotExplained(t *testing.T) {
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
	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, scheduleSlotsMigration)); err != nil {
		t.Fatalf("previous schema: %v", err)
	}
	must(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'upgrade', 'x', 'upgrade_reader') ON CONFLICT (id) DO NOTHING`)
	wf := text(`INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES (1, 'w', 1, now(), now()) RETURNING id::text`)
	// Every two hours since 24 hours and a minute ago, so 12 slots are past.
	schedule := func(name, status, paused, updated string) string {
		return text(`INSERT INTO workflow_schedules (account_id, name, workflow_id, input, every_seconds, status, created_at, next_fire_at, paused_at, ended_at, updated_at, updated_by, approved_at)
			VALUES (1, $1, $2, 'Go', 7200, $3, now() - interval '24 hours 1 minute', CASE WHEN $3 = 'active' THEN now() + interval '119 minutes' END,
				now() - nullif($4, '')::interval, CASE WHEN $3 = 'ended' THEN now() - interval '3 hours' END, now() - $5::interval, 'browser:owner', now()) RETURNING id::text`,
			name, wf, status, paused, updated)
	}
	active := schedule("active", "active", "", "1 day")
	paused := schedule("paused", "paused", "5 hours", "5 hours")
	edited := schedule("paused, then edited", "paused", "5 hours", "1 hour")
	pending := schedule("pending", "pending_approval", "", "5 hours")
	ended := schedule("ended", "ended", "", "3 hours")
	// The active one fired its 1st, 2nd and 12th slots; 9 in a row have no row.
	fire := func(id string, n int) {
		must(`INSERT INTO workflow_schedule_firings (schedule_id, account_id, slot, kind, outcome, actor, created_at)
			SELECT id, 1, date_trunc('second', created_at) + $2 * interval '2 hours', 'scheduled', 'started', 'scheduler', date_trunc('second', created_at) + $2 * interval '2 hours 1 second' FROM workflow_schedules WHERE id = $1`, id, n)
	}
	fire(active, 1)
	fire(active, 2)
	fire(active, 12)

	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	counts := func(id string) string {
		return text(`SELECT coalesce(string_agg(outcome || '/' || cause || ' ' || n, ', ' ORDER BY outcome, cause), '') FROM
			(SELECT outcome, cause, count(*) n FROM workflow_schedule_slots WHERE schedule_id = $1 GROUP BY 1, 2) c`, id)
	}
	for _, tt := range []struct{ name, id, want string }{
		{"active", active, "not_recorded/not_recorded 9, started/ 3"},
		{"paused", paused, "not_recorded/not_recorded 9, not_run/paused 3"},
		{"edited", edited, "not_recorded/not_recorded 9, not_run/paused 3"},
		{"pending", pending, "not_recorded/not_recorded 9, not_run/waiting_for_approval 3"},
		{"ended", ended, "not_recorded/not_recorded 10"},
	} {
		if got := counts(tt.id); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
	by := func(id string) string {
		return text(`SELECT string_agg(DISTINCT gap_by, ',') FROM workflow_schedule_slots WHERE schedule_id = $1 AND cause = 'paused'`, id)
	}
	// Whoever last changed a schedule paused it only if nothing changed it since.
	if a, b := by(paused), by(edited); a != "browser:owner" || b != "" {
		t.Errorf("paused by %q and, edited since, %q", a, b)
	}
	if got := text(`SELECT min(reason) FROM workflow_schedule_slots WHERE schedule_id = $1 AND cause = 'not_recorded'`, active); !strings.HasPrefix(got, "not recorded") {
		t.Errorf("reason %q", got)
	}

	// The live version's statements name no new column.
	must(`UPDATE workflow_schedules SET status = 'paused', next_fire_at = NULL, paused_at = now(), updated_by = 'host:host-1', updated_at = now() WHERE id = $1`, active)
	if got := text(`SELECT state || ' ' || state_by FROM workflow_schedule_periods WHERE schedule_id = $1 AND ended_at IS NULL`, active); got != "paused host:host-1" {
		t.Errorf("a pause by the live version: %s", got)
	}
	must(`UPDATE workflow_schedules SET status = 'active', next_fire_at = now() - interval '4 hours', paused_at = NULL WHERE id = $1`, paused)
	must(`INSERT INTO workflow_schedule_firings (schedule_id, account_id, slot, kind, outcome, reason, actor, created_at)
		VALUES ($1, 1, now(), 'scheduled', 'missed', 'late', 'scheduler', now())`, paused)
	if got := text(`SELECT date_trunc('hour', slot - first_slot)::text FROM workflow_schedule_firings WHERE schedule_id = $1`, paused); got != "04:00:00" {
		t.Errorf("a late firing by the live version covers %s", got)
	}
}
