package devbox_test

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// boxState puts the fixture's box in state, as its provisioning does.
func (f *loginsFixture) boxState(state string) {
	f.t.Helper()
	f.exec(`UPDATE devbox_instances SET state = $2 WHERE host_name = $1`, loginsBox, state)
}

// A box connects to Intelligence before its readiness checks have passed. Until they have, no path
// that places or moves a run by itself uses it, even for work it may take; once it is ready, the
// same path does.
func TestNothingIsPlacedOnABoxBeforeItIsReady(t *testing.T) {
	t.Parallel()
	auto := func(t *testing.T, f *loginsFixture) string {
		id, err := f.eng.StartRun(t.Context(), f.accountID, f.workflow, "Repo: /w/app\nfix it", workflow.HostAuto)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	for _, p := range []struct {
		name  string
		state string
		place func(t *testing.T, f *loginsFixture) string
	}{
		{"re-placed after a long wait", "verifying", func(_ *testing.T, f *loginsFixture) string {
			f.eng.Limits.ReplaceAfter = 30 * time.Minute
			id := f.queued("seed-host", "/w/app")
			f.now = f.now.Add(31 * time.Minute)
			f.load("seed-host", 95)
			f.load(loginsBox, 5)
			f.pass()
			return id
		}},
		{"a queue pass over a run on host auto", "verifying", func(_ *testing.T, f *loginsFixture) string {
			id := f.queued("seed-host", "/w/app")
			f.exec(`UPDATE workflow_runs SET host_auto = true WHERE id = $1`, id)
			f.pass()
			return id
		}},
		{"a new run on host auto", "verifying", auto},
		{"a new run on host auto, while the box installs", "bootstrapping", auto},
		{"a new run on host auto, while the box is made", "provisioning", auto},
		{"a queued run moved to host auto", "verifying", func(t *testing.T, f *loginsFixture) string {
			id := f.queued("seed-host", "/w/app")
			if _, err := f.eng.MoveRunHost(t.Context(), f.accountID, id, workflow.HostAuto); err != nil {
				t.Fatal(err)
			}
			return id
		}},
		{"released from its dependencies on host auto", "verifying", func(t *testing.T, f *loginsFixture) string {
			up := f.insertRun("seed-host", workflow.Running, f.now)
			id, err := f.eng.StartRunWithRepoAndDependencies(t.Context(), f.accountID, f.workflow, "fix it", workflow.HostAuto, "/w/app",
				[]string{up}, workflow.DependencyOnAnyFinish)
			if err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, up, f.now)
			if err := f.eng.ReconcileDependencies(t.Context()); err != nil {
				t.Fatal(err)
			}
			return id
		}},
		{"a start retry whose computer is away", "verifying", func(t *testing.T, f *loginsFixture) string {
			f.exec(`UPDATE hosts SET features = array_append(features, 'start_retry_keys')`)
			id := f.queued("seed-host", "/w/app")
			f.failStart(id, "seed-host", "workspace.create.request: paseo connection closed")
			f.exec(`UPDATE hosts SET connected = false WHERE name = 'seed-host'`)
			f.now = f.now.Add(workflow.StartReplaceGrace + 5*time.Minute)
			f.load("seed-host", 5)
			f.load(loginsBox, 5)
			f.exec(`UPDATE hosts SET last_seen = now()`) // host_status.online reads the real clock
			if err := f.eng.RetryStarts(t.Context()); err != nil {
				t.Fatal(err)
			}
			return id
		}},
	} {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			for _, state := range []string{p.state, "ready"} {
				t.Run(state, func(t *testing.T) {
					t.Parallel()
					f := newLogins(t)
					f.allow("example/app")
					f.boxState(state)
					want := "seed-host"
					if state == "ready" {
						want = loginsBox
					}
					f.on(p.place(t, f), want, "a box that is "+state)
				})
			}
		})
	}
}

// What is on a box already is left alone while its checks run again: a running run goes on, and a
// queued one waits there, saying why, and starts once the box is ready.
func TestRunsAlreadyOnABoxWaitForItsChecksThere(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	running := f.insertRun(loginsBox, workflow.Running, f.now)
	queued := f.queued(loginsBox, "/w/app")
	f.boxState("verifying")
	f.pass()
	f.on(running, loginsBox, "a running run")
	f.on(queued, loginsBox, "a queued run")
	if s := f.status(running); s != workflow.Running {
		t.Errorf("the running run is %s", s)
	}
	if s := f.status(queued); s != workflow.Queued {
		t.Errorf("a run started on a box that is not ready: %s", s)
	}
	if why := f.text(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, queued); why != loginsBox+" is still being set up: it takes work once its readiness checks pass" {
		t.Errorf("queue reason = %q", why)
	}
	f.boxState("ready")
	f.pass()
	if s := f.status(queued); s == workflow.Queued {
		t.Errorf("the run did not start once its box was ready: %s", f.text(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, queued))
	}
}
