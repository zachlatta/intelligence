package workflow

import "testing"

// workflow_run_assigned_hosts names a run's machine only once it needs that one: a person named it, or
// the run began there. Until then it says auto. For a queued run that is the queue's own rule of which
// runs it may move at once, so the two are compared in every case.
func TestAssignedHost(t *testing.T) {
	t.Parallel()
	g := newContainerTrainRig(t)
	const (
		unnamed = "host_named = false"
		moved   = `INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind) SELECT id, account_id, now(), 'box-1', host, 'reschedule' FROM workflow_runs WHERE title = 'it'`
	)
	for _, tc := range []struct{ name, status, set, after, want string }{
		{"nobody named one", Queued, unnamed, "", "auto"},
		{"set to auto", Queued, "host_auto = true, host_named = false", "", "auto"},
		{"set to auto before host_named", Queued, "host_auto = true, host_named = NULL", "", "auto"},
		{"placed on another host than the workflow's", Queued, unnamed + ", host = 'worker-b', host_chosen = true", "", "auto"},
		{"named", Queued, "host_named = true", "", "worker-a"},
		{"not known who named it", Queued, "host_named = NULL", "", "worker-a"},
		{"started by hand", Queued, unnamed + ", started_by_hand = true", "", "worker-a"},
		{"on auto, refused there after a start by hand", Queued, "host_auto = true, host_named = false, started_by_hand = true", "", "auto"},
		{"answered, back in the queue", Queued, unnamed + ", resume_queued_at = now()", "", "worker-a"},
		{"has a workspace", Queued, unnamed + ", workspace_id = 'w1'", "", "worker-a"},
		{"launched", Queued, unnamed + ", launched_at = now()", "", "worker-a"},
		{"a start retry", StartingOrchestrator, unnamed + ", start_retry_queued = true, start_retry_at = now()", "", "worker-a"},
		{"has done steps", Queued, unnamed + ", step = 2", "", "worker-a"},
		{"came home from a box for a login", Queued, unnamed + ", burst_barred = 'returned'", "", "worker-a"},
		{"scheduled", Queued, unnamed + ", burst_barred = 'scheduled'", "", "auto"},
		{"evacuated from a box", Queued, unnamed, moved, "worker-a"},

		{"waits on a dependency", WaitingDependency, unnamed, "", "auto"},
		{"named, waits on a dependency", WaitingDependency, "host_named = true", "", "worker-a"},
		{"blocked on a dependency", DependencyBlocked, unnamed, "", "auto"},

		{"finding its project", FindingProject, unnamed, "", "worker-a"},
		{"starting", StartingOrchestrator, "host_auto = true, host_named = false", "", "worker-a"},
		{"running", Running, "host_auto = true, host_named = false, launched_at = now()", "", "worker-a"},
		{"waiting for an answer", Waiting, unnamed + ", launched_at = now()", "", "worker-a"},
		{"stalled", Stalled, unnamed + ", launched_at = now()", "", "worker-a"},
		{"succeeded", Succeeded, unnamed + ", launched_at = now()", "", "worker-a"},
		{"canceled while it ran", Canceled, unnamed + ", launched_at = now()", "", "worker-a"},
		{"canceled in the queue", Canceled, unnamed, "", "auto"},
		{"named, canceled in the queue", Canceled, "host_named = true", "", "worker-a"},
		{"failed before any host took it", Failed, unnamed, "", "auto"},
		{"left the queue, then failed", Failed, unnamed + ", dequeued_at = now()", "", "worker-a"},
		{"lost its agent, then canceled", Canceled, unnamed + ", project_agent_id = 'a1'", "", "worker-a"},
		{"a fixed action runs on its host", Succeeded, unnamed + ", fixed_action = 'ci_retry'", "", "worker-a"},
		{"a fixed action that failed", Failed, unnamed + ", fixed_action = 'ci_retry'", "", "worker-a"},

		{"V2, any host", Queued, "runtime = 'container', host = '', host_auto = true", "", "auto"},
		{"V2, any host, placed", StartingOrchestrator, "runtime = 'container', host = 'worker-b', host_auto = true", "", "worker-b"},
		{"V2, named, not placed yet", Queued, "runtime = 'container', host = ''",
			"INSERT INTO run_placements (run_id, account_id, pool, affinity, req_cpus, req_mem, req_disk, queued_at) SELECT id, account_id, 'default', 'worker-b', 1, 1, 0, now() FROM workflow_runs WHERE title = 'it'", "worker-b"},
		{"V2, canceled before a host took it", Canceled, "runtime = 'container', host = '', host_auto = true", "", "auto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := *g
			g.t = t
			g.exec(`DELETE FROM workflow_runs WHERE title = 'it'`)
			g.exec(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, runtime, created_at, updated_at)
				VALUES (1, $1, 1, 'worker-a', 'it', 'work', $2, 'paseo', $3, $3)`, g.wf, tc.status, g.now)
			g.exec(`UPDATE workflow_runs SET ` + tc.set + ` WHERE title = 'it'`)
			if tc.after != "" {
				g.exec(tc.after)
			}
			if got := g.one(`SELECT a.assigned_host FROM workflow_run_assigned_hosts a JOIN workflow_runs r ON r.id = a.run_id WHERE r.title = 'it'`); got != tc.want {
				t.Errorf("assigned host = %q, want %q", got, tc.want)
			}
			if tc.status != Queued || g.one(`SELECT runtime FROM workflow_runs WHERE title = 'it'`) != RuntimePaseo {
				return
			}
			movable := g.one(`SELECT (` + unbegunSQL + ` AND (r.host_auto OR ` + mayOverflowSQL + `))::text FROM workflow_runs r WHERE r.title = 'it'`)
			if (movable == "true") != (tc.want == HostAuto) {
				t.Errorf("the queue may move it at once: %s, but it is assigned to %s", movable, tc.want)
			}
		})
	}
}
