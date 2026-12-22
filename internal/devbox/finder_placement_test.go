package devbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// A run whose project is still to be found picks from its host's repositories. A burst box has
// only some of them, so such a run moves to one only when it names a repository the box has, or
// the box has every one its own host does; otherwise it would work in the wrong project.
func TestAProjectFinderMovesOnlyToABoxWithItsChoices(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := context.Background()
	now := t0
	const provs = `[{"name":"claude","models":[{"id":"claude-sonnet-4-6"}]}]`
	const both = `[{"directory":"/w/app","name":"app","kind":"git"},{"directory":"/w/other","name":"other","kind":"git"}]`
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1, projects = $2::jsonb, providers = $3::jsonb
		WHERE name = 'seed-host'`, now, both, provs)
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('seed-host', $1, 1, 8, 95, 7.5, 68719476736, 1073741824)`, now.Add(-time.Minute))
	f.exec(`UPDATE workflow_versions SET definition = $2 WHERE workflow_id = $1`, f.workflow,
		`{"trigger":"task","host":"seed-host","project":{"mode":"match","provider":"claude","model":"claude-sonnet-4-6"},"orchestrator":{"provider":"claude","model":"claude-sonnet-4-6"},"steps":[{"id":"do","title":"Do","prompt":"go"}]}`)
	f.exec(`INSERT INTO hosts (name, stream_id, connected, last_seen, ephemeral, projects, providers)
		VALUES ('devbox-f-1', gen_random_uuid(), true, $1, true, '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb, $2::jsonb)`, now, provs)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('devbox-f-1', $1, 'hash-f-1', $2)`, f.accountID, now)
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('devbox-f-1', $1, 1, 8, 5, 0.2, 68719476736, 60000000000)`, now.Add(-time.Minute))
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, state, hourly_usd, created_at, ready_at, hard_expires_at)
		VALUES ($1, 'devbox-f-1', 'hetzner_auction', 'ready', 0.18, $2, $2, $3)`, f.accountID, now, now.Add(8*time.Hour))
	run := func(input string) string {
		id := f.insertRun("seed-host", workflow.Queued, now)
		f.exec(`UPDATE workflow_runs SET input = $2 WHERE id = $1`, id, input)
		return id
	}
	hostOf := func(id string) (h string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, `SELECT host FROM workflow_runs WHERE id = $1`, id).Scan(&h); err != nil {
			t.Fatal(err)
		}
		return h
	}
	open, there, elsewhere := run("fix the login page"), run("Repo: /w/app\nfix it"), run("Repo: /w/other\nfix it")
	eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	if h := hostOf(open); h != "seed-host" {
		t.Errorf("a run with no repository named moved to %s, which has only one of its choices", h)
	}
	if h := hostOf(elsewhere); h != "seed-host" {
		t.Errorf("a run naming /w/other moved to %s, which lacks it", h)
	}
	if h := hostOf(there); h != "devbox-f-1" {
		t.Errorf("a run naming /w/app stayed on %s", h)
	}

	// The box has room again, and no other run wants it.
	f.exec(`UPDATE workflow_runs SET status = 'succeeded' WHERE id IN ($1, $2)`, there, elsewhere)
	f.exec(`UPDATE hosts SET projects = $1::jsonb WHERE name = 'devbox-f-1'`, both)
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	if h := hostOf(open); h != "devbox-f-1" {
		var why string
		_ = f.d.Owner.QueryRow(ctx, `SELECT queue_reason FROM workflow_runs WHERE id = $1`, open).Scan(&why)
		t.Errorf("a run stayed on %s though the box has every choice (%s)", h, why)
	}
}
