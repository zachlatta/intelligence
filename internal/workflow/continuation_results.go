package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// What the host says of a continue_email command (or does not: it expires) can come long after the
// agent got the prompt, went on with the run and asked Zach something. The run's own events decide
// then, not the command's result: once the orchestrator has moved the run it has the prompt
// (settleContinuation), and a late result ends no run, drops no question and starts no second agent.
// Only an agent that can no longer work is replaced (replaceable, loseOrchestrator).

// orchestratorLost is the event of a continued orchestrator found gone after it had the prompt. It
// stands until the next orchestrator starts (a `workspace` event).
const orchestratorLost = "orchestrator_lost"

// movedByOrchestrator says whether r's orchestrator has made a move on it, which it can only know
// of from the prompt that names the run.
func movedByOrchestrator(ctx context.Context, tx pgx.Tx, runID string) (moved bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_run_events WHERE run_id = $1
		AND kind IN ('ask', 'next', 'skip', 'back', 'status', 'summarize', 'claim'))`, runID).Scan(&moved)
	return moved, err
}

// settleContinuation records that r's pending email continuation arrived, as its orchestrator is
// moving the run (moving) or has: the run no longer waits on the host's word, and the host is not
// sent the prompt again. The messages queued behind it are the run's to send (holdBehind). A first
// prompt still queued never reached anyone, and a failed one has a result to follow first; one that
// is queued to go again (sendToOrchestrator) is not needed: the first arrived.
func (e *Engine) settleContinuation(ctx context.Context, tx pgx.Tx, r run, moving bool) (settled bool, err error) {
	if r.ContinuedRun == "" || r.Status == Succeeded || r.Status == Failed || r.Status == Canceled {
		return false, nil
	}
	var id string
	err = tx.QueryRow(ctx, `SELECT c.id::text FROM workflow_runs r JOIN commands c ON c.id = r.pending_command
		WHERE r.id = $1 AND c.kind = $2 AND c.status <> 'failed'
		  AND (c.status <> 'queued' OR EXISTS (SELECT 1 FROM workflow_run_input_deliveries d WHERE d.command_id = c.id))`,
		r.ID, hostclient.ContinueEmailKind).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !moving {
		if moving, err = movedByOrchestrator(ctx, tx, r.ID); err != nil || !moving {
			return false, err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET pending_command = NULL WHERE id = $1", r.ID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, "UPDATE commands SET status = 'failed', error = $2, finished_at = $3 WHERE id = $1 AND status = 'queued'",
		id, notSent, e.Now()); err != nil {
		return false, err
	}
	if err := e.holdBehind(ctx, tx, id); err != nil {
		return false, err
	}
	if _, err := e.followUpReceived(ctx, tx, r.ID); err != nil {
		return false, err
	}
	return true, e.recordContinued(ctx, tx, r)
}

// recordContinued records once that r's earlier orchestrator has the follow-up.
func (e *Engine) recordContinued(ctx context.Context, tx pgx.Tx, r run) error {
	var recorded bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM workflow_run_events WHERE run_id = $1 AND kind = 'email_continued')", r.ID).Scan(&recorded); err != nil || recorded {
		return err
	}
	return e.continuityEvent(ctx, tx, r.Account, r.ID, "email_continued", fmt.Sprintf("Resumed orchestrator %s of run %s", r.Orchestrator, r.ContinuedRun), r.ContinuedRun)
}

// notSent is the error of a message taken back before any host had it.
const notSent = "Not sent: goes with a later message"

// holdBehind takes back the messages queued to go after continuation command id. Their inputs are
// undelivered then (undeliveredInputs), so the next message to the orchestrator has them, in order.
func (e *Engine) holdBehind(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `UPDATE commands SET status = 'failed', error = $4, finished_at = $2
		WHERE args->>'afterCommand' = $1 AND status = 'queued' AND kind = $3`, id, e.Now(), hostclient.SendMessageKind, notSent)
	return err
}

// sendHeld sends r's orchestrator the inputs it has not had, while r is running: one that waits
// gets them with its answer, and one that leaves its burst devbox at home.
func (e *Engine) sendHeld(ctx context.Context, tx pgx.Tx, runID string) error {
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", runID))
	if err != nil || r.Status != Running || r.Orchestrator == "" {
		return err
	}
	if leaving, err := goingHome(ctx, tx, r); err != nil || leaving {
		return err // they go home with it (carryMessages)
	}
	lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
	if err != nil || len(lost) == 0 {
		return err
	}
	args, _ := json.Marshal(hostclient.AgentArgs{AgentID: r.Orchestrator, Text: redelivery(lost) + "Take this into account as you continue the run."})
	c, err := e.enqueueAgentCmd(ctx, tx, r, hostclient.SendMessageKind, args, replyTTL)
	if err != nil {
		return err
	}
	return e.carried(ctx, tx, r, lost, "redelivery", &c.ID)
}

// stallUncertain leaves r waiting on show when nobody can say whether continuation c arrived: its
// orchestrator's next move, a message or Resume takes it on, and no other agent starts. Whoever
// resumes it sends the prompt again, with the warning every redelivery has.
func (e *Engine) stallUncertain(ctx context.Context, tx pgx.Tx, r run, c fleet.Command, resent bool) error {
	if !resent {
		var started int64
		if err := tx.QueryRow(ctx, "SELECT min(id) FROM workflow_run_events WHERE run_id = $1 AND kind = 'started'", r.ID).Scan(&started); err != nil {
			return err
		}
		if err := e.carried(ctx, tx, r, []input{{Event: started}}, "original", &c.ID); err != nil {
			return err
		}
	}
	return e.stallContinued(ctx, tx, r, fmt.Sprintf("it is not known whether the earlier orchestrator got this follow-up (%s). No other agent was started. "+
		"Check what it did, then resume the run or send it a message.", c.Error))
}

// stalledPrefix starts the reason of a run stalled by what came of a message to its continued
// orchestrator, and marks its alert as a stall's, not a failure's (failure_alerts.go).
const stalledPrefix = "Stalled, still open: "

// stallContinued leaves continued run r waiting on show, saying why, and alerts Zach.
func (e *Engine) stallContinued(ctx context.Context, tx pgx.Tx, r run, why string) error {
	reason := stalledPrefix + why
	if err := e.event(ctx, tx, r, "stalled", ptr(r.Step), nil, reason); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET status = $2, error = $3, pending_command = NULL, updated_at = $4 WHERE id = $1",
		r.ID, Stalled, reason, e.Now()); err != nil {
		return err
	}
	if err := e.recordFailureAlert(ctx, tx, r, reason); err != nil {
		return err
	}
	r.Status = Stalled
	return e.refreshActivity(ctx, tx, r)
}

// followUpReceived records that the orchestrator of a run stalled by stallUncertain had the prompt
// after all: it moved the run. The prompt does not go again. first says it was not recorded before.
func (e *Engine) followUpReceived(ctx context.Context, tx pgx.Tx, runID string) (first bool, err error) {
	tag, err := tx.Exec(ctx, `INSERT INTO workflow_run_input_deliveries (run_id, account_id, event_id, via, created_at)
		SELECT s.run_id, s.account_id, s.id, 'redelivery', $2 FROM workflow_run_events s WHERE s.run_id = $1 AND s.kind = 'started'
		  AND EXISTS (SELECT 1 FROM workflow_run_input_deliveries d WHERE d.event_id = s.id)
		  AND NOT EXISTS (SELECT 1 FROM workflow_run_input_deliveries d WHERE d.event_id = s.id AND d.command_id IS NULL)`, runID, e.Now())
	return tag.RowsAffected() > 0, err
}

// promptResent says whether r's first prompt already went once with no word of what came of it.
func promptResent(ctx context.Context, tx pgx.Tx, runID string) (resent bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_run_input_deliveries d JOIN workflow_run_events s ON s.id = d.event_id
		WHERE d.run_id = $1 AND s.kind = 'started')`, runID).Scan(&resent)
	return resent, err
}

