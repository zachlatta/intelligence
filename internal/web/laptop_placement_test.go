package web

import (
	"net/http"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// laptop marks host as one that comes and goes, up for an hour and available now.
func (f *crossFleet) laptop(t *testing.T, host string) {
	t.Helper()
	ownerExec(t, f.d, `UPDATE hosts SET intermittent = true, online_since = $2 WHERE name = $1`, host, f.clock.Now().Add(-time.Hour))
}

func (f *crossFleet) cancel(t *testing.T, run string) {
	t.Helper()
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
}

// A laptop comes and goes, and would drop the work when its lid closes. Nothing that places or moves
// a run by itself picks one, though it is awake, idle and first by name: the run goes to a permanent
// host, and waits for one when only the laptop has room.
func TestNothingGoesToALaptopByItself(t *testing.T) {
	t.Parallel()
	task := func(f *crossFleet) map[string]any { return map[string]any{"workflowId": f.wf, "input": "Fix it"} }
	auto := func(f *crossFleet) map[string]any {
		b := task(f)
		b["host"] = "auto"
		return b
	}
	for _, p := range []struct {
		name  string
		place func(t *testing.T, f *crossFleet, three float64) string // with host-3's CPU at three
	}{
		{"overflow", func(t *testing.T, f *crossFleet, three float64) string {
			run := f.start(t, task(f))
			f.loads(t, 97, 5, three)
			return run
		}},
		{"a new run on auto", func(t *testing.T, f *crossFleet, _ float64) string { return f.start(t, auto(f)) }},
		{"a queue pass over a run on auto", func(t *testing.T, f *crossFleet, three float64) string {
			f.load(t, "host-3", 97)
			run := f.start(t, auto(f))
			f.loads(t, 97, 5, three)
			return run
		}},
		{"set to auto by hand", func(t *testing.T, f *crossFleet, _ float64) string {
			run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "host-1"})
			if code, body := moveHost(t, f.h, run, "auto"); code != http.StatusOK {
				t.Fatalf("move to auto = %d %s", code, body)
			}
			return run
		}},
		{"a long wait", func(t *testing.T, f *crossFleet, three float64) string {
			run := f.start(t, task(f))
			ownerExec(t, f.d, `UPDATE workflow_runs SET host_named = NULL WHERE id = $1`, run)
			f.clock.Add(workflow.DefaultLimits().ReplaceAfter + time.Minute)
			f.loads(t, 97, 5, three)
			f.load(t, "host-3", three)
			return run
		}},
		{"released on auto", func(t *testing.T, f *crossFleet, three float64) string {
			up := f.start(t, map[string]any{"workflowId": f.wf, "input": "First", "host": "host-1"})
			b := auto(f)
			b["dependsOn"], b["dependencyCondition"] = []string{up}, "on_any_finish"
			run := f.start(t, b)
			f.cancel(t, up)
			f.loads(t, 97, 5, three)
			return run
		}},
	} {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			for name, tc := range map[string]struct {
				three  float64
				host   string
				dir    string
				queued bool
			}{
				"another host has room": {5, "host-3", otherApp, false},
				"only the laptop does":  {97, "host-1", linuxApp, true},
			} {
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					f := newCrossFleet(t)
					f.folders["host-3"] = map[string]string{otherApp: httpsApp}
					f.laptop(t, "host-2")
					f.loads(t, 97, 5, tc.three)
					run := p.place(t, f, tc.three)
					f.in(t, run, tc.host, tc.dir)
					f.queued(t, run, tc.queued)
				})
			}
		})
	}

	// With no host connected, a release goes to one that has the project, but not to a laptop.
	t.Run("released with no host connected", func(t *testing.T) {
		t.Parallel()
		f := newCrossFleet(t)
		f.laptop(t, "host-2")
		f.loads(t, 5, 5, 5)
		up := f.start(t, map[string]any{"workflowId": f.wf, "input": "First", "host": "host-1"})
		run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "auto", "dependsOn": []string{up}, "dependencyCondition": "on_any_finish"})
		f.folders["host-2"], f.folders["host-3"] = map[string]string{linuxApp: httpsApp}, map[string]string{linuxApp: httpsApp}
		f.loads(t, 5, 5, 5)
		// Give the stale streams their own IDs so a pong cannot make them fresh.
		ownerExec(t, f.d, `UPDATE hosts SET stream_id = gen_random_uuid(), last_seen = last_seen - interval '1 hour',
			projects = CASE WHEN name = 'host-1' THEN '[{"directory":"/srv/none","name":"none","kind":"git"}]' ELSE projects END`)
		f.cancel(t, up)
		if err := workflow.NewEngine(f.d.Owner, f.clock.Now).ReconcileDependencies(t.Context()); err != nil {
			t.Fatal(err)
		}
		if h := runField(t, f.h, run, "host"); h != "host-3" {
			t.Fatalf("released onto %v, want host-3", h)
		}
	})

	t.Run("a start retry whose host went away", func(t *testing.T) {
		t.Parallel()
		f := newAwayFleet(t, "/w/app", "host-a")
		ownerExec(t, f.d, `UPDATE hosts SET intermittent = true, online_since = $1 WHERE name = 'host-b'`, f.clock.Now().Add(-time.Hour))
		run := startRun(t, f.h, f.wf, "Fix the login page")
		f.stays(t, run, f.dropA(t, run))
	})
}

