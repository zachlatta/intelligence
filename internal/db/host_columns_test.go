package db_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

const hostColumnsMigration = "20270101T1153_host_columns.sql"

// What five tables held of a host arrives on its row, in the form that the program reads, and the two views say the
// same of every host. So do filesystems of two minutes, which two reports at once could leave: only the host's next report
// put that right, and one that is gone sends none. A host with a memory ceiling, a column that goes, stops the upgrade with
// nothing changed.
func TestHostColumnsMigrationCopiesEveryHost(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, hostColumnsMigration)
	exec := func(sql string) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	one := func(sql string) (out string) {
		t.Helper()
		if err := d.Owner.QueryRow(ctx, sql).Scan(&out); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return out
	}
	exec(`INSERT INTO hosts (name, last_seen, connected, stream_id, runtime, lifecycle, ephemeral, intermittent, archived_at, cpus, mem_total, disk_total, disk_free, capacity_at, run_slots,
			start_retry_keys, scoped_remove, bot_lanes, bot_keep_files, run_handovers, bot_sessions, started_at) VALUES
		('full', now() + interval '1 hour', true, gen_random_uuid(), 'both', 'ready', false, false, NULL, 32, 128000000000, 1000000000000, 400000000000, now(), 6, true, true, true, true, true, true, '2026-12-30T00:00Z'),
		('some', now() - interval '3 hours', false, NULL, 'paseo', 'lost', false, true, NULL, 8, 16000000000, 500000000000, 100000000000, now(), NULL, false, false, true, false, true, false, NULL),
		('none', now() + interval '1 hour', true, gen_random_uuid(), 'container', 'draining', true, false, NULL, NULL, NULL, NULL, NULL, NULL, NULL, false, false, false, false, false, false, NULL),
		('away', now() - interval '9 days', false, NULL, 'paseo', 'drained', false, false, now(), NULL, NULL, NULL, NULL, NULL, NULL, false, false, false, false, false, false, NULL)`)
	// A limit that is null is none of its own, and 0 turns it off. "gone" has no row in hosts: what was kept of it stays behind.
	exec(`INSERT INTO host_admission_overrides (host, max_concurrent_runs, cpu_pct, mem_pct, mem_peak_pct, load_per_cpu, reserved_memory_bytes, reserved_cpus, note, updated_at, min_disk_free_bytes) VALUES
		('full', 0, 92.5, 1e-7, 100, 0.1, 9007199254740993, 1.1, 'kept "as is"', '2026-12-01T01:02:03.123456Z', 0),
		('some', NULL, NULL, NULL, NULL, NULL, NULL, 2, '', '2026-12-02T00:00Z', NULL), ('gone', 1, NULL, NULL, NULL, NULL, NULL, NULL, '', now(), NULL)`)
	exec(`INSERT INTO host_filesystems (host, mount, device, fs_type, total, available, minute) VALUES
		('full', '/', '/dev/a', 'ext4', 1000, 400, '2026-12-31T00:01Z'), ('full', '/data "x"', '', '', 0, 0, '2026-12-31T00:01Z'), ('gone', '/', 'b', 'xfs', 5, 5, now()),
		('away', '/', '/dev/a', 'ext4', 9, 4, '2026-12-22T10:00Z'), ('away', '/x', '/dev/b', 'xfs', 8, 3, '2026-12-22T10:01Z')`)
	exec(`INSERT INTO host_gpus (host, uuid, idx, model, vram_bytes, mig, seen_at) VALUES ('full', 'GPU-b', 1, 'X 100', 24000000000, true, now()), ('full', 'GPU-a', 0, '', 0, false, now())`)
	exec(`INSERT INTO host_probes (host, running, version, error, tracked, received_at) VALUES ('full', true, 'v1', '', 12, '2026-12-31T00:00:00.000001Z'), ('some', false, '', 'no kernel', 0, '2026-12-31T00:00Z'), ('gone', true, '', '', 1, now())`)
	exec(`INSERT INTO host_provider_refusals (host, provider, error, at, daemon_started_at, catalog_entry) VALUES
		('full', 'claude', 'not enabled', '2026-12-31T00:00Z', '2026-12-30T00:00Z', '{"name":"claude","note":null}'), ('full', 'codex', '', '2026-12-31T00:00Z', NULL, NULL), ('gone', 'codex', 'x', now(), NULL, NULL)`)
	exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, mem_total, mem_available_min) SELECT h, date_trunc('minute', now()), 12, 8, 10, 64000000000, 32000000000 FROM unnest('{full,some,none}'::text[]) h`)
	const views = `SELECT (SELECT jsonb_agg(to_jsonb(v) ORDER BY name)::text FROM host_status v) || E'\n' || (SELECT jsonb_agg(to_jsonb(v) ORDER BY host)::text FROM host_capacity v)`

	exec(`UPDATE hosts SET mem_ceiling_bytes = 1 WHERE name = 'some'`)
	if err := db.Migrate(ctx, d.Owner); err == nil || !strings.Contains(err.Error(), "hosts differ from what they were copied from: mem_ceiling_bytes some") {
		t.Fatalf("with a memory ceiling: %v", err)
	}
	exec(`UPDATE hosts SET mem_ceiling_bytes = 0`) // which is still there
	before := one(views)
	if err := db.Migrate(ctx, d.Owner); err != nil {
		t.Fatal(err)
	}
	if got := one(views); got != before {
		t.Errorf("host_status and host_capacity say\n%s\nwant as before\n%s", got, before)
	}

	for host, want := range map[string][6]string{
		"full": {
			`{"note": "kept \"as is\"", "cpuPct": 92.5, "memPct": 0.0000001, "updatedAt": "2026-12-01T01:02:03.123456+00:00", "loadPerCpu": 0.1, "memPeakPct": 100, "reservedCpus": 1.1, "minDiskFreeBytes": 0, "maxConcurrentRuns": 0, "reservedMemoryBytes": 9007199254740993}`,
			`[{"type": "ext4", "mount": "/", "total": 1000, "device": "/dev/a", "available": 400}, {"type": "", "mount": "/data \"x\"", "total": 0, "device": "", "available": 0}]`,
			`[{"mig": false, "uuid": "GPU-a", "index": 0, "model": "", "vramBytes": 0}, {"mig": true, "uuid": "GPU-b", "index": 1, "model": "X 100", "vramBytes": 24000000000}]`,
			`{start_retry_keys,scoped_remove,bot_lanes,bot_keep_files,run_handovers,bot_sessions}`,
			`{"probe": {"error": "", "running": true, "tracked": 12, "version": "v1", "received_at": "2026-12-31T00:00:00.000001+00:00"}, "provider_refusals": {"codex": {"at": "2026-12-31T00:00:00+00:00", "error": "", "catalog_entry": null, "daemon_started_at": null}, "claude": {"at": "2026-12-31T00:00:00+00:00", "error": "not enabled", "catalog_entry": {"name": "claude", "note": null}, "daemon_started_at": "2026-12-30T00:00:00+00:00"}}}`,
			`false 1`},
		"some": {`{"updatedAt": "2026-12-02T00:00:00+00:00", "reservedCpus": 2}`, `[]`, `[]`, `{bot_lanes,run_handovers}`,
			`{"probe": {"error": "no kernel", "running": false, "tracked": 0, "version": "", "received_at": "2026-12-31T00:00:00+00:00"}}`, `false none`},
		"none": {`{}`, `[]`, `[]`, `{}`, `{}`, `true none`},
		"away": {`{}`, `[{"type": "ext4", "mount": "/", "total": 9, "device": "/dev/a", "available": 4}, {"type": "xfs", "mount": "/x", "total": 8, "device": "/dev/b", "available": 3}]`, `[]`, `{}`, `{}`, `true 1`},
	} {
		var got [6]string
		if err := d.Owner.QueryRow(ctx, `SELECT limits::text, filesystems::text, gpus::text, features::text, state::text, draining || ' ' || coalesce(extract(minute FROM filesystems_at)::text, 'none')
			FROM hosts WHERE name = $1`, host).Scan(&got[0], &got[1], &got[2], &got[3], &got[4], &got[5]); err != nil {
			t.Fatal(err)
		}
		for i, col := range []string{"limits", "filesystems", "gpus", "features", "state", "draining and the minute of filesystems_at"} {
			if got[i] != want[i] {
				t.Errorf("%s of %s: %s\nwant %s", col, host, got[i], want[i])
			}
		}
	}
	if got := one(`SELECT string_agg(n::text, ' ') FROM (SELECT count(*) FROM old_host_admission_overrides UNION ALL SELECT count(*) FROM old_host_filesystems UNION ALL SELECT count(*) FROM old_host_gpus
		UNION ALL SELECT count(*) FROM old_host_probes UNION ALL SELECT count(*) FROM old_host_provider_refusals) c(n)`); got != "3 5 2 3 3" {
		t.Errorf("rows left in the old tables = %s, want all: 3 5 2 3 3", got)
	}
}