// orchestratorReported says whether r's host reports its orchestrator among its live agents. It
// does not report an archived one, and no message restores that one's archived workspace.
func orchestratorReported(ctx context.Context, tx pgx.Tx, r run) (reported bool, err error) {
	err = tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM agents WHERE host = $1 AND id = $2 AND status <> 'closed')", r.Host, r.Orchestrator).Scan(&reported)
	return reported, err
}

// needsRestore says whether what stalled run r is sent next, with lost, must first restore its
// continued orchestrator, or carries the prompt that it may not have. A stalled run that waits for room
// to go on (wakeRun, resumeWaiting) is queued, with no agents parked by an ask.
func needsRestore(ctx context.Context, tx pgx.Tx, r run, lost []input) (bool, error) {
	wakes := r.Status == Queued && r.ResumeQueuedAt != nil && r.ParkCommand == nil
	if r.ContinuedRun == "" || r.Status != Stalled && !wakes {
		return false, nil
	}
	if len(ofKind(lost, "started")) > 0 {
		return true, nil
	}
	reported, err := orchestratorReported(ctx, tx, r)
	if err != nil || reported {
		return false, err
	}
	// Another message wakes a parked one (parkedWake) unless the last failed for want of its workspace.
	var stuck bool
	err = tx.QueryRow(ctx, `SELECT coalesce((SELECT status IN ('failed', 'expired') AND (kind = $4 OR error LIKE 'refresh parked agent %')
		FROM commands WHERE host = $1 AND args->>'agentId' = $2 AND kind IN ($4, $5) AND error <> $6
		  AND created_at >= (SELECT created_at FROM workflow_runs WHERE id = $3)
		ORDER BY created_at DESC, id DESC LIMIT 1), false)`, r.Host, r.Orchestrator, r.ID,
		hostclient.ContinueEmailKind, hostclient.SendMessageKind, notSent).Scan(&stuck)
	return stuck, err
}

