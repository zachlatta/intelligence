package schedule

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Snapshot is a schedule in a schedule_update proposal (workflow.GroupItem.State): its settings, and
// what says whether it changed since. What firing moves (its next slot, its count) is not in it.
type Snapshot struct {
	Name           string     `json:"name"`
	WorkflowID     string     `json:"workflowId"`
	WorkflowName   string     `json:"workflowName"` // for the reviewer
	Input          string     `json:"input"`
	Host           string     `json:"host"`
	Repo           string     `json:"repo"`
	Model                     // its fields are the snapshot's own
	Cron           string     `json:"cron"`
	Timezone       string     `json:"timezone"`
	EverySeconds   *int       `json:"everySeconds"`
	RunAt          *time.Time `json:"at"`
	Overlap        string     `json:"overlap"`
	QueuePriority  string     `json:"queuePriority"`
	CatchUpSeconds int        `json:"catchUpSeconds"`
	MaxRuns        *int       `json:"maxRuns"`
	ExpiresAt      *time.Time `json:"expiresAt"`
	Source         string     `json:"source"`
	RunsMayEnd     bool       `json:"runsMayEnd"`
	Status         string     `json:"status"`
	Revision       int        `json:"revision"` // the schedule's when it was read; of a proposed state, the one it is a change of
}

func snapshotTx(ctx context.Context, tx pgx.Tx, s Schedule) (Snapshot, error) {
	n := Snapshot{
		Name: s.Name, WorkflowID: s.WorkflowID, Input: s.Input, Host: s.Host, Repo: s.Repo, Model: s.Uses(), Cron: s.Cron, Timezone: s.Timezone,
		EverySeconds: s.EverySeconds, RunAt: s.RunAt, Overlap: s.Overlap, QueuePriority: s.QueuePriority, CatchUpSeconds: s.CatchUpSeconds,
		MaxRuns: s.MaxRuns, ExpiresAt: s.ExpiresAt, Source: s.Source, RunsMayEnd: s.RunsMayEnd, Status: s.Status, Revision: s.Revision,
	}
	return n, tx.QueryRow(ctx, "SELECT name FROM workflows WHERE id = $1", s.WorkflowID).Scan(&n.WorkflowName)
}

// give gives sc the settings of n, and leaves its status and what firing moves.
func (n Snapshot) give(sc *Schedule) {
	sc.Name, sc.WorkflowID, sc.Input, sc.Host, sc.Repo = n.Name, n.WorkflowID, n.Input, n.Host, n.Repo
	sc.use(n.Model)
	sc.Cron, sc.Timezone, sc.EverySeconds, sc.RunAt = n.Cron, n.Timezone, n.EverySeconds, n.RunAt
	sc.Overlap, sc.QueuePriority, sc.CatchUpSeconds = n.Overlap, n.QueuePriority, n.CatchUpSeconds
	sc.MaxRuns, sc.ExpiresAt, sc.Source, sc.RunsMayEnd = n.MaxRuns, n.ExpiresAt, n.Source, n.RunsMayEnd
}

// Cadence says when it runs, with the zone of a cron one.
func (n Snapshot) Cadence() string {
	text := CadenceText(n.Cron, n.EverySeconds, n.RunAt)
	if n.Cron != "" {
		zone := n.Timezone
		if zone == "" {
			zone = "UTC"
		}
		text += " (" + zone + ")"
	}
	return text
}

// asRefusal is err as the workflow engine answers it.
func asRefusal(err error) error {
	var e *Error
	switch {
	case errors.Is(err, ErrNotFound):
		return workflow.ErrNotFound
	case errors.As(err, &e):
		return &workflow.Refusal{Conflict: e.Status == 409 || e.Status == 412, Forbidden: e.Status == 403, ScheduleOverlap: e.Code == "overlap_skip", Msg: e.Msg}
	}
	return err
}

// readTx reads the account's schedule id without a lock: the caller may hold the account's, which a
// schedule that fires waits for with its own locked.
func readTx(ctx context.Context, tx pgx.Tx, account int64, id string) (Schedule, error) {
	if !validID(id) {
		return Schedule{}, ErrNotFound
	}
	return scanSchedule(tx.QueryRow(ctx, "SELECT "+scheduleColumns+" FROM workflow_schedules WHERE id = $1 AND account_id = $2", id, account))
}

// PrepareProposalTx is schedule id as it is and as the Patch raw would have it, for a proposal.
func (s *Service) PrepareProposalTx(ctx context.Context, tx pgx.Tx, account int64, id string, baseRevision int, raw json.RawMessage) (string, json.RawMessage, json.RawMessage, error) {
	sc, err := readTx(ctx, tx, account, id)
	if err != nil {
		return "", nil, nil, asRefusal(err)
	}
	before, proposed, err := s.prepare(ctx, tx, account, sc, baseRevision, raw)
	return sc.Name, before, proposed, asRefusal(err)
}

