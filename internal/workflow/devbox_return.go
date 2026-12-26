package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The safety net under devbox_logins.go: work thought to need no login can still find one missing on
// a burst devbox. Its agent says so (an ask for a credential, or fail --blocked-by credential), and
// instead of asking a person or failing, the run goes back to its own host, once: its branch is
// pushed, then EvacuateFromDevbox requeues it there at the same step. workflow_runs.burst_barred is
// 'returned' from the moment the agent says so, which keeps the run off boxes from then on, and
// while its host is still the box, marks a return ReconcileDevboxReturns has yet to finish.
//
// Landing and deploying never run on a box: a run goes home the same way as it enters that step,
// marked 'landing', whatever its agent says.

// devboxPushTTL is how long a returning run's box has to push its branch before it goes home anyway.
const devboxPushTTL = 10 * time.Minute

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
		"This does not fail the run: Intelligence pushes its branch and starts it again at this step on its own computer, where the logins are. It works once. " +
		"Landing and deploying always run on the run's own computer: never do either here. As you move into that step, Intelligence takes the run there and another agent does it. " +
		"An ask about anything else says what it is about, with --blocked-by (other needs --why '<one line>'); an ordinary sign-off needs none. " +
		"Pass this rule to every worker."
}

// hostReadsPDW says whether host holds live read-only PDW access (internal/pdwtokens).
func hostReadsPDW(ctx context.Context, tx pgx.Tx, host string, now time.Time) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM host_pdw_tokens
		WHERE host = $1 AND access_hash IS NOT NULL AND revoked_at IS NULL AND expires_at > $2)`, host, now).Scan(&ok)
	return ok, err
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
	if !credentialMove(m) {
		return "", false, nil
	}
	home, _, err := resolveHomeHost(ctx, tx, r, r.repoRefs())
	if err != nil || home == "" {
		return "", false, err // nowhere to go: the usual ask or failure
	}
	said := strings.TrimSpace(m.Why)
	if m.Move == "ask" {
		said = strings.TrimSpace(m.Note)
	}
	if said == "" {
		said = "A login is missing."
	}
	if err := e.leaveDevbox(ctx, tx, r, "returned", said); err != nil {
		return "", false, err
	}
	return fmt.Sprintf("Not asked, and not failed: %s has no logins, so this run goes back to %s, which may have what is missing. "+
		"Intelligence pushes its branch and starts it there again at this step. Do nothing more for it: end your turn.", r.Host, home), true, nil
}

// leaveDevbox marks r as going home from its box, barred as why, and has the box push its branch.
// ReconcileDevboxReturns moves it once that has ended.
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
	if r.Branch == "" || r.Repo == "" {
		return nil
	}
	args, err := json.Marshal(hostclient.DevboxPushBranchArgs{RunID: r.ID, WorkspaceID: r.WorkspaceID, Directory: r.Repo, Branch: r.Branch})
	if err != nil {
		return err
	}
	_, err = fleet.EnqueueTx(ctx, tx, r.Host, hostclient.DevboxPushBranchKind, args, devboxPushTTL, now)
	return err
}

// leavingDevbox says whether barred (workflow_runs.burst_barred) is that of a run which left its box
// or, while its host is still the box, is about to.
func leavingDevbox(barred string) bool {
	return barred == "returned" || landingBar(barred)
}

func landingBar(barred string) bool { return barred == "landing" || barred == "scheduled_landing" }

// goingHome says whether r is still on a burst devbox that it is leaving: its agent there does
// nothing more, so whatever it would be told waits for the one at home.
func goingHome(ctx context.Context, tx pgx.Tx, r run) (bool, error) {
	if r.Runtime == RuntimeContainer {
		return false, nil
	}
	var barred string
	var box bool
	if err := tx.QueryRow(ctx, `SELECT r.burst_barred, coalesce((SELECT h.ephemeral FROM hosts h WHERE h.name = r.host), false)
		FROM workflow_runs r WHERE r.id = $1`, r.ID).Scan(&barred, &box); err != nil {
		return false, err
	}
	return box && leavingDevbox(barred), nil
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
		escalated_reason = '', resume_prompt = $3, resume_event_id = CASE WHEN $2 = 'queued' THEN $5::bigint ELSE resume_event_id END, updated_at = $4 WHERE id = $1`, r.ID, status, prompt, e.Now(), event); err != nil {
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
		"Intelligence pushes this run's branch and another agent starts the step there. Do nothing more for it: end your turn.",
		r.Step+1, r.Def.Steps[r.Step].Title, home), true, nil
}

// reconcileDevboxReturnsBestEffort is ReconcileDevboxReturns after a commit: the queue's next pass
// tries again what fails here.
func (e *Engine) reconcileDevboxReturnsBestEffort(ctx context.Context) {
	if err := e.ReconcileDevboxReturns(ctx); err != nil {
		log.Printf("devbox returns: %v", err)
	}
}

// ReconcileDevboxReturns sends home every run that said a login is missing on its burst devbox, or
// reached the step that lands, once the box has pushed its branch, failed to, or run out of time to.
// A return that fails is tried again on the next queue pass; when no host can take the run, the run
// says why, once.
func (e *Engine) ReconcileDevboxReturns(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT r.id::text, r.account_id, r.burst_barred IN ('landing', 'scheduled_landing'), coalesce(c.status, ''), coalesce(c.error, '')
		FROM workflow_runs r JOIN hosts h ON h.name = r.host
		LEFT JOIN LATERAL (SELECT c.status, c.error, c.expires_at FROM commands c
			WHERE c.host = r.host AND c.kind = $1 AND c.args->>'runId' = r.id::text ORDER BY c.created_at DESC LIMIT 1) c ON true
		WHERE r.burst_barred IN ('returned', 'landing', 'scheduled_landing') AND h.ephemeral AND r.status NOT IN ('succeeded', 'failed', 'canceled')
		  AND (c.status IS NULL OR c.status NOT IN ('queued', 'sent', 'running') OR c.expires_at <= $2)
		ORDER BY r.created_at, r.id`, hostclient.DevboxPushBranchKind, e.Now())
	if err != nil {
		return err
	}
	type returning struct {
		id, push, pushErr string
		account           int64
		landing           bool
	}
	runs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (v returning, err error) {
		return v, row.Scan(&v.id, &v.account, &v.landing, &v.push, &v.pushErr)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range runs {
		reason := "a login this run needs is missing on that burst devbox"
		if r.landing {
			reason = "landing and deploying run on its own computer, not on a burst devbox"
		}
		if r.push != "" && r.push != hostclient.CommandSucceeded {
			reason += "; its branch could not be pushed from there"
			if r.pushErr != "" {
				reason += " (" + oneLine(r.pushErr) + ")"
			}
			reason += ", so its newest commits may be missing"
			if r.landing {
				reason += ": do not land until the branch here holds the whole change that was reviewed"
			}
		}
		if err := e.EvacuateFromDevbox(ctx, r.account, r.id, reason); err != nil {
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