// sendToOrchestrator queues msg, after what r's orchestrator has not had (lost), and records lost
// as carried by it. msg has the text and its delivery options (AfterCommand, UnparkAgents and
// Behavior), which it keeps either way. A stalled run that needsRestore gets it by continue_email,
// which restores an archived agent and its workspace first; the run waits on that command, so a
// failure or an expiry is followed (emailContinued) and never leaves it running with no agent at
// work. Fleet releases continue_email even if AfterCommand failed or expired. Only send_message
// picks up additional sub-agents when a pending park finishes.
func (e *Engine) sendToOrchestrator(ctx context.Context, tx pgx.Tx, r run, lost []input, msg hostclient.AgentArgs) (fleet.Command, error) {
	restore, err := needsRestore(ctx, tx, r, lost)
	if err != nil {
		return fleet.Command{}, err
	}
	msg.AgentID, msg.Text = r.Orchestrator, withRedelivery(lost, msg.Text)
	kind, args := hostclient.SendMessageKind, any(msg)
	if restore {
		kind, args = hostclient.ContinueEmailKind, hostclient.ContinueEmailArgs{RunID: r.ID, AgentID: r.Orchestrator, Text: msg.Text,
			AfterCommand: msg.AfterCommand, UnparkAgents: msg.UnparkAgents, Behavior: msg.Behavior}
	}
	raw, _ := json.Marshal(args)
	c, err := e.enqueueAgentCmd(ctx, tx, r, kind, raw, replyTTL)
	if err != nil {
		return c, err
	}
	if restore {
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET pending_command = $2 WHERE id = $1", r.ID, c.ID); err != nil {
			return c, err
		}
	}
	return c, e.carried(ctx, tx, r, lost, "redelivery", &c.ID)
}

// holdNotice records prompt as input that r's orchestrator has not had, without sending it: the
// next message that someone sends the run carries it.
func (e *Engine) holdNotice(ctx context.Context, tx pgx.Tx, r run, kind, eventText, prompt string) error {
	args, _ := json.Marshal(hostclient.AgentArgs{AgentID: r.Orchestrator, Text: prompt})
	c, err := e.enqueueAgentCmd(ctx, tx, r, hostclient.SendMessageKind, args, replyTTL)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE commands SET status = 'failed', error = $2, finished_at = $3 WHERE id = $1", c.ID, notSent, e.Now()); err != nil {
		return err
	}
	return e.recordInput(ctx, tx, r, kind, ptr(r.Step), eventText, c.ID)
}

