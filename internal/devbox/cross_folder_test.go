package devbox_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// boxFolders keeps every repository on the box in its own layout (/box/...), never where seed-host
// has it, so only the origin says which is which.
const boxFolders = `[{"directory":"/box/app","name":"app","kind":"git","originUrl":"https://github.com/example/app"},
	{"directory":"/box/data","name":"data","kind":"git","originUrl":"https://github.com/example/private-data"},
	{"directory":"/box/local","name":"local","kind":"git"}]`

// Finding a project by its origin opens no box: whatever the path, only recorded work goes to one,
// into the box's own folder; work that may need a login, a scheduled run, its retry, and a run on a
// host someone named all stay, however little room their host has.
func TestABoxWithItsOwnFoldersStillTakesOnlyAllowedWork(t *testing.T) {
	t.Parallel()
	named := func(f *loginsFixture, id string, named bool) string {
		f.exec(`UPDATE workflow_runs SET host_named = $2 WHERE id = $1`, id, named)
		return id
	}
	paths := map[string]func(t *testing.T, f *loginsFixture, id string){
		"overflow": func(_ *testing.T, f *loginsFixture, _ string) { f.pass() },
		"overflow, with no box counted ready to burst to": func(_ *testing.T, f *loginsFixture, _ string) {
			f.exec(`UPDATE devbox_instances SET state = 'draining'`)
			f.pass()
		},
		"host auto": func(t *testing.T, f *loginsFixture, id string) {
			f.exec(`UPDATE workflow_runs SET host_auto = true WHERE id = $1 AND host_named IS FALSE`, id)
			f.pass()
		},
		"a long wait": func(_ *testing.T, f *loginsFixture, id string) {
			f.eng.Limits.ReplaceAfter = 30 * time.Minute
			f.exec(`UPDATE workflow_runs SET host_named = NULL WHERE id = $1 AND host_named IS FALSE`, id)
			f.now = f.now.Add(31 * time.Minute)
			f.load("seed-host", 95)
			f.load(loginsBox, 5)
			f.pass()
		},
	}
	runs := map[string]struct {
		make func(f *loginsFixture) string
		goes bool
	}{
		"allowed work":         {func(f *loginsFixture) string { return named(f, f.queued("seed-host", "/w/app"), false) }, true},
		"other work":           {func(f *loginsFixture) string { return named(f, f.queued("seed-host", "/w/data"), false) }, false},
		"work with no origin":  {func(f *loginsFixture) string { return named(f, f.queued("seed-host", "/w/local"), false) }, false},
		"a project not chosen": {func(f *loginsFixture) string { return named(f, f.queued("seed-host", ""), false) }, false},
		"a named host":         {func(f *loginsFixture) string { return named(f, f.queued("seed-host", "/w/app"), true) }, false},
		"a scheduled run": {func(f *loginsFixture) string {
			id := named(f, f.queued("seed-host", "/w/app"), false)
			f.schedule(id)
			return id
		}, false},
		"a retry of a scheduled run": {func(f *loginsFixture) string {
			first := f.queued("seed-host", "/w/app")
			f.schedule(first)
			f.exec(`UPDATE workflow_runs SET status = 'failed', finished_at = $2 WHERE id = $1`, first, f.now)
			id := named(f, f.queued("seed-host", "/w/app"), false)
			f.exec(`UPDATE workflow_runs SET retried_from_run_id = $2 WHERE id = $1`, id, first)
			return id
		}, false},
		"a run a box sent home for a login": {func(f *loginsFixture) string {
			id := named(f, f.queued("seed-host", "/w/app"), false)
			f.exec(`UPDATE workflow_runs SET burst_barred = 'returned' WHERE id = $1`, id)
			return id
		}, false},
	}
	for path, place := range paths {
		for what, r := range runs {
			t.Run(path+"/"+what, func(t *testing.T) {
				t.Parallel()
				f := newLogins(t)
				f.exec(`UPDATE hosts SET projects = $2::jsonb WHERE name = $1`, loginsBox, boxFolders)
				f.allow("example/app")
				id := r.make(f)
				dir := f.text(`SELECT repo FROM workflow_runs WHERE id = $1`, id)
				place(t, f, id)
				if !r.goes {
					f.on(id, "seed-host", what)
					if s := f.status(id); s != workflow.Queued {
						t.Errorf("%s is %s, want queued", what, s)
					}
					if got := f.text(`SELECT repo FROM workflow_runs WHERE id = $1`, id); got != dir {
						t.Errorf("%s works in %s, want still %s", what, got, dir)
					}
					return
				}
				f.on(id, loginsBox, what)
				if got := f.text(`SELECT repo FROM workflow_runs WHERE id = $1`, id); got != "/box/app" {
					t.Errorf("%s works in %s, want the box's /box/app", what, got)
				}
			})
		}
	}
}

