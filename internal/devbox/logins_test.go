package devbox_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A burst box has no PDW login, vault or other login of the account's. These tests check that no
// run reaches one unless its workflow and repository are recorded as working without them
// (devbox_allowed_work), whatever the way in.

const (
	loginsBox   = "devbox-l-1"
	loginsRepos = `[{"directory":"/w/app","name":"app","kind":"git","originUrl":"git` + "@" + `github.com:Example/App.git"},
		{"directory":"/w/data","name":"data","kind":"git","originUrl":"https://github.com/example/private-data"},
		{"directory":"/w/local","name":"local","kind":"git"}]`
	loginsDef = `{"trigger":"task","host":%q,"project":{"mode":"match","provider":"claude","model":"claude-sonnet-4-6"},
		"orchestrator":{"provider":"claude","model":"claude-sonnet-4-6"},
		"steps":[{"id":"build","title":"Build","kind":"work","prompt":"build it"},{"id":"send","title":"Send","kind":"work","prompt":"send it"}]}`
)

type loginsFixture struct {
	*fixture
	now time.Time
	eng *workflow.Engine
}

// newLogins has a full seed-host and a ready box with room, the models and every repository
// seed-host has (cloning grants nothing). No work is allowed on the box yet.
func newLogins(t *testing.T) *loginsFixture {
	t.Helper()
	f := &loginsFixture{fixture: setup(t), now: t0}
	f.eng = workflow.NewEngine(f.d.Owner, func() time.Time { return f.now })
	f.exec(`UPDATE hosts SET stream_id = gen_random_uuid(), connected = true, last_seen = $1, projects = $2::jsonb, providers = $3::jsonb
		WHERE name = 'seed-host'`, f.now, loginsRepos, finderProviders)
	f.exec(`UPDATE workflow_versions SET definition = $2 WHERE workflow_id = $1`, f.workflow, fmt.Sprintf(loginsDef, "seed-host"))
	f.exec(`INSERT INTO hosts (name, stream_id, connected, last_seen, ephemeral, projects, providers, run_handovers)
		VALUES ($1, gen_random_uuid(), true, $2, true, $3::jsonb, $4::jsonb, true)`, loginsBox, f.now, loginsRepos, finderProviders)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, 'hash-l-1', $3)`, loginsBox, f.accountID, f.now)
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, state, hourly_usd, created_at, ready_at, hard_expires_at)
		VALUES ($1, $2, 'hetzner_auction', 'ready', 0.18, $3, $3, $4)`, f.accountID, loginsBox, f.now, f.now.Add(8*time.Hour))
	f.load("seed-host", 95)
	f.load(loginsBox, 5)
	return f
}

// load reports host as up now, with its CPU at cpu percent.
func (f *loginsFixture) load(host string, cpu int) {
	f.t.Helper()
	avail := int64(60000000000)
	if cpu > 50 {
		avail = 1 << 30
	}
	f.exec(`UPDATE hosts SET last_seen = $2 WHERE name = $1`, host, f.now)
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min)
		VALUES ($1, $2, 1, 8, $3, 0.2, 68719476736, $4)
		ON CONFLICT (host, minute) DO UPDATE SET cpu_avg_pct = EXCLUDED.cpu_avg_pct, mem_available_min = EXCLUDED.mem_available_min`,
		host, f.now.Add(-time.Minute), cpu, avail)
}

// allow records that the fixture's workflow works on repo without any login.
func (f *loginsFixture) allow(repo string) {
	f.t.Helper()
	f.exec(`INSERT INTO devbox_allowed_work (account_id, workflow_id, repository) VALUES ($1, $2, $3)`, f.accountID, f.workflow, repo)
}

// queued is a run waiting on host with dir chosen for it ("": its project is not chosen yet).
func (f *loginsFixture) queued(host, dir string) string {
	f.t.Helper()
	id := f.insertRun(host, workflow.Queued, f.now)
	if dir != "" {
		f.exec(`UPDATE workflow_runs SET repo = $2, project_selected = true WHERE id = $1`, id, dir)
	}
	return id
}

// schedule marks run as started by a schedule.
func (f *loginsFixture) schedule(run string) {
	f.t.Helper()
	f.exec(`WITH s AS (INSERT INTO workflow_schedules (account_id, workflow_id, name, input, every_seconds)
			VALUES ($1, $2, 'Nightly', 'do work', 3600) RETURNING id)
		UPDATE workflow_runs SET schedule_id = (SELECT id FROM s) WHERE id = $3`, f.accountID, f.workflow, run)
}

func (f *loginsFixture) pass() {
	f.t.Helper()
	if err := f.eng.StartQueued(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *loginsFixture) text(sql string, args ...any) (s string) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return s
}

func (f *loginsFixture) status(run string) string {
	f.t.Helper()
	return f.text(`SELECT status FROM workflow_runs WHERE id = $1`, run)
}

func (f *loginsFixture) on(run, host, why string) {
	f.t.Helper()
	if h := f.hostOf(run); h != host {
		f.t.Errorf("%s: run is on %s, want %s", why, h, host)
	}
}

// moveKinds are the kinds of run's host moves, in order.
func (f *loginsFixture) moveKinds(run string) string {
	f.t.Helper()
	return f.text(`SELECT coalesce(string_agg(kind, ' ' ORDER BY id), '') FROM workflow_run_host_moves WHERE run_id = $1`, run)
}

// The case that was found: a full computer, a ready box with room, the models and the repositories,
// and six scheduled runs waiting, five on one private repository and one on another. Every one stays
// queued on its own computer, and starts there once it has room.
func TestScheduledRunsStayOffAReadyBox(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	var runs []string
	for i := range 6 {
		dir := "/w/data"
		if i == 5 {
			dir = "/w/app"
		}
		id := f.queued("seed-host", dir)
		f.schedule(id)
		runs = append(runs, id)
	}
	for range 2 {
		f.pass()
	}
	for i, id := range runs {
		f.on(id, "seed-host", fmt.Sprintf("scheduled run %d", i+1))
		if s := f.status(id); s != workflow.Queued {
			t.Errorf("scheduled run %d is %s, want queued", i+1, s)
		}
		if k := f.moveKinds(id); k != "" {
			t.Errorf("scheduled run %d moved: %s", i+1, k)
		}
	}
	started := map[string]bool{}
	for range 8 {
		f.now = f.now.Add(time.Minute)
		f.load("seed-host", 5)
		f.load(loginsBox, 5)
		f.pass()
		for _, id := range runs {
			if f.status(id) != workflow.Queued && !started[id] {
				started[id] = true
				f.on(id, "seed-host", "a started scheduled run")
				f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, id, f.now)
			}
		}
	}
	if len(started) != len(runs) {
		t.Errorf("%d of %d scheduled runs started once their computer had room", len(started), len(runs))
	}
}

// Everything not recorded as working without a login stays: an unknown workflow, an unknown
// repository, one with no known origin, a project not chosen yet, and any scheduled run, even of
// allowed work. The box has every repository cloned, which changes nothing.
func TestOnlyRecordedWorkMovesToABox(t *testing.T) {
	t.Parallel()
	t.Run("nothing recorded", func(t *testing.T) {
		t.Parallel()
		f := newLogins(t)
		runs := map[string]string{"unknown workflow and repository": f.queued("seed-host", "/w/app"), "unchosen project": f.queued("seed-host", ""),
			"home directory": f.queued("seed-host", "")}
		f.exec(`UPDATE workflow_runs SET project_selected = true WHERE id = $1`, runs["home directory"])
		f.pass()
		for why, id := range runs {
			f.on(id, "seed-host", why)
		}
	})
	t.Run("one workflow on one repository recorded", func(t *testing.T) {
		t.Parallel()
		f := newLogins(t)
		f.allow("example/app")
		var other string
		if err := f.d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, version, created_at, updated_at)
			VALUES ($1, 'Other', 1, $2, $2) RETURNING id`, f.accountID, t0).Scan(&other); err != nil {
			t.Fatal(err)
		}
		f.exec(`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
			SELECT $1, 1, account_id, definition, created_at FROM workflow_versions WHERE workflow_id = $2`, other, f.workflow)
		unknownWorkflow := f.queued("seed-host", "/w/app")
		f.exec(`UPDATE workflow_runs SET workflow_id = $2 WHERE id = $1`, unknownWorkflow, other)
		scheduled := f.queued("seed-host", "/w/app")
		f.schedule(scheduled)
		retried := f.queued("seed-host", "/w/app")
		f.exec(`UPDATE workflow_runs SET retried_from_run_id = $2 WHERE id = $1`, retried, scheduled)
		mixed := f.queued("seed-host", "/w/app")
		f.exec(`UPDATE workflow_runs SET requested_repo = '/w/data' WHERE id = $1`, mixed)
		stay := map[string]string{"unknown workflow": unknownWorkflow, "unknown repository": f.queued("seed-host", "/w/data"),
			"repository with no origin": f.queued("seed-host", "/w/local"), "unchosen project": f.queued("seed-host", ""),
			"scheduled run": scheduled, "retry of a scheduled run": retried, "allowed and other repository": mixed}
		allowed := f.queued("seed-host", "/w/app")
		f.pass()
		for why, id := range stay {
			f.on(id, "seed-host", why)
			if s := f.status(id); s != workflow.Queued {
				t.Errorf("%s is %s, want queued", why, s)
			}
		}
		f.on(allowed, loginsBox, "allowed work")
		if s := f.status(allowed); s == workflow.Queued {
			t.Errorf("allowed work did not start on the box: %s", f.text(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, allowed))
		}
	})
}

