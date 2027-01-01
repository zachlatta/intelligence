package db_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/settings"
)

const settingsMigration = "20270101T1020_settings.sql"

// movedToSettings are the tables that settings took the place of. They are there until the next release.
const movedToSettings = `bot_comms_settings|devbox_allowed_work|devbox_quote_defaults|devbox_spend_limit_server|devbox_spend_limits|ephemeral_host_device_ids|owner_time_zones|provider_plan_settings`

// Upgrading a server: every row of the eight old tables is there, with who and when, and what was left empty stays
// empty: an account with no row, and a field that says the server's value applies.
func TestSettingsTakeInTheOldTables(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, settingsMigration)
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	const wf = "11111111-2222-4333-8444-555555555555"
	hex, uuid := strings.Repeat("0123456789abcdef", 4), "00000000-0000-4000-8000-00000000000a"
	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'ann_reader'), (2, 'bob', 'x', 'bob_reader'), (3, 'cat', 'x', 'cat_reader')`)
	exec(`INSERT INTO workflows (id, account_id, name, version, created_at, updated_at) VALUES ('` + wf + `', 1, 'Listed', 1, now(), now())`)
	exec(`INSERT INTO provider_plan_settings (provider, enabled) VALUES ('claude', true), ('codex', false)`)
	exec(`INSERT INTO devbox_spend_limit_server (monthly_usd, box_usd, updated_at, max_active) VALUES (50, 2.1, '2026-12-01 10:00:00.123456Z', NULL)`)
	exec(`INSERT INTO devbox_spend_limits (account_id, monthly_usd, box_usd, max_active, auto_approve, updated_by, updated_at)
		VALUES (1, 123.45, NULL, 3, true, 'ann', '2026-12-02 10:00Z'), (2, NULL, NULL, NULL, false, '', '2026-12-02 11:00Z')`)
	exec(`INSERT INTO devbox_quote_defaults (account_id, min_ram_gib, min_cpus, max_hourly_usd, locations, prefer_fast, updated_by, updated_at)
		VALUES (1, 64, NULL, 0.1, '{fsn1,hel1}', false, 'ann', '2026-12-03 10:00Z'), (2, NULL, 8, NULL, NULL, NULL, 'bob', '2026-12-03 11:00Z')`)
	exec(`INSERT INTO ephemeral_host_device_ids (account_id, claude_machine_id, claude_user_id, codex_installation_id, antigravity_installation_id, created_at)
		VALUES (1, '` + hex + `', '` + hex + `', '` + uuid + `', '` + uuid + `', '2026-12-04 10:00Z')`)
	exec(`INSERT INTO devbox_allowed_work (account_id, workflow_id, repository, created_by, created_at)
		VALUES (1, '` + wf + `', 'acme/app', 'ann', '2026-12-05 10:00Z'), (1, '` + wf + `', 'acme/site', '', '2026-12-05 11:00Z')`)
	exec(`INSERT INTO bot_comms_settings (account_id, bot_comms_paused, updated_by, updated_at) VALUES (1, false, 'ann', '2026-12-06 10:00Z'), (2, true, '', '2026-12-06 11:00Z')`)
	exec(`INSERT INTO owner_time_zones (account_id, time_zone, reported_at) VALUES (1, 'Europe/Berlin', '2026-12-07 10:00Z')`)

	if err := db.MigrateFrom(ctx, d.Owner, shippedMigrations(t, "")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}

	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	usd := func(v float64) *float64 { return &v }
	num := func(v int) *int { return &v }
	no := false
	rows := 3 // the providers that an older migration turned off or on: muse, gemini and antigravity
	for _, tt := range []struct {
		account int64
		got     settings.Value // empty, or with what names its row
		want    settings.Value
		by      string
		at      time.Time // zero: the old table said no time
	}{
		{settings.Server, &settings.Provider{Name: "claude"}, &settings.Provider{Name: "claude", Enabled: true}, "", time.Time{}},
		{settings.Server, &settings.Provider{Name: "codex", Enabled: true}, &settings.Provider{Name: "codex"}, "", time.Time{}},
		{settings.Server, &settings.DevboxServerLimits{}, &settings.DevboxServerLimits{MonthlyUSD: 50, BoxUSD: 2.1}, "", at("2026-12-01T10:00:00.123456Z")},
		{1, &settings.DevboxLimits{}, &settings.DevboxLimits{MonthlyUSD: usd(123.45), MaxActive: num(3), AutoApprove: true}, "ann", at("2026-12-02T10:00:00Z")},
		{2, &settings.DevboxLimits{}, &settings.DevboxLimits{}, "", at("2026-12-02T11:00:00Z")},
		{1, &settings.DevboxQuoteDefaults{}, &settings.DevboxQuoteDefaults{MinRAMGiB: num(64), MaxHourlyUSD: usd(0.1), Locations: []string{"fsn1", "hel1"}, PreferFast: &no}, "ann", at("2026-12-03T10:00:00Z")},
		{2, &settings.DevboxQuoteDefaults{}, &settings.DevboxQuoteDefaults{MinCPUs: num(8)}, "bob", at("2026-12-03T11:00:00Z")},
		{1, &settings.DevboxDeviceIDs{}, &settings.DevboxDeviceIDs{ClaudeMachineID: hex, ClaudeUserID: hex, CodexInstallationID: uuid, AntigravityInstallationID: uuid}, "", at("2026-12-04T10:00:00Z")},
		{1, &settings.DevboxWork{WorkflowID: wf, Repository: "acme/app"}, &settings.DevboxWork{WorkflowID: wf, Repository: "acme/app"}, "ann", at("2026-12-05T10:00:00Z")},
		{1, &settings.DevboxWork{WorkflowID: wf, Repository: "acme/site"}, &settings.DevboxWork{WorkflowID: wf, Repository: "acme/site"}, "", at("2026-12-05T11:00:00Z")},
		{1, &settings.BotWakes{Paused: true}, &settings.BotWakes{}, "ann", at("2026-12-06T10:00:00Z")},
		{2, &settings.BotWakes{}, &settings.BotWakes{Paused: true}, "", at("2026-12-06T11:00:00Z")},
		{1, &settings.OwnerTimeZone{}, &settings.OwnerTimeZone{TimeZone: "Europe/Berlin"}, "", at("2026-12-07T10:00:00Z")},
	} {
		rows++
		found, err := settings.Get(ctx, d.Owner, tt.account, tt.got)
		if err != nil || !found || !reflect.DeepEqual(tt.got, tt.want) {
			t.Errorf("account %d: %#v (found %t, %v), want %#v", tt.account, tt.got, found, err, tt.want)
		}
		if tt.at.IsZero() {
			continue
		}
		var n int
		if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM settings WHERE coalesce(account_id, 0) = $1 AND updated_by = $2 AND updated_at = $3`, tt.account, tt.by, tt.at).Scan(&n); err != nil || n != 1 {
			t.Errorf("account %d: %d rows of %T by %q at %s (%v), want 1", tt.account, n, tt.want, tt.by, tt.at, err)
		}
	}
	var n int
	if err := d.Owner.QueryRow(ctx, `SELECT count(*) FROM settings`).Scan(&n); err != nil || n != rows {
		t.Errorf("%d rows (%v), want %d", n, err, rows)
	}
	for _, v := range []settings.Value{&settings.DevboxLimits{}, &settings.DevboxQuoteDefaults{}, &settings.DevboxDeviceIDs{}, &settings.BotWakes{}, &settings.OwnerTimeZone{}} {
		if found, err := settings.Get(ctx, d.Owner, 3, v); err != nil || found {
			t.Errorf("an account that had no row has %#v (%v)", v, err)
		}
	}
}

