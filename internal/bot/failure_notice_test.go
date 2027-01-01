package bot

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestFailureNoticePolicy(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"retry", "goal_pause"} {
		for _, policy := range []string{NotifyImportant, NotifyUrgentOnly, NotifyNone} {
			t.Run(kind+"/"+policy, func(t *testing.T) {
				t.Parallel()
				f := newEngineFixture(t)
				b := f.bot(f.ann, "helper")
				f.exec(`UPDATE bots SET notify_policy=$2, quiet_hours='{"start":"11:00","end":"13:00","tz":"UTC"}' WHERE id=$1`, b.ID, policy)
				if kind == "retry" {
					if _, err := f.s.PostMessage(f.ctx, f.ann, owner, b.Slug, "", "Check the list"); err != nil {
						t.Fatal(err)
					}
				} else if _, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.Slug, CreateGoalInput{Title: "List", Objective: "Complete the list", StallLimit: 1}); err != nil {
					t.Fatal(err)
				}
				f.pass()
				var id string
				for i, agent := range []string{"first", "second"} {
					starts := f.commands(hostclient.BotTurnStartKind)
					if len(starts) != i+1 {
						t.Fatalf("starts: %d", len(starts))
					}
					id = startArgs(t, starts[i]).TurnID
					f.finish(starts[i].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "shed", AgentID: agent}, "")
					f.agent(agent, "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
					f.pass()
					f.clock.Add(15 * time.Second)
					f.pass()
					if i == 0 {
						f.finish(f.commands(hostclient.BotWorkspaceCollectKind)[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{BotFiles: &hostclient.BotFilesResult{}}, "")
						f.clock.Add(time.Second)
						f.pass()
					}
				}
				want := "suppressed"
				if policy == NotifyImportant {
					want = "deferred"
				}
				check := func(state string, events int) {
					t.Helper()
					if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id=$1 AND kind='bot_alert'`, f.ann); n != events {
						t.Fatalf("%s: %d events, want %d", state, n, events)
					}
					if n := f.count(`SELECT count(*) FROM bot_turns t LEFT JOIN bot_goal_events g ON g.turn_id=t.id AND g.pause_notice_state IS NOT NULL
						WHERE t.id=$1 AND t.bot_id=$2 AND CASE WHEN $3='goal_pause' THEN g.id IS NOT NULL ELSE g.id IS NULL AND t.retry_of_turn_id IS NOT NULL END
						AND coalesce(g.pause_notice_state,t.failure_notice_state)=$4 AND coalesce(g.pause_notice_recorded_at,t.failure_notice_recorded_at) IS NOT NULL
						AND (coalesce(g.pause_event_id,t.failure_event_id) IS NOT NULL)=($4='sent')`, id, b.ID, kind, state); n != 1 {
						t.Fatalf("missing %s receipt", state)
					}
				}
				check(want, 0)
				f.exec("UPDATE bots SET notify_policy='important' WHERE id=$1", b.ID)
				f.clock.Add(65 * time.Minute)
				f.e = NewEngine(f.s)
				f.pass()
				f.pass()
				if want == "suppressed" {
					check(want, 0)
				} else {
					check("sent", 1)
				}
			})
		}
	}
}

func TestStartFailureReceipt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, policy, initial, later string
	}{
		{"direct", NotifyImportant, "sent", "sent"},
		{"quiet", NotifyImportant, "deferred", "sent"},
		{"urgent outage", NotifyUrgentOnly, "suppressed", "sent"},
		{"disabled", NotifyNone, "suppressed", "suppressed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "helper")
			f.exec("UPDATE bots SET notify_policy=$1", tc.policy)
			if tc.name == "quiet" {
				f.exec(`UPDATE bots SET quiet_hours='{"start":"00:00","end":"00:00","tz":"UTC"}'`)
			}
			id := f.post("helper", "Check the list").TurnID
			f.pass()
			cmd := f.liveStart()
			f.exec("UPDATE commands SET sent_at=$2, attempts=1 WHERE id=$1", cmd, f.clock.Now())
			f.finish(cmd, hostclient.CommandFailed, nil, "deadline exceeded")
			check := func(state string) {
				t.Helper()
				if f.count(`SELECT count(*) FROM bot_turns t LEFT JOIN notification_events e ON e.id=coalesce(t.failure_event_id,t.start_event_id)
					WHERE t.id=$1 AND t.start_failed AND t.failure_notice_state=$2 AND t.failure_notice_recorded_at=t.finished_at
					AND CASE WHEN $2='sent' THEN e.kind='bot_alert' ELSE coalesce(t.failure_event_id,t.start_event_id) IS NULL END`, id, state) != 1 {
					t.Errorf("missing %s start receipt", state)
				}
			}
			check(tc.initial)
			f.clock.Add(11 * time.Minute)
			f.pass()
			f.pass()
			check(tc.later)
			if tc.later != "sent" {
				f.alerts(0, "suppressed")
				return
			}
			f.alerts(1, "before retry")
			if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "helper", id); err != nil {
				t.Fatal(err)
			}
			f.pass()
			f.run(id, "fresh")
			f.done(id)
			if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND status='succeeded'
				AND failure_notice_state IS NULL AND failure_notice_recorded_at IS NULL AND start_event_id IS NULL AND failure_event_id IS NULL`, id) != 1 {
				t.Error("retry retained a previous start receipt")
			}
		})
	}
}

func TestGoalPauseReceipt(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"sent", "covered"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "helper")
			b := f.ownerMain("helper", state == "sent")
			g, err := f.s.CreateGoal(f.ctx, f.ann, owner, b.ID, CreateGoalInput{Objective: "Check the list", StallLimit: 1, ThreadID: b.BackgroundThreadID})
			if err != nil {
				t.Fatal(err)
			}
			turn := f.runGoalTurnToEnd(b.ID, func(id string) {
				if state == "covered" {
					f.exec("UPDATE bot_turns SET notify_count=1 WHERE id=$1", id)
				}
			}, "No progress")
			if f.count(`SELECT count(*) FROM bot_turns t JOIN bot_goal_events g ON g.turn_id=t.id
				LEFT JOIN notification_events e ON e.id=g.pause_event_id
				WHERE t.id=$1 AND g.goal_id=$2 AND g.pause_notice_state=$3 AND g.pause_notice_recorded_at IS NOT NULL
				AND CASE WHEN $3='sent' THEN e.id IS NOT NULL
				AND EXISTS (SELECT 1 FROM bot_owner_posts WHERE turn_id=t.id AND reason='asked')
				ELSE g.pause_event_id IS NULL AND t.failure_event_id IS NULL END`, turn.ID, g.ID, state) != 1 {
				t.Fatalf("missing %s goal pause receipt", state)
			}
		})
	}
}
