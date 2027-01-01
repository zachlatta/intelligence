package workflow

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
)

// The safety net under devbox_logins.go: work thought to need no login can still find one missing on
// a burst devbox. Its agent says so (an ask for a credential, or fail --blocked-by credential), and
// instead of asking a person or failing, the run goes back to its own host, once: its branch is
// saved on the server (handover.go), then EvacuateFromDevbox requeues it there at the same step.
// workflow_runs.burst_barred is 'returned' from the moment the agent says so, which keeps the run off
// boxes from then on, and while its host is still the box, marks a return ReconcileDevboxReturns has
// yet to finish.
//
// Landing and deploying never run on a box: a run goes home the same way as it enters that step,
// marked 'landing', whatever its agent says.

// devboxSaveTime is how long a returning run's box has to save its branch, from when it is first
// asked to, before the run stops, saying where its work is: it never goes home without it. A box whose
// client cannot save yet is not asked, and the run waits for the client to update (SaveDevboxWork).
const devboxSaveTime = 10 * time.Minute

// What an agent on a burst devbox is told the box lacks, without and with read-only PDW.
const (
	devboxLacks = "This run is on a burst devbox, a temporary computer with no PDW login, no vault and none of the account's other logins. " +
		"If a step needs one of them, never ask"
	devboxLacksButReadsPDW = "This run is on a burst devbox, a temporary computer with no vault, no SSH to the account's other computers and none of its other logins. " +
		"It has read-only PDW: the pdw command reads (sql, search, context, run, skills), and refuses anything that writes, sends or proposes. " +
		"If a step needs anything the box lacks (a PDW write, the vault, another computer), never ask"
)

// devboxRule tells an agent of run on a burst devbox what it lacks and how to say that it matters.
// pdw says the box holds read-only PDW access.
func devboxRule(run string, pdw bool) string {
	lacks := devboxLacks
	if pdw {
		lacks = devboxLacksButReadsPDW
	}
	return lacks + " anyone for a login, and never paste, copy or set one up here. Commit your work, then run:\n\n" +
		"  intelligence workflow fail --run " + run + " --blocked-by credential --why '<which login is missing, and what outside this repository you already did>'\n\n" +
		"This does not fail the run: Intelligence saves its branch, uncommitted work too, and starts it again at this step on its own computer, where the logins are. It works once. " +
		"Landing and deploying always run on the run's own computer: never do either here. As you move into that step, Intelligence takes the run there and another agent does it. " +
		"An ask about anything else says what it is about, with --blocked-by (other needs --why '<one line>'); an ordinary sign-off needs none. " +
		"Pass this rule to every worker."
}