// A row that would arrive changed, or not at all, stops the upgrade and leaves everything as it was.
func TestAWrongCopyIntoSettingsStopsTheUpgrade(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, settingsMigration)
	if _, err := d.Owner.Exec(ctx, `INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'ann_reader');
		INSERT INTO owner_time_zones (account_id, time_zone, reported_at) VALUES (1, 'Europe/Berlin', now());
		INSERT INTO devbox_spend_limits (account_id, box_usd) VALUES (1, 5)`); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ right, wrong, table string }{
		{"jsonb_build_object('enabled', enabled)", "jsonb_build_object('enabled', NOT enabled)", "3 of provider_plan_settings"},
		{"'', reported_at", "'', now() - interval '1 day'", "1 of owner_time_zones"},
		{"FROM owner_time_zones;", "FROM owner_time_zones WHERE false;", "1 of owner_time_zones"},
		{"'box_usd', box_usd, 'max_active', max_active, 'auto_approve'", "'max_active', max_active, 'auto_approve'", "1 of devbox_spend_limits"},
	} {
		dir := shippedMigrations(t, "")
		sql := string(dir[settingsMigration].Data)
		if strings.Count(sql, tt.right) != 1 {
			t.Fatalf("%q is not in the migration once", tt.right)
		}
		dir[settingsMigration].Data = []byte(strings.Replace(sql, tt.right, tt.wrong, 1))
		if err := db.MigrateFrom(ctx, d.Owner, dir); err == nil || !strings.Contains(err.Error(), tt.table+" differ") {
			t.Errorf("with %s: %v, want it to say %s", tt.wrong, err, tt.table)
		}
		var there bool
		if err := d.Owner.QueryRow(ctx, `SELECT to_regclass('settings') IS NOT NULL`).Scan(&there); err != nil || there {
			t.Fatalf("with %s: settings is there (%t, %v)", tt.wrong, there, err)
		}
	}
}

