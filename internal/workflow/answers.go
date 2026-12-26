package workflow

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// Answer is a sent message, including sends made before the final checked answer.
type Answer struct {
	Channel   string    `json:"channel"`
	MessageID string    `json:"messageId"`
	ThreadID  string    `json:"threadId"`
	SentAt    time.Time `json:"sentAt"`
	Checked   bool      `json:"checked"`
}

// Validate requires a channel and a message id, and bounds each identifier's length.
func (a Answer) Validate() error {
	if strings.TrimSpace(a.Channel) == "" || len(a.Channel) > 80 || strings.TrimSpace(a.MessageID) == "" || len(a.MessageID) > 500 || len(a.ThreadID) > 500 {
		return bad("answer needs channel, messageId and an optional sentAt; identifiers must fit their limits")
	}
	return nil
}

// RecordAnswer permits retries of an identical record, but never rewrites delivery history.
func (e *Engine) RecordAnswer(ctx context.Context, host, id string, a Answer) error {
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	if err := a.Validate(); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id=$1 AND r.host=$2 FOR UPDATE OF r", id, host))
		if err != nil {
			return err
		}
		if err := r.checkWriter(ctx); err != nil {
			return err
		}
		var sentAt *time.Time
		if !a.SentAt.IsZero() {
			sentAt = &a.SentAt
		}
		if a.Checked {
			// A resumed agent knows earlier message IDs. Those are evidence for the
			// new request, not a checked answer to it (including a cold fallback).
			var earlier bool
			if err := tx.QueryRow(ctx, `SELECT
 (r.continued_run_id IS NOT NULL OR EXISTS(SELECT 1 FROM workflow_run_events e WHERE e.run_id=r.id AND e.kind='email_cold_start'))
 AND (coalesce($2::timestamptz,now())<r.requested_at OR EXISTS(
  SELECT 1 FROM workflow_run_answers a WHERE a.account_id=r.account_id AND a.run_id<>r.id AND a.channel=$3 AND a.message_id=$4))
 FROM workflow_runs r WHERE r.id=$1`, id, sentAt, a.Channel, a.MessageID).Scan(&earlier); err != nil {
				return err
			}
			if earlier {
				return bad("a follow-up needs its own answer sent after its request; earlier thread replies are context")
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO workflow_run_answers (run_id,account_id,channel,message_id,thread_id,sent_at,checked)
   VALUES ($1,$2,$3,$4,$5,coalesce($6,now()),$7) ON CONFLICT (run_id,channel,message_id) DO NOTHING`, id, r.Account, a.Channel, a.MessageID, a.ThreadID, sentAt, a.Checked)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return e.auditRun(ctx, tx, r.Account, id, "answer_recorded", map[string]any{"channel": a.Channel, "checked": a.Checked})
		}
		var same bool
		err = tx.QueryRow(ctx, `SELECT thread_id=$4 AND ($5::timestamptz IS NULL OR sent_at=$5) AND checked=$6 FROM workflow_run_answers WHERE run_id=$1 AND channel=$2 AND message_id=$3`, id, a.Channel, a.MessageID, a.ThreadID, sentAt, a.Checked).Scan(&same)
		if err == nil && !same {
			return bad("this message is already recorded with different delivery details")
		}
		return err
	})
}

// AnswerResolution settles a run's owed answer without a send of its own: Kind "steered" hands the
// request to the run SteeredTo (answered once that run, or the run it hands it on to, sends a
// checked answer at or after At), and "not_needed" says, with Reason, that no answer is due.
// Kind "legacy" exists only from migration 0050, never from an agent.
type AnswerResolution struct {
	Kind      string    `json:"kind"`
	SteeredTo string    `json:"steeredTo,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	At        time.Time `json:"at,omitzero"`
}

const (
	ResolutionSteered   = "steered"
	ResolutionNotNeeded = "not_needed"
)

// Validate checks a as run's resolution: a steer names another run, and not_needed says why.
func (a AnswerResolution) Validate(run string) error {
	if len(a.Reason) > 2000 {
		return bad("the reason must fit in 2000 bytes")
	}
	switch a.Kind {
	case ResolutionSteered:
		if !uuidRe.MatchString(a.SteeredTo) || a.SteeredTo == run {
			return bad("steered needs steeredTo: the UUID of the other run that took this request")
		}
	case ResolutionNotNeeded:
		if strings.TrimSpace(a.Reason) == "" || a.SteeredTo != "" {
			return bad("not_needed needs a reason (why no answer is due) and no steeredTo")
		}
	default:
		return bad("kind must be steered or not_needed")
	}
	return nil
}

// RecordAnswerResolution records how run id settled its answer. A run has at most one; an
// identical retry is accepted, a different one refused, and a steer may not close a loop.
func (e *Engine) RecordAnswerResolution(ctx context.Context, host, id string, a AnswerResolution) error {
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	if err := a.Validate(id); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id=$1 AND r.host=$2 FOR UPDATE OF r", id, host))
		if err != nil {
			return err
		}
		if err := r.checkWriter(ctx); err != nil {
			return err
		}
		recorded, err := recordResolution(ctx, tx, r, a)
		if err != nil || !recorded {
			return err
		}
		settled := map[string]any{"kind": a.Kind}
		if a.SteeredTo != "" {
			settled["steered_to"] = a.SteeredTo
		}
		return e.auditRun(ctx, tx, r.Account, id, "answer_resolved", settled)
	})
}

