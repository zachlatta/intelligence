package bot

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// What the server before too_late_after asked of bot_routines, verbatim (its routines.go), and of commands (fleet's commands.go).
const (
	previousInsertRoutine = `INSERT INTO bot_routines (account_id, bot_id, name, instructions, cron, every_seconds, run_at, tz, gate_command,
			isolated_session, overlap_policy, model_class, max_consecutive_failures, status, next_at, created_by, created_by_agent_token_id,
			created_at, updated_at, posts_to_main)
		VALUES ($1, $2, $3, $4, nullif($5, ''), $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $18, $19) RETURNING id::text`
	previousSaveRoutine = `UPDATE bot_routines SET name = $2, instructions = $3, cron = nullif($4, ''), every_seconds = $5, run_at = $6, tz = $7,
			gate_command = $8, isolated_session = $9, overlap_policy = $10, model_class = $11, max_consecutive_failures = $12,
			consecutive_failures = $13, status = $14, status_reason = $15, next_at = $16, updated_at = $17, posts_to_main = $18
		WHERE id = $1`
	previousRoutineColumns = `id::text, bot_id::text, name, instructions, coalesce(cron, ''), every_seconds, run_at, tz, gate_command,
	isolated_session, overlap_policy, model_class, max_consecutive_failures, consecutive_failures, status, status_reason, next_at,
	created_by, created_at, posts_to_main`
	previousDue = `SELECT ` + previousRoutineColumns + `, account_id FROM bot_routines
				WHERE status = 'active' AND (next_at IS NULL OR next_at <= $1)
				  AND NOT (next_at IS NULL AND run_at IS NOT NULL AND EXISTS (SELECT 1 FROM bot_turns t
					WHERE t.routine_id = bot_routines.id AND t.status IN ('queued', 'starting', 'running')))
				ORDER BY next_at NULLS FIRST LIMIT $2 FOR UPDATE SKIP LOCKED`
	previousFiring = `INSERT INTO bot_routine_firings (account_id, bot_id, routine_id, kind, slot, status, reason, turn_id, fired_by, at, gate_command_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`
	previousCommand = `INSERT INTO commands (host, kind, args, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5)`
	previousExpire = `UPDATE commands SET status = 'expired', finished_at = expires_at,
		error = CASE status WHEN 'queued' THEN 'expired before the host was connected to receive it'
		                    ELSE 'expired with no result from the host: it may or may not have run' END
		WHERE host = $2 AND status IN ('queued', 'sent', 'running') AND expires_at <= $1`
)

// The server before this one creates, changes and fires routines on this schema, and lists those with a
// deadline and what expired. A deadline it left behind when it moved a routine expires nothing afterwards.
func TestThePreviousServerRunsRoutinesOnThisSchema(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "test-bot")
	at := t0.Add(time.Hour)
	insert := func(name string, every *int, runAt *time.Time) string {
		t.Helper()
		var id string
		if err := f.d.Owner.QueryRow(f.ctx, previousInsertRoutine, f.ann, b.ID, name, "x", "", every, runAt, "UTC", "", true, "skip", "background", 3, "active", at,
			"account:ann", nil, t0, false).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	hourly := 3600
	insert("Recurring", &hourly, nil)
	one := insert("Once", nil, &at)
	if r := f.routine(one); r.TooLateAfter != nil {
		t.Fatalf("a routine of the previous server has a deadline: %v", r.TooLateAfter)
	}

	// it moves one that this server gave a deadline
	moved := f.once("test-bot", "Moved", 10*time.Minute, "")
	f.once("test-bot", "Kept", 10*time.Minute, "")
	later := at.Add(3 * time.Hour)
	f.exec(previousSaveRoutine, moved.ID, "Moved", "x", "", nil, later, "UTC", "", true, "skip", "background", 3, 0, "active", "", later, t0, false)

	f.clock.Add(time.Hour)
	err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
		rows, err := tx.Query(f.ctx, previousDue, f.clock.Now(), fireBatch)
		if err != nil {
			return err
		}
		due, err := pgx.CollectRows(rows, pgx.RowToMap)
		if err != nil {
			return err
		}
		if len(due) != 3 {
			t.Errorf("the previous server finds %d due, want 3", len(due))
		}
		for _, r := range due {
			var turn string
			if err := tx.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, created_by, created_at, gate_summary, gate_data, reports)
				VALUES ($1, $2, $3, 'routine', $4, $5, $6, $7, $8, $9, (SELECT asked_message_id IS NOT NULL FROM bot_routines WHERE id = $5)) RETURNING id::text`,
				f.ann, b.ID, b.DefaultThreadID, "background", r["id"], "scheduler", f.clock.Now(), "", nil).Scan(&turn); err != nil {
				return err
			}
			if _, err := tx.Exec(f.ctx, previousFiring, f.ann, b.ID, r["id"], "scheduled", at, "fired", "", turn, "scheduler", f.clock.Now(), nil); err != nil {
				return err
			}
			if _, err := tx.Exec(f.ctx, `UPDATE bot_routines SET status = 'ended', status_reason = 'fired its one time', next_at = NULL WHERE id = $1 AND run_at IS NOT NULL`, r["id"]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Back on this server, the one it had queued expires, and the one it moved runs at its new time.
	f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE routine_id = $1`, one)
	f.clock.Add(3 * time.Hour)
	if _, err := f.s.FireDue(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, words := f.wake("test-bot"); words == "" {
		t.Fatal("nothing expired")
	}
	if got, _ := f.turn(f.routineTurn(moved.ID)); got.Status != TurnQueued {
		t.Fatalf("the moved one = %+v", got)
	}
	if n := f.count(`SELECT count(*) FROM bot_routine_status WHERE last_firing_status = 'expired'`); n != 1 {
		t.Fatalf("%d last fired as expired, want 1", n)
	}
	// its reads of the firing log and its removal of a routine, expired or not
	if n := f.count(`SELECT count(*) FROM bot_routine_firings f LEFT JOIN bot_turns t ON t.id = f.turn_id WHERE f.status = 'expired' AND t.status = 'canceled'`); n != 1 {
		t.Fatalf("%d expired firings, want 1", n)
	}
	f.exec(`DELETE FROM bot_routines WHERE bot_id = $1`, b.ID)

	// it queues, sends and expires commands as ever: what this server is to send by a time has its expiry there
	f.exec(`DELETE FROM commands`)
	f.exec(previousCommand, "host-1", hostclient.CancelAgentKind, []byte(`{"agentId":"a1"}`), f.clock.Now(), f.clock.Now().Add(time.Hour))
	if n := f.count(`SELECT count(*) FROM commands WHERE deliver_by IS NULL`); n != 1 {
		t.Fatalf("%d commands of the previous server have no deliver_by, want 1", n)
	}
	f.exec(`UPDATE commands SET deliver_by = $1`, f.clock.Now().Add(-time.Minute))
	f.exec(previousExpire, f.clock.Now(), "host-1")
	if n := f.count(`SELECT count(*) FROM commands WHERE status = 'queued' AND expires_at > $1`, f.clock.Now()); n != 1 {
		t.Fatalf("the previous server expired it")
	}
}
