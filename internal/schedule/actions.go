package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// ActionSnapshot includes the next slot for display only. A firing can move it
// without changing the revision or invalidating the request.
type ActionSnapshot struct {
	Snapshot
	ID         string          `json:"id"`
	NextFireAt *time.Time      `json:"nextFireAt"`
	Approval   json.RawMessage `json:"approval"`
}

func actionSnapshot(ctx context.Context, tx pgx.Tx, sc Schedule) ([]byte, error) {
	n, err := snapshotTx(ctx, tx, sc)
	if err != nil {
		return nil, err
	}
	state := ActionSnapshot{Snapshot: n, ID: sc.ID, NextFireAt: sc.NextFireAt}
	if err := tx.QueryRow(ctx, `SELECT schedule_action_approval(s) FROM workflow_schedules s WHERE id=$1 AND account_id=$2`, sc.ID, sc.Account).Scan(&state.Approval); err != nil {
		return nil, err
	}
	return json.Marshal(state)
}

func checkAction(sc Schedule, op string, now time.Time) error {
	if sc.Status == StatusEnded {
		return conflict("schedule has ended (%s)", sc.EndReason)
	}
	switch op {
	case "schedule_run", "schedule_resume", "undo_pause":
		// Undo restores the approved schedule that was active at filing. Any
		// pending change must still match the snapshot and remains undecided.
		if sc.ApprovedAt == nil || op != "undo_pause" && (sc.NeedsApproval() || sc.PendingHost != nil) {
			return conflict("the schedule or a change to it needs approval first")
		}
		if why, over := isOver(sc, now); over {
			return conflict("schedule has ended (%s)", why)
		}
		if op != "schedule_run" && sc.Status != StatusPaused {
			return conflict("only a paused schedule can resume")
		}
	case "schedule_pause":
		if sc.Status != StatusActive {
			return conflict("only an active schedule can pause")
		}
	case "schedule_delete":
	default:
		return bad("unknown schedule action")
	}
	return nil
}

func (s *Service) PrepareActionTx(ctx context.Context, tx pgx.Tx, account int64, r workflow.ProposalRequest) ([]byte, []byte, error) {
	sc, err := readTx(ctx, tx, account, r.ScheduleID)
	if err != nil {
		return nil, nil, asRefusal(err)
	}
	if r.BaseRevision != 0 && sc.Revision != r.BaseRevision {
		return nil, nil, asRefusal(conflict("schedule changed (now revision %d)", sc.Revision))
	}
	if err := checkAction(sc, r.Operation, s.now()); err != nil {
		return nil, nil, asRefusal(err)
	}
	before, err := actionSnapshot(ctx, tx, sc)
	if err != nil {
		return nil, nil, err
	}
	proposed, err := json.Marshal(map[string]string{"id": sc.ID, "name": sc.Name, "operation": r.Operation, "askedBy": r.ProposedBy})
	return before, proposed, err
}

// The revision trigger counts all setting edits. Pending changes and an end
// can leave it alone, so check those separately, also on Undo and Reopen.
func (s *Service) actionState(ctx context.Context, tx pgx.Tx, account int64, op string, state []byte) (Schedule, bool, error) {
	var n ActionSnapshot
	if err := json.Unmarshal(state, &n); err != nil {
		return Schedule{}, false, err
	}
	sc, err := readTx(ctx, tx, account, n.ID)
	if errors.Is(err, ErrNotFound) {
		return sc, false, nil
	}
	if err != nil {
		return sc, false, err
	}
	if sc.Revision != n.Revision || sc.Status != n.Status || checkAction(sc, op, s.now()) != nil {
		return sc, false, nil
	}
	var same bool
	err = tx.QueryRow(ctx, `SELECT schedule_action_approval(s)=$3::jsonb FROM workflow_schedules s WHERE id=$1 AND account_id=$2`, sc.ID, account, n.Approval).Scan(&same)
	return sc, same, err
}

func (s *Service) ActionFreshTx(ctx context.Context, tx pgx.Tx, account int64, op string, state []byte) (bool, error) {
	_, fresh, err := s.actionState(ctx, tx, account, op, state)
	return fresh, err
}

// ApplyActionTx runs under the schedule and account locks in the owner's decision.
func (s *Service) ApplyActionTx(ctx context.Context, tx pgx.Tx, account int64, owner, op string, state []byte, details map[string]any) ([]byte, string, bool, error) {
	sc, fresh, err := s.actionState(ctx, tx, account, op, state)
	if err != nil || !fresh {
		return nil, "", !fresh, err
	}
	actor, now := Actor{Browser: true, Name: owner}, s.now()
	switch op {
	case "schedule_delete":
		err = s.deleteTx(ctx, tx, account, sc.ID, details)
		return []byte("null"), "", false, asRefusal(err)
	case "schedule_run":
		run, refusal, err := s.runNowTx(ctx, tx, sc, actor, nil, now)
		if err != nil {
			return nil, "", false, asRefusal(err)
		}
		if refusal != nil {
			return nil, "", false, asRefusal(bad("%s", refusalText(refusal)))
		}
		details["run_id"], details["name"] = run, sc.Name
		err = audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: now, AccountID: audit.AccountID(account), Action: "workflow_schedule.run", ObjectType: "workflow_schedule", ObjectID: sc.ID, Summary: details})
		return state, run, false, err
	case "schedule_pause":
		err = pauseTx(ctx, tx, &sc, actor, now, details)
	case "schedule_resume", "undo_pause":
		err = s.resumeTx(ctx, tx, &sc, actor, now, nil, details)
	default:
		return nil, "", false, asRefusal(bad("unknown schedule action"))
	}
	if err != nil {
		return nil, "", false, asRefusal(err)
	}
	if err := save(ctx, tx, sc, now); err != nil {
		return nil, "", false, err
	}
	sc, err = readTx(ctx, tx, account, sc.ID)
	if err != nil {
		return nil, "", false, err
	}
	after, err := actionSnapshot(ctx, tx, sc)
	return after, "", false, err
}
