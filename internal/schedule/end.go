package schedule

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A V2 run ending its own schedule (README, Workflow schedules, Ending from a run). A V2 run holds no
// host key, so it cannot delete or pause a schedule as a V1 run can. It has this one action: the
// run, authenticated by its container's run credential, ends the schedule whose slot started it,
// if the owner allowed that and the schedule is still the version that started it. Nothing is
// deleted, and every request is kept in workflow_schedule_end_requests.

// Outcomes of a run's request to end its schedule.
const (
	EndOutcomeEnded   = "ended"         // this run ended it (now, or in an earlier request)
	EndOutcomeAlready = "already_ended" // it had ended some other way: nothing to do
	endOutcomeRefused = "refused"
)

const maxWhyRunes = 500

// RunCaller is the run that asks, as its run credential proved it (runcreds.Authenticate).
type RunCaller struct {
	RunID        string
	Host         string
	ContainerID  string
	Generation   int
	CredentialID string
}

// EndResult is what a granted request came to.
type EndResult struct {
	ScheduleID string     `json:"scheduleId"`
	Outcome    string     `json:"outcome"` // ended or already_ended
	Repeated   bool       `json:"repeated"`
	EndedAt    *time.Time `json:"endedAt"`
	Reason     string     `json:"reason"`
	Message    string     `json:"message"`
}

// endable are the statuses of a run whose orchestrator is at work, or waits with its container up.
var endable = []string{workflow.Running, workflow.Waiting, workflow.Stalled, workflow.WaitingBudget,
	workflow.WaitingGateway, workflow.WaitingQuota}

// endRequest is a request as it is judged, and then recorded.
type endRequest struct {
	caller    RunCaller
	account   int64
	requested string
	why       string
	schedule  string // the run's own; "" when none
	firing    *int64
	slot      *time.Time
	revision  *int
}

func refuse(status int, code, format string, a ...any) *Error {
	return &Error{Status: status, Code: code, Msg: fmt.Sprintf(format, a...)}
}

// EndFromRun ends schedule id for the run c, which must be its live run: see judgeEnd. The
// schedule's row is locked first, as a firing locks it, so the end and a slot are in one order: a
// slot that fired first keeps its run, and none fires after. A repeated request finds it ended and
// changes nothing. A refusal is recorded too.
func (s *Service) EndFromRun(ctx context.Context, account int64, c RunCaller, id, why string) (EndResult, error) {
	why = strings.TrimSpace(why)
	switch {
	case !validID(id):
		return EndResult{}, bad("scheduleId: want the id of the schedule that started this run")
	case strings.ContainsRune(why, 0) || len([]rune(why)) > maxWhyRunes:
		return EndResult{}, bad("why: at most %d characters, and no NUL", maxWhyRunes)
	}
	if err := agenttext.Validate(why); err != nil {
		return EndResult{}, bad("why: %v", err)
	}
	now := s.now()
	var res EndResult
	var refusal *Error
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		req := endRequest{caller: c, account: account, requested: id, why: why}
		sc, err := s.judgeEnd(ctx, tx, &req)
		if errors.As(err, &refusal) {
			return req.record(ctx, tx, now, endOutcomeRefused, refusal.Code, refusal.Msg)
		}
		if err != nil {
			return err
		}
		if sc.Status == StatusEnded {
			return s.alreadyEnded(ctx, tx, &req, sc, now, &res)
		}
		reason := fmt.Sprintf("ended by its run %s (slot %s)", c.RunID, req.slot.UTC().Format(time.RFC3339))
		if why != "" {
			reason += ": " + why
		}
		end(&sc, now, reason)
		sc.UpdatedBy = "run:" + c.RunID
		if err := save(ctx, tx, sc, now); err != nil {
			return err
		}
		note, err := laterRun(ctx, tx, sc.ID, *req.slot)
		if err != nil {
			return err
		}
		if err := req.record(ctx, tx, now, EndOutcomeEnded, EndOutcomeEnded, strings.TrimSpace(reason+note)); err != nil {
			return err
		}
		if err := s.Engine.RecordScheduleEndTx(ctx, tx, account, c.RunID, sc.Name, why); err != nil {
			return err
		}
		res = EndResult{ScheduleID: sc.ID, Outcome: EndOutcomeEnded, EndedAt: sc.EndedAt, Reason: reason,
			Message: "ended schedule " + sc.ID + ": no later slot starts a run; this run, the schedule and its history stay." + note}
		return nil
	})
	if err != nil {
		return EndResult{}, err
	}
	if refusal != nil {
		return EndResult{}, refusal
	}
	return res, nil
}

