package devbox_test

import (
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