// resumeRestored is Resume for a stalled run that needsRestore. Its orchestrator need not be
// reported, but one that is must be idle. unpark are the sub-agents parked with it.
func (e *Engine) resumeRestored(ctx context.Context, tx pgx.Tx, r run, lost []input, unpark []string) error {
	d, err := e.fillModels(ctx, tx, r, r.Step)
	if err != nil {
		return err
	}
	v, err := e.runVars(ctx, tx, r)
	if err != nil {
		return err
	}
	step, err := StepMessage(d, r.Step, v)
	if err != nil {
		return credentialRefusal(err)
	}
	prompt := continueWorkflow + step + sameTurnReminder
	msg := hostclient.AgentArgs{AgentID: r.Orchestrator, UnparkAgents: unpark, Text: prompt}
	if queued, err := e.wakeRun(ctx, tx, r, "", "", msg); err != nil || queued {
		return err // a stalled run gave its place back: the queue sends it (sendResumePrompt)
	}
	if err := goesOn(ctx, tx, r.ID); err != nil {
		return err
	}
	if _, err := e.sendToOrchestrator(ctx, tx, r, lost, msg); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE workflow_runs SET status = $2, error = '', updated_at = $3, idle_since = NULL, idle_observation = '' WHERE id = $1", r.ID, Running, e.Now())
	return err
}

// finishes says whether move m would end r.
func finishes(r run, m Move) bool {
	switch m.Move {
	case "done", "fail", "cancel", "steer":
		return true
	case "next", "skip":
		return r.Step >= len(r.Def.Steps)-1
	}
	return false
}

// notFinished hands continued run r's orchestrator, whose move would end the run, what it has not
// been sent, instead of making the move: nothing reaches it once the run is over. It is "" when there
// is nothing to hand over.
func (e *Engine) notFinished(ctx context.Context, tx pgx.Tx, r run, move string) (string, error) {
	lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
	if err != nil || len(lost) == 0 {
		return "", err
	}
	return fmt.Sprintf("Not done: %s would end this run, and it has input that did not reach you. The run is still running. Do not end your turn: act on the input in this turn, "+
		"then make the move again if it is still right.\n\n", move) + redelivery(lost), e.carried(ctx, tx, r, lost, "ask", nil)
}

func ofKind(ins []input, kind string) []input {
	var out []input
	for _, in := range ins {
		if in.Kind == kind {
			out = append(out, in)
		}
	}
	return out
}

// cannotRestore says whether the host found no way to give a continued agent its workspace back:
// what it reports before it sends anything (hostclient, continue_email).
func cannotRestore(c fleet.Command) bool {
	return c.Kind == hostclient.ContinueEmailKind && c.Status == hostclient.CommandFailed && strings.HasPrefix(c.Error, "workspace cannot be recovered (")
}

// replaceable says whether what came of c, a command to r's continued orchestrator, lets another
// agent take its place: the agent is gone, or its workspace is and its host does not report it. One
// that is still reported may have had an earlier prompt and be at work, so nobody competes with it.
func replaceable(ctx context.Context, tx pgx.Tx, r run, c fleet.Command, res hostclient.CommandResult) (bool, error) {
	if c.Status != hostclient.CommandFailed {
		return false, nil
	}
	if res.AgentGone || strings.Contains(c.Error, "Agent not found:") {
		return true, nil
	}
	if !cannotRestore(c) {
		return false, nil
	}
	reported, err := orchestratorReported(ctx, tx, r)
	return err == nil && !reported, err
}

