package paseo_test

import (
	"testing"
	"time"

	. "github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

func TestSchedulesListsWhatIntelligenceReads(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	inAgent := paseotest.Schedule("sch3", "completed")
	inAgent["target"] = map[string]any{"type": "agent", "agentId": "agent-1"}
	f.SetSchedules(paseotest.Schedule("sch1", "active"), paseotest.Schedule("sch2", "paused"), inAgent)
	c := dial(t, f)
	list, err := c.Schedules(ctx5(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("schedules = %+v", list)
	}
	if s := list[0]; s.ID != "sch1" || s.Name != "Schedule sch1" || s.Status != "active" || s.Target.Config.Provider != "claude" ||
		!s.NextRunAt.Equal(time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("schedule = %+v", s)
	}
	if s := list[1]; s.Status != "paused" || !s.NextRunAt.IsZero() {
		t.Errorf("paused schedule = %+v", s)
	}
	if s := list[2]; s.Status != "completed" || s.Target.Config.Provider != "" {
		t.Errorf("schedule of an existing agent = %+v", s)
	}
}

func TestPauseAndDeleteSchedule(t *testing.T) {
	t.Parallel()
	f := paseotest.New(t, token)
	f.SetSchedules(paseotest.Schedule("sch1", "active"))
	c := dial(t, f)
	ctx := ctx5(t)
	for range 2 {
		if err := c.PauseSchedule(ctx, "sch1"); err != nil || f.ScheduleStatus("sch1") != "paused" {
			t.Fatalf("pause: %v, status %s", err, f.ScheduleStatus("sch1"))
		}
	}
	if err := c.DeleteSchedule(ctx, "sch1"); err != nil {
		t.Fatal(err)
	}
	for what, err := range map[string]error{"delete": c.DeleteSchedule(ctx, "sch1"), "pause": c.PauseSchedule(ctx, "sch1")} {
		if !IsScheduleNotFound(err) {
			t.Errorf("%s of a deleted schedule: %v, want not found", what, err)
		}
	}
	if list, _ := c.Schedules(ctx); len(list) != 0 {
		t.Errorf("schedules after delete = %+v", list)
	}
}
