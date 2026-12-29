package schedule

import "testing"

// Overlapping slots wait for their predecessor. The run must remember its
// own firing kind even if both the schedule and its firing log disappear.
func TestScheduleOriginSurvivesDeletion(t *testing.T) {
	t.Parallel()
	for _, runtime := range []string{"paseo", "container"} {
		t.Run(runtime, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			wf := f.workflow
			if runtime == "container" {
				wf = f.containerWorkflow()
			}
			id := f.create(browser, Spec{WorkflowID: wf, Every: "1h", Overlap: OverlapQueue})
			f.hour()
			if _, err := f.svc.RunNow(f.ctx, f.account, browser, id, nil); err != nil {
				t.Fatal(err)
			}
			f.hour()
			fs := f.firings(id)
			if len(fs) != 3 || fs[0].kind != "scheduled" || fs[1].kind != "manual" || fs[2].kind != "scheduled" {
				t.Fatalf("firings: %+v", fs)
			}
			if err := f.svc.Delete(f.ctx, f.account, browser, id); err != nil {
				t.Fatal(err)
			}
			reader, err := f.roles.Pool(f.ctx, f.reader[f.account])
			if err != nil {
				t.Fatal(err)
			}
			for _, fire := range fs {
				var automatic, deleted bool
				if err := reader.QueryRow(f.ctx, `SELECT automatic_schedule, schedule_id IS NULL FROM workflow_runs WHERE id=$1 AND runtime=$2`, fire.run, runtime).Scan(&automatic, &deleted); err != nil {
					t.Fatal(err)
				}
				if !deleted || automatic != (fire.kind == "scheduled") {
					t.Errorf("%s: deleted %t automatic %t", fire.kind, deleted, automatic)
				}
			}
		})
	}
}

// Run now and a timer use the same workflow and queue priority. Only the timer can
// request a short cache, even if the user later starts a queued run by hand.
func TestScheduleOrchestratorCache(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		multi, queued bool
	}{
		{"single", false, false}, {"multi", true, false},
		{"single queued", false, true}, {"multi queued", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			const report = `UPDATE hosts SET providers='[{"name":"claude","models":[{"id":"claude-opus-5-5"}]}]'`
			if tc.multi {
				f.exec(`UPDATE workflow_versions SET definition=jsonb_insert(definition, '{steps,1}',
					'{"id":"s2","title":"Review","kind":"step","instructions":"review"}') WHERE workflow_id=$1`, f.workflow)
			}
			if !tc.queued {
				f.exec(report)
			}
			id := f.create(browser, Spec{Every: "1h", Host: "host-1", Overlap: OverlapAllow, QueuePriority: QueuePriorityNormal})
			if _, err := f.svc.RunNow(f.ctx, f.account, browser, id, nil); err != nil {
				t.Fatal(err)
			}
			f.hour()
			fs := f.firings(id)
			if len(fs) != 2 || fs[0].kind != "manual" || fs[1].kind != "scheduled" || fs[0].run == "" || fs[1].run == "" {
				t.Fatalf("firings: %+v", fs)
			}
			if tc.queued {
				if f.count(`SELECT count(*) FROM workflow_runs WHERE schedule_id=$1 AND status='queued'`, id) != 2 {
					t.Fatal("runs did not wait in the queue")
				}
				if err := f.svc.Delete(f.ctx, f.account, browser, id); err != nil {
					t.Fatal(err)
				}
				f.exec(report)
			}
			for _, fire := range fs {
				if tc.queued {
					if err := f.svc.Engine.StartNow(f.ctx, f.account, fire.run); err != nil {
						t.Fatal(err)
					}
				}
				var status, role, label string
				err := f.pool.QueryRow(f.ctx, `SELECT r.status, coalesce(c.args->'agent'->'labels'->>'intelligence.role',''),
					coalesce(c.args->'agent'->'labels'->>'intelligence.singleStepSchedule','')
					FROM workflow_runs r LEFT JOIN commands c ON c.id=r.pending_command WHERE r.id=$1`, fire.run).Scan(&status, &role, &label)
				if err != nil {
					t.Fatal(err)
				}
				want := ""
				if fire.kind == "scheduled" && !tc.multi {
					want = "true"
				}
				if role != "orchestrator" || label != want {
					t.Errorf("%s firing: status %s, role %q, label %q, want %q", fire.kind, status, role, label, want)
				}
			}
		})
	}
}
