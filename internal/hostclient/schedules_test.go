package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/usage"
)

// fakeSchedules is a daemon's schedules for a ScheduleSync, and the reports it sent.
type fakeSchedules struct {
	list    []paseo.Schedule
	listErr error
	sendErr error
	sent    []ScheduleReport
}

func (f *fakeSchedules) sync() *ScheduleSync {
	return &ScheduleSync{
		List: func(context.Context) ([]paseo.Schedule, error) { return slices.Clone(f.list), f.listErr },
		Send: func(_ context.Context, r ScheduleReport) error {
			if f.sendErr == nil {
				f.sent = append(f.sent, r)
			}
			return f.sendErr
		},
	}
}

func sched(id, status string, next time.Time) paseo.Schedule {
	s := paseo.Schedule{ID: id, Name: "S " + id, Status: status, NextRunAt: next}
	s.Target.Config.Provider = "claude"
	return s
}

func TestScheduleSyncSendsOnlyWhatChanged(t *testing.T) {
	t.Parallel()
	next := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	f := &fakeSchedules{list: []paseo.Schedule{sched("b", "paused", time.Time{}), sched("a", "active", next)}}
	s := f.sync()
	for _, step := range []struct {
		name   string
		change func()
		err    error
		sent   int
		want   string // the schedules of the newest report
	}{
		{"first", func() {}, nil, 1, `[{"id":"a","name":"S a","status":"active","provider":"claude","nextRunAt":"2026-11-09T12:00:00Z"},{"id":"b","name":"S b","status":"paused","provider":"claude"}]`},
		{"nothing changed", func() {}, nil, 1, ""},
		{"listed in another order", func() { slices.Reverse(f.list) }, nil, 1, ""},
		{"one changed, and the send fails", func() { f.list[0], f.sendErr = sched("a", "paused", time.Time{}), ErrNotConnected }, ErrNotConnected, 1, ""},
		{"sent again", func() { f.sendErr = nil }, nil, 2, `[{"id":"a","name":"S a","status":"paused","provider":"claude"},{"id":"b","name":"S b","status":"paused","provider":"claude"}]`},
		{"one deleted", func() { f.list = f.list[1:] }, nil, 3, `[{"id":"b","name":"S b","status":"paused","provider":"claude"}]`},
		{"a new stream", s.Reset, nil, 4, `[{"id":"b","name":"S b","status":"paused","provider":"claude"}]`},
		{"all deleted", func() { f.list = nil }, nil, 5, `[]`},
	} {
		step.change()
		if err := s.Sync(t.Context()); !errors.Is(err, step.err) {
			t.Fatalf("%s: %v, want %v", step.name, err, step.err)
		}
		if len(f.sent) != step.sent {
			t.Fatalf("%s: %d reports sent, want %d", step.name, len(f.sent), step.sent)
		}
		r := f.sent[step.sent-1]
		if got, _ := json.Marshal(r.Schedules); step.want != "" && string(got) != step.want || r.CollectedAt.IsZero() {
			t.Errorf("%s: %s at %s, want %s", step.name, got, r.CollectedAt, step.want)
		}
	}
}

func TestScheduleSyncReportsADaemonWithoutSchedulesOnce(t *testing.T) {
	t.Parallel()
	f := &fakeSchedules{listErr: errors.New("schedule/list: Unknown request, try upgrading the daemon")}
	s := f.sync()
	sync := func(want int) ScheduleReport {
		t.Helper()
		if err := s.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(f.sent) != want {
			t.Fatalf("%d reports sent, want %d", len(f.sent), want)
		}
		return f.sent[want-1]
	}
	sync(1)
	if r := sync(1); !strings.Contains(r.Error, "Unknown request") || r.Schedules != nil {
		t.Errorf("report = %+v", r)
	}
	f.listErr = errNoDaemon // not connected to the daemon at all: nothing to say
	sync(1)
	f.listErr = nil // it works again
	if r := sync(2); r.Error != "" || r.Schedules == nil {
		t.Errorf("report = %+v", r)
	}
}