// Every way the system places or moves a run gives the same answer: allowed work (/w/app) goes to
// the box, and work that may need a login (/w/data) never does.
func TestEveryPlacementPathKeepsWorkThatNeedsLoginsOffABox(t *testing.T) {
	t.Parallel()
	upstream := func(f *loginsFixture) string {
		id := f.insertRun("seed-host", workflow.Running, f.now)
		return id
	}
	paths := []struct {
		name string
		// place sends a run for dir through the path and returns it.
		place func(t *testing.T, f *loginsFixture, dir string) string
		kind  string // the move an allowed run makes
	}{
		{"a new run on host auto", func(t *testing.T, f *loginsFixture, dir string) string {
			id, err := f.eng.StartRun(t.Context(), f.accountID, f.workflow, "Repo: "+dir+"\nfix it", workflow.HostAuto)
			if err != nil {
				t.Fatal(err)
			}
			return id
		}, ""},
		{"a new run on host auto that waits on another", func(t *testing.T, f *loginsFixture, dir string) string {
			f.exec(`UPDATE hosts SET stream_id = NULL, connected = false WHERE name = 'seed-host'`)
			id, err := f.eng.StartRunWithRepoAndDependencies(t.Context(), f.accountID, f.workflow, "fix it", workflow.HostAuto, dir,
				[]string{upstream(f)}, workflow.DependencyOnAnyFinish)
			if err != nil {
				t.Fatal(err)
			}
			return id
		}, ""},
		{"a run on host auto released from its dependencies", func(t *testing.T, f *loginsFixture, dir string) string {
			up := upstream(f)
			id, err := f.eng.StartRunWithRepoAndDependencies(t.Context(), f.accountID, f.workflow, "fix it", workflow.HostAuto, dir,
				[]string{up}, workflow.DependencyOnAnyFinish)
			if err != nil {
				t.Fatal(err)
			}
			f.on(id, "seed-host", "waiting on its dependency")
			f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, up, f.now)
			if err := f.eng.ReconcileDependencies(t.Context()); err != nil {
				t.Fatal(err)
			}
			return id
		}, "auto"},
		{"released with no connected host but its repository on a box", func(t *testing.T, f *loginsFixture, dir string) string {
			up := upstream(f)
			id, err := f.eng.StartRunWithRepoAndDependencies(t.Context(), f.accountID, f.workflow, "fix it", workflow.HostAuto, dir,
				[]string{up}, workflow.DependencyOnAnyFinish)
			if err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE hosts SET stream_id = NULL, connected = false`)
			f.exec(`UPDATE hosts SET projects = '[{"directory":"/w/none","name":"none","kind":"git"}]' WHERE name = 'seed-host'`)
			f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, up, f.now)
			if err := f.eng.ReconcileDependencies(t.Context()); err != nil {
				t.Fatal(err)
			}
			return id
		}, "auto"},
		{"a queued run moved to host auto", func(t *testing.T, f *loginsFixture, dir string) string {
			id := f.queued("seed-host", dir)
			if _, err := f.eng.MoveRunHost(t.Context(), f.accountID, id, workflow.HostAuto); err != nil {
				t.Fatal(err)
			}
			return id
		}, "auto"},
		{"a queue pass over a run on host auto", func(t *testing.T, f *loginsFixture, dir string) string {
			id := f.queued("seed-host", dir)
			f.exec(`UPDATE workflow_runs SET host_auto = true WHERE id = $1`, id)
			f.pass()
			return id
		}, "auto"},
		{"a queue pass that bursts to a ready box", func(t *testing.T, f *loginsFixture, dir string) string {
			id := f.queued("seed-host", dir)
			f.pass()
			return id
		}, "burst"},
		{"a queue pass over a run that waited too long", func(t *testing.T, f *loginsFixture, dir string) string {
			f.exec(`UPDATE devbox_instances SET state = 'draining'`) // not a burst target
			id := f.queued("seed-host", dir)
			f.eng.Limits.ReplaceAfter = 30 * time.Minute
			f.now = f.now.Add(31 * time.Minute)
			f.load("seed-host", 95)
			f.load(loginsBox, 5)
			f.pass()
			return id
		}, "replace"},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			t.Run("disallowed", func(t *testing.T) {
				t.Parallel()
				f := newLogins(t)
				id := p.place(t, f, "/w/data")
				f.on(id, "seed-host", "work that may need a login")
				if k := f.moveKinds(id); k != "" {
					t.Errorf("moved: %s", k)
				}
			})
			t.Run("allowed", func(t *testing.T) {
				t.Parallel()
				f := newLogins(t)
				f.allow("example/app")
				id := p.place(t, f, "/w/app")
				f.on(id, loginsBox, "allowed work")
				if k := f.moveKinds(id); k != p.kind {
					t.Errorf("moves = %q, want %q", k, p.kind)
				}
			})
		})
	}
}

// failStart fails run's start command on host with msg.
func (f *loginsFixture) failStart(run, host, msg string) {
	f.t.Helper()
	cmd := f.text(`INSERT INTO commands (host, kind, args, status, error, created_at, expires_at, finished_at)
		VALUES ($1, $2, '{}', 'failed', $3, $4, $5, $4) RETURNING id::text`, host, hostclient.CreateWorkspaceKind, msg, f.now, f.now.Add(time.Hour))
	f.exec(`UPDATE workflow_runs SET status = 'starting', launched_at = $2, pending_command = $3, launch_command = $3 WHERE id = $1`, run, f.now, cmd)
	if err := f.eng.CommandUpdated(context.Background(), cmd); err != nil {
		f.t.Fatal(err)
	}
}

// A computer that refuses a run's provider does not hand the run to a box it may not use.
func TestAProviderRefusalSendsOnlyAllowedWorkToABox(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, dir, host, status string }{
		{"disallowed", "/w/data", "seed-host", workflow.Failed},
		{"allowed", "/w/app", loginsBox, workflow.Queued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			if tc.name == "allowed" {
				f.allow("example/app")
			}
			run := f.queued("seed-host", tc.dir)
			f.exec(`UPDATE workflow_runs SET host_auto = true WHERE id = $1`, run)
			f.failStart(run, "seed-host", "provider claude is not installed")
			if s := f.status(run); s != tc.status {
				t.Errorf("status = %s, want %s", s, tc.status)
			}
			f.pass()
			f.on(run, tc.host, "after the refusal")
		})
	}
}

// A start retry waiting for a computer that went away is not sent to a box it may not use.
func TestAnAwayRetryGoesToABoxOnlyWithAllowedWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, dir, host string }{{"disallowed", "/w/data", "seed-host"}, {"allowed", "/w/app", loginsBox}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			if tc.name == "allowed" {
				f.allow("example/app")
			}
			f.exec(`UPDATE hosts SET start_retry_keys = true`)
			run := f.queued("seed-host", tc.dir)
			f.failStart(run, "seed-host", "workspace.create.request: paseo connection closed")
			f.exec(`UPDATE hosts SET connected = false WHERE name = 'seed-host'`)
			f.now = f.now.Add(workflow.StartReplaceGrace + 5*time.Minute)
			f.load("seed-host", 5)
			f.load(loginsBox, 5)
			f.exec(`UPDATE hosts SET last_seen = now()`) // host_status.online reads the real clock
			if err := f.eng.RetryStarts(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.on(run, tc.host, "a retry whose computer is away")
		})
	}
}

// The last check, before a queued run starts: one that sits on a box it may not use (moved there
// before the rule, or its workflow's record was removed) goes back to its own computer.
func TestAQueuedRunThatMayNotUseItsBoxGoesHomeInsteadOfStarting(t *testing.T) {
	t.Parallel()
	ways := map[string]func(t *testing.T, f *loginsFixture, run string){
		"the queue": func(_ *testing.T, f *loginsFixture, _ string) { f.pass() },
		"Start now": func(t *testing.T, f *loginsFixture, run string) {
			if err := f.eng.StartNow(t.Context(), f.accountID, run); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, start := range ways {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, scheduled := range []bool{false, true} {
				f := newLogins(t)
				f.allow("example/app")
				f.load("seed-host", 5)
				dir := "/w/data"
				if scheduled {
					dir = "/w/app"
				}
				run, allowed := f.queued(loginsBox, dir), f.queued(loginsBox, "/w/app")
				if scheduled {
					f.schedule(run)
				}
				start(t, f, run)
				f.on(run, "seed-host", fmt.Sprintf("a run (scheduled %v) that may not use its box", scheduled))
				if n := f.text(`SELECT count(*)::text FROM commands c JOIN workflow_runs r ON r.launch_command = c.id WHERE r.id = $1 AND c.host = $2`, run, loginsBox); n != "0" {
					t.Error("the run was launched on the box")
				}
				f.on(allowed, loginsBox, "allowed work")
				if name == "the queue" && f.status(allowed) == workflow.Queued {
					t.Error("allowed work did not start on the box")
				}
			}
		})
	}
	t.Run("own computer away", func(t *testing.T) {
		t.Parallel()
		f := newLogins(t)
		f.exec(`UPDATE hosts SET stream_id = NULL, connected = false WHERE name = 'seed-host'`)
		run := f.queued(loginsBox, "/w/data")
		f.pass()
		f.on(run, "seed-host", "a run whose own computer is away")
		if s := f.status(run); s != workflow.Queued {
			t.Errorf("status = %s, want queued there until it is back", s)
		}
	})
	t.Run("no other computer", func(t *testing.T) {
		t.Parallel()
		f := newLogins(t)
		f.exec(`UPDATE hosts SET archived_at = $1 WHERE name = 'seed-host'`, f.now)
		run := f.queued(loginsBox, "/w/data")
		f.pass()
		if s := f.status(run); s != workflow.Queued {
			t.Errorf("status = %s: it started on the box", s)
		}
		if why := f.text(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, run); !strings.Contains(why, "login") {
			t.Errorf("queue_reason = %q, want it to say why it waits", why)
		}
	})
}

// A run released from its dependencies on a box it may not use goes home first.
func TestAReleasedRunThatMayNotUseItsBoxGoesHome(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.load("seed-host", 5)
	up := f.insertRun("seed-host", workflow.Running, f.now)
	run, err := f.eng.StartRunWithRepoAndDependencies(t.Context(), f.accountID, f.workflow, "fix it", "", "/w/data", []string{up}, workflow.DependencyOnAnyFinish)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE workflow_runs SET host = $2, host_chosen = true WHERE id = $1`, run, loginsBox)
	f.exec(`UPDATE workflow_runs SET status = 'succeeded', finished_at = $2 WHERE id = $1`, up, f.now)
	if err := f.eng.ReconcileDependencies(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.on(run, "seed-host", "a released run")
}

// A workflow whose own host is a box: work that may not use it goes to a permanent computer.
func TestAWorkflowSetToABoxUsesItOnlyForAllowedWork(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	f.exec(`UPDATE workflow_versions SET definition = $2 WHERE workflow_id = $1`, f.workflow, fmt.Sprintf(loginsDef, loginsBox))
	for dir, want := range map[string]string{"/w/app": loginsBox, "/w/data": "seed-host"} {
		run, err := f.eng.StartRun(t.Context(), f.accountID, f.workflow, "Repo: "+dir+"\nfix it", "")
		if err != nil {
			t.Fatal(err)
		}
		f.on(run, want, "a new run for "+dir)
	}
	run, err := f.eng.StartRun(t.Context(), f.accountID, f.workflow, "fix it", "")
	if err != nil {
		t.Fatal(err)
	}
	f.on(run, "seed-host", "a new run with no project chosen")
}

// A retry of a failed run does not go back to the box unless its work is allowed there.
func TestARetryReturnsToABoxOnlyWithAllowedWork(t *testing.T) {
	t.Parallel()
	for dir, want := range map[string]string{"/w/app": loginsBox, "/w/data": "seed-host"} {
		f := newLogins(t)
		f.allow("example/app")
		failed := f.queued(loginsBox, dir)
		f.exec(`UPDATE workflow_runs SET status = 'failed', host_chosen = true, requested_repo = $2, finished_at = $3 WHERE id = $1`, failed, dir, f.now)
		run, err := f.eng.RetryRun(t.Context(), f.accountID, failed)
		if err != nil {
			t.Fatal(err)
		}
		f.on(run, want, "the retry for "+dir)
	}
}

// A follow-up email to a run that finished on a box continues there only for allowed work.
func TestAnEmailFollowUpContinuesOnABoxOnlyWithAllowedWork(t *testing.T) {
	t.Parallel()
	for dir, want := range map[string]bool{"/w/app": true, "/w/data": false} {
		f := newLogins(t)
		f.allow("example/app")
		prev := f.queued(loginsBox, dir)
		f.exec(`UPDATE workflow_runs SET status = 'succeeded', orchestrator_id = 'orch-1', workspace_id = 'ws-1', finished_at = $2 WHERE id = $1`, prev, f.now)
		err := pgx.BeginFunc(t.Context(), f.d.Owner, func(tx pgx.Tx) error {
			_, ok, err := f.eng.ContinueEmailTx(t.Context(), tx, f.accountID, prev, "and another thing", f.now)
			if ok != want {
				t.Errorf("continued on the box for %s = %v, want %v", dir, ok, want)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Queue pressure for a box, its size, and the repositories it is proposed with count only the runs
// a box can take.
func TestABoxIsProposedOnlyForWorkItCanTake(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.exec(`DELETE FROM devbox_instances`)
	fake := devbox.NewFakeProvider("hetzner_auction")
	_, det := newTestDetector(f.fixture, fake, &fakePush{}, &f.now)
	for range 5 {
		f.schedule(f.queued("seed-host", "/w/data"))
	}
	f.queued("seed-host", "/w/data")
	f.queued("seed-host", "")
	f.exec(`INSERT INTO workflow_proposals (account_id, workflow_id, operation, repo, input, summary, proposer, proposed_by, status, expires_at, created_at, before_state, proposed_state)
		VALUES ($1, $2, 'run', '/w/data', 'do work', 'Do work', 'seed-host', 'seed-host', 'pending', $3, $4, '{}', '{}')`, f.accountID, f.workflow, f.now.Add(24*time.Hour), f.now)
	f.now = f.now.Add(time.Hour)
	if props, err := det.Detect(t.Context()); err != nil || len(props) != 0 {
		t.Fatalf("with only work a box may not take: %d proposals, %v", len(props), err)
	}

	f.allow("example/app")
	allowed := f.queued("seed-host", "/w/app")
	f.now = f.now.Add(11 * time.Minute)
	props, err := det.Detect(t.Context())
	if err != nil || len(props) != 1 {
		t.Fatalf("with one allowed run: %d proposals, %v", len(props), err)
	}
	p := props[0]
	if !slices.Equal(p.QueuedRunIDs, []string{allowed}) || !strings.HasPrefix(p.TriggerReason, "1 run queued") {
		t.Errorf("proposed for %v (%s), want only %s", p.QueuedRunIDs, p.TriggerReason, allowed)
	}
	var repos []string
	for _, r := range p.Repos {
		repos = append(repos, strings.ToLower(r.Repo))
	}
	if !slices.Equal(repos, []string{"example/app"}) {
		t.Errorf("proposed with repositories %v, want only example/app", repos)
	}
}

// A ready box clones repositories only for runs it may take.
func TestABoxClonesOnlyForWorkItCanTake(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.exec(`UPDATE hosts SET projects = '[]' WHERE name = $1`, loginsBox)
	f.queued("seed-host", "/w/data")
	f.schedule(f.queued("seed-host", "/w/app"))
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": devbox.NewFakeProvider("hetzner_auction")},
		Now: func() time.Time { return f.now }}
	clones := func() string {
		t.Helper()
		if err := rec.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		return f.text(`SELECT coalesce(string_agg(lower(args->>'repo'), ' ' ORDER BY created_at), '') FROM commands WHERE host = $1 AND kind = $2`,
			loginsBox, hostclient.DevboxEnsureRepoKind)
	}
	if got := clones(); got != "" {
		t.Fatalf("cloned %s for work the box may not take", got)
	}
	f.allow("example/app")
	f.queued("seed-host", "/w/app")
	if got := clones(); got != "example/app" {
		t.Fatalf("cloned %q, want example/app", got)
	}
}

// running is run going on the box at its second step, with a worktree branch.
func (f *loginsFixture) running(dir string) string {
	f.t.Helper()
	run := f.queued(loginsBox, dir)
	f.exec(`UPDATE workflow_runs SET status = 'running', step = 1, orchestrator_id = 'orch-1', workspace_id = 'ws-1', branch = 'wf-work', launched_at = $2, host_chosen = true
		WHERE id = $1`, run, f.now)
	f.exec(`INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind, reason) VALUES ($1, $2, $3, 'seed-host', $4, 'burst', 'ready box')`,
		run, f.accountID, f.now, loginsBox)
	return run
}

// The safety net: an agent on a box that finds a login missing, and asks for it or fails for it,
// goes home once with its step and branch, and nobody is asked for a login while it is on the box.
// On its own computer the usual rules apply again.
func TestARunMissingALoginOnABoxGoesHomeOnce(t *testing.T) {
	t.Parallel()
	for name, m := range map[string]workflow.Move{
		"ask naming a credential":  {Move: "ask", Note: "The service wants me to sign in.", BlockedBy: "credential"},
		"ask with a secret field":  {Move: "ask", Note: "Please help.", Secrets: []workflow.SecretRequest{{Name: "Service token"}}},
		"ask in words":             {Move: "ask", Note: "I need an access token for the service."},
		"fail naming a credential": {Move: "fail", Why: "The data service has no login here.", BlockedBy: "credential"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			f.allow("example/app")
			run := f.running("/w/app")
			msg, err := f.eng.MoveRun(t.Context(), loginsBox, run, m)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(msg, "seed-host") || !strings.Contains(msg, "nd your turn") {
				t.Errorf("the agent was told %q", msg)
			}
			if s := f.status(run); s == workflow.Waiting || s == workflow.Failed {
				t.Fatalf("run is %s, want on its way home", s)
			}
			if n := f.text(`SELECT count(*)::text FROM workflow_run_secrets WHERE run_id = $1`, run); n != "0" {
				t.Error("a secret was asked for while the run was on the box")
			}
			if n := f.text(`SELECT count(*)::text FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, run); n != "0" {
				t.Error("a person was asked while the run was on the box")
			}
			// Its branch is saved first, however long the box takes to say so.
			f.pass()
			f.on(run, loginsBox, "while its branch is being saved")
			save := f.saveCommand(run)
			f.saved(run, save, "", f.now)
			if err := f.eng.CommandUpdated(t.Context(), save); err != nil {
				t.Fatal(err)
			}
			f.on(run, "seed-host", "after its branch was saved")
			if got := f.text(`SELECT status || ' ' || step || ' ' || branch FROM workflow_runs WHERE id = $1`, run); got != "queued 1 wf-work" {
				t.Errorf("run = %q, want queued at its step with its branch", got)
			}

			// It stays home, though the box has room and its work is allowed there.
			for range 2 {
				f.pass()
			}
			f.on(run, "seed-host", "while queued at home")
			if _, err := f.eng.MoveRunHost(t.Context(), f.accountID, run, workflow.HostAuto); err != nil {
				t.Fatal(err)
			}
			f.on(run, "seed-host", "after a move to host auto")

			f.now = f.now.Add(time.Minute)
			f.load("seed-host", 5)
			f.pass()
			if s := f.status(run); s != workflow.StartingOrchestrator {
				t.Fatalf("run is %s, want starting at home", s)
			}
			var ws hostclient.CreateWorkspaceArgs
			if err := json.Unmarshal([]byte(f.text(`SELECT c.args::text FROM commands c JOIN workflow_runs r ON r.launch_command = c.id WHERE r.id = $1`, run)), &ws); err != nil {
				t.Fatal(err)
			}
			if ws.Base != "" || ws.Handover == nil || ws.Handover.Head != savedHead {
				t.Errorf("worktree starts from %q, %+v, want its saved work", ws.Base, ws.Handover)
			}
			for _, want := range []string{"already", "message", "order", "step 2 of 2"} {
				if !strings.Contains(ws.Agent.Prompt, want) {
					t.Errorf("the resumed agent is not told %q", want)
				}
			}

			// At home an ask is an ordinary ask, and a failure an ordinary failure.
			f.exec(`UPDATE workflow_runs SET status = 'running', orchestrator_id = 'orch-2', workspace_id = 'ws-2', pending_command = NULL WHERE id = $1`, run)
			if _, err := f.eng.MoveRun(t.Context(), "seed-host", run, m); err != nil {
				t.Fatal(err)
			}
			want := workflow.Waiting
			if m.Move == "fail" {
				want = workflow.Failed
			}
			if s := f.status(run); s != want {
				t.Errorf("at home the run is %s, want %s", s, want)
			}
		})
	}
}

// landAfter makes the step after the one running runs are at the landing step id, with a step after it.
func (f *loginsFixture) landAfter(id string) {
	f.t.Helper()
	f.exec(`UPDATE workflow_versions SET definition = $2 WHERE workflow_id = $1`, f.workflow,
		strings.Replace(fmt.Sprintf(loginsDef, "seed-host"), `"prompt":"send it"}`,
			fmt.Sprintf(`"prompt":"send it"},{"id":%q,"title":"Ship it","kind":"work","prompt":"ship it"},{"id":"after","title":"After","kind":"work","prompt":"after"}`, id), 1))
}

// arrives has the box's save of run's branch arrive.
func (f *loginsFixture) arrives(run string) {
	f.t.Helper()
	save := f.saveCommand(run)
	f.saved(run, save, "", f.now)
	if err := f.eng.CommandUpdated(f.t.Context(), save); err != nil {
		f.t.Fatal(err)
	}
}

// Landing and deploying run on a run's own computer: as a run on a box enters that step, its work
// is saved and it starts the step at home, though nothing is missing and its work is allowed there.
func TestARunOnABoxGoesHomeToLand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ step, move string }{{"land", "next"}, {"land", "skip"}, {"deploy", "next"}, {"land-and-deploy", "next"}} {
		t.Run(tc.step+"/"+tc.move, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			f.allow("example/app")
			f.landAfter(tc.step)
			run := f.running("/w/app")
			msg, err := f.eng.MoveRun(t.Context(), loginsBox, run, workflow.Move{Move: tc.move, Summary: "Sent.", Why: "Nothing to send."})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(msg, "Step 3 of 4: Ship it") || !strings.Contains(msg, "seed-host") || !strings.Contains(msg, "nd your turn") {
				t.Errorf("the agent on the box was told %q", msg)
			}
			f.pass()
			f.on(run, loginsBox, "while its work is being saved")
			for _, again := range []string{"land", "next", "ask"} {
				if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, workflow.Move{Move: again, Summary: "x", Note: "x"}); err == nil || !strings.Contains(err.Error(), "own computer") {
					t.Errorf("%s from the box while it goes home: %v", again, err)
				}
			}
			f.arrives(run)
			f.on(run, "seed-host", "after its work was saved")
			if got := f.text(`SELECT status || ' ' || step || ' ' || branch || ' ' || burst_barred FROM workflow_runs WHERE id = $1`, run); got != "queued 2 wf-work landing" {
				t.Errorf("run = %q, want queued at the landing step with its branch", got)
			}
			f.pass()
			f.on(run, "seed-host", "while queued at home beside a box with room")
			if _, err := f.eng.MoveRunHost(workflow.WithDevboxAccepted(t.Context()), f.accountID, run, loginsBox); err == nil {
				t.Error("it was put back on the box")
			}
			f.now = f.now.Add(time.Minute)
			f.load("seed-host", 5)
			f.pass()
			prompt := f.text(`SELECT c.args->'agent'->>'prompt' FROM commands c JOIN workflow_runs r ON r.launch_command = c.id WHERE r.id = $1`, run)
			if !strings.Contains(prompt, "step 3 of 4") || strings.Contains(prompt, "said it was missing") {
				t.Error("the agent at home is not told to start at the landing step, or is told of a missing login")
			}
		})
	}
}

// A landing begun at the landing step itself (a run already there) goes home too; a report of one
// already pushed, and leaving the step, are taken where they are.
func TestALandOnABoxIsSentHome(t *testing.T) {
	t.Parallel()
	for move, home := range map[string]bool{"land": true, "base-check": true, "next": false} {
		t.Run(move, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			f.allow("example/app")
			f.landAfter("land")
			run := f.running("/w/app")
			f.exec(`UPDATE workflow_runs SET step = 2 WHERE id = $1`, run)
			if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, workflow.Move{Move: move, Summary: "Landed."}); err != nil {
				t.Fatal(err)
			}
			want := "2 landing"
			if !home {
				want = "3 "
			}
			if got := f.text(`SELECT step || ' ' || burst_barred FROM workflow_runs WHERE id = $1`, run); got != want {
				t.Errorf("run is %q, want %q", got, want)
			}
		})
	}
}

// A run that lands goes home only with the whole of its work: a save that failed is asked for again,
// and what the agent at home starts from is what was saved.
func TestALandingNeverStartsWithoutItsWork(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	f.landAfter("land")
	run := f.running("/w/app")
	if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, workflow.Move{Move: "next", Summary: "Sent."}); err != nil {
		t.Fatal(err)
	}
	f.failed(run, f.now)
	if err := f.eng.CommandUpdated(t.Context(), f.saveCommand(run)); err != nil {
		t.Fatal(err)
	}
	f.on(run, loginsBox, "after a save failed")
	f.now = f.now.Add(30 * time.Second)
	f.pass()
	if n := f.saves(run); n != "2" {
		t.Fatalf("%s saves asked for, want another after the one that failed", n)
	}
	f.arrives(run)
	f.on(run, "seed-host", "after its work was saved")
	f.now = f.now.Add(time.Minute)
	f.load("seed-host", 5)
	f.pass()
	var ws hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal([]byte(f.text(`SELECT c.args::text FROM commands c JOIN workflow_runs r ON r.launch_command = c.id WHERE r.id = $1`, run)), &ws); err != nil {
		t.Fatal(err)
	}
	if ws.Handover == nil || ws.Handover.Head != savedHead {
		t.Errorf("the landing starts from %q, %+v, want its saved work", ws.Base, ws.Handover)
	}
	if !strings.Contains(ws.Agent.Prompt, "landing and deploying run on its own computer") {
		t.Error("the agent at home is not told why the run moved")
	}
}

// With no computer of its own to go to, a run lands where it is.
func TestARunWithNoOtherHostLandsOnItsBox(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	f.landAfter("land")
	run := f.running("/w/app")
	f.exec(`UPDATE hosts SET archived_at = $1 WHERE name = 'seed-host'`, f.now)
	msg, err := f.eng.MoveRun(t.Context(), loginsBox, run, workflow.Move{Move: "next", Summary: "Sent."})
	if err != nil || !strings.Contains(msg, "Step 3 of 4: Ship it") {
		t.Fatalf("%q %v", msg, err)
	}
	if got := f.text(`SELECT step || ' ' || burst_barred FROM workflow_runs WHERE id = $1`, run); got != "2 " {
		t.Errorf("run is %q", got)
	}
}

// startsAtHome ends run's launch command at home, its agent up on its saved work, and returns the prompt
// it started with.
func (f *loginsFixture) startsAtHome(run string) (prompt string) {
	f.t.Helper()
	return f.startsAtHomeAt(run, 2)
}

func (f *loginsFixture) startsAtHomeAt(run string, step int) (prompt string) {
	f.t.Helper()
	f.now = f.now.Add(time.Minute)
	f.load("seed-host", 5)
	f.pass()
	if s := f.status(run); s != workflow.StartingOrchestrator {
		f.t.Fatalf("run is %s, want starting at home", s)
	}
	launch := f.text(`SELECT launch_command::text FROM workflow_runs WHERE id = $1`, run)
	f.exec(`UPDATE commands SET status = 'succeeded', result = jsonb_build_object('workspaceId', 'ws-home', 'agentId', 'agent-home', 'handoverHead', $3::text), finished_at = $2 WHERE id = $1`,
		launch, f.now, savedHead)
	if err := f.eng.CommandUpdated(f.t.Context(), launch); err != nil {
		f.t.Fatal(err)
	}
	if got := f.text(`SELECT status || ' ' || step || ' ' || orchestrator_id FROM workflow_runs WHERE id = $1`, run); got != fmt.Sprintf("running %d agent-home", step) {
		f.t.Fatalf("run is %q, want running at step %d", got, step)
	}
	return f.text(`SELECT args->'agent'->>'prompt' FROM commands WHERE id = $1`, launch)
}

// An ask ahead for the landing step holds that step when the run goes home to land: the run waits
// there with no agent, the ask on show, and the answer starts the step, whether it comes once the
// run is home, while its work is still being saved, or as a secret.
func TestALandingAtHomeWaitsForItsAskAhead(t *testing.T) {
	t.Parallel()
	const ask, answer = "I need the paid registry account opened before landing.", "The account is open, plan B."
	for _, when := range []string{"at home", "while saving", "secret at home", "secret while saving"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			box, err := secretbox.New("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
			if err != nil {
				t.Fatal(err)
			}
			f.eng.SecretBox = box
			f.allow("example/app")
			f.landAfter("land")
			run := f.running("/w/app")
			secret := strings.HasPrefix(when, "secret")
			if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, workflow.Move{Move: "ask", Note: ask, ForStep: "land", BlockedBy: "other", Why: "a paid account"}); err != nil {
				t.Fatal(err)
			}
			if secret {
				// a box takes no ask for a secret, so this one is from before it got there
				f.exec(`INSERT INTO workflow_run_secrets (run_id, account_id, ask_event_id, name, status, created_at)
					SELECT run_id, account_id, id, 'Registry key', 'pending', at FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, run)
			}
			msg, err := f.eng.MoveRun(t.Context(), loginsBox, run, workflow.Move{Move: "next", Summary: "Sent."})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(msg, "comes as your next message") || strings.Contains(msg, "What comes next") || !strings.Contains(msg, "not to you") || !strings.Contains(msg, "nd your turn") {
				t.Errorf("the agent on the box was told %q", msg)
			}
			reply := func() {
				t.Helper()
				if secret {
					id := f.text(`SELECT id::text FROM workflow_run_secrets WHERE run_id = $1`, run)
					err = f.eng.SubmitSecretsFromBrowser(t.Context(), f.accountID, "owner", run, []workflow.SecretSubmission{{ID: id, Value: "made-up-registry-value"}}, answer, false)
				} else {
					err = f.eng.Reply(t.Context(), f.accountID, run, answer)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			waits := func(host string) {
				t.Helper()
				if got := f.text(`SELECT status || ' ' || step || ' ' || host || ' ' || note FROM workflow_runs WHERE id = $1`, run); !strings.HasPrefix(got, "waiting 2 "+host+" ") || !strings.HasSuffix(got, ask) {
					t.Fatalf("run is %q, want waiting on its ask on %s", got, host)
				}
			}
			waits(loginsBox)
			if strings.HasSuffix(when, "saving") {
				reply()
				if n := f.text(`SELECT count(*)::text FROM commands WHERE host = $1 AND kind = $2`, loginsBox, hostclient.SendMessageKind); n != "0" {
					t.Error("the answer went to the agent on the box")
				}
				f.on(run, loginsBox, "while its work is being saved")
				f.arrives(run)
			} else {
				f.arrives(run)
				waits("seed-host")
				f.now = f.now.Add(time.Minute)
				f.load("seed-host", 5)
				f.pass()
				waits("seed-host") // room at home does not start the step without the answer
				reply()
			}
			f.on(run, "seed-host", "after the answer")
			prompt := f.startsAtHome(run)
			if !strings.Contains(prompt, answer) || !strings.Contains(prompt, "step 3 of 4") {
				t.Error("the agent at home did not get the answer with its landing step")
			}
			if secret && !strings.Contains(prompt, "intelligence secret env --run "+run) {
				t.Error("the agent at home is not told how to fetch the secret")
			}
			if strings.Contains(prompt, "made-up-registry-value") {
				t.Error("the prompt carries the secret itself")
			}
			if n := f.text(`SELECT count(*)::text FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, run); n != "1" {
				t.Errorf("asked %s times", n)
			}
		})
	}
}

// A run waiting at home for its answer, with no agent, can still be canceled.
func TestALandingWaitingAtHomeCanBeCanceled(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	f.landAfter("land")
	run := f.running("/w/app")
	for _, m := range []workflow.Move{{Move: "ask", Note: "Open the account.", ForStep: "land", BlockedBy: "other", Why: "an account"}, {Move: "next", Summary: "Sent."}} {
		if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, m); err != nil {
			t.Fatal(err)
		}
	}
	f.arrives(run)
	if err := f.eng.Cancel(t.Context(), f.accountID, run); err != nil {
		t.Fatal(err)
	}
	if s := f.status(run); s != workflow.Canceled {
		t.Errorf("run is %s", s)
	}
}

// A schedule's run keeps its bar through a landing, so its retry stays off boxes once the schedule
// is deleted.
func TestAScheduledRunKeepsItsBarWhenItLands(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	f.landAfter("land")
	run := f.running("/w/app")
	f.exec(`UPDATE workflow_runs SET burst_barred = 'scheduled' WHERE id = $1`, run)
	if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, workflow.Move{Move: "next", Summary: "Sent."}); err != nil {
		t.Fatal(err)
	}
	f.arrives(run)
	f.on(run, "seed-host", "to land")
	f.exec(`UPDATE workflow_runs SET status = 'failed' WHERE id = $1`, run)
	if got := f.text(`SELECT devbox_allows($1, $2, $3, ARRAY['/w/app'])::text`, f.accountID, f.workflow, run); got != "false" {
		t.Error("a retry of a schedule's run may use a box")
	}
}

// Going home to land is no missing login: a retry or follow-up of such a run may use a box again.
func TestARunThatLandedAtHomeDoesNotKeepItsRetryOffBoxes(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	run := f.queued("seed-host", "/w/app")
	allows := func() string {
		return f.text(`SELECT devbox_allows($1, $2, $3, ARRAY['/w/app'])::text`, f.accountID, f.workflow, run)
	}
	for _, tc := range []struct{ barred, status, want string }{
		{"landing", "queued", "false"}, {"landing", "running", "false"}, {"landing", "succeeded", "true"}, {"landing", "failed", "true"},
		{"returned", "failed", "false"}, {"scheduled", "succeeded", "false"},
	} {
		f.exec(`UPDATE workflow_runs SET burst_barred = $2, status = $3 WHERE id = $1`, run, tc.barred, tc.status)
		if got := allows(); got != tc.want {
			t.Errorf("%s, %s: allowed = %s, want %s", tc.barred, tc.status, got, tc.want)
		}
	}
}

// signoffStep makes the step running runs are at a sign-off.
func (f *loginsFixture) signoffStep() {
	f.t.Helper()
	f.exec(`UPDATE workflow_versions SET definition = $2 WHERE workflow_id = $1`, f.workflow,
		strings.Replace(fmt.Sprintf(loginsDef, "seed-host"), `"title":"Send","kind":"work"`, `"title":"Send","kind":"signoff"`, 1))
}

// However an agent on a box words it, and on a sign-off step too, nobody is asked for a login there:
// an ask the server would record as a credential's goes home, and one it cannot tell is refused
// until its agent says what it is about, which then sends it home.
func TestNoAskForALoginWaitsOnABox(t *testing.T) {
	t.Parallel()
	for note, recognized := range map[string]bool{
		"Please paste a PDW token so I can go on.":                        true,
		"I need a PDW token.":                                             true,
		"PDW is not logged in on this computer. Please log in and reply.": false,
		"The vault is not set up here; I need vault access.":              false,
		"vaultwarden-agent is missing. Can you sign in to the vault?":     false,
		"I need you to log in to PDW.":                                    false,
		"pdw returned 401 unauthorized. Please run `pdw login`.":          false,
	} {
		for _, kind := range []string{"work", "signoff"} {
			t.Run(kind+"/"+note, func(t *testing.T) {
				t.Parallel()
				f := newLogins(t)
				f.allow("example/app")
				if kind == "signoff" {
					f.signoffStep()
				}
				run := f.running("/w/app")
				m := workflow.Move{Move: "ask", Note: note}
				_, err := f.eng.MoveRun(t.Context(), loginsBox, run, m)
				if !recognized {
					if err == nil || !strings.Contains(err.Error(), "--blocked-by credential") {
						t.Fatalf("ask = %v, want it refused, naming --blocked-by credential", err)
					}
					if got := f.text(`SELECT status || burst_barred FROM workflow_runs WHERE id = $1`, run); got != workflow.Running {
						t.Fatalf("after the refusal the run is %q, want still running", got)
					}
					m.BlockedBy = "credential"
					_, err = f.eng.MoveRun(t.Context(), loginsBox, run, m)
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := f.text(`SELECT burst_barred || ' ' || (status = 'waiting')::text || ' ' || ask_blocked_by FROM workflow_runs WHERE id = $1`, run); got != "returned false " {
					t.Fatalf("barred, waiting, asked for = %q, want on its way home with nobody asked", got)
				}
				if n := f.text(`SELECT count(*)::text FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, run); n != "0" {
					t.Error("a person was asked while the run was on the box")
				}
			})
		}
	}
}

// An ask ahead for a later step's login goes home or is refused in the same way.
func TestAnAskAheadForALoginDoesNotStayOnABox(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	run := f.running("/w/app")
	f.exec(`UPDATE workflow_runs SET step = 0 WHERE id = $1`, run)
	m := workflow.Move{Move: "ask", Note: "Please log in to PDW before I send.", ForStep: "send"}
	if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, m); err == nil || !strings.Contains(err.Error(), "--blocked-by credential") {
		t.Fatalf("ask ahead = %v, want it refused", err)
	}
	m.BlockedBy = "credential"
	if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, m); err != nil {
		t.Fatal(err)
	}
	if got := f.text(`SELECT burst_barred FROM workflow_runs WHERE id = $1`, run); got != "returned" {
		t.Fatalf("barred = %q, want returned", got)
	}
}

// Only a login sends a run home. An ordinary sign-off reaches the person exactly as written; another
// question does once it says what it is about; and a failure's words alone are no signal.
func TestOtherAsksAndFailuresOnABoxStayThere(t *testing.T) {
	t.Parallel()
	const layout = "Which of the two layouts do you want?"
	for name, tc := range map[string]struct {
		signoff bool
		move    workflow.Move
		status  string
		note    string
	}{
		"ordinary sign-off":  {true, workflow.Move{Move: "ask", Note: "The new header is ready. OK to ship?"}, workflow.Waiting, "The new header is ready. OK to ship?"},
		"layout at sign-off": {true, workflow.Move{Move: "ask", Note: layout}, workflow.Waiting, layout},
		"sign-off about a login page": {true, workflow.Move{Move: "ask", Note: "The login page is ready. OK to ship?", BlockedBy: "other", Why: "sign-off"},
			workflow.Waiting, "**Blocked by:** other: sign-off\n\nThe login page is ready. OK to ship?"},
		"layout question": {false, workflow.Move{Move: "ask", Note: layout, BlockedBy: "other", Why: "a design choice"},
			workflow.Waiting, "**Blocked by:** other: a design choice\n\n" + layout},
		"failure": {false, workflow.Move{Move: "fail", Why: "I could not log in to the vault."}, workflow.Failed, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			f.allow("example/app")
			if tc.signoff {
				f.signoffStep()
			}
			run := f.running("/w/app")
			if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, tc.move); err != nil {
				t.Fatal(err)
			}
			f.on(run, loginsBox, name)
			if s := f.status(run); s != tc.status {
				t.Errorf("the run is %s, want %s", s, tc.status)
			}
			if got := f.text(`SELECT note FROM workflow_runs WHERE id = $1`, run); got != tc.note {
				t.Errorf("the person reads %q, want %q", got, tc.note)
			}
			if n := f.text(`SELECT count(*)::text FROM workflow_run_secrets WHERE run_id = $1`, run); n != "0" {
				t.Error("the ask has a password field")
			}
		})
	}
}