// lateAgentResult follows a command that no run waits on: a continuation the run settled or gave up
// on (stallUncertain), or a message to a continued orchestrator. It is safe to repeat. A continuation
// that failed and left a running run with input that no agent will get stalls it, on show; a message
// that failed is the stall watchdog's to send again (parkedWake).
func (e *Engine) lateAgentResult(ctx context.Context, tx pgx.Tx, c fleet.Command, res hostclient.CommandResult) error {
	var a hostclient.ContinueEmailArgs // a send_message has the same agentId
	if err := json.Unmarshal(c.Args, &a); err != nil {
		return nil // not one of ours
	}
	succeeded := c.Status == hostclient.CommandSucceeded
	if succeeded && c.Kind != hostclient.ContinueEmailKind {
		return nil
	}
	r, err := scanRun(tx.QueryRow(ctx, runSelect+`WHERE r.host = $1 AND r.orchestrator_id = $2 AND r.continued_run_id IS NOT NULL AND r.runtime = 'paseo'
		AND r.finished_at IS NULL AND (r.id::text = $3 OR r.id = (SELECT d.run_id FROM workflow_run_input_deliveries d WHERE d.command_id = $4 LIMIT 1))
		FOR UPDATE OF r`, c.Host, a.AgentID, a.RunID, c.ID))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// A late result must not start a second replacement or wake the old
	// orchestrator while the quota watchdog owns the handoff.
	if r.quotaHeld() {
		return nil
	}
	if replace, err := replaceable(ctx, tx, r, c, res); err != nil {
		return err
	} else if replace {
		return e.loseOrchestrator(ctx, tx, r, c.Error)
	}
	if !succeeded {
		if c.Kind != hostclient.ContinueEmailKind || r.Status != Running {
			return nil // the answer or the stall watchdog carries what it has not had
		}
		if reported, err := orchestratorReported(ctx, tx, r); err != nil || reported {
			return err // as above
		}
		lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
		if err != nil || len(lost) == 0 {
			return err
		}
		return e.stallContinued(ctx, tx, r, fmt.Sprintf("a message did not reach its orchestrator (%s), and its host does not report that agent. "+
			"What it was sent is kept. Resume the run or send it a message to try again.", c.Error))
	}
	settled, err := e.settleContinuation(ctx, tx, r, true) // the prompt that was to go again, if any
	if err != nil {
		return err
	}
	if err := e.recordContinued(ctx, tx, r); err != nil {
		return err
	}
	if r.Status != Stalled {
		if settled {
			return e.sendHeld(ctx, tx, r.ID)
		}
		return nil
	}
	if err := e.unstall(ctx, tx, r, "Resumed: the host says the earlier orchestrator got this follow-up."); err != nil {
		return err
	}
	return e.sendHeld(ctx, tx, r.ID)
}

