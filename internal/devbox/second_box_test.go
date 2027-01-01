package devbox_test

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const secondBox = "devbox-l-2"

// leftBox is a run whose box reached its cap: its work is saved and it is queued at home, which is
// full, while a second box is ready with room. With nothing saved, it had started nothing on the
// first box.
func (f *loginsFixture) leftBox(saved bool) string {
	f.t.Helper()
	f.allow("example/app")
	run := f.running("/w/app")
	f.saved(run, "11111111-1111-4111-8111-111111111111", "", f.now)
	if err := f.eng.EvacuateFromDevbox(f.t.Context(), f.accountID, run, "cap"); err != nil {
		f.t.Fatal(err)
	}
	f.on(run, "seed-host", "after its box's cap")
	if !saved {
		f.exec(`UPDATE run_handovers SET head = '' WHERE run_id = $1`, run)
	}
	f.exec(`UPDATE hosts SET lifecycle = 'draining' WHERE name = $1`, loginsBox)
	f.exec(`UPDATE devbox_instances SET state = 'deleting' WHERE host_name = $1`, loginsBox)
	f.exec(`INSERT INTO hosts (name, stream_id, connected, last_seen, ephemeral, projects, providers, features)
		VALUES ($1, gen_random_uuid(), true, $2, true, $3::jsonb, $4::jsonb, '{run_handovers}')`, secondBox, f.now, loginsRepos, finderProviders)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, 'hash-l-2', $3)`, secondBox, f.accountID, f.now)
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, state, hourly_usd, created_at, ready_at, hard_expires_at)
		VALUES ($1, $2, 'hetzner_auction', 'ready', 0.18, $3, $3, $4)`, f.accountID, secondBox, f.now, f.now.Add(8*time.Hour))
	f.load("seed-host", 95)
	f.load(secondBox, 5)
	return run
}

// startsWithItsWork has the home host make room, and checks that the run starts there from what the
// first box saved.
func (f *loginsFixture) startsWithItsWork(run string) {
	f.t.Helper()
	f.now = f.now.Add(time.Minute)
	f.load("seed-host", 5)
	f.pass()
	f.on(run, "seed-host", "once its home has room")
	if s := f.status(run); s != workflow.StartingOrchestrator {
		f.t.Fatalf("the run is %s, want it starting at home: %s", s, f.text(`SELECT queue_reason FROM workflow_runs WHERE id = $1`, run))
	}
	if _, ws := f.lastStart(); ws.Base != "" || ws.Handover == nil || ws.Handover.Head != savedHead {
		f.t.Errorf("it starts from base %q, %+v, want its saved work", ws.Base, ws.Handover)
	}
}

// Only a run's home host may read its saved work, so no path puts a run that has some on another
// box. The same run with nothing saved goes there.
func TestARunWithSavedWorkGoesToNoSecondBox(t *testing.T) {
	t.Parallel()
	auto := func(f *loginsFixture, run string) {
		f.exec(`UPDATE workflow_runs SET host_auto = true WHERE id = $1`, run)
	}
	for name, place := range map[string]func(f *loginsFixture, run string) error{
		"the queue, its home full": func(f *loginsFixture, _ string) error { f.pass(); return nil },
		"the queue, host auto":     func(f *loginsFixture, run string) error { auto(f, run); f.pass(); return nil },
		"moved to host auto": func(f *loginsFixture, run string) error {
			_, err := f.eng.MoveRunHost(f.t.Context(), f.accountID, run, workflow.HostAuto)
			return err
		},
		"moved by name": func(f *loginsFixture, run string) error {
			_, err := f.eng.MoveRunHost(workflow.WithDevboxAccepted(f.t.Context()), f.accountID, run, secondBox)
			if err != nil && strings.Contains(err.Error(), "saved work") && f.hostOf(run) == "seed-host" {
				return nil // refused, saying why
			}
			if err == nil && f.hostOf(run) == "seed-host" {
				f.t.Error("the move was not refused")
			}
			return err
		},
		"a start retry, its home away": func(f *loginsFixture, run string) error {
			f.exec(`UPDATE hosts SET features = array_append(features, 'start_retry_keys')`)
			f.failStart(run, "seed-host", "workspace.create.request: paseo connection closed")
			f.exec(`UPDATE hosts SET connected = false WHERE name = 'seed-host'`)
			f.now = f.now.Add(workflow.StartReplaceGrace + 5*time.Minute)
			f.load("seed-host", 5)
			f.load(secondBox, 5)
			f.exec(`UPDATE hosts SET last_seen = now()`) // host_status.online reads the real clock
			return f.eng.RetryStarts(f.t.Context())
		},
	} {
		for what, c := range map[string]struct {
			saved bool
			host  string
		}{"saved work": {true, "seed-host"}, "nothing saved": {false, secondBox}} {
			t.Run(name+"/"+what, func(t *testing.T) {
				t.Parallel()
				f := newLogins(t)
				run := f.leftBox(c.saved)
				if err := place(f, run); err != nil {
					t.Fatal(err)
				}
				f.on(run, c.host, name)
				if c.saved && !strings.HasPrefix(name, "a start retry") {
					f.startsWithItsWork(run)
				}
			})
		}
	}
}

// No box is proposed for a run that may not go to one.
func TestNoBoxIsProposedForARunWithSavedWork(t *testing.T) {
	t.Parallel()
	for what, c := range map[string]struct {
		saved bool
		want  int
	}{"saved work": {true, 0}, "nothing saved": {false, 1}} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			f.leftBox(c.saved)
			f.exec(`DELETE FROM devbox_instances`)
			_, det := newTestDetector(f.fixture, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &f.now)
			f.now = f.now.Add(11 * time.Minute)
			props, err := det.Detect(t.Context())
			if err != nil || len(props) != c.want {
				t.Errorf("%d proposals (%v), want %d", len(props), err, c.want)
			}
		})
	}
}

// A run that reached a second box all the same (a server from before this put it there) goes home
// without starting there, or is evacuated from it, and neither hides the work the first box saved:
// it starts from that.
func TestASecondBoxDoesNotHideSavedWork(t *testing.T) {
	t.Parallel()
	for name, leave := range map[string]func(f *loginsFixture, run string){
		"evacuated before it started": func(f *loginsFixture, run string) {
			if err := f.eng.EvacuateFromDevbox(f.t.Context(), f.accountID, run, "cap"); err != nil {
				f.t.Fatal(err)
			}
			if n := f.text(`SELECT count(*)::text FROM run_handovers WHERE run_id = $1`, run); n != "1" {
				f.t.Errorf("%s handovers, want the first box's alone", n)
			}
		},
		"sent home by the queue": func(f *loginsFixture, _ string) { f.pass() },
		"a newer empty record": func(f *loginsFixture, run string) {
			f.exec(`INSERT INTO run_handovers (account_id, run_id, from_host, branch, started_at, stored_at)
				SELECT account_id, id, host, branch, $2, $2 FROM workflow_runs WHERE id = $1`, run, f.now.Add(time.Second))
			f.exec(`UPDATE workflow_runs SET host = 'seed-host' WHERE id = $1`, run)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLogins(t)
			run := f.leftBox(true)
			f.exec(`UPDATE workflow_runs SET host = $2 WHERE id = $1`, run, secondBox)
			leave(f, run)
			f.on(run, "seed-host", name)
			f.startsWithItsWork(run)
			w, err := f.eng.LoadHandover(t.Context(), f.accountID, run, "seed-host", "")
			if err != nil || w.Head != savedHead {
				t.Errorf("its home reads %q, %v, want the saved work", w.Head, err)
			}
		})
	}
}