// On a pre-approved run an ordinary decision stays the agent's to take, on a box as anywhere, while a
// missing login still has its way home.
func TestAPreApprovedRunOnABoxDecidesForItselfButGoesHomeForALogin(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	run := f.running("/w/app")
	f.exec(`INSERT INTO workflow_run_events (run_id, account_id, kind, text, at) VALUES ($1, $2, 'input', 'Zach pre-approves this run.', $3)`, run, f.accountID, f.now)
	for _, note := range []string{"Which of the two layouts do you want?", "PDW is not logged in on this computer. Please log in and reply."} {
		_, err := f.eng.MoveRun(t.Context(), loginsBox, run, workflow.Move{Move: "ask", Note: note})
		if err == nil {
			t.Fatalf("%q was asked on a pre-approved run", note)
		}
		for _, want := range []string{"Do not ask: take your recommendation", "and continue the step", "--blocked-by credential: the run then goes back to its own computer"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q: refusal lacks %q: %v", note, want, err)
			}
		}
		if strings.Contains(err.Error(), "a decision or a sign-off, ask again") {
			t.Errorf("%q: told to ask about an ordinary decision: %v", note, err)
		}
		if got := f.text(`SELECT status || burst_barred FROM workflow_runs WHERE id = $1`, run); got != workflow.Running {
			t.Fatalf("after the refusal the run is %q, want still running", got)
		}
	}
	if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, workflow.Move{Move: "ask", Note: "PDW is not logged in.", BlockedBy: "credential"}); err != nil {
		t.Fatal(err)
	}
	if got := f.text(`SELECT burst_barred || ' ' || (status = 'waiting')::text FROM workflow_runs WHERE id = $1`, run); got != "returned false" {
		t.Fatalf("barred, waiting = %q, want on its way home", got)
	}
}

