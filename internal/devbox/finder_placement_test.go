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
	return f
}

func (f *fixture) hostOf(id string) (h string) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT host FROM workflow_runs WHERE id = $1`, id).Scan(&h); err != nil {
		f.t.Fatal(err)
	}
	return h
}

// Starting a run on host auto, and setting a queued or waiting one to it, follow the queue's rule:
// a run whose project is still to be found takes a burst box only if the box has its choices.
func TestHostAutoKeepsAProjectFinderOffABoxWithoutItsChoices(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, input, boxHas, want string
	}{
		{"no repository named", "fix the login page", "", "seed-host"},
		{"a named repository no host has", "Repo: /w/none\nfix it", "", "seed-host"},
		{"a named repository the box lacks", "Repo: /w/other\nfix it", "", "seed-host"},
		{"a named repository the box has", "Repo: /w/app\nfix it", "", "devbox-f-1"},
		{"a box with every choice", "fix the login page", finderBoth, "devbox-f-1"},
		{"a box with every choice, and a repository no host has", "Repo: /w/none\nfix it", finderBoth, "devbox-f-1"},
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
			if h := f.hostOf(moved); h != tc.want {
				t.Errorf("MoveRunHost put the queued run on %s, want %s", h, tc.want)
			}
			f.exec(`UPDATE workflow_runs SET status = 'succeeded' WHERE id = $1`, moved)

			started, err := eng.StartRun(ctx, f.accountID, f.workflow, tc.input, workflow.HostAuto)
			if err != nil {
				t.Fatal(err)
			}
			if h := f.hostOf(started); h != tc.want {
				t.Errorf("StartRun put the run on %s, want %s", h, tc.want)
			}
		})
	}
}

// With its own host away, a finder's run is not sent to a box that lacks its choices: a new one is
// refused with the reason, and one waiting on its dependencies stays where it is.
func TestHostAutoWithOnlyABoxWithoutTheFindersChoices(t *testing.T) {
	t.Parallel()
	ctx, now := context.Background(), t0
	f := finderFixture(t, now)
	f.exec(`UPDATE hosts SET stream_id = NULL, connected = false WHERE name = 'seed-host'`)
	eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })

	if id, err := eng.StartRun(ctx, f.accountID, f.workflow, "fix the login page", workflow.HostAuto); err == nil {
		t.Errorf("StartRun put the run on %s", f.hostOf(id))
	} else if !strings.Contains(err.Error(), "Repo:") {
		t.Errorf("the refusal does not say how to use the box: %v", err)
	}
	waiting := f.insertRun("seed-host", workflow.WaitingDependency, now)
	if _, err := eng.MoveRunHost(ctx, f.accountID, waiting, workflow.HostAuto); err != nil {
		t.Fatal(err)
	}
	if h := f.hostOf(waiting); h != "seed-host" {
		t.Errorf("MoveRunHost put the waiting run on %s", h)
	}
}

// A run whose project is still to be found picks from its host's repositories. A burst box has
// only some of them, so such a run moves to one only when it names a repository the box has, or
// the box has every one its own host does; otherwise it would work in the wrong project.
func TestAProjectFinderMovesOnlyToABoxWithItsChoices(t *testing.T) {
	t.Parallel()
	ctx, now := context.Background(), t0
	f := finderFixture(t, now)
	run := func(input string) string {
		id := f.insertRun("seed-host", workflow.Queued, now)
		f.exec(`UPDATE workflow_runs SET input = $2 WHERE id = $1`, id, input)
		return id
	}
	open, there, elsewhere := run("fix the login page"), run("Repo: /w/app\nfix it"), run("Repo: /w/other\nfix it")
	eng := workflow.NewEngine(f.d.Owner, func() time.Time { return now })
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	if h := f.hostOf(open); h != "seed-host" {
		t.Errorf("a run with no repository named moved to %s, which has only one of its choices", h)
	}
	if h := f.hostOf(elsewhere); h != "seed-host" {
		t.Errorf("a run naming /w/other moved to %s, which lacks it", h)
	}
	if h := f.hostOf(there); h != "devbox-f-1" {
		t.Errorf("a run naming /w/app stayed on %s", h)
	}

	// The box has room again, and no other run wants it.
	f.exec(`UPDATE workflow_runs SET status = 'succeeded' WHERE id IN ($1, $2)`, there, elsewhere)
	f.exec(`UPDATE hosts SET projects = $1::jsonb WHERE name = 'devbox-f-1'`, finderBoth)
	if err := eng.StartQueued(ctx); err != nil {
		t.Fatal(err)
	}
	if h := f.hostOf(open); h != "devbox-f-1" {
		var why string
		_ = f.d.Owner.QueryRow(ctx, `SELECT queue_reason FROM workflow_runs WHERE id = $1`, open).Scan(&why)
		t.Errorf("a run stayed on %s though the box has every choice (%s)", h, why)
	}
}
