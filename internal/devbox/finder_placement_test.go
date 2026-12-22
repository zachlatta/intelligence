package devbox_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	finderProviders = `[{"name":"claude","models":[{"id":"claude-sonnet-4-6"}]}]`
	finderBoth      = `[{"directory":"/w/app","name":"app","kind":"git"},{"directory":"/w/other","name":"other","kind":"git"}]`
)

// finderFixture has a full seed-host with two repositories, a ready box, devbox-f-1, with room and
// only /w/app, and a workflow whose project finder picks the repository.
func finderFixture(t *testing.T, now time.Time) *fixture {
	t.Helper()
	f := setup(t)
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1, projects = $2::jsonb, providers = $3::jsonb
		WHERE name = 'seed-host'`, now, finderBoth, finderProviders)
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('seed-host', $1, 1, 8, 95, 7.5, 68719476736, 1073741824)`, now.Add(-time.Minute))
	f.exec(`UPDATE workflow_versions SET definition = $2 WHERE workflow_id = $1`, f.workflow,
		`{"trigger":"task","host":"seed-host","project":{"mode":"match","provider":"claude","model":"claude-sonnet-4-6"},"orchestrator":{"provider":"claude","model":"claude-sonnet-4-6"},"steps":[{"id":"do","title":"Do","prompt":"go"}]}`)
	f.exec(`INSERT INTO hosts (name, stream_id, connected, last_seen, ephemeral, projects, providers)
		VALUES ('devbox-f-1', gen_random_uuid(), true, $1, true, '[{"directory":"/w/app","name":"app","kind":"git"}]'::jsonb, $2::jsonb)`, now, finderProviders)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('devbox-f-1', $1, 'hash-f-1', $2)`, f.accountID, now)
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ('devbox-f-1', $1, 1, 8, 5, 0.2, 68719476736, 60000000000)`, now.Add(-time.Minute))
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, state, hourly_usd, created_at, ready_at, hard_expires_at)
		VALUES ($1, 'devbox-f-1', 'hetzner_auction', 'ready', 0.18, $2, $2, $3)`, f.accountID, now, now.Add(8*time.Hour))
	f.allowOnBoxes("/w/app", "example/app")
	f.allowOnBoxes("/w/other", "example/other")
	return f
}

func (f *fixture) hostOf(id string) (h string) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT host FROM workflow_runs WHERE id = $1`, id).Scan(&h); err != nil {
		f.t.Fatal(err)
	}
	return h
}

// A run whose project is still to be found may turn out to need any login, so it never goes to a
// burst box by itself, even one with every repository its workflow is allowed there. Only naming one
// with a "Repo:" line chooses the project, for a new run.
func TestHostAutoKeepsAProjectFinderOffABox(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, input, boxHas, moved, started string
	}{
		{"no repository named", "fix the login page", "", "seed-host", "seed-host"},
		{"a named repository no host has", "Repo: /w/none\nfix it", "", "seed-host", "seed-host"},
		{"a named repository the box lacks", "Repo: /w/other\nfix it", "", "seed-host", "seed-host"},
		{"a named repository the box has", "Repo: /w/app\nfix it", "", "seed-host", "devbox-f-1"},
		{"a box with every choice", "fix the login page", finderBoth, "seed-host", "seed-host"},
		{"a box with every choice, and a repository no host has", "Repo: /w/none\nfix it", finderBoth, "seed-host", "seed-host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, now := context.Background(), t0
			f := finderFixture(t, now)
			if tc.boxHas != "" {
				f.exec(`UPDATE hosts SET projects = $1::jsonb WHERE name = 'devbox-f-1'`, tc.boxHas)
			}
			eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })

			moved := f.insertRun("seed-host", workflow.Queued, now)
			f.exec(`UPDATE workflow_runs SET input = $2 WHERE id = $1`, moved, tc.input)
			if _, err := eng.MoveRunHost(ctx, f.accountID, moved, workflow.HostAuto); err != nil {
				t.Fatal(err)
			}
			if h := f.hostOf(moved); h != tc.moved {
				t.Errorf("MoveRunHost put the queued run on %s, want %s", h, tc.moved)
			}
			f.exec(`UPDATE workflow_runs SET status = 'succeeded' WHERE id = $1`, moved)

			started, err := eng.StartRun(ctx, f.accountID, f.workflow, tc.input, workflow.HostAuto)
			if err != nil {
				t.Fatal(err)
			}
			if h := f.hostOf(started); h != tc.started {
				t.Errorf("StartRun put the run on %s, want %s", h, tc.started)
			}
		})
	}
}

// With its own host away, a finder's run is not sent to a box either: a new one is
// refused with the reason, and one waiting on its dependencies stays where it is.
func TestHostAutoWithOnlyABoxConnected(t *testing.T) {
	t.Parallel()
	ctx, now := context.Background(), t0
	f := finderFixture(t, now)
	f.exec(`UPDATE hosts SET stream_id = NULL, connected = false WHERE name = 'seed-host'`)
	eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })

	if id, err := eng.StartRun(ctx, f.accountID, f.workflow, "fix the login page", workflow.HostAuto); err == nil {
		t.Errorf("StartRun put the run on %s", f.hostOf(id))
	} else if !strings.Contains(err.Error(), "devbox_allowed_work") {
		t.Errorf("the refusal does not say why the box is no use: %v", err)
	}
	waiting := f.insertRun("seed-host", workflow.WaitingDependency, now)
	if _, err := eng.MoveRunHost(ctx, f.accountID, waiting, workflow.HostAuto); err != nil {
		t.Fatal(err)
	}
	if h := f.hostOf(waiting); h != "seed-host" {
		t.Errorf("MoveRunHost put the waiting run on %s", h)
	}
}

// The queue leaves such a run where it is too, until its project is chosen.
func TestAProjectFinderNeverMovesToABox(t *testing.T) {
	t.Parallel()
	ctx, now := context.Background(), t0
	f := finderFixture(t, now)
	f.exec(`UPDATE hosts SET projects = $1::jsonb WHERE name = 'devbox-f-1'`, finderBoth)
	run := func(input string) string {
		id := f.insertRun("seed-host", workflow.Queued, now)
		f.exec(`UPDATE workflow_runs SET input = $2 WHERE id = $1`, id, input)
		return id
	}
	open, named := run("fix the login page"), run("Repo: /w/app\nfix it")
	eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{open, named} {
		if h := f.hostOf(id); h != "seed-host" {
			t.Errorf("a run with no project chosen moved to %s", h)
		}
	}
	f.exec(`UPDATE workflow_runs SET repo = '/w/app', project_selected = true WHERE id = $1`, named)
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	if h := f.hostOf(named); h != "devbox-f-1" {
		t.Errorf("with its project chosen the run stayed on %s", h)
	}
}
