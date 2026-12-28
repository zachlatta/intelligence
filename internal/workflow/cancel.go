package workflow

import (
	"cmp"
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
)

// CancelOptions describes the choices shown in command help and run prompts.
const CancelOptions = "--replaced-by <run UUID> | --finished-in <run UUID> | --dropped-because '<why>'"

// CancelFields records where a run's work went. Older clients send none of these.
type CancelFields struct {
	ReplacedBy     string `json:"replaced_by,omitempty"`
	FinishedIn     string `json:"finished_in,omitempty"`
	DroppedBecause string `json:"dropped_because,omitempty"`
}

type cancelFieldsKey struct{}

// WithCancelFields carries the optional JSON fields through the same authorization and
// transaction as a browser, API key, token or orchestrator cancel.
func WithCancelFields(ctx context.Context, c CancelFields) context.Context {
	return context.WithValue(ctx, cancelFieldsKey{}, c)
}

func cancelFields(ctx context.Context) CancelFields {
	c, _ := ctx.Value(cancelFieldsKey{}).(CancelFields)
	return c
}

// Count returns the number of cancel outcomes supplied.
func (c CancelFields) Count() int {
	n := 0
	for _, s := range []string{c.ReplacedBy, c.FinishedIn, c.DroppedBecause} {
		if s != "" {
			n++
		}
	}
	return n
}

// Reason uses the supplied text or describes the selected outcome.
func (c CancelFields) Reason(text string) string {
	if text != "" {
		return text
	}
	switch {
	case c.ReplacedBy != "":
		return "Replaced by run " + c.ReplacedBy
	case c.FinishedIn != "":
		return "Finished in run " + c.FinishedIn
	default:
		return strings.TrimSpace(c.DroppedBecause)
	}
}

func (c CancelFields) target() string {
	return strings.ToLower(cmp.Or(c.ReplacedBy, c.FinishedIn))
}

// cancelEvent writes the fields on the very event that records who stopped the run.
func (e *Engine) cancelEvent(ctx context.Context, tx pgx.Tx, r run, step *int, text string) error {
	c := cancelFields(ctx)
	n := c.Count()
	if n > 1 {
		return bad("pass only one of replaced_by, finished_in or dropped_because")
	}
	if c.DroppedBecause != "" {
		c.DroppedBecause = strings.TrimSpace(c.DroppedBecause)
		if c.DroppedBecause == "" {
			return bad("dropped_because needs a reason")
		}
		if err := validateCancelReason(c.DroppedBecause); err != nil {
			return err
		}
	}
	if target := c.target(); target != "" {
		var found bool
		if uuidRe.MatchString(target) && target != r.ID {
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM workflow_runs WHERE account_id=$1 AND id=$2)", r.Account, target).Scan(&found); err != nil {
				return err
			}
		}
		if !found {
			return bad("name a different run in this account by its full ID")
		}
	}
	id, err := e.eventID(ctx, tx, r, "cancel", step, nil, c.Reason(text))
	if err != nil || n == 0 {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_run_events SET replaced_by=$2, finished_in=$3, dropped_because=$4 WHERE id=$1`, id, nullUUID(c.ReplacedBy), nullUUID(c.FinishedIn), nullText(c.DroppedBecause))
	return err
}
