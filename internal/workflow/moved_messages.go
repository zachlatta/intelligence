package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A run that leaves its burst devbox takes along every message to its agents there that none of them
// has: its commands are the box's, and go with it. (A run that nothing of was sent to a host has none, so
// the other moves, moveRunHost's, have nothing to take.)

// unlinkedMessage is a command c for run r that is no message of someone's: what Intelligence itself sent
// to have the agent go on, which its start at home does, or an input that is recorded as one.
const unlinkedMessage = `NOT EXISTS (SELECT 1 FROM workflow_run_input_deliveries d WHERE d.command_id = c.id)
	AND NOT EXISTS (SELECT 1 FROM workflow_run_continuations k WHERE k.command_id = c.id)
	AND NOT EXISTS (SELECT 1 FROM workflow_model_waits w WHERE w.command_id = c.id)
	AND NOT EXISTS (SELECT 1 FROM agent_interruptions i WHERE i.command_id = c.id)
	AND r.orchestrator_recovery->>'wake' IS DISTINCT FROM c.id::text`

// carryMessages keeps for the agent that starts r at home what did not reach those on the host it
// leaves. Messages from a transcript and inputs become inputs that are yet to be delivered
// (deliverQueuedInputs), and replies and notices join what it starts with (resume_prompt). The caller
// holds r's row, still with its old host.
func (e *Engine) carryMessages(ctx context.Context, tx pgx.Tx, r run) error {
	rows, err := tx.Query(ctx, `SELECT c.id::text, c.args, coalesce(a.title, '') FROM workflow_runs r JOIN commands c ON c.host = r.host
		LEFT JOIN agents a ON a.host = c.host AND a.id = c.args->>'agentId'
		WHERE r.id = $1 AND c.kind = $2 AND c.status IN ('queued', 'sent', 'running')
		  AND (EXISTS (SELECT 1 FROM workflow_run_held_commands h WHERE h.command_id = c.id AND h.run_id = r.id)
			OR c.args->>'agentId' IN (`+runMembersSQL+` SELECT id FROM members) AND `+unlinkedMessage+`)
		ORDER BY c.created_at, c.id FOR UPDATE OF c`, r.ID, hostclient.SendMessageKind)
	if err != nil {
		return err
	}
	type message struct {
		id, title string
		args      []byte
	}
	messages, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (m message, err error) {
		return m, row.Scan(&m.id, &m.args, &m.title)
	})
	if err != nil {
		return err
	}

	// A message still on its way there arrives too late, if at all: it counts as lost.
	lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now().AddDate(100, 0, 0))
	if err != nil {
		return err
	}
	later, again := "", []int64{}
	for _, in := range lost {
		if in.Kind == "input" {
			again = append(again, in.Event)
			continue
		}
		// Its approval goes with it (moved_approval.go), and so does the run's input.
		if in.Kind != "signoff_approved" && !inFirstPrompt(r, in) {
			var args []byte
			var more bool // it carried earlier inputs too, which are on this list
			var command string
			if err := tx.QueryRow(ctx, `SELECT c.id::text, c.args, EXISTS (SELECT 1 FROM workflow_run_input_deliveries x WHERE x.command_id = c.id AND x.via = 'redelivery')
				FROM workflow_run_input_deliveries d JOIN commands c ON c.id = d.command_id
				WHERE d.event_id = $1 AND d.via = 'original'`, in.Event).Scan(&command, &args, &more); err != nil {
				return err
			}
			_, text, err := fleet.MessageText(args)
			if err != nil {
				return err
			}
			if q := r.Recovery; q != nil && q.Wake == command {
				text = q.Sent[in.Event] // the rest has the agent there go on where it was
			} else if more {
				text = ownText(text)
			}
			later += "\n\n" + text
		}
		if err := e.carried(ctx, tx, r, []input{in}, "redelivery", nil); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, "DELETE FROM workflow_run_input_deliveries WHERE event_id = ANY($1)", again); err != nil {
		return err
	}
	if later != "" {
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET resume_prompt = resume_prompt || $2 WHERE id = $1", r.ID, later); err != nil {
			return err
		}
	}

	for _, m := range messages {
		agent, text, err := fleet.MessageText(m.args)
		if err != nil {
			return err
		}
		if agent != r.Orchestrator {
			who := "a worker"
			if title := oneLine(strings.TrimSpace(m.title)); title != "" {
				who = fmt.Sprintf("the worker %q", clipRunes(title, 80))
			}
			text = fmt.Sprintf("This was for %s, which stopped when the run moved here from %s:\n\n%s", who, r.Host, text)
		}
		if err := e.recordQueuedInput(ctx, tx, r, text); err != nil {
			return err
		}
		// Whoever sent it reads that the run has it, and need not send it again.
		result, err := json.Marshal(hostclient.CommandResult{RunID: r.ID})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `WITH held AS (DELETE FROM workflow_run_held_commands WHERE command_id = $1)
			UPDATE commands SET status = 'succeeded', result = $2, finished_at = $3 WHERE id = $1`, m.id, result, e.Now()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.CommandTopic(m.id)); err != nil {
			return err
		}
	}
	return nil
}
