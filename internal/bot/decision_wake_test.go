package bot

import (
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestDecisionWakeNoRetry(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"provider", "start", "stale", "manual", "no host", "ordinary start", "ordinary provider"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			b := f.bot(f.ann, "helper")
			m := f.post("helper", "Review this plan")
			f.exec("UPDATE bot_messages SET origin_class='system',author='intelligence' WHERE id=$1", m.ID)
			f.exec("UPDATE bot_threads SET title='Run decision' WHERE id=$1", m.ThreadID)
			ordinary := failure == "ordinary start" || failure == "ordinary provider"
			if !ordinary {
				id, _, _, _ := f.seedPendingTargets(f.ann)
				f.exec(`INSERT INTO workflow_proposal_routes(account_id,proposal_id,revision,first_filed_at,bot_id,woken_at,wake_message_id,released_at) VALUES($1,$2,1,now(),$3,now(),$4,now())`, f.ann, id, b.ID, m.ID)
				f.exec("UPDATE bot_threads SET title='Renamed' WHERE id=$1", m.ThreadID)
			}
			if failure == "stale" {
				if err := f.e.startTurn(f.ctx, f.ann, m.TurnID); err != nil {
					t.Fatal(err)
				}
				if turn, _ := f.turn(m.TurnID); turn.Status != TurnCanceled {
					t.Fatalf("stale work %s", turn.Status)
				}
				return
			}
			if failure == "manual" {
				f.exec("UPDATE bot_turns SET status='failed',outcome='failed',finished_at=now() WHERE id=$1", m.TurnID)
				_, err := f.s.RetryTurn(f.ctx, f.ann, owner, b.Slug, m.TurnID)
				wantStatus(t, err, 409)
				return
			}
			err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
				turn, err := lockTurn(f.ctx, tx, f.ann, m.TurnID)
				if err != nil {
					return err
				}
				switch failure {
				case "provider", "ordinary provider":
					_, _, err = providerErrorFailedTx(f.ctx, tx, f.ann, turn, "Unavailable", f.clock.Now())
				case "no host":
					err = noHostTx(f.ctx, tx, f.ann, turn, ErrNoHost.Msg, f.clock.Now())
				default:
					_, err = startFailedTx(f.ctx, tx, f.ann, m.TurnID, startFailure{certain: true, why: "Unavailable"}, f.clock.Now())
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			queued := f.count("SELECT count(*) FROM bot_turns WHERE bot_id=$1 AND status='queued'", b.ID)
			if (queued == 1) != ordinary {
				t.Fatalf("queued=%d, ordinary=%v", queued, ordinary)
			}
			if !ordinary && f.count("SELECT count(*) FROM notification_events") != 0 {
				t.Fatal("failure alert")
			}
		})
	}
}