// hostReadsPDW says whether host holds live read-only PDW access (internal/pdwtokens).
func hostReadsPDW(ctx context.Context, tx pgx.Tx, host string, now time.Time) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM credentials
		WHERE kind = 'host_pdw' AND host = $1 AND token_hash IS NOT NULL AND revoked_at IS NULL AND expires_at > $2)`, host, now).Scan(&ok)
	return ok, err
}

// returnsTo is the host that r goes home to when move m says that a login is missing on the burst devbox
// it is on, "" when it goes nowhere: for any other move or run, and with no host to take it.
func returnsTo(ctx context.Context, tx pgx.Tx, r run, m Move) (home string, _ error) {
	if !credentialMove(m) || r.Runtime == RuntimeContainer {
		return "", nil
	}
	if box, err := IsDevbox(ctx, tx, r.Host); err != nil || !box {
		return "", err
	}
	home, _, err := resolveHomeHost(ctx, tx, r, r.repoRefs())
	return home, err
}

// returnFromDevbox handles move m when it says that r, on a burst devbox, misses a login: r will go
// home, nobody is asked, and it does not fail. handled is false for any other move or run.
func (e *Engine) returnFromDevbox(ctx context.Context, tx pgx.Tx, r run, m Move) (msg string, handled bool, _ error) {
	if r.Runtime == RuntimeContainer {
		return "", false, nil
	}
	if box, err := IsDevbox(ctx, tx, r.Host); err != nil || !box {
		return "", false, err
	}
	var barred string
	if err := tx.QueryRow(ctx, "SELECT burst_barred FROM workflow_runs WHERE id = $1", r.ID).Scan(&barred); err != nil {
		return "", false, err
	}
	if leavingDevbox(barred) {
		return "", true, conflict("This run is going back to its own computer, where another agent takes it from here. Do nothing more for it: end your turn.")
	}
	if (m.Move == "land" || m.Move == "base-check") && landsAt(r.Def, r.Step) {
		return e.goHomeToLand(ctx, tx, r) // it was at the step already
	}
	home, err := returnsTo(ctx, tx, r, m)
	if err != nil || home == "" {
		return "", false, err // another move, or nowhere to go: the usual ask or failure
	}
	said := strings.TrimSpace(m.Why)
	if m.Move == "ask" {
		said = strings.TrimSpace(m.Note)
	}
	if said == "" {
		said = noReturnReason
	}
	if err := e.leaveDevbox(ctx, tx, r, "returned", said); err != nil {
		return "", false, err
	}
	return fmt.Sprintf("Not asked, and not failed: %s has no logins, so this run goes back to %s, which may have what is missing. "+
		"Intelligence saves its work and starts it there again at this step. Do nothing more for it: end your turn.", r.Host, home), true, nil
}

// leaveDevbox marks r as going home from its box, barred as why, and has the box save its branch
// here (SaveDevboxWork). ReconcileDevboxReturns moves it once that is done.
func (e *Engine) leaveDevbox(ctx context.Context, tx pgx.Tx, r run, barred, why string) error {
	if err := e.event(ctx, tx, r, "devbox_return", ptr(r.Step), nil, why); err != nil {
		return err
	}
	now := e.Now()
	// A schedule's run that lands stays marked as one, for its retries once the schedule is deleted.
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET burst_barred = CASE WHEN burst_barred = 'scheduled' AND $2 = 'landing'
		THEN 'scheduled_landing' ELSE $2 END, updated_at = $3 WHERE id = $1`, r.ID, barred, now); err != nil {
		return err
	}
	if _, err := e.resolveModelWait(ctx, tx, r.ID, "evacuated"); err != nil { // a model's return resumes no agent here
		return err
	}
	_, err := SaveDevboxWork(ctx, tx, saveRequest(r.Account, r.ID, r.Host, r.WorkspaceID, r.Branch, now), now)
	return err
}

// leavingDevbox says whether barred (workflow_runs.burst_barred) is that of a run which left its box
// or, while its host is still the box, is about to.
func leavingDevbox(barred string) bool {
	return barred == "returned" || landingBar(barred)
}

func landingBar(barred string) bool { return barred == "landing" || barred == "scheduled_landing" }

// noReturnReason is a devbox_return event's text when the agent that asked to go home did not say why.
const noReturnReason = "The agent gave no reason."

// maxReturnReason is how many characters of an agent's words the moved event repeats: the devbox_return
// event has them all.
const maxReturnReason = 300

// whyItLeaves is why a run marked barred (leavingDevbox) is on its way off its box: said is the text of
// its devbox_return event, its agent's own words when it asked to go. logged is the same without them, for
// the server's log.
func whyItLeaves(barred, said string) (why, logged string) {
	if landingBar(barred) {
		why = "landing and deploying run on its own computer, not on a burst devbox"
		return why, why
	}
	logged = "its agent asked to"
	said = oneLine(said)
	if said == "" || said == noReturnReason {
		return logged + ", and gave no reason", logged
	}
	if words := []rune(said); len(words) > maxReturnReason {
		said = string(words[:maxReturnReason]) + "…"
	}
	return logged + ": " + said, logged
}

// onItsWayHome is a live run r (workflow_runs) still on a burst devbox that it is leaving
// (leavingDevbox). Its agent there does nothing more, and nothing wakes it: whatever it would be told
// waits for the one at home.
const onItsWayHome = `(r.burst_barred IN ('returned', 'landing', 'scheduled_landing') AND r.status NOT IN ` + overStatuses + `
	AND EXISTS (SELECT 1 FROM hosts b WHERE b.name = r.host AND b.ephemeral))`

// goingHome says whether r is onItsWayHome.
func goingHome(ctx context.Context, tx pgx.Tx, r run) (leaving bool, _ error) {
	err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM workflow_runs r WHERE r.id = $1 AND "+onItsWayHome+")", r.ID).Scan(&leaving)
	return leaving, err
}