// An agent on a box that holds read-only PDW is told to use it, and still to go home for the rest.
func TestAnAgentOnABoxWithPDWIsToldItMayRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, revoked string
		ends          time.Duration
		pdw           bool
	}{
		{"none", "", 0, false}, {"live", "", time.Hour, true}, {"ended", "", -time.Minute, false}, {"revoked", "policy", time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			f.allow("example/app")
			if tc.ends != 0 {
				f.exec(`INSERT INTO host_pdw_tokens (account_id, host, token_id, client_name, sealed, access_hash, issued_at, expires_at, idle_timeout_s, revoked_at, revoke_reason)
					VALUES ($1, $2, 'tok1', $2, '\x00', '\x01', $3::timestamptz - interval '1 hour', $4, 3600, CASE WHEN $5 <> '' THEN $3::timestamptz END, $5)`,
					f.accountID, loginsBox, f.now, f.now.Add(tc.ends), tc.revoked)
			}
			run := f.queued(loginsBox, "/w/app")
			f.pass()
			prompt := f.text(`SELECT c.args->'agent'->>'prompt' FROM commands c JOIN workflow_runs r ON r.launch_command = c.id WHERE r.id = $1`, run)
			if got := strings.Contains(prompt, "read-only PDW"); got != tc.pdw {
				t.Errorf("told of read-only PDW = %v, want %v", got, tc.pdw)
			}
			if got := strings.Contains(prompt, "no PDW login"); got == tc.pdw {
				t.Errorf("told there is no PDW login = %v", got)
			}
			if !strings.Contains(prompt, "fail --run "+run+" --blocked-by credential") {
				t.Error("not told the way home")
			}
			if !strings.Contains(prompt, "Landing and deploying always run on the run's own computer") {
				t.Error("not told that landing and deploying run at home")
			}
		})
	}
}

