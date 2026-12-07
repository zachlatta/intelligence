package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/scheduler"
)

// The server runs V2's pool scheduler: a container run waiting in its pool is placed on a container
// host without anyone asking, and a V1 run beside it is left to the queue.
func TestServerRunsThePoolScheduler(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	now := time.Now().UTC()
	var wf, v2, v1 string
	for _, q := range []string{
		`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'ann', 'x', 'role_1')`,
		`INSERT INTO hosts (name, last_seen, stream_id, runtime, arch, cpus, mem_total, disk_of, disk_total, disk_free, docker_version, capacity_at)
			VALUES ('v2-host', now(), gen_random_uuid(), 'container', 'amd64', 8, 34359738368, 'docker', 1099511627776, 1099511627776, '27.3.1', now()),
			       ('v1-host', now(), gen_random_uuid(), 'paseo', NULL, NULL, NULL, NULL, NULL, NULL, '', NULL)`,
		`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('v2-host', 1, 'k2', now()), ('v1-host', 1, 'k1', now())`,
	} {
		if _, err := d.Owner.Exec(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
		VALUES (1, 'Task', 1, now(), now()) RETURNING id::text`).Scan(&wf); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at)
		VALUES ($1, 1, 1, '{}', now())`, wf); err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, created_at, updated_at)
		VALUES (1, $1, 1, $2, $3, '', 'queued', $4, now(), now()) RETURNING id::text`
	if err := d.Owner.QueryRow(t.Context(), insert, wf, "", "v2", "container").Scan(&v2); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(t.Context(), insert, wf, "v1-host", "v1", "paseo").Scan(&v1); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(t.Context(), d.Owner, func(tx pgx.Tx) error {
		return scheduler.Enqueue(t.Context(), tx, v2, scheduler.Request{CPUs: 1, Mem: 1 << 30}, now)
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := New(Config{Context: ctx, Version: "test", DB: d.Owner, Readonly: d.Readonly, SchedulerInterval: 20 * time.Millisecond,
		VoiceMemoInterval: time.Hour})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d", rec.Code)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var host string
		if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(host, '') FROM run_placements WHERE run_id = $1`, v2).Scan(&host); err != nil {
			t.Fatal(err)
		}
		if host == "v2-host" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("container run not placed by the server's scheduler (on %q)", host)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var v1Host, v1Pool string
	if err := d.Owner.QueryRow(t.Context(), `SELECT host, coalesce(pool, '') FROM workflow_runs WHERE id = $1`, v1).Scan(&v1Host, &v1Pool); err != nil {
		t.Fatal(err)
	}
	if v1Host != "v1-host" || v1Pool != "" {
		t.Errorf("V1 run touched by the scheduler: host %q pool %q", v1Host, v1Pool)
	}
	if n := countRows(t, d, `SELECT count(*) FROM run_placements WHERE run_id = $1`, v1); n != 0 {
		t.Errorf("V1 run has %d placements", n)
	}
}

func countRows(t *testing.T, d dbtest.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := d.Owner.QueryRow(t.Context(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