// judgeEnd is the schedule req's run may end, locked, or an *Error (with a Code) that says why it
// may not. All of it must hold, and evidence that is missing or ambiguous is a refusal:
//
//   - the run was started by a slot of the schedule it names: exactly one firing, scheduled (not
//     run now) and started, names the run;
//   - the run is the account's, live, on the calling host, and the container that asks is its
//     current one (container, generation and credential);
//   - the schedule is the version that slot fired, approved, and its owner allows its runs to end it.
func (s *Service) judgeEnd(ctx context.Context, tx pgx.Tx, req *endRequest) (Schedule, error) {
	c := req.caller
	var own *string
	err := tx.QueryRow(ctx, "SELECT schedule_id::text FROM workflow_runs WHERE id = $1 AND account_id = $2", c.RunID, req.account).Scan(&own)
	if errors.Is(err, pgx.ErrNoRows) {
		return Schedule{}, refuse(404, "no_run", "no such run in this account")
	}
	if err != nil {
		return Schedule{}, err
	}
	if own == nil {
		return Schedule{}, refuse(403, "not_scheduled", "this run was not started by a schedule (or its schedule was deleted), so it can end none; a retry or a follow-up of a scheduled run is a run of its own")
	}
	req.schedule = *own
	if *own != req.requested {
		return Schedule{}, refuse(403, "other_schedule", "a run ends only the schedule that started it")
	}
	// The schedule, then the run: the order a firing takes them in.
	sc, err := locked(ctx, tx, req.account, *own)
	if errors.Is(err, ErrNotFound) {
		return sc, refuse(404, "no_schedule", "the schedule that started this run was deleted")
	}
	if err != nil {
		return sc, err
	}
	req.revision = &sc.Revision
	if err := req.liveRun(ctx, tx); err != nil {
		return sc, err
	}
	fired, err := req.startedBy(ctx, tx)
	if err != nil {
		return sc, err
	}
	switch {
	case fired != sc.Revision:
		return sc, refuse(409, "schedule_changed", "schedule %s changed since it started this run (it was edited, approved, paused or resumed), so this run may not end it; its owner can, at /schedules/%s", sc.Name, sc.ID)
	case !sc.RunsMayEnd || sc.ApprovedAt == nil:
		return sc, refuse(403, "not_allowed", "the owner of schedule %s has not allowed its runs to end it; they can end it, or allow its later runs to, at /schedules/%s", sc.Name, sc.ID)
	case sc.Status != StatusActive && sc.Status != StatusEnded:
		return sc, refuse(409, "schedule_changed", "schedule %s is %s", sc.Name, sc.Status)
	}
	return sc, nil
}