// A laptop takes the work meant for it: a run that names it, one moved to it by hand, and one whose
// workflow runs on it. A run already there stays while it has room, and one set to auto there too.
func TestALaptopTakesTheWorkMeantForIt(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(t *testing.T, f *crossFleet) string{
		"named": func(t *testing.T, f *crossFleet) string {
			return f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it", "host": "host-2"})
		},
		"moved by hand": func(t *testing.T, f *crossFleet) string {
			run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
			if code, body := moveHost(t, f.h, run, "host-2"); code != http.StatusOK {
				t.Fatalf("move = %d %s", code, body)
			}
			f.loads(t, 97, 5, 97)
			return run
		},
		"moved by hand, then set to auto there": func(t *testing.T, f *crossFleet) string {
			f.load(t, "host-2", 97)
			run := f.start(t, map[string]any{"workflowId": f.wf, "input": "Fix it"})
			for _, to := range []string{"host-2", "auto"} {
				if code, body := moveHost(t, f.h, run, to); code != http.StatusOK {
					t.Fatalf("move to %s = %d %s", to, code, body)
				}
			}
			f.loads(t, 97, 5, 97)
			return run
		},
		"its own workflow": func(t *testing.T, f *crossFleet) string {
			return f.start(t, map[string]any{"workflowId": f.own(t, "host-2", macApp), "input": "Fix it"})
		},
		"its own workflow, on auto": func(t *testing.T, f *crossFleet) string {
			return f.start(t, map[string]any{"workflowId": f.own(t, "host-2", macApp), "input": "Fix it", "host": "auto"})
		},
		"its own workflow, back from another host": func(t *testing.T, f *crossFleet) string {
			f.loads(t, 97, 97, 97)
			run := f.start(t, map[string]any{"workflowId": f.own(t, "host-2", macApp), "input": "Fix it"})
			for _, to := range []string{"host-1", "auto"} {
				if code, body := moveHost(t, f.h, run, to); code != http.StatusOK {
					t.Fatalf("move to %s = %d %s", to, code, body)
				}
			}
			f.in(t, run, "host-1", linuxApp)
			f.loads(t, 97, 5, 97)
			return run
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCrossFleet(t)
			f.laptop(t, "host-2")
			f.loads(t, 97, 5, 97)
			run := start(t, f)
			f.in(t, run, "host-2", macApp)
			f.queued(t, run, false)
			if c := f.streams["host-2"].command(); c.Kind != hostclient.CreateWorkspaceKind {
				t.Fatalf("host-2 got %s", c.Kind)
			}
		})
	}
}

// own is a workflow that always works in dir on host.
func (f *crossFleet) own(t *testing.T, host, dir string) string {
	t.Helper()
	def := workflow.Starting
	def.Host = host
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: dir}
	return createWorkflow(t, f.h, def)
}