// A schedule's run that nobody pinned still leaves its full computer for another permanent one that
// has the project, and passes over a ready box with room to do it.
func TestAScheduledRunOverflowsToAPermanentHostNeverABox(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.exec(`UPDATE hosts SET projects = $2::jsonb WHERE name = $1`, loginsBox, boxFolders)
	f.allow("example/app")
	id := f.queued("seed-host", "/w/app")
	f.exec(`UPDATE workflow_runs SET host_named = false, burst_barred = 'scheduled' WHERE id = $1`, id)
	f.schedule(id)
	f.pass()
	f.on(id, "seed-host", "with only a box free")
	f.exec(`INSERT INTO hosts (name, stream_id, connected, last_seen, projects, providers)
		VALUES ('second-host', gen_random_uuid(), true, $1, '[{"directory":"/opt/app","name":"app","kind":"git","originUrl":"https://github.com/example/app"}]', $2::jsonb)`, f.now, finderProviders)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ('second-host', $1, 'hash-second', $2)`, f.accountID, f.now)
	f.load("second-host", 5)
	f.pass()
	f.on(id, "second-host", "with a permanent host free")
	if got := f.text(`SELECT repo FROM workflow_runs WHERE id = $1`, id); got != "/opt/app" {
		t.Errorf("it works in %s, want /opt/app", got)
	}
}

// A run taken off a box goes on in its own computer's folder for the project.
func TestARunSentHomeWorksInItsOwnComputersFolder(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.exec(`UPDATE hosts SET projects = $2::jsonb WHERE name = $1`, loginsBox, boxFolders)
	queued := f.queued(loginsBox, "/box/app") // not allowed there: nothing is recorded
	f.pass()
	started := f.insertRun(loginsBox, workflow.Running, f.now)
	f.exec(`UPDATE workflow_runs SET repo = '/box/app', requested_repo = '/box/app', project_selected = true, branch = 'wf-1', step = 1, host_named = true WHERE id = $1`, started)
	if err := f.eng.EvacuateFromDevbox(t.Context(), f.accountID, started, "its box expired"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{queued, started} {
		f.on(id, "seed-host", "sent home")
		if got := f.text(`SELECT repo FROM workflow_runs WHERE id = $1`, id); got != "/w/app" {
			t.Errorf("sent home to work in %s, want /w/app", got)
		}
	}
	if got := f.text(`SELECT requested_repo || ' ' || coalesce(host_named::text, 'unknown') FROM workflow_runs WHERE id = $1`, started); got != "/w/app unknown" {
		t.Errorf("requested_repo and host_named = %q", got)
	}
}

// A run sent home during orchestrator quota recovery starts there with a fresh orchestrator, which
// the old host's recovery must not fence. What arrived during the recovery goes with it.
func TestARunSentHomeLeavesItsQuotaRecoveryBehind(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.exec(`UPDATE hosts SET projects = $2::jsonb WHERE name = $1`, loginsBox, boxFolders)
	run := f.insertRun(loginsBox, workflow.Stalled, f.now)
	f.exec(`UPDATE workflow_runs SET repo = '/box/app', requested_repo = '/box/app', project_selected = true, step = 1, orchestrator_id = 'first',
		orchestrator_recovery = '{"phase":"held","old":"first","step":1,"pending":{"10":"Then check B","9":"Check A"}}' WHERE id = $1`, run)
	if err := f.eng.EvacuateFromDevbox(t.Context(), f.accountID, run, "its box expired"); err != nil {
		t.Fatal(err)
	}
	f.on(run, "seed-host", "sent home")
	if got := f.text(`SELECT coalesce(orchestrator_recovery::text, 'none') FROM workflow_runs WHERE id = $1`, run); got != "none" {
		t.Errorf("orchestrator_recovery = %s, want none", got)
	}
	if got := f.text(`SELECT resume_prompt FROM workflow_runs WHERE id = $1`, run); got != "\n\nCheck A\n\nThen check B" {
		t.Errorf("resume_prompt = %q", got)
	}
}

// A run that will never leave the host someone named is no reason to buy a box.
func TestARunOnANamedHostIsNoReasonForABox(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.exec(`DELETE FROM devbox_instances`)
	f.allow("example/app")
	_, det := newTestDetector(f.fixture, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &f.now)
	run := f.queued("seed-host", "/w/app")
	f.exec(`UPDATE workflow_runs SET host_named = true WHERE id = $1`, run)
	f.now = f.now.Add(time.Hour)
	if props, err := det.Detect(t.Context()); err != nil || len(props) != 0 {
		t.Fatalf("for a run pinned to its host: %d proposals, %v", len(props), err)
	}
	f.exec(`UPDATE workflow_runs SET host_named = false WHERE id = $1`, run)
	if props, err := det.Detect(t.Context()); err != nil || len(props) != 1 {
		t.Fatalf("for a run nobody pinned: %d proposals, %v, want one", len(props), err)
	}
}

// A run leaving a box never works in a folder of another repository's that its home keeps at the
// box's path, whatever leaves it no clear folder of its own there: it goes to a permanent host that
// has its project, and with none it stays on the box, saying which folders are in question.
func TestARunLeavingABoxNeverWorksInAnotherRepositorysFolder(t *testing.T) {
	t.Parallel()
	const other = `{"directory":"/p","name":"p","kind":"git","originUrl":"https://github.com/example/other","checkout":"own"}`
	app := func(dir, checkout string) string {
		return `{"directory":"` + dir + `","name":"app","kind":"git","originUrl":"https://github.com/example/app","checkout":"` + checkout + `"}`
	}
	for name, tc := range map[string]struct {
		box, home string
		elsewhere bool   // z-host, which has one clone, may take it
		why       string // the folders its reason names
	}{
		"home has only a worktree of it":        {app("/p", "own"), other + "," + app("/q", "worktree"), true, "/q"},
		"home has two clones of it":             {app("/p", "own"), other + "," + app("/q", "own") + "," + app("/r", "own"), true, "/q, /r"},
		"home does not have it":                 {app("/p", "own"), other, true, "example/app"},
		"the box's own folder is in a worktree": {app("/p", "worktree"), other + "," + app("/q", "own"), false, "/p"},
	} {
		for how, leave := range map[string]func(t *testing.T, f *loginsFixture, id string) string{
			"evacuated": func(t *testing.T, f *loginsFixture, id string) string {
				f.exec(`UPDATE workflow_runs SET status = 'running', branch = 'wf-1', step = 1 WHERE id = $1`, id)
				if err := f.eng.EvacuateFromDevbox(t.Context(), f.accountID, id, "its box expired"); err != nil {
					return err.Error()
				}
				return ""
			},
			"not started": func(_ *testing.T, f *loginsFixture, id string) string {
				f.pass()
				return f.text(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, id)
			},
		} {
			for _, free := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/another host has it %v", name, how, free), func(t *testing.T) {
					t.Parallel()
					f := newLogins(t)
					f.exec(`UPDATE hosts SET projects = $2::jsonb WHERE name = $1`, loginsBox, "["+tc.box+"]")
					f.exec(`UPDATE hosts SET projects = $1::jsonb WHERE name = 'seed-host'`, "["+tc.home+"]")
					if free {
						f.addHost("z-host", false)
						f.load("z-host", 95) // it waits there, so its folder is as the move left it
					}
					id := f.queued(loginsBox, "/p")
					f.exec(`UPDATE workflow_runs SET requested_repo = '/p' WHERE id = $1`, id)
					said := leave(t, f, id)
					host, dir := loginsBox, "/p"
					if free && tc.elsewhere {
						host, dir = "z-host", "/opt/app"
					} else if !strings.Contains(said, tc.why) || !strings.Contains(said, "seed-host") {
						t.Errorf("it says %q, want seed-host and %s named", said, tc.why)
					}
					f.on(id, host, name)
					if got := f.text(`SELECT repo || ' ' || requested_repo FROM workflow_runs WHERE id = $1`, id); got != dir+" "+dir {
						t.Errorf("it works in %q on %s, want %s", got, f.hostOf(id), dir)
					}
				})
			}
		}
	}
}

// unclearHome gives the box example/app at /p, and seed-host two clones of it and another repository
// at /p.
func (f *loginsFixture) unclearHome() {
	f.t.Helper()
	f.exec(`UPDATE hosts SET projects = '[{"directory":"/p","name":"app","kind":"git","originUrl":"https://github.com/example/app"}]' WHERE name = $1`, loginsBox)
	f.exec(`UPDATE hosts SET projects = '[{"directory":"/p","name":"p","kind":"git","originUrl":"https://github.com/example/other"},
		{"directory":"/q","name":"app","kind":"git","originUrl":"https://github.com/example/app"},
		{"directory":"/r","name":"app","kind":"git","originUrl":"https://github.com/example/app"}]' WHERE name = 'seed-host'`)
}

