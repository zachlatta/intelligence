package bot

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

const silentStopAfter = 9 * time.Minute

func (e *Engine) ordinary(x running) bool {
	return (x.kind == "message" || x.kind == "routine") && !x.ofGoal && x.limitMinutes == 0 && e.TurnTimeout == 0
}

// Keep the request and transcript cursor together on the original turn.
// Only a turn which never got beyond thinking can be stopped and retried.
// Return true when waiting for a stop to settle or after handling it.
func (e *Engine) checkStall(ctx context.Context, x running, now time.Time) (bool, error) {
	if !e.ordinary(x) || now.Sub(x.since) < wrapUpFirmAfter || x.ended() {
		return false, nil
	}
	if x.handed && (x.runtime != RuntimePaseo || x.evidence() || now.Sub(x.since) < silentStopAfter ||
		x.steerPending || !x.heard || x.agentStatus != "idle" && x.agentStatus != "running") {
		return false, nil
	}
	handled := false
	err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		t, y, ok, err := lockRunning(ctx, tx, x.account, x.id)
		if err != nil || !ok || !y.sameAgent(x) || !e.ordinary(y) || now.Sub(y.since) < wrapUpFirmAfter || e.late(y, now) {
			return nil, err
		}
		var check hostclient.StallCheck
		var untouched, waiting, stopped, attempted bool
		var finished *time.Time
		err = tx.QueryRow(ctx, `SELECT greatest(0, t.transcript_seq), coalesce(tr.epoch, ''), coalesce(s.last, 0),
				coalesce(s.safe, false) AND NOT t.asked_owner AND NOT t.urgent AND NOT t.start_uncertain
					AND t.notify_count = 0 AND t.retry_of_turn_id IS NULL AND t.reply_held_at IS NULL
					AND t.held_command_id IS NULL AND t.written_files = '{}'::jsonb
					AND NOT EXISTS (SELECT 1 FROM bot_messages m WHERE m.from_turn_id = t.id)
					AND NOT EXISTS (SELECT 1 FROM bot_messages m WHERE m.turn_id = t.id AND m.role = 'bot')
					AND b.status = 'active' AND b.deleted_at IS NULL,
				coalesce(c.status IN ('queued', 'sent', 'running') AND c.expires_at > $2, false),
				coalesce(c.status = 'succeeded' AND c.result->>'stallStopped' = 'true'
					AND c.args->'ifStalled'->>'epoch' = tr.epoch AND (c.args->'ifStalled'->>'seq')::int = s.last, false),
				t.stall_command_id IS NOT NULL, c.finished_at
			FROM bot_turns t JOIN bots b ON b.id = t.bot_id
			LEFT JOIN commands c ON c.id = t.stall_command_id
			LEFT JOIN transcripts tr ON tr.host = t.host AND tr.agent_id = t.agent_id
			LEFT JOIN LATERAL (
				SELECT max(seq_end) AS last, bool_and(kind IN ('reasoning', 'user_message')) AS safe
				FROM transcript_entries WHERE host = t.host AND agent_id = t.agent_id AND seq_start > t.transcript_seq
			) s ON true
			WHERE t.id = $1`, t.ID, now).Scan(&check.After, &check.Epoch, &check.Seq, &untouched, &waiting, &stopped, &attempted, &finished)
		if err != nil {
			return nil, err
		}
		if !y.handed {
			if _, err := tx.Exec(ctx, `UPDATE bot_turns SET handoff_at=$2,handoff_seq=$3 WHERE id=$1 AND handoff_at IS NULL`, t.ID, now, check.Seq); err != nil {
				return nil, err
			}
		}
		if !untouched || y.runtime != RuntimePaseo || y.agentID == "" || y.evidence() || y.steerPending || !y.heard || y.hostAwaySince != nil ||
			y.reportedAt == nil || now.Sub(*y.reportedAt) > finishedFresh || check.Epoch == "" || check.Seq <= check.After {
			return nil, nil
		}
		if attempted {
			if y.agentStatus != "idle" || y.stale() {
				return nil, nil
			}
			if waiting {
				handled = true
				return nil, nil
			}
			if !stopped {
				return nil, nil
			}
			if !y.whole() {
				// Allow a late transcript its usual grace before falling back to the normal idle path.
				handled = finished != nil && now.Sub(*finished) < lateGrace
				return nil, nil
			}
			_, p, err := providerErrorFailedTx(ctx, tx, t.Account, t, "No response after the request to wrap up.", now)
			handled = true
			return addPending(nil, p), err
		}
		if y.agentStatus != "running" || y.toldFor() < wrapUpFirmAfter || now.Sub(y.since) < silentStopAfter || y.updatedAt == nil || y.lastAt == nil ||
			y.updatedAt.After(y.lastAt.Add(finishedLag)) || now.Sub(latest(y.since, y.steeredAt, y.receivedAt)) < time.Minute {
			return nil, nil
		}
		check.UpdatedAt = *y.updatedAt
		by := now.Add(15 * time.Second)
		d, err := enqueueBefore(ctx, tx, y.host, hostclient.CancelAgentKind, hostclient.AgentArgs{AgentID: y.agentID, IfStalled: &check}, 30*time.Second, &by, now)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `UPDATE bot_turns SET stall_command_id=$2 WHERE id=$1`, t.ID, d.CommandID)
		return nil, err
	})
	return handled, err
}