// liveRun locks req's run and checks that it is live, on the calling host, in the calling container.
func (req *endRequest) liveRun(ctx context.Context, tx pgx.Tx) error {
	c := req.caller
	var status, host, runtime string
	var schedule *string
	if err := tx.QueryRow(ctx, "SELECT status, host, runtime, schedule_id::text FROM workflow_runs WHERE id = $1 AND account_id = $2 FOR UPDATE",
		c.RunID, req.account).Scan(&status, &host, &runtime, &schedule); err != nil {
		return err
	}
	if runtime != workflow.RuntimeContainer || host != c.Host || schedule == nil || *schedule != req.schedule || !slices.Contains(endable, status) {
		return refuse(409, "run_not_live", "this run is not live on this host (it is %s), so it cannot end its schedule", status)
	}
	var current bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM containers rc JOIN run_credentials k ON k.run_id = rc.run_id
		WHERE rc.run_id = $1 AND rc.current AND rc.account_id = $2 AND rc.host = $3 AND rc.container_id = $4 AND rc.generation = $5 AND rc.status = 'ready'
			AND k.id = $6 AND k.host = rc.host AND k.container_id = rc.container_id AND k.generation = rc.generation
			AND k.revoked_at IS NULL AND k.suspended_at IS NULL)`,
		c.RunID, req.account, c.Host, c.ContainerID, c.Generation, c.CredentialID).Scan(&current); err != nil {
		return err
	}
	if !current {
		return refuse(409, "stale_container", "this container is not the run's current one, so it cannot end the run's schedule")
	}
	return nil
}

// startedBy is the version of the schedule whose slot started req's run.
func (req *endRequest) startedBy(ctx context.Context, tx pgx.Tx) (int, error) {
	type row struct {
		id       int64
		slot     time.Time
		schedule string
		kind     string
		outcome  string
		revision *int
	}
	rows, err := tx.Query(ctx, `SELECT id, slot, schedule_id::text, kind, outcome, schedule_revision FROM workflow_schedule_firings
		WHERE run_id = $1 AND account_id = $2 ORDER BY id LIMIT 2`, req.caller.RunID, req.account)
	if err != nil {
		return 0, err
	}
	fs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var f row
		return f, r.Scan(&f.id, &f.slot, &f.schedule, &f.kind, &f.outcome, &f.revision)
	})
	if err != nil {
		return 0, err
	}
	if len(fs) != 1 || fs[0].schedule != req.schedule || fs[0].outcome != "started" {
		return 0, refuse(409, "no_firing", "there is no single record of the slot that started this run, so it cannot end the schedule")
	}
	f := fs[0]
	req.firing, req.slot = &f.id, &f.slot
	if f.kind != "scheduled" {
		return 0, refuse(403, "manual_run", "this run was started by hand (run now), not by a slot of its schedule, so it cannot end it")
	}
	if f.revision == nil {
		return 0, refuse(409, "unknown_version", "this run started before Intelligence kept which version of a schedule starts a run, so it cannot end it; the schedule's owner can, at /schedules/%s", req.schedule)
	}
	return *f.revision, nil
}

// alreadyEnded answers a request for a schedule that has ended: by this run, which asks again, or
// some other way (its bounds, its one slot, another of its runs).
func (s *Service) alreadyEnded(ctx context.Context, tx pgx.Tx, req *endRequest, sc Schedule, now time.Time, res *EndResult) error {
	var mine bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_schedule_end_requests WHERE run_id = $1 AND schedule_id = $2
		AND outcome = 'ended' AND schedule_revision = $3)`, req.caller.RunID, sc.ID, sc.Revision).Scan(&mine); err != nil {
		return err
	}
	*res = EndResult{ScheduleID: sc.ID, Outcome: EndOutcomeAlready, EndedAt: sc.EndedAt, Reason: sc.EndReason,
		Message: "schedule " + sc.ID + " had already ended (" + sc.EndReason + "); nothing changed."}
	if mine {
		res.Outcome, res.Repeated = EndOutcomeEnded, true
		res.Message = "this run already ended schedule " + sc.ID + "; nothing changed."
	}
	return req.record(ctx, tx, now, res.Outcome, res.Outcome, sc.EndReason)
}

// laterRun names the newest run a slot after slot had already started, which goes on, or "".
func laterRun(ctx context.Context, tx pgx.Tx, schedule string, slot time.Time) (string, error) {
	var run string
	var at time.Time
	err := tx.QueryRow(ctx, `SELECT run_id::text, slot FROM workflow_schedule_firings WHERE schedule_id = $1 AND kind = 'scheduled'
		AND outcome = 'started' AND slot > $2 AND run_id IS NOT NULL ORDER BY slot DESC LIMIT 1`, schedule, slot).Scan(&run, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(" Slot %s had already started run %s, which goes on.", at.UTC().Format(time.RFC3339), run), nil
}

// record keeps the request: a new row, or one more attempt on the run's row for that outcome.
func (req *endRequest) record(ctx context.Context, tx pgx.Tx, now time.Time, outcome, code, reason string) error {
	c := req.caller
	_, err := tx.Exec(ctx, `INSERT INTO workflow_schedule_end_requests (account_id, run_id, schedule_id, requested_schedule_id, firing_id,
			slot, schedule_revision, host, container_id, generation, run_credential_id, outcome, code, reason, why, created_at, last_at)
		VALUES ($1, $2, nullif($3, '')::uuid, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $16)
		ON CONFLICT (run_id, outcome, code) DO UPDATE SET attempts = workflow_schedule_end_requests.attempts + 1,
			last_at = EXCLUDED.last_at, requested_schedule_id = EXCLUDED.requested_schedule_id`,
		req.account, c.RunID, req.schedule, req.requested, req.firing, req.slot, req.revision, c.Host, c.ContainerID, c.Generation,
		c.CredentialID, outcome, code, reason, req.why, now)
	return err
}
