package bot

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

const silentStopAfter = 9 * time.Minute

func (e *Engine) ordinary(x running) bool {
	return (x.kind == "message" || x.kind == "routine") && !x.ofGoal && x.limitMinutes == 0 && e.TurnTimeout == 0
}

// Keep the inputs, edits and original transcript on this turn. The stop
// command holds an immutable index of the actions at the checkpoint.
// Only an attempt which never got past thinking may run again.
func (e *Engine) checkStall(ctx context.Context, x running, now time.Time) (bool, error) {
	if !e.ordinary(x) || now.Sub(x.since) < wrapUpFirmAfter || !x.handed && x.ended() {
		return false, nil
	}
	if x.handed && (x.replied || x.outcome != "" || x.runtime != RuntimePaseo || now.Sub(x.since) < silentStopAfter || x.steerPending || !x.heard || x.agentStatus != "idle" && x.agentStatus != "running") {
		return false, nil
	}
	handled := false
	err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		t, y, ok, err := lockRunning(ctx, tx, x.account, x.id)
		if err != nil || !ok || !y.sameAgent(x) || !e.ordinary(y) || now.Sub(y.since) < wrapUpFirmAfter || e.late(y, now) {
			return nil, err
		}
		if !y.handed {
			_, err = tx.Exec(ctx, `UPDATE bot_turns t SET handoff_at=$2,handoff_seq=coalesce((
			SELECT max(seq_end) FROM transcript_entries WHERE host=t.host AND agent_id=t.agent_id AND seq_start>t.transcript_seq),0)
			WHERE id=$1 AND handoff_at IS NULL`, t.ID, now)
			return nil, err
		}
		if y.runtime != RuntimePaseo || y.agentID == "" || y.replied || y.outcome != "" || y.steerPending || !y.heard || y.hostAwaySince != nil ||
			y.reportedAt == nil || now.Sub(*y.reportedAt) > finishedFresh || y.toldFor() < wrapUpFirmAfter || now.Sub(y.since) < silentStopAfter {
			return nil, nil
		}
		var check hostclient.StallCheck
		var checkpoint int
		var at time.Time
		var ready, waiting, stopped, noRetry bool
		var finished *time.Time
		var previous []byte
		err = tx.QueryRow(ctx, `SELECT greatest(0,t.transcript_seq),coalesce(tr.epoch,''),t.handoff_seq,t.handoff_at,
			NOT t.asked_owner AND NOT t.urgent AND NOT t.start_uncertain AND t.notify_count=0
			AND t.reply_held_at IS NULL AND t.held_command_id IS NULL
			AND NOT EXISTS (SELECT 1 FROM bot_messages m WHERE m.from_turn_id=t.id AND NOT m.ack)
			AND NOT EXISTS (SELECT 1 FROM bot_messages m WHERE m.turn_id=t.id AND m.role='bot' AND NOT m.ack)
			AND b.status='active' AND b.deleted_at IS NULL,
			EXISTS(SELECT 1 FROM bot_messages m WHERE m.turn_id=t.id AND m.ack) OR t.written_files <> '{}'::jsonb OR t.retry_of_turn_id IS NOT NULL,
			coalesce(c.status IN ('queued','sent','running') AND c.expires_at>$2,false),
			coalesce(c.status='succeeded' AND c.result->>'stallStopped'='true',false),
			c.finished_at,c.args->'ifStalled'
			FROM bot_turns t JOIN bots b ON b.id=t.bot_id
			LEFT JOIN commands c ON c.id=t.stall_command_id
			LEFT JOIN transcripts tr ON tr.host=t.host AND tr.agent_id=t.agent_id
			WHERE t.id=$1`, t.ID, now).Scan(&check.After, &check.Epoch, &checkpoint, &at, &ready, &noRetry, &waiting, &stopped, &finished, &previous)
		if err != nil || !ready || check.Epoch == "" || now.Sub(at) < time.Minute {
			return nil, err
		}
		if waiting {
			handled = true
			return nil, nil
		}
		if previous != nil {
			if !stopped || y.agentStatus != "idle" || y.stale() {
				return nil, nil
			}
			// A canceled shell can be dated just after the idle from the
			// same stop. stale() already requires repeated reports then.
			cut := y.cutLast && y.wholeAt != nil && y.updatedAt != nil && !y.wholeAt.Before(*y.updatedAt) &&
				y.lastAt != nil && y.lastAt.Sub(*y.updatedAt) <= sameStop
			if !y.whole() && !cut {
				handled = finished != nil && now.Sub(*finished) < lateGrace
				return nil, nil
			}
		} else if y.agentStatus != "running" || y.updatedAt == nil || y.lastAt == nil || y.updatedAt.After(y.lastAt.Add(finishedLag)) || now.Sub(latest(y.since, y.steeredAt, y.receivedAt)) < time.Minute {
			return nil, nil
		}
		ok, err = stallTimeline(ctx, tx, y, checkpoint, at, &check, previous)
		if err != nil || !ok || len(check.Actions) == 0 && noRetry {
			return nil, err
		}
		if stopped {
			handled = true
			if len(check.Actions) > 0 {
				// The command alone is not a handoff. Only after verification
				// does this stop need its own notice, even on a retry whose
				// original failure was already reported.
				if _, err := tx.Exec(ctx, `UPDATE bot_turns SET tool_handoff=true, retry_alerted_at=NULL WHERE id=$1`, t.ID); err != nil {
					return nil, err
				}
				p, err := failTurnTx(ctx, tx, t.Account, t.ID, "Stopped after no progress. Check the saved actions and files before continuing. Do not repeat completed or uncertain actions.", now)
				return addPending(nil, p), err
			}
			_, p, err := providerErrorFailedTx(ctx, tx, t.Account, t, "No response after the request to wrap up.", now)
			return addPending(nil, p), err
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

// Require a complete prefix. Concurrent tool spans can overlap. After the
// checkpoint only the firm steer may arrive. After a stop an open shell
// can acquire a cancellation suffix, but never a new step or answer.
func stallTimeline(ctx context.Context, tx pgx.Tx, x running, checkpoint int, at time.Time, check *hostclient.StallCheck, previous []byte) (bool, error) {
	var before hostclient.StallCheck
	if previous != nil && (json.Unmarshal(previous, &before) != nil || before.Epoch != check.Epoch || before.After != check.After) {
		return false, nil
	}
	rows, err := tx.Query(ctx, `SELECT e.seq_start,e.seq_end,e.kind,e.tool,e.status,e.received_at,
			coalesce(e.kind='tool_call' AND `+leftRunning+`,false),
			e.kind='user_message' AND EXISTS(SELECT 1 FROM commands c WHERE c.id::text=e.item->>'clientMessageId'
			AND c.host=e.host AND c.kind='send_message' AND c.created_at=$4 AND c.args->>'agentId'=e.agent_id AND c.status='succeeded')
			FROM transcript_entries e WHERE e.host=$1 AND e.agent_id=$2 AND e.seq_start>$3 ORDER BY e.seq_start`, x.host, x.agentID, check.After, x.wrapUpTried)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	check.Seq = check.After
	lastText, lastTool := 0, 0
	for rows.Next() {
		var a hostclient.StallAction
		var kind string
		var received time.Time
		var left, firm bool
		if err := rows.Scan(&a.Seq, &a.End, &kind, &a.Name, &a.Status, &received, &left, &firm); err != nil {
			return false, err
		}
		if a.Seq > check.Seq+1 || left || a.Seq > checkpoint && !firm {
			return false, nil
		}
		switch kind {
		case "user_message":
			// The message belongs to the saved input or is the firm steer.
		case "reasoning", "assistant_message":
			if a.End > checkpoint {
				return false, nil
			}
			if kind == "assistant_message" {
				lastText = a.Seq
			}
		case "tool_call":
			if !a.Checkable() || len(check.Actions) >= 256 {
				return false, nil
			}
			if previous != nil {
				i := len(check.Actions)
				if i >= len(before.Actions) {
					return false, nil
				}
				old := before.Actions[i]
				if old.Status == "running" && (a.Status == "canceled" || a.Status == "cancelled") && a.End <= before.Seq+1 {
					a.Status, a.End = old.Status, old.End
				}
				if a != old {
					return false, nil
				}
			} else if received.After(at.Add(-2*time.Minute)) || a.End > checkpoint {
				return false, nil
			}
			lastTool = a.Seq
			check.Actions = append(check.Actions, a)
		default:
			return false, nil
		}
		check.Seq = max(check.Seq, a.End)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if previous != nil && (len(check.Actions) != len(before.Actions) || check.Seq != before.Seq) {
		return false, nil
	}
	return check.Seq > check.After && lastTool >= lastText, nil
}