func TestParseScheduleCommands(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{PauseScheduleKind, DeleteScheduleKind} {
		if _, err := ParseCommand(kind, json.RawMessage(`{"scheduleId":"s1"}`)); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
		for _, args := range []string{`{}`, `"s1"`, `{"scheduleId":"s1","agentId":"a1"}`} {
			if _, err := ParseCommand(kind, json.RawMessage(args)); err == nil {
				t.Errorf("%s %s: no error", kind, args)
			}
		}
	}
	// recurring work is a workflow schedule: nothing starts or changes one of the daemon's
	for _, kind := range []string{"create_schedule", "update_schedule", "resume_schedule", "run_schedule"} {
		if _, err := ParseCommand(kind, json.RawMessage(`{"scheduleId":"s1"}`)); err == nil || !strings.Contains(err.Error(), "unknown command kind") {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

func TestExecuteScheduleCommands(t *testing.T) {
	t.Parallel()
	d := daemon(t)
	d.SetSchedules(paseotest.Schedule("sch1", "active"))
	w := watcher(t, d)
	eventually(t, w, "connected", func(s PaseoStatus) bool { return s.Connected })

	if _, err := execute(t, w, PauseScheduleKind, `{"scheduleId":"sch1"}`); err != nil || d.ScheduleStatus("sch1") != "paused" {
		t.Fatalf("pause: %v, status %s", err, d.ScheduleStatus("sch1"))
	}
	// a refusal is the daemon's reason
	if _, err := execute(t, w, PauseScheduleKind, `{"scheduleId":"nope"}`); err == nil || !strings.Contains(err.Error(), "Schedule not found") {
		t.Errorf("pause of an unknown schedule: %v", err)
	}
	// delete is safe to repeat: a schedule already gone is deleted
	for range 2 {
		if _, err := execute(t, w, DeleteScheduleKind, `{"scheduleId":"sch1"}`); err != nil {
			t.Fatal(err)
		}
	}
	if d.ScheduleStatus("sch1") != "" {
		t.Error("schedule not deleted")
	}
}

func TestClientSendsSchedulesAndReportsThemBeforeACommandsResult(t *testing.T) {
	t.Parallel()
	s, d := newStreamServer(t), daemon(t)
	d.SetSchedules(paseotest.Schedule("sch1", "active"))
	hostRig(t, s, d)
	deadline := time.Now().Add(5 * time.Second)
	for len(s.frames(SchedulesFrame)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no schedules sent")
		}
		time.Sleep(10 * time.Millisecond)
	}
	first := s.frames(SchedulesFrame)[0].Schedules
	if len(first.Schedules) != 1 || first.Schedules[0].ID != "sch1" || first.Schedules[0].Status != "active" {
		t.Fatalf("schedules = %+v", first)
	}
	s.push(Frame{Type: CommandFrame, Command: &Command{ID: "cmd-pause", Kind: PauseScheduleKind, Args: json.RawMessage(`{"scheduleId":"sch1"}`)}})
	for {
		var done bool
		paused := false
		for _, f := range s.ordered() {
			switch {
			case f.Type == SchedulesFrame && len(f.Schedules.Schedules) == 1 && f.Schedules.Schedules[0].Status == "paused":
				paused = true
			case f.Type == CommandUpdateFrame && f.Update.ID == "cmd-pause" && f.Update.Status == CommandSucceeded:
				if !paused {
					t.Fatal("the command succeeded before the host sent the paused schedule")
				}
				done = true
			}
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the pause never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *streamServer) ordered() []Frame {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Frame(nil), s.got...)
}

// switch_login switches the host's Claude login, then sends a fresh usage read before its result,
// so the server sees the new active login as soon as the switch is reported.
func TestClientSwitchesLoginAndSendsUsageBeforeTheResult(t *testing.T) {
	t.Parallel()
	s, d := newStreamServer(t), daemon(t)
	var mu sync.Mutex
	active, switched := "one", ""
	hostRig(t, s, d, func(b *Client) {
		b.Usage = &UsageSync{Every: time.Hour, RetryEvery: 20 * time.Millisecond, Read: func(context.Context) usage.Report {
			mu.Lock()
			defer mu.Unlock()
			return usage.Report{CollectedAt: time.Now(), Sources: []usage.Source{{Provider: usage.Claude, Accounts: []usage.Account{{ID: active, Active: true}}}}}
		}}
		b.SwitchLogin = func(_ context.Context, provider, login string) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			if provider != usage.Claude {
				return 0, errors.New("unexpected provider")
			}
			active, switched = login, login
			return 4, nil
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for len(s.frames(UsageFrame)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("never connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.push(Frame{Type: CommandFrame, Command: &Command{ID: "cmd-switch", Kind: SwitchLoginKind, Args: json.RawMessage(`{"provider":"claude","login":"two","from":"one","why":"one is out of quota"}`)}})
	for {
		sawUsage := false
		for _, f := range s.ordered() {
			switch {
			case f.Type == UsageFrame && len(f.Usage.Sources) == 1 && f.Usage.Sources[0].Accounts[0].ID == "two":
				sawUsage = true
			case f.Type == CommandUpdateFrame && f.Update.ID == "cmd-switch" && f.Update.Status == CommandSucceeded:
				if !sawUsage {
					t.Fatal("the switch succeeded before the host sent usage showing the new login")
				}
				var res CommandResult
				if err := json.Unmarshal(f.Update.Result, &res); err != nil || res.Login != "two" || res.Slot != 4 {
					t.Fatalf("result = %s", f.Update.Result)
				}
				mu.Lock()
				defer mu.Unlock()
				if switched != "two" {
					t.Fatalf("switched = %q", switched)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the switch never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
