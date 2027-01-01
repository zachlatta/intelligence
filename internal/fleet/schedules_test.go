package fleet

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestRecordSchedulesKeepsWhatTheHostLastListed(t *testing.T) {
	t.Parallel()
	r := New(dbtestOwner(t))
	// a stream attaches before the first report; schedules can come first
	if err := r.Attach(ctx, "host-1", "00000000-0000-0000-0000-000000000001", t1); err != nil {
		t.Fatal(err)
	}
	both := `[{"id": "s1", "name": "Nightly", "status": "active", "provider": "claude", "next_run_at": "2026-11-09T02:00:00Z"}, {"id": "s2", "name": "", "status": "paused", "provider": "codex", "next_run_at": null}]`
	nightly := hostclient.Schedule{ID: "s1", Name: "Nightly", Status: "active", Provider: "claude", NextRunAt: t1.Add(14 * time.Hour)}
	ping := hostclient.Schedule{ID: "s2", Status: "paused", Provider: "codex"}
	for _, step := range []struct {
		name      string
		rep       hostclient.ScheduleReport
		err, want string
		active    int
	}{
		{"both", hostclient.ScheduleReport{Schedules: []hostclient.Schedule{nightly, ping}}, "", both, 1},
		{"a failed list keeps them, and says why", hostclient.ScheduleReport{Error: "Unknown request"}, "Unknown request", both, 1},
		{"one gone from the host goes", hostclient.ScheduleReport{Schedules: []hostclient.Schedule{ping}}, "",
			`[{"id": "s2", "name": "", "status": "paused", "provider": "codex", "next_run_at": null}]`, 0},
		{"none", hostclient.ScheduleReport{Schedules: []hostclient.Schedule{}}, "", `[]`, 0},
	} {
		if err := r.RecordSchedules(ctx, "host-1", step.rep, t1); err != nil {
			t.Fatal(err)
		}
		var reason string
		var same bool
		var active int
		if err := r.p.QueryRow(ctx, `SELECT schedules_error, engine_schedules = $1::jsonb, (SELECT count(*) FROM hosts, jsonb_array_elements(engine_schedules) s WHERE s->>'status' = 'active') FROM hosts WHERE schedules_at = $2`, step.want, t1).
			Scan(&reason, &same, &active); err != nil {
			t.Fatal(err)
		}
		if reason != step.err || !same || active != step.active {
			t.Errorf("%s: error %q, as wanted %v, %d active", step.name, reason, same, active)
		}
	}
	var old int
	if err := r.p.QueryRow(ctx, `SELECT (SELECT count(*) FROM schedules) + (SELECT count(*) FROM schedule_runs)`).Scan(&old); err != nil || old != 0 {
		t.Errorf("%d rows written to the tables that the next release drops: %v", old, err)
	}
}