func (s *Service) prepare(ctx context.Context, tx pgx.Tx, account int64, sc Schedule, baseRevision int, raw json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	now := s.now()
	switch {
	case baseRevision != 0 && baseRevision != sc.Revision:
		return nil, nil, conflict("schedule changed (now revision %d); read its latest state and propose again", sc.Revision)
	case sc.NeedsApproval() || sc.PendingHost != nil:
		return nil, nil, conflict("schedule, or a change of it, waits for approval: that is decided first")
	case sc.Status == StatusEnded:
		return nil, nil, conflict("schedule has ended (%s)", sc.EndReason)
	}
	var p Patch
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, nil, bad("schedule: %v", err)
	}
	if p.Why != nil {
		return nil, nil, bad("why: say it in the proposal's summary")
	}
	was, err := snapshotTx(ctx, tx, sc)
	if err != nil {
		return nil, nil, err
	}
	if err := s.patch(&sc, p, now); err != nil {
		return nil, nil, err
	}
	if err := s.settle(ctx, tx, account, &sc, now); err != nil {
		return nil, nil, err
	}
	will, err := snapshotTx(ctx, tx, sc)
	if err != nil {
		return nil, nil, err
	}
	b, err := json.Marshal(was)
	if err != nil {
		return nil, nil, err
	}
	a, err := json.Marshal(will)
	if err == nil && bytes.Equal(a, b) {
		err = bad("nothing changes")
	}
	return b, a, err
}

// settle checks sc as changed, and works out the next slot of an active one.
func (s *Service) settle(ctx context.Context, tx pgx.Tx, account int64, sc *Schedule, now time.Time) error {
	if err := s.check(ctx, tx, account, sc, now); err != nil {
		return err
	}
	if sc.Status == StatusActive {
		if activate(sc, now); sc.Status == StatusEnded {
			return conflict("schedule would have no slots left: %s", sc.EndReason)
		}
	}
	return nil
}

// ProposalFreshTx says whether schedule id still is as the Snapshot raw has it, as
// workflow_proposal_status does.
func (s *Service) ProposalFreshTx(ctx context.Context, tx pgx.Tx, account int64, id string, raw json.RawMessage) (bool, error) {
	var n Snapshot
	if err := json.Unmarshal(raw, &n); err != nil {
		return false, err
	}
	sc, err := readTx(ctx, tx, account, id)
	if err != nil {
		return false, asRefusal(err)
	}
	return sc.Revision == n.Revision && sc.Status == n.Status && sc.PendingModel == nil && sc.PendingHost == nil, nil
}

// ApplyProposalTx gives schedule id the settings of the Snapshot raw, as an edit by owner in a browser
// does: an active one goes on from its next slot, and a paused one stays paused.
func (s *Service) ApplyProposalTx(ctx context.Context, tx pgx.Tx, account int64, owner, id string, raw json.RawMessage) (json.RawMessage, error) {
	now := s.now()
	var n Snapshot
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil, err
	}
	sc, err := locked(ctx, tx, account, id)
	if err != nil {
		return nil, asRefusal(err)
	}
	before := sc
	n.give(&sc)
	if at := sc.RunAt; at != nil && at.Before(now.Add(-time.Minute)) && (before.RunAt == nil || !at.Equal(*before.RunAt)) {
		return nil, asRefusal(bad("at %s has passed", at.UTC().Format(time.RFC3339)))
	}
	if err := s.settle(ctx, tx, account, &sc, now); err != nil {
		return nil, asRefusal(err)
	}
	sc.UpdatedBy = Actor{Browser: true, Name: owner}.label()
	if err := auditUpdate(ctx, tx, account, before, sc, now); err != nil {
		return nil, err
	}
	if err := save(ctx, tx, sc, now); err != nil {
		return nil, err
	}
	if sc, err = readTx(ctx, tx, account, id); err != nil { // its revision is the database's
		return nil, err
	}
	after, err := snapshotTx(ctx, tx, sc)
	if err != nil {
		return nil, err
	}
	return json.Marshal(after)
}

func auditUpdate(ctx context.Context, tx pgx.Tx, account int64, before, after Schedule, now time.Time) error {
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt:  now,
		AccountID:  audit.AccountID(account),
		Action:     "workflow_schedule.update",
		ObjectType: "workflow_schedule",
		ObjectID:   after.ID,
		Summary: map[string]any{
			"name": after.Name, "before": auditState(before), "after": auditState(after),
			// but for what follows from the change
			"changed_fields": audit.ChangedFields(before, after, "nextFireAt", "updatedBy", "updatedAt", "approvedAt", "approvedBy", "pausedAt", "endedAt", "endReason"),
		},
	})
}