// A box that expires with a run no host can take cancels the run, and the run says why.
func TestAnExpiredBoxSaysWhyItsRunCouldNotGoHome(t *testing.T) {
	t.Parallel()
	f := newLogins(t)
	f.unclearHome()
	run := f.queued(loginsBox, "/p")
	f.exec(`UPDATE workflow_runs SET status = 'running', step = 1, launched_at = $2 WHERE id = $1`, run, f.now)
	f.now = f.now.Add(8 * time.Hour)
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{"hetzner_auction": devbox.NewFakeProvider("hetzner_auction")},
		Runs: f.eng, Push: &fakePush{}, Now: func() time.Time { return f.now }}
	if err := rec.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.on(run, loginsBox, "with no clear home")
	if s := f.status(run); s != workflow.Canceled {
		t.Fatalf("run is %s, want canceled", s)
	}
	if got := f.text(`SELECT string_agg(text, ' | ') FROM workflow_run_events WHERE run_id = $1`, run); !strings.Contains(got, "/q, /r") || !strings.Contains(got, "seed-host") {
		t.Errorf("its events say %q, want seed-host's two folders named", got)
	}
}

// A run on a box that misses a login is asked about as usual when no home can take it. One whose
// home became unclear while its branch was pushed stays, says why once, and goes when it is clear.
func TestARunMissingALoginNeedsAHomeWithItsProject(t *testing.T) {
	t.Parallel()
	ask := workflow.Move{Move: "ask", Note: "The service wants me to sign in.", BlockedBy: "credential"}
	t.Run("before it asks", func(t *testing.T) {
		t.Parallel()
		f := newLogins(t)
		f.unclearHome()
		run := f.running("/p")
		if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, ask); err != nil {
			t.Fatal(err)
		}
		if s := f.status(run); s != workflow.Waiting {
			t.Errorf("run is %s, want waiting on a person", s)
		}
	})
	t.Run("while its branch is pushed", func(t *testing.T) {
		t.Parallel()
		f := newLogins(t)
		run := f.running("/w/app")
		if _, err := f.eng.MoveRun(t.Context(), loginsBox, run, ask); err != nil {
			t.Fatal(err)
		}
		f.unclearHome()
		f.exec(`UPDATE workflow_runs SET repo = '/p' WHERE id = $1`, run)
		f.exec(`UPDATE commands SET status = 'succeeded', finished_at = $2 WHERE host = $1 AND kind = 'devbox_push_branch'`, loginsBox, f.now)
		for range 2 {
			_ = f.eng.StartQueued(t.Context()) // it says so to the log too
		}
		f.on(run, loginsBox, "while its home is unclear")
		if got := f.text(`SELECT count(*)::text FROM workflow_run_events WHERE run_id = $1 AND kind = 'error' AND text LIKE '%/q, /r%'`, run); got != "1" {
			t.Errorf("%s events say why it stays, want 1", got)
		}
		f.exec(`UPDATE hosts SET projects = '[{"directory":"/q","name":"app","kind":"git","originUrl":"https://github.com/example/app"}]' WHERE name = 'seed-host'`)
		f.pass()
		f.on(run, "seed-host", "once its home is clear")
		if got := f.text(`SELECT repo FROM workflow_runs WHERE id = $1`, run); got != "/q" {
			t.Errorf("it works in %s, want /q", got)
		}
	})
}
