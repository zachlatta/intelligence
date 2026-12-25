package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// An ask ahead (`intelligence workflow ask --for-step <later step id>`) asks Zach now for what a
// later step needs and only he can give (a token, a login, access, a paid account), while the run
// keeps running. A run on 2026-12-06 found two minutes in that publishing needed a registry
// login, kept it for its landing plan, and asked at landing, two hours on; Zach had been in the
// run's chat when it found it. It is recorded as an `ask` event at the current step with `to_step`
// set to the step that needs it. It is open until a `reply` event follows it: a later plain ask
// carries it, and Intelligence resolving that plain ask by itself (model quota) does not answer it.
// Whether it is open is read from the events, never from workflow_runs.note, which other paths
// clear; the note shows its question again after every move and resume (keepAheadAsk). The run
// waits on it like any ask only if it reaches that step with it open, whoever moved it there.
// Zach can answer it in every live status but finished ones. Answering stays Zach's.

// aheadAnswerable are the statuses in which an open ask ahead takes Zach's reply and secrets, and
// shows on the run page, beside waiting (an ask) and parked_signoff, which take them anyway.
var aheadAnswerable = []string{Running, Stalled, WaitingQuota, WaitingGateway}

// AheadAnswerable says whether a run in status shows and takes an answer to its open ask ahead.
func AheadAnswerable(status string) bool {
	for _, s := range aheadAnswerable {
		if s == status {
			return true
		}
	}
	return false
}

// EarlyAskRule is appended to every step (StepMessage), so saved workflows and every worker the
// orchestrator passes its rules to get it too.
const EarlyAskRule = "When a worker finds that this or a later step needs something only Zach can give (a token, a login, access, a paid account), " +
	"it does not keep going toward that step without it: it should report it at once, first in a report it ends its turn with, not in a landing plan or a final summary. " +
	"The orchestrator then asks Zach right away with intelligence workflow ask --run {{run}} --for-step <id of the step that needs it> --note <file> " +
	"(add --secret \"<name>: <purpose>\" when it is a password, token or key), sends the worker back to its work (paseo send) and keeps the rest of the work and the gates going; " +
	"it does not wait for the landing step. An ask with --for-step keeps the run running, and the run waits on it only if it reaches that step unanswered. " +
	"When the current step cannot go on without it, ask without --for-step. Use --for-step only for what Zach must provide, not for a decision; only Zach answers either kind, and no agent decides in his place. " +
	"Pass this rule to every worker."

// aheadAsk is the run's open ask ahead, if it has one.
type aheadAsk struct {
	Open  bool
	Event int64
	Step  int // the step that needs it
	Note  string
}

// openAheadAsk is the run's latest ask ahead, when no reply has followed it.
func openAheadAsk(ctx context.Context, tx pgx.Tx, runID string) (aheadAsk, error) {
	a := aheadAsk{Open: true}
	err := tx.QueryRow(ctx, `SELECT a.id, a.to_step, a.text FROM workflow_run_events a
		WHERE a.run_id = $1 AND a.kind = 'ask' AND a.to_step IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM workflow_run_events r WHERE r.run_id = $1 AND r.kind = 'reply' AND r.id > a.id)
		ORDER BY a.id DESC LIMIT 1`, runID).
		Scan(&a.Event, &a.Step, &a.Note)
	if errors.Is(err, pgx.ErrNoRows) {
		return aheadAsk{}, nil
	}
	return a, err
}