// Nothing in the database reads or writes the tables that settings took the place of.
func TestNothingUsesTheTablesThatSettingsReplaced(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	var used string
	if err := d.Owner.QueryRow(ctx, `SELECT coalesce(string_agg(name, ', '), '') FROM (
		SELECT 'view ' || viewname AS name FROM pg_views WHERE schemaname = 'public' AND definition ~ $1
		UNION ALL SELECT 'function ' || proname FROM pg_proc WHERE pronamespace = 'public'::regnamespace AND (prosrc ~ $1 OR pg_get_functiondef(oid) ~ $1)
		UNION ALL SELECT 'trigger ' || tgname FROM pg_trigger WHERE NOT tgisinternal AND tgrelid::regclass::text ~ $1
		UNION ALL SELECT 'foreign key ' || conname FROM pg_constraint WHERE contype = 'f' AND confrelid::regclass::text ~ $1) used`,
		`\m(`+movedToSettings+`)\M`).Scan(&used); err != nil || used != "" {
		t.Errorf("still used by %s (%v)", used, err)
	}
}

// Each account reads its own settings, and the whole server's that are for everyone to read: a provider's plan and the
// server's limits. A row of no account under any other scope is nobody's to read.
func TestSettingsAreSiloed(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	_, ann, bob := twoAccounts(t, d)
	if _, err := d.Owner.Exec(ctx, `DELETE FROM settings; INSERT INTO settings (account_id, scope, key, value) VALUES
		(1, 'owner', 'time_zone', '{"time_zone": "Europe/Berlin"}'), (1, 'devbox', 'limits', '{}'), (1, 'provider', 'claude', '{}'),
		(2, 'channels', 'bot_wakes', '{}'), (2, 'devbox_work', 'w/acme/app', '{}'),
		(NULL, 'provider', 'claude', '{}'), (NULL, 'devbox', 'server_limits', '{}'), (NULL, 'owner', 'time_zone', '{}'), (NULL, 'merging', 'switch', '{}')`); err != nil {
		t.Fatal(err)
	}
	const read = `SELECT coalesce(account_id, 0) || ' ' || scope || '/' || key FROM settings ORDER BY 1`
	if got, want := strings1(t, ann, read), []string{"0 devbox/server_limits", "0 provider/claude", "1 devbox/limits", "1 owner/time_zone", "1 provider/claude"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ann reads %v, want %v", got, want)
	}
	if got, want := strings1(t, bob, read), []string{"0 devbox/server_limits", "0 provider/claude", "2 channels/bot_wakes", "2 devbox_work/w/acme/app"}; !reflect.DeepEqual(got, want) {
		t.Errorf("bob reads %v, want %v", got, want)
	}
	if _, err := ann.Exec(ctx, `UPDATE settings SET value = '{}'`); err == nil {
		t.Error("an account's SQL changed settings")
	}
}
