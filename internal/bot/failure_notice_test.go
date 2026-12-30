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
				// Keep noon in the audit's rolling day.
				f.clock.Add(time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour).Sub(f.clock.Now()))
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
					if n := f.count(`SELECT count(*) FROM bot_turn_audit_24h WHERE turn_id=$1 AND bot_id=$2 AND failure_notice_kind=$3 AND failure_notice_state=$4 AND failure_notice_recorded_at IS NOT NULL AND (alert_event_id IS NOT NULL)=($4='sent')`, id, b.ID, kind, state); n != 1 {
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