// An agent that starts on a box is told what the box lacks and how to say so; elsewhere it is not.
func TestAnAgentOnABoxIsToldItHasNoLogins(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	f.load("seed-host", 5)
	for host, want := range map[string]bool{loginsBox: true, "seed-host": false} {
		run := f.queued(host, "/w/app")
		f.pass()
		prompt := f.text(`SELECT c.args->'agent'->>'prompt' FROM commands c JOIN workflow_runs r ON r.launch_command = c.id WHERE r.id = $1`, run)
		if got := strings.Contains(prompt, "fail --run "+run+" --blocked-by credential"); got != want {
			t.Errorf("on %s the prompt teaches the way home = %v, want %v", host, got, want)
		}
	}
}

func TestDisabledTrainCannotStartReturn(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.allow("example/app")
	f.landAfter("land")
	id := f.running("/w/app")
	f.exec("UPDATE workflow_runs SET step=2,paused_at=now() WHERE id=$1", id)
	ctx := workflow.WithCallerAgentID(t.Context(), "orch-1")
	before := f.text("SELECT count(*)::text FROM commands")
	if _, err := f.eng.MoveRun(ctx, loginsBox, id, workflow.Move{Move: "land", Train: true}); err == nil {
		t.Fatal("disabled train accepted")
	}
	if got := f.text("SELECT count(*)::text FROM commands"); got != before {
		t.Fatal("unexpected host command")
	}
	if f.text("SELECT (burst_barred='' AND paused_at IS NOT NULL AND step=2)::text FROM workflow_runs WHERE id=$1", id) != "true" {
		t.Fatal("run moved or resumed")
	}
	if _, err := f.eng.MoveRun(ctx, loginsBox, id, workflow.Move{Move: "land"}); err != nil {
		t.Fatal(err)
	}
	if f.text("SELECT burst_barred FROM workflow_runs WHERE id=$1", id) != "landing" {
		t.Fatal("ordinary land did not start the return")
	}
}