// DismissAnswer records, for account's ended run id that owed an answer, that none is needed, with
// reason (Dismiss in the Needs you list). A live run may still answer, so it is refused, as is a run
// that owed no answer. An identical repeat is accepted; a run already settled differently is refused.
func (e *Engine) DismissAnswer(ctx context.Context, account int64, id, reason string) error {
	a := AnswerResolution{Kind: ResolutionNotNeeded, Reason: reason}
	if !uuidRe.MatchString(id) {
		return ErrNotFound
	}
	if err := a.Validate(id); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := e.lockRun(ctx, tx, account, id)
		if err != nil {
			return err
		}
		if !r.AnswerExpected {
			return conflict("this run owed no answer")
		}
		if r.Status != Succeeded && r.Status != Failed && r.Status != Canceled {
			return conflict("only an ended run's answer can be dismissed (%s)", strings.ReplaceAll(r.Status, "_", " "))
		}
		if recorded, err := recordResolution(ctx, tx, r, a); err != nil || !recorded {
			return err
		}
		return e.event(ctx, tx, r, "answer_dismissed", nil, nil, "No answer needed: "+strings.TrimSpace(reason))
	})
}

// recordResolution is RecordAnswerResolution for r, locked in tx; a is valid for r. It reports
// whether this recorded it: an identical retry changes nothing.
func recordResolution(ctx context.Context, tx pgx.Tx, r run, a AnswerResolution) (bool, error) {
	id := r.ID
	var to *string
	if a.Kind == ResolutionSteered {
		to = &a.SteeredTo
		var exists, loops bool
		// The run it went to must be this account's (any host), and must not lead back here.
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_runs WHERE id=$1 AND account_id=$2),
 EXISTS (WITH RECURSIVE chain (id, path) AS (SELECT $1::uuid, ARRAY[$1::uuid]
  UNION ALL SELECT s.steered_to, c.path || s.steered_to FROM chain c JOIN workflow_run_answer_resolutions s ON s.run_id=c.id AND s.kind='steered' WHERE s.steered_to <> ALL (c.path))
  SELECT 1 FROM chain WHERE id=$3::uuid)`, a.SteeredTo, r.Account, id).Scan(&exists, &loops)
		if err != nil {
			return false, err
		}
		if !exists {
			return false, bad("no run %s in this account to steer to", a.SteeredTo)
		}
		if loops {
			return false, bad("run %s already hands its request back to this run", a.SteeredTo)
		}
	}
	var at *time.Time
	if !a.At.IsZero() {
		at = &a.At
	}
	tag, err := tx.Exec(ctx, `INSERT INTO workflow_run_answer_resolutions (run_id,account_id,kind,steered_to,reason,at)
 VALUES ($1,$2,$3,$4,$5,coalesce($6,now())) ON CONFLICT (run_id) DO NOTHING`, id, r.Account, a.Kind, to, strings.TrimSpace(a.Reason), at)
	if err != nil || tag.RowsAffected() > 0 {
		return err == nil, err
	}
	var same bool
	err = tx.QueryRow(ctx, `SELECT kind=$2 AND steered_to IS NOT DISTINCT FROM $3::uuid AND reason=$4 AND ($5::timestamptz IS NULL OR at=$5)
 FROM workflow_run_answer_resolutions WHERE run_id=$1`, id, a.Kind, to, strings.TrimSpace(a.Reason), at).Scan(&same)
	if err == nil && !same {
		return false, bad("this run already records a different answer resolution")
	}
	return false, err
}

// auditRun records a change to run id that adds no workflow_run_events row.
func (e *Engine) auditRun(ctx context.Context, tx pgx.Tx, account int64, id, did string, summary map[string]any) error {
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: e.Now(), AccountID: audit.AccountID(account), Action: "workflow_run." + did, ObjectType: "workflow_run", ObjectID: id, Summary: summary,
	})
}