// answerForHome keeps prompt, the answer to r's ask, for the agent that starts r at home, when no
// agent may be sent it: r is still going home from its box, or got there with the ask open and waits
// without one. That agent did not ask, so it is told the question too. kept is false for any other run.
func (e *Engine) answerForHome(ctx context.Context, tx pgx.Tx, r run, prompt, kind, recorded string, approve bool) (kept bool, _ error) {
	status := Queued // it starts with the answer (loadRescheduledResumeContext)
	if r.Orchestrator != "" {
		leaving, err := goingHome(ctx, tx, r)
		if err != nil || !leaving {
			return false, err
		}
		status = Running // until ReconcileDevboxReturns takes it home
	}
	var note string
	if err := tx.QueryRow(ctx, `SELECT note FROM workflow_runs WHERE id = $1`, r.ID).Scan(&note); err != nil {
		return false, err
	}
	if note != "" {
		prompt = "This run had asked:\n\n" + note + "\n\n---\n\n" + prompt
	}
	event, err := e.eventID(ctx, tx, r, kind, ptr(r.Step), nil, recorded)
	if err != nil {
		return false, err
	}
	if err := e.recordDecision(ctx, tx, r, approve, recorded); err != nil {
		return false, err
	}
	if err := e.dismissPendingSecrets(ctx, tx, r); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, note = '', ask_blocked_by = '', escalated_to_owner = false,
		escalated_reason = '', resume_prompt = $3, resume_event_id = $5, updated_at = $4 WHERE id = $1`, r.ID, status, prompt, e.Now(), event); err != nil {
		return false, err
	}
	r.Status = status
	return true, e.refreshActivity(ctx, tx, r)
}

// landsAt says whether step i of d lands or deploys, by its id: land (LandStepID), deploy, or an id
// with either word in it, like land-and-deploy.
func landsAt(d Definition, i int) bool {
	if i < 0 || i >= len(d.Steps) {
		return false
	}
	words := strings.FieldsFunc(strings.ToLower(d.Steps[i].ID), func(c rune) bool { return c == '-' || c == '_' || c == '.' })
	return slices.Contains(words, LandStepID) || slices.Contains(words, "deploy")
}

// goHomeToLand sends r, at a step that lands or deploys, home from its burst devbox. gone is false
// for a run that is not on one, a V2 run (its land service lands it), and one with no other host to
// go to, which lands where it is.
func (e *Engine) goHomeToLand(ctx context.Context, tx pgx.Tx, r run) (msg string, gone bool, _ error) {
	if r.Runtime == RuntimeContainer {
		return "", false, nil
	}
	if box, err := IsDevbox(ctx, tx, r.Host); err != nil || !box {
		return "", false, err
	}
	home, _, err := resolveHomeHost(ctx, tx, r, r.repoRefs())
	if err != nil || home == "" {
		return "", false, err
	}
	if err := e.leaveDevbox(ctx, tx, r, "landing", "landing and deploying run there, not on a burst devbox"); err != nil {
		return "", false, err
	}
	return fmt.Sprintf("Step %d, %s, runs on %s, this run's own computer: nothing lands or deploys from a burst devbox. "+
		"Intelligence saves this run's work and another agent starts the step there. Do nothing more for it: end your turn.",
		r.Step+1, r.Def.Steps[r.Step].Title, home), true, nil
}

// reconcileDevboxReturnsBestEffort is ReconcileDevboxReturns after a commit: the queue's next pass
// tries again what fails here.
func (e *Engine) reconcileDevboxReturnsBestEffort(ctx context.Context) {
	if err := e.ReconcileDevboxReturns(ctx); err != nil {
		log.Printf("devbox returns: %v", err)
	}
}

func saveRequest(account int64, runID, host, workspace, branch string, since time.Time) SaveRequest {
	return SaveRequest{Account: account, RunID: runID, Host: host, WorkspaceID: workspace, Branch: branch, Since: since}
}

// ReconcileDevboxReturns sends home every run that said a login is missing on its burst devbox, or
// reached the step that lands, once the box has saved its branch here, and asks the box again for
// one that failed to. A run whose work could not be saved in time stops there instead (stopUnsaved).
// A return that fails is tried again on the next queue pass; when no host can take the run, the run
// says why, once.
func (e *Engine) ReconcileDevboxReturns(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT r.id::text, r.account_id, r.burst_barred, coalesce((SELECT text FROM workflow_run_events
			WHERE run_id = r.id AND kind = 'devbox_return' ORDER BY id DESC LIMIT 1), '') FROM workflow_runs r
		WHERE `+onItsWayHome+`
		ORDER BY r.created_at, r.id`)
	if err != nil {
		return err
	}
	type returning struct {
		id, barred, said string
		account          int64
	}
	runs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (v returning, err error) {
		return v, row.Scan(&v.id, &v.account, &v.barred, &v.said)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range runs {
		reason, logged := whyItLeaves(r.barred, r.said)
		saved, err := e.saveReturning(ctx, r.account, r.id, reason)
		if err == nil && saved {
			err = e.evacuate(ctx, r.account, r.id, reason, logged)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("return run %s from its devbox: %w", r.id, err))
			var refused *Refusal
			if errors.As(err, &refused) {
				errs = append(errs, e.sayWhyItStays(ctx, r.account, r.id, refused.Msg))
			}
		}
	}
	return errors.Join(errs...)
}

