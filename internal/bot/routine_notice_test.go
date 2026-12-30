package bot

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestGateNoticeDisposition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, policy string
		max          int
		paused       bool
	}{
		{"restricted pause", NotifyUrgentOnly, 2, false},
		{"muted pause", NotifyNone, 2, false},
		{"paused bot", NotifyAll, 2, true},
		{"repeated errors", NotifyUrgentOnly, 0, false},
		{"quiet only", NotifyAll, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			b := f.bot(f.ann, "watch")
			r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, b.Slug, RoutineSpec{Name: str("Monitor"), Instructions: str("Check progress."), Every: str("5m"), GateCommand: str("./check"), MaxConsecutiveFailures: &tc.max})
			if err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE bots SET notify_policy=$1, quiet_hours='{"start":"11:00","end":"15:00","tz":"UTC"}'`, tc.policy)
			n := tc.max
			if n == 0 {
				n = gateErrorAlertAfter
			}
			for i := range n {
				f.clock.Add(6 * time.Minute)
				f.pass()
				cmd := f.commands(hostclient.BotGateRunKind)[i]
				if tc.paused && i == n-1 {
					f.exec("UPDATE bots SET status='paused'")
				}
				f.finish(cmd.ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ExitCode: 2}}, "")
			}
			want := "suppressed"
			if tc.policy == NotifyAll && !tc.paused {
				want = "deferred"
			}
			check := func(state string, events int) {
				t.Helper()
				if n := f.count(`SELECT count(*) FROM bot_routine_firings WHERE routine_id=$1 AND notice_state=$2 AND notice_recorded_at IS NOT NULL`, r.ID, state); n != 1 {
					t.Errorf("got %d %s records", n, state)
				}
				if n := f.count("SELECT count(*) FROM notification_events"); n != events {
					t.Fatalf("%d events, want %d", n, events)
				}
			}
			check(want, 0)
			if want == "suppressed" {
				// Lifting the policy later must not send the old notice.
				f.exec("UPDATE bots SET notify_policy='all',status='active'")
			}
			f.e = NewEngine(f.s)
			f.clock.Add(4 * time.Hour)
			f.pass()
			f.pass()
			if want == "deferred" {
				check("sent", 1)
				if f.count("SELECT count(*) FROM bot_routine_firings f JOIN notification_events e ON e.id=f.notice_event_id WHERE f.notice_sent_at>f.notice_recorded_at") != 1 {
					t.Fatal("missing delivery receipt")
				}
			} else {
				check(want, 0)
			}
		})
	}
}

func TestGateNoticeRecoveryDuringLongQuietHours(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	f.exec(`UPDATE bots SET quiet_hours='{"start":"11:00","end":"02:00","tz":"UTC"}'`)
	f.gated("watch", RoutineSpec{Every: str("5m"), MaxConsecutiveFailures: new(0)})
	for i := range gateErrorAlertAfter {
		f.finish(f.commands(hostclient.BotGateRunKind)[i].ID, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &hostclient.BotGateResult{ExitCode: 1}}, "")
		f.clock.Add(12 * time.Minute)
		f.pass()
	}
	if !f.runGates(false) || f.count("SELECT count(*) FROM bot_routine_firings WHERE notice_state='recovered'") != 1 {
		t.Fatal("clean verdict did not retire the deferred receipt")
	}
	f.clock.Add(15 * time.Hour)
	f.pass()
	f.alerts(0, "after recovery")
}

func TestUnmarkedPauseAfterUpgrade(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	f.gated("watch", RoutineSpec{Every: str("1h")})
	f.exec("UPDATE bot_routine_firings SET status='gate_failed'")
	f.exec("UPDATE bot_routines SET status='auto_paused',consecutive_failures=3,updated_at=$1", f.clock.Now())
	f.exec("UPDATE bots SET status='paused',notify_policy='urgent_only'")
	f.clock.Add(time.Hour)
	f.pass()
	f.pass()
	if f.count("SELECT count(*) FROM bot_routine_firings WHERE notice_state='suppressed' AND notice_kind='pause' AND notice_event_id IS NULL") != 1 ||
		f.count("SELECT count(*) FROM notification_events") != 0 {
		t.Fatal("old pause was announced or unrecorded")
	}
}

func TestGateNoticeExpiredJobsShareReceipt(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	f.once("watch", "First job", time.Minute, "true")
	f.once("watch", "Second job", time.Minute, "true")
	f.clock.Add(2 * time.Hour)
	f.pass()
	f.failFor(11 * time.Minute)
	f.alerts(1, "after two missed slots")
	if f.count(`SELECT count(*) FROM bot_routine_firings f JOIN notification_events e ON e.id=f.notice_event_id
		WHERE f.status='expired' AND f.notice_kind='expiry'`) != 2 {
		t.Fatal("expired slots missing their shared event")
	}
}

func TestGateNoticeResumeBeforeDelivery(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	f.exec(`UPDATE bots SET quiet_hours='{"start":"11:00","end":"15:00","tz":"UTC"}'`)
	r := f.gated("watch", RoutineSpec{Every: str("1h"), MaxConsecutiveFailures: new(1)})
	f.finish(f.commands(hostclient.BotGateRunKind)[0].ID, hostclient.CommandSucceeded,
		hostclient.CommandResult{Gate: &hostclient.BotGateResult{ExitCode: 1}}, "")
	if _, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "watch", r.ID, RoutineSpec{Status: str(RoutineActive)}); err != nil {
		t.Fatal(err)
	}
	if f.count("SELECT count(*) FROM bot_routine_firings WHERE notice_state='recovered'") != 1 ||
		f.count("SELECT count(*) FROM bot_routines WHERE notice_firing_id IS NOT NULL") != 0 {
		t.Fatal("resumed routine still has a pending pause")
	}
}
