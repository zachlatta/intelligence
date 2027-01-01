package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A confirmed tool stop cannot retry. Its notice must survive a restart
// even when the input has no owner question and the first try failed.
func TestToolHandoffNotice(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"routine", "system", "owner", "auto-pause", "already paused"} {
		for _, tc := range []struct {
			name, policy, state string
			quiet               bool
		}{
			{"permitted", NotifyImportant, "sent", false},
			{"quiet", NotifyImportant, "deferred", true},
			{"restricted", NotifyUrgentOnly, "suppressed", false},
			{"restricted during quiet", NotifyUrgentOnly, "suppressed", true},
			{"disabled", NotifyNone, "suppressed", false},
		} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				f := newToolHandoff(t, source, tc.policy, tc.quiet)
				check := func(state string) {
					t.Helper()
					want := 0
					if state == "sent" {
						want = 1
					}
					if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id=$1 AND kind IN ('bot_alert','bot_routine_paused')`, f.ann); n != want {
						t.Errorf("%s: %d notices, want %d", state, n, want)
					}
					kind := "bot_alert"
					if source == "auto-pause" {
						kind = "bot_routine_paused"
					}
					if n := f.count(`SELECT count(*) FROM bot_turns t LEFT JOIN bot_routine_firings f ON f.turn_id=t.id AND f.notice_kind='pause'
						LEFT JOIN notification_events e ON e.id=coalesce(t.failure_event_id,f.notice_event_id)
						WHERE t.id=$1 AND t.status='failed' AND NOT t.timed_out AND t.tool_handoff
						AND coalesce(t.failure_notice_state,f.notice_state)=$2
						AND coalesce(t.failure_notice_recorded_at,f.notice_recorded_at)=t.finished_at
						AND CASE WHEN $2='sent' THEN e.kind=$3 ELSE coalesce(t.failure_event_id,f.notice_event_id) IS NULL AND f.notice_sent_at IS NULL END`, f.turnID, state, kind); n != 1 {
						t.Errorf("missing %s receipt for %s", state, kind)
					}
					if want == 1 && kind == "bot_alert" {
						alerts := f.alerted()
						if len(alerts) != 1 || !strings.Contains(strings.ToLower(alerts[0]), "stopped") ||
							strings.Contains(alerts[0], "after retrying") || source != "owner" && strings.Contains(alerts[0], "Your message") {
							t.Errorf("misleading handoff alert: %q", alerts)
						}
					}
					if f.count("SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1", f.turnID) != 0 || len(f.commands(hostclient.BotTurnStartKind)) != 1 {
						t.Error("handoff replayed")
					}
				}
				check(tc.state)
				f.reportLeft(f.turnID, nil)
				f.e = NewEngine(f.s)
				f.pass()
				check(tc.state)
				f.exec("UPDATE bots SET notify_policy='important'")
				f.clock.Add(65 * time.Minute)
				f.pass()
				f.e = NewEngine(f.s)
				f.pass()
				if tc.state == "deferred" {
					check("sent")
				} else {
					check(tc.state)
				}
			})
		}
	}
}

func newToolHandoff(t *testing.T, source, policy string, quiet bool) *stuckFixture {
	t.Helper()
	f := &stuckFixture{engineFixture: newEngineFixture(t)}
	b := f.bot(f.ann, "helper")
	f.exec("UPDATE bots SET notify_policy=$1", policy)
	if quiet {
		f.exec(`UPDATE bots SET quiet_hours='{"start":"11:00","end":"13:00","tz":"UTC"}'`)
	}
	switch source {
	case "owner", "system":
		actor := owner
		if source == "system" {
			actor = Actor{Name: "scheduler", Origin: OriginSystem}
		}
		m, err := f.s.PostMessage(f.ctx, f.ann, actor, b.Slug, "", "Review the list.")
		if err != nil {
			t.Fatal(err)
		}
		f.turnID = m.TurnID
	default:
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, b.Slug, RoutineSpec{Name: str("List"), Instructions: str("Review the list."), Every: str("12h")})
		if err != nil {
			t.Fatal(err)
		}
		if source == "auto-pause" {
			f.exec("UPDATE bot_routines SET max_consecutive_failures=1 WHERE id=$1", r.ID)
		}
		if source == "already paused" {
			f.exec("UPDATE bot_routines SET status='auto_paused',next_at=NULL,pause_alerted_at=$2 WHERE id=$1", r.ID, f.clock.Now())
		}
		f.turnID, err = f.s.RunRoutine(f.ctx, f.ann, owner, b.Slug, r.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	f.pass()
	f.run(f.turnID, stuckAgent)
	f.entry(stuckAgent, 1, f.clock.Now(), asked("initial"))
	f.clock.Add(time.Second)
	f.entry(stuckAgent, 2, f.clock.Now(), used("edit_file", "completed"))
	f.report(stuckAgent, "running", new(f.clock.Now()))
	f.pass()
	f.clock.Add(8 * time.Minute)
	f.pass()
	_, ids := f.steers(stuckAgent)
	if len(ids) != 1 {
		t.Fatalf("steers: %v", ids)
	}
	f.finish(ids[0], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	f.entry(stuckAgent, 3, f.clock.Now(), asked(ids[0]))
	f.report(stuckAgent, "running", new(f.clock.Now()))
	f.quiet(90 * time.Second)
	stops := f.commands(hostclient.CancelAgentKind)
	if len(stops) != 1 {
		t.Fatalf("got %d stops", len(stops))
	}
	f.finish(stops[0].ID, hostclient.CommandSucceeded, map[string]any{"stallStopped": true}, "")
	f.agent(stuckAgent, "idle", 4, "")
	f.pass()
	if f.status() != TurnFailed {
		t.Fatalf("expected a handoff, got %s", f.status())
	}
	return f
}