// sayWhyItStays records why run id could not go home, unless it is the last thing the run said.
func (e *Engine) sayWhyItStays(ctx context.Context, account int64, id, why string) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var said bool
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT kind = 'error' AND text = $2 FROM workflow_run_events
			WHERE run_id = $1 ORDER BY id DESC LIMIT 1), false)`, id, why).Scan(&said); err != nil || said {
			return err
		}
		return e.event(ctx, tx, run{ID: id, Account: account}, "error", nil, nil, why)
	})
}

// saveReturning has the box save the work of run id, which leaves it for reason (SaveDevboxWork), and
// stops the run when the box was asked and could not in time.
func (e *Engine) saveReturning(ctx context.Context, account int64, id, reason string) (saved bool, _ error) {
	ctx, flushPushes := e.CollectPushes(ctx)
	ctx, flushEnded := e.collectEndedRuns(ctx)
	stopped := false
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		now := e.Now()
		var host, workspace, branch string
		var since time.Time
		if err := tx.QueryRow(ctx, `SELECT host, workspace_id, branch, coalesce((SELECT max(at) FROM workflow_run_events
				WHERE run_id = r.id AND kind = 'devbox_return'), r.created_at)
			FROM workflow_runs r WHERE id = $1`, id).Scan(&host, &workspace, &branch, &since); err != nil {
			return err
		}
		state, err := SaveDevboxWork(ctx, tx, saveRequest(account, id, host, workspace, branch, since), now)
		if err != nil || state.Failed == "" {
			saved = state.Saved
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", id))
		if err != nil {
			return err
		}
		if r.Host != host || r.Status == Succeeded || r.Status == Failed || r.Status == Canceled {
			return nil
		}
		stopped = true
		return e.stopUnsaved(ctx, tx, r, reason+", and "+state.Failed)
	})
	if err != nil {
		return false, err
	}
	flushPushes()
	if stopped {
		flushEnded()
		e.sendFailureAlertsBestEffort(ctx)
		e.reconcileDependenciesBestEffort(ctx)
	}
	return saved, nil
}

// stopUnsaved fails locked run r on its devbox, stopping its agents. Its worktree is not archived as
// a failed run's is: it is the only copy of the work.
func (e *Engine) stopUnsaved(ctx context.Context, tx pgx.Tx, r run, msg string) error {
	now := e.Now()
	if err := e.stopRunAgents(ctx, tx, r, ""); err != nil {
		return err
	}
	if _, err := e.resolveModelWait(ctx, tx, r.ID, "failed"); err != nil {
		return err
	}
	if err := fleet.CaptureWorkflowAgents(ctx, tx, r.Host, r.ID, now); err != nil {
		return err
	}
	if err := e.event(ctx, tx, r, "error", nil, nil, msg); err != nil {
		return err
	}
	if err := e.noteUnansweredSteers(ctx, tx, r, Failed); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, error = $3, pending_command = NULL, start_retry_at = NULL,
		start_retry_queued = false, resume_queued_at = NULL, queue_reason = '', updated_at = $4, finished_at = $4 WHERE id = $1`,
		r.ID, Failed, msg, now); err != nil {
		return err
	}
	if err := e.recordFailureAlert(ctx, tx, r, msg); err != nil {
		return err
	}
	noteEndedRun(ctx, r, Failed)
	return nil
}