// askAhead asks Zach now for what step m.ForStep needs, and leaves the run running.
func (e *Engine) askAhead(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	to := -1
	var later []string
	for i, s := range r.Def.Steps {
		if s.ID == m.ForStep {
			to = i
		}
		if i > r.Step {
			later = append(later, s.ID)
		}
	}
	if to <= r.Step {
		if len(later) == 0 {
			return "", bad("--for-step names a later step this run has not reached, and this is its last step: ask without --for-step.")
		}
		return "", bad("--for-step names a later step this run has not reached (%s); for what this step needs now, ask without --for-step.", strings.Join(later, ", "))
	}
	if r.Step >= 0 && r.Step < len(r.Def.Steps) && r.Def.Steps[r.Step].Kind == KindSignoff {
		return "", bad("on a sign-off step, ask without --for-step: the sign-off is Zach's decision now.")
	}
	open, err := openAheadAsk(ctx, tx, r.ID)
	if err != nil {
		return "", err
	}
	if open.Open {
		return "", conflict("Zach has not answered your ask ahead for step %d (%s) yet: one ask ahead is open at a time. Keep going; when a step cannot go on without both, ask without --for-step, and that ask carries the open one.",
			open.Step+1, r.Def.Steps[open.Step].Title)
	}
	note, err := askBlockedBy(ctx, tx, r, m)
	if err != nil {
		return "", err
	}
	id, err := e.eventID(ctx, tx, r, "ask", ptr(r.Step), ptr(to), note)
	if err != nil {
		return "", err
	}
	askBlocked := strings.ToLower(strings.TrimSpace(m.BlockedBy))
	secrets := m.Secrets
	if len(secrets) == 0 && askBlocked == "credential" {
		secrets = []SecretRequest{defaultCredentialSlot()}
	}
	if err := e.insertSecretRequests(ctx, tx, r, id, secrets); err != nil {
		return "", err
	}
	if len(secrets) == 0 && AskNeedsCredentialSlot(m.BlockedBy, m.Note) {
		if err := e.insertInferredCredentialSlot(ctx, tx, r, id); err != nil {
			return "", err
		}
	}
	if askBlocked == "" && len(secrets) > 0 {
		askBlocked = "credential"
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET note = $2, ask_blocked_by = $3, escalated_to_owner = false, escalated_reason = '', updated_at = $4 WHERE id = $1`, r.ID, note, askBlocked, e.Now()); err != nil {
		return "", err
	}
	asked := fmt.Sprintf("Asked Zach ahead of step %d (%s); the run keeps running. Keep going: carry on with this step and the gates in this same turn, "+
		"and send any worker that reported the need back to its work. His answer comes as a message whenever he gives it. "+
		"If the run reaches step %d before he answers, it waits there for him.", to+1, r.Def.Steps[to].Title, to+1)
	if len(m.Secrets) > 0 && e.SecretBox == nil {
		asked += " Secret storage is not configured on this server (INTELLIGENCE_SECRETS_KEY), so he cannot give the secrets on the page; he can still reply."
	}
	return asked, nil
}

// keepAheadAsk runs after anything that moves or resumes the run without answering it: every move
// (the orchestrator's, and an automatic sign-off's) and a quota resume. While an ask ahead is open
// the run keeps its question and an owner-only reason on show (those paths clear them), and once
// the run is running at or past the step it is for, it waits on it like an ordinary ask, and Zach
// is told if the ask had not alerted him yet: that step does not start without his answer. msg is what the mover is told next; it
// says so when the run waits.
func (e *Engine) keepAheadAsk(ctx context.Context, tx pgx.Tx, runID, msg string) (string, error) {
	ahead, err := openAheadAsk(ctx, tx, runID)
	if err != nil || !ahead.Open {
		return msg, err
	}
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", runID))
	if err != nil {
		return msg, err
	}
	if r.Status != Running || r.Step < ahead.Step {
		if AheadAnswerable(r.Status) || r.Status == Queued {
			_, err := tx.Exec(ctx, `UPDATE workflow_runs SET note = $2, ask_blocked_by = coalesce(nullif($3, ''), ask_blocked_by)
				WHERE id = $1 AND (note <> $2 OR ($3 <> '' AND ask_blocked_by <> $3))`, r.ID, ahead.Note, ownerOnlyReasonIn(ahead.Note))
			return msg, err
		}
		return msg, nil // waiting on another ask (which carries it), parked for sign-off, or over
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, note = $3, ask_blocked_by = coalesce(nullif($5, ''), ask_blocked_by), updated_at = $4 WHERE id = $1`,
		r.ID, Waiting, ahead.Note, e.Now(), ownerOnlyReasonIn(ahead.Note)); err != nil {
		return msg, err
	}
	r.Status = Waiting
	if err := e.refreshActivity(ctx, tx, r); err != nil {
		return msg, err
	}
	if err := e.parkRun(ctx, tx, r); err != nil {
		return msg, err
	}
	target, err := EvaluateRunWaitTarget(ctx, tx, r.ID, e.Now())
	if err != nil {
		return msg, err
	}
	if target.NeedsOwner {
		if err := e.alertAskTx(ctx, tx, r, ahead.Note, false); err != nil {
			return msg, err
		}
	}
	title := ""
	if r.Step >= 0 && r.Step < len(r.Def.Steps) {
		title = r.Def.Steps[r.Step].Title
	}
	leaving, err := goingHome(ctx, tx, r)
	if err != nil {
		return msg, err
	}
	if leaving {
		return msg + " The step waits for Zach's answer to your ask ahead, which goes to the agent there, not to you.", nil
	}
	wait := fmt.Sprintf("Step %d (%s) needs Zach's answer to your ask ahead, and he has not given it yet, so the run now waits on it here. End your turn now: his reply comes as your next message.", r.Step+1, title)
	if strings.TrimSpace(msg) == "" {
		return wait, nil
	}
	return wait + "\n\nWhat comes next, for when he answers:\n\n" + strings.ReplaceAll(msg, sameTurnReminder, "") + "\n\n" + wait, nil
}

// aheadReplyHeading is how an answer to an open ask ahead reaches the orchestrator, which is still
// at work on an earlier step.
func aheadReplyHeading(r run, ahead aheadAsk, who string) (heading, closing string) {
	title := ""
	if ahead.Step >= 0 && ahead.Step < len(r.Def.Steps) {
		title = r.Def.Steps[ahead.Step].Title
	}
	return fmt.Sprintf("%s answered your ask ahead for step %d (%s):", who, ahead.Step+1, title),
		fmt.Sprintf("Pass it to whoever needs it and keep it for step %d. Carry on with the current step where you are; this answer does not move the run.", ahead.Step+1)
}