// loseOrchestrator takes r off its continued orchestrator, which its host says no longer exists, so
// no agent competes with the one that replaces it. A question still open stays on show, and the
// replacement starts with its answer (answerForHome); otherwise it starts once there is room. It goes
// on from the run's step with what was asked, answered and not delivered (lostContext), on this host
// (host_named: the queue never moves it), which has the work done so far.
func (e *Engine) loseOrchestrator(ctx context.Context, tx pgx.Tx, r run, why string) error {
	ahead, err := openAheadAsk(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	status, note, next := Queued, "", fmt.Sprintf("a new one goes on from step %d", r.Step+1)
	if r.Status == Waiting || ahead.Open {
		status, next = Waiting, "a new one starts with the answer to the open question"
		if r.Status != Waiting {
			note = ahead.Note
		}
	}
	// What was on its way to it cannot arrive.
	if _, err := tx.Exec(ctx, `UPDATE commands SET status = 'failed', error = 'Agent not found: ' || $3::text, finished_at = $4
		WHERE host = $2 AND status IN ('queued', 'sent', 'running') AND args->>'agentId' = $3
		  AND id IN (SELECT command_id FROM workflow_run_input_deliveries WHERE run_id = $1)`, r.ID, r.Host, r.Orchestrator, e.Now()); err != nil {
		return err
	}
	if _, err := e.resolveModelWait(ctx, tx, r.ID, "orchestrator lost"); err != nil {
		return err
	}
	if err := e.continuityEvent(ctx, tx, r.Account, r.ID, orchestratorLost,
		fmt.Sprintf("Orchestrator %s is gone (%s): %s.", r.Orchestrator, why, next), r.ContinuedRun); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, note = CASE WHEN $3 <> '' THEN $3 ELSE note END, error = '',
		orchestrator_id = '', workspace_id = '', pending_command = NULL, launch_command = NULL, launched_at = NULL, park_command = NULL,
		host_named = true, host_auto = false, resume_queued_at = NULL, idle_since = NULL, idle_observation = '', queue_reason = '', updated_at = $4 WHERE id = $1`,
		r.ID, status, note, e.Now()); err != nil {
		return err
	}
	r.Status, r.Orchestrator, r.WorkspaceID = status, "", ""
	return e.refreshActivity(ctx, tx, r)
}

// replacesLost says whether r's next orchestrator replaces one that was lost. One that starts at home
// after a move off a burst devbox goes on from the move instead (loadRescheduledResumeContext).
func replacesLost(ctx context.Context, tx pgx.Tx, r run) (lost bool, err error) {
	if r.ContinuedRun == "" || r.Orchestrator != "" {
		return false, nil
	}
	err = tx.QueryRow(ctx, `SELECT coalesce(max(id) FILTER (WHERE kind = $2), 0) > coalesce(max(id) FILTER (WHERE kind = 'workspace'), 0)
		AND coalesce(max(at) FILTER (WHERE kind = $2) > (SELECT max(at) FROM workflow_run_host_moves WHERE run_id = $1 AND kind = 'reschedule'), true)
		FROM workflow_run_events WHERE run_id = $1`, r.ID, orchestratorLost).Scan(&lost)
	return lost, err
}

// lostContext is what the orchestrator that replaces a lost one reads after the run's input.
func (e *Engine) lostContext(ctx context.Context, tx pgx.Tx, r run, d Definition) (string, error) {
	var b strings.Builder
	b.WriteString("Resumed after losing an agent: the earlier orchestrator of this run no longer exists, and you replace it.\n")
	if r.Step >= 0 && r.Step < len(d.Steps) {
		fmt.Fprintf(&b, "- Resuming at step %d of %d: %s (id %s). Do not redo completed earlier steps.\n", r.Step+1, len(d.Steps), d.Steps[r.Step].Title, d.Steps[r.Step].ID)
	}
	b.WriteString("- Part of this step may already be done, including actions outside this repository: a message or email sent, an order or payment placed, a form submitted, a push. " +
		"Check what was done (sent mail, the service itself, this run's page and branch) before you act, and never repeat one.\n")
	lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
	if err != nil {
		return "", err
	}
	var ask, reply string
	var human bool
	err = tx.QueryRow(ctx, `SELECT a.text, coalesce(p.text, ''), coalesce(p.api_key_id IS NULL AND p.mcp_token_id IS NULL AND p.actor_host IS NULL AND p.agent_token_id IS NULL, false)
		FROM workflow_run_events a
		LEFT JOIN LATERAL (SELECT * FROM workflow_run_events p WHERE p.run_id = a.run_id AND p.kind = 'reply' AND p.id > a.id ORDER BY p.id DESC LIMIT 1) p ON true
		WHERE a.run_id = $1 AND a.kind = 'ask' ORDER BY a.id DESC LIMIT 1`, r.ID).Scan(&ask, &reply, &human)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if ask != "" && !strings.Contains(r.ResumePrompt, strings.TrimSpace(ask)) { // answerForHome says it with the answer
		fmt.Fprintf(&b, "\nThe last question this run asked Zach. Do not ask it again if it is answered below:\n\n%s\n", strings.TrimSpace(ask))
	}
	var missing []input
	for _, in := range lost {
		if r.ResumeEventID != nil && in.Event == *r.ResumeEventID {
			continue // in the resume prompt, below
		}
		// The run's input, above, has its first email and those that came while it was being sent.
		if inFirstPrompt(r, in) {
			continue
		}
		missing = append(missing, in)
	}
	if len(missing) > 0 {
		b.WriteString("\n" + redelivery(missing))
	}
	switch {
	case strings.TrimSpace(r.ResumePrompt) != "":
		fmt.Fprintf(&b, "\nThe answer, which no agent has acted on:\n\n%s\n", strings.TrimSpace(r.ResumePrompt))
	case reply != "" && !answeredAsk(missing):
		who := "Zach's answer"
		if !human {
			who = "The answer, which an agent or an API key gave, not Zach himself"
		}
		fmt.Fprintf(&b, "\n%s, which the earlier orchestrator may have acted on:\n\n%s\n", who, strings.TrimSpace(reply))
	}
	return b.String(), nil
}

// inFirstPrompt says whether r's own input, which every new orchestrator starts with, has in: the
// follow-up itself, or an email that came while it was being sent.
func inFirstPrompt(r run, in input) bool {
	return in.Kind == "started" || r.ContinuedRun != "" && in.Kind == "message" && strings.Contains(r.Input, strings.TrimSuffix(in.Text, carryOn))
}

// carriedByStart records that command c, which starts the orchestrator replacing a lost one, has the
// run's undelivered inputs in its prompt (lostContext).
func (e *Engine) carriedByStart(ctx context.Context, tx pgx.Tx, r run, command string) error {
	lost, err := replacesLost(ctx, tx, r)
	if err != nil || !lost {
		return err
	}
	ins, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
	if err != nil {
		return err
	}
	if id := r.ResumeEventID; id != nil && !slices.ContainsFunc(ins, func(in input) bool { return in.Event == *id }) {
		ins = append(ins, input{Event: *id, New: true})
	}
	return e.carried(ctx, tx, r, ins, "redelivery", &command)
}
