package devbox_test

import (
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// addHost is another permanent host of the account's with example/app, idle and up.
func (f *loginsFixture) addHost(name string, laptop bool) {
	f.t.Helper()
	f.exec(`INSERT INTO hosts (name, stream_id, connected, last_seen, intermittent, online_since, projects, providers)
		VALUES ($1, gen_random_uuid(), true, $2, $3, $2::timestamptz - interval '1 hour', '[{"directory":"/opt/app","name":"app","kind":"git","originUrl":"https://github.com/example/app"}]', $4::jsonb)`,
		name, f.now, laptop, finderProviders)
	f.exec(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, 'hash-' || $1, $3)`, name, f.accountID, f.now)
	f.load(name, 5)
}

// A run leaving a devbox goes home to a permanent computer, never to a laptop, not even one it was on
// before, unless the laptop is its workflow's own.
func TestARunLeavingABoxDoesNotGoHomeToALaptop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(f *loginsFixture, run string)
		want  string // where it goes, "" to stay
	}{
		{"a permanent host too", func(f *loginsFixture, _ string) { f.addHost("z-host", false) }, "z-host"},
		{"only a laptop", func(*loginsFixture, string) {}, ""},
		{"it was on the laptop before", func(f *loginsFixture, run string) {
			f.addHost("z-host", false)
			f.exec(`INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind) VALUES ($1, $2, $3, 'laptop-1', $4, 'move')`, run, f.accountID, f.now, loginsBox)
		}, "z-host"},
		{"the laptop is its workflow's own", func(f *loginsFixture, _ string) {
			f.addHost("z-host", false)
			f.exec(`UPDATE workflow_versions SET definition = jsonb_set(definition, '{host}', '"laptop-1"') WHERE workflow_id = $1`, f.workflow)
		}, "laptop-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, started := range []bool{false, true} {
				f := newLogins(t)
				f.addHost("laptop-1", true)
				f.exec(`UPDATE hosts SET archived_at = now() WHERE name = 'seed-host'`) // the workflow's host is gone
				run := f.queued(loginsBox, "/w/app")                                    // nothing is allowed on the box
				tc.setup(f, run)
				if started {
					f.exec(`UPDATE workflow_runs SET status = 'running', branch = 'wf-1', step = 1 WHERE id = $1`, run)
					err := f.eng.EvacuateFromDevbox(t.Context(), f.accountID, run, "its box expired")
					if tc.want == "" && (err == nil || !strings.Contains(err.Error(), "no non-ephemeral home host")) || tc.want != "" && err != nil {
						t.Fatalf("evacuate = %v", err)
					}
				} else {
					f.pass()
				}
				want := tc.want
				if want == "" {
					want = loginsBox
					if s := f.status(run); !started && s != workflow.Queued {
						t.Errorf("a run with no home is %s, want waiting", s)
					}
				}
				f.on(run, want, tc.name)
			}
		})
	}
}
