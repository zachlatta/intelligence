package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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

// devboxPushTTL is how long a returning run's box has to push its branch before it goes home anyway.
const devboxPushTTL = 10 * time.Minute

// What an agent on a burst devbox is told the box lacks, without and with read-only PDW.
const (
	devboxLacks = "This run is on a burst devbox, a temporary computer with no PDW login, no vault and none of the account's other logins. " +
		"If a step needs one of them, never ask"
	devboxLacksButReadsPDW = "This run is on a burst devbox, a temporary computer with no vault, no SSH to the account's other computers and none of its other logins. " +
		"It has read-only PDW: the pdw command reads (sql, search, context, run, skills), and refuses anything that writes, sends or proposes. " +
		"If a step needs anything the box lacks (a PDW write, the vault, another computer, or landing or deploying a project that takes one of those), never ask"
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
	if barred == "returned" {
		return "", true, conflict("This run is going back to its own computer, where another agent takes it from here. Do nothing more for it: end your turn.")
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
	if err := e.event(ctx, tx, r, "devbox_return", ptr(r.Step), nil, said); err != nil {
		return "", false, err
	}
	now := e.Now()
	if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET burst_barred = 'returned', updated_at = $2 WHERE id = $1", r.ID, now); err != nil {
		return "", false, err
	}
	if r.Branch != "" && r.Repo != "" {
		args, err := json.Marshal(hostclient.DevboxPushBranchArgs{RunID: r.ID, WorkspaceID: r.WorkspaceID, Directory: r.Repo, Branch: r.Branch})
		if err != nil {
			return "", false, err
		}
		if _, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.DevboxPushBranchKind, args, devboxPushTTL, now); err != nil {
			return "", false, err
		}
	}
	return fmt.Sprintf("Not asked, and not failed: %s has no logins, so this run goes back to %s, which may have what is missing. "+
		"Intelligence pushes its branch and starts it there again at this step. Do nothing more for it: end your turn.", r.Host, home), true, nil
}

// reconcileDevboxReturnsBestEffort is ReconcileDevboxReturns after a commit: the queue's next pass
// tries again what fails here.
func (e *Engine) reconcileDevboxReturnsBestEffort(ctx context.Context) {
	if err := e.ReconcileDevboxReturns(ctx); err != nil {
		log.Printf("devbox returns: %v", err)
	}
}

// ReconcileDevboxReturns sends home every run that said a login is missing on its burst devbox, once
// the box has pushed its branch, failed to, or run out of time to. A return that fails is tried
// again on the next queue pass; when no host can take the run, the run says why, once.
func (e *Engine) ReconcileDevboxReturns(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT r.id::text, r.account_id, coalesce(c.status, ''), coalesce(c.error, '')
		FROM workflow_runs r JOIN hosts h ON h.name = r.host
		LEFT JOIN LATERAL (SELECT c.status, c.error, c.expires_at FROM commands c
			WHERE c.host = r.host AND c.kind = $1 AND c.args->>'runId' = r.id::text ORDER BY c.created_at DESC LIMIT 1) c ON true
		WHERE r.burst_barred = 'returned' AND h.ephemeral AND r.status NOT IN ('succeeded', 'failed', 'canceled')
		  AND (c.status IS NULL OR c.status NOT IN ('queued', 'sent', 'running') OR c.expires_at <= $2)
		ORDER BY r.created_at, r.id`, hostclient.DevboxPushBranchKind, e.Now())
	if err != nil {
		return err
	}
	type returning struct {
		id, push, pushErr string
		account           int64
	}
	runs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (v returning, err error) {
		return v, row.Scan(&v.id, &v.account, &v.push, &v.pushErr)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range runs {
		reason := "a login this run needs is missing on that burst devbox"
		if r.push != "" && r.push != hostclient.CommandSucceeded {
			reason += "; its branch could not be pushed from there"
			if r.pushErr != "" {
				reason += " (" + oneLine(r.pushErr) + ")"
			}
			reason += ", so its newest commits may be missing"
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
