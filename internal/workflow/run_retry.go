package workflow

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
)

// AutoRetryWindow is how recently a failed-to-start run must have failed to be re-run automatically
// when its workflow gets a new version.
const AutoRetryWindow = 24 * time.Hour

// RetryRun starts a new run of account's failed run's workflow (on its latest version) with the
// same input, links the two runs, and settles the failed run's answer expectation onto the retry.
func (e *Engine) RetryRun(ctx context.Context, account int64, runID string) (string, error) {
	if !uuidRe.MatchString(runID) {
		return "", ErrNotFound
	}
	var preWF, preInput, preHost, preRepo string
	var preHostChosen bool
	if err := e.p.QueryRow(ctx, `SELECT workflow_id::text, input, host, host_chosen OR host_named IS TRUE, requested_repo FROM workflow_runs WHERE id = $1 AND account_id = $2`, runID, account).Scan(&preWF, &preInput, &preHost, &preHostChosen, &preRepo); err == nil {
		chosen := ""
		if preHostChosen {
			chosen = preHost
		}
		ctx, err = e.prepareVerifiedTree(ctx, account, preWF, preInput, chosen)
		if err != nil {
			return "", err
		}
		ctx = e.checkSetupRepository(ctx, account, preWF, preInput, preRepo)
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	var newID string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var workflowID, runHost string
		var hostChosen bool
		err := tx.QueryRow(ctx, `SELECT workflow_id::text, host, host_chosen OR host_named IS TRUE FROM workflow_runs WHERE id = $1 AND account_id = $2`, runID, account).Scan(&workflowID, &runHost, &hostChosen)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		_, d, deleted, err := lockForStart(ctx, tx, account, workflowID)
		if err != nil {
			return err
		}
		if deleted {
			return conflict("this run's workflow was deleted")
		}
		host := d.Host
		if hostChosen { // a run's host never changes: its retry goes where it went
			host = runHost
		}
		hosts, err := retryQueues(ctx, tx, account, []string{host})
		if err != nil {
			return err
		}
		if err := lockQueues(ctx, tx, hosts...); err != nil {
			return err
		}
		r, err := e.lockRun(ctx, tx, account, runID)
		if err != nil {
			return err
		}
		var existing string
		err = tx.QueryRow(ctx, `SELECT id::text FROM workflow_runs WHERE retried_from_run_id = $1 ORDER BY created_at DESC LIMIT 1`, r.ID).Scan(&existing)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := r.notFixed(); err != nil {
			return err
		}
		if err := retryRefusal(r.Status, existing); err != nil {
			return err
		}
		newID, err = e.retryRunLocked(ctx, tx, account, r, false)
		return err
	})
	if err == nil {
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
	}
	return newID, err
}

// retryQueues are the hosts whose queues a retry on one of hosts may join: those, and when one is a
// burst devbox, any permanent host of the account's, where newRunHost may send the retry instead.
func retryQueues(ctx context.Context, tx pgx.Tx, account int64, hosts []string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT h FROM unnest($2::text[]) h WHERE h <> ''
		UNION SELECT k.host FROM host_keys k JOIN hosts p ON p.name = k.host
		WHERE k.account_id = $1 AND NOT p.ephemeral AND p.archived_at IS NULL
		  AND EXISTS (SELECT 1 FROM hosts b WHERE b.name = ANY($2::text[]) AND b.ephemeral)`, account, hosts)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// retryRefusal says why a run may not be retried, or nil: only a failed run may be, and only once,
// so concurrent retries start one run (d36a461). alreadyRetriedAs is its earlier retry's id or "".
func retryRefusal(status, alreadyRetriedAs string) error {
	if status != Failed {
		return conflict("only a failed run can be retried (%s)", strings.ReplaceAll(status, "_", " "))
	}
	if alreadyRetriedAs != "" {
		return conflict("this run was already retried as run %s", alreadyRetriedAs)
	}
	return nil
}

// retryRunLocked starts a new run on failed's workflow's latest version with the same input.
// The caller holds the workflow lock, the target host's queue lock, and failed's row lock.
func (e *Engine) retryRunLocked(ctx context.Context, tx pgx.Tx, account int64, failed run, automatic bool) (string, error) {
	host := ""
	if failed.HostChosen || failed.HostNamed != nil && *failed.HostNamed {
		host = failed.Host
	}
	named := failed.HostNamed
	if failed.HostAuto {
		nobody := false
		named = &nobody
	}
	explicitRepo := strings.TrimSpace(failed.RequestedRepo)
	if explicitRepo == "" {
		if err := tx.QueryRow(ctx, `SELECT coalesce(p.repo, '')
			FROM workflow_proposals p
			WHERE p.started_run_id = $1
			LIMIT 1`, failed.ID).Scan(&explicitRepo); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	var failedSummary string
	var ov OrchestratorOverride
	if err := tx.QueryRow(ctx, `SELECT coalesce(
		nullif(r.task_summary, ''),
		(SELECT p.summary FROM workflow_proposals p WHERE p.started_run_id = r.id ORDER BY p.created_at DESC, p.id DESC LIMIT 1),
		''
	), r.orchestrator_provider, r.orchestrator_model, r.orchestrator_thinking, r.orchestrator_model_group
	FROM workflow_runs r WHERE r.id = $1`, failed.ID).Scan(&failedSummary, &ov.Provider, &ov.Model, &ov.Thinking, &ov.Group); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	// Someone who put the failed run on its burst devbox by name put its retry there too, unless the
	// box turned out to lack a login; otherwise the retry goes there only if it may (newRunHost).
	var accepted bool
	if err := tx.QueryRow(ctx, "SELECT burst_accepted_at IS NOT NULL AND burst_barred <> 'returned' FROM workflow_runs WHERE id = $1", failed.ID).Scan(&accepted); err != nil {
		return "", err
	}
	if accepted {
		ctx = WithDevboxAccepted(ctx)
	}
	retryCtx := withHostNamed(withRetryOf(WithInitialSummary(ctx, normalizeProposalSummary(failedSummary)), failed.ID), named)
	if !ov.IsZero() {
		retryCtx = WithOrchestratorOverride(retryCtx, ov)
	}
	newID, err := e.startRunWithDepsTx(retryCtx, tx, account, failed.WorkflowID, failed.Input, host, explicitRepo, time.Time{}, nil)
	if err != nil {
		return "", err
	}
	actor := apiActorFrom(ctx)
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET api_key_id = coalesce(api_key_id, $2) WHERE id = $1`, newID, nullUUID(actor.KeyID)); err != nil {
		return "", err
	}
	var newVersion int
	if err := tx.QueryRow(ctx, `SELECT version FROM workflow_runs WHERE id = $1`, newID).Scan(&newVersion); err != nil {
		return "", err
	}
	retriedText := fmt.Sprintf("Retried as run %s on %s v%d.", newID, failed.Name, newVersion)
	reason := "Retried as run " + newID
	if automatic {
		retriedText = fmt.Sprintf("Automatically retried as run %s on %s v%d.", newID, failed.Name, newVersion)
		reason = "Automatically retried as run " + newID
	}
	// The retry starts from the default branch: it says so when the failed run's work is still here.
	note, err := savedWorkNote(ctx, tx, failed.ID)
	if err != nil {
		return "", err
	}
	if note != "" {
		note = " It starts without the failed run's saved work. " + note
	}
	retriedText += note
	if err := e.event(ctx, tx, failed, "retried", nil, nil, retriedText); err != nil {
		return "", err
	}
	retryOfRun := run{ID: newID, Account: account}
	if err := e.event(ctx, tx, retryOfRun, "retry_of", nil, nil, fmt.Sprintf("Retry of failed run %s.%s", failed.ID, note)); err != nil {
		return "", err
	}
	if failed.AnswerExpected {
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_answer_resolutions (run_id, account_id, kind, steered_to, reason, at)
			VALUES ($1, $2, 'steered', $3, $4, $5) ON CONFLICT (run_id) DO NOTHING`,
			failed.ID, account, newID, reason, e.Now()); err != nil {
			return "", err
		}
	}
	return newID, nil
}

// retryFailedRunsForWorkflow automatically re-runs recent failed-to-start runs of workflowID when a
// new workflow version is saved. Each run retries in its own savepoint so an unstartable old run
// never blocks saving the workflow. A run whose saved work is still here (handover.go) is left for
// a person: its re-run would start without it.
func (e *Engine) retryFailedRunsForWorkflow(ctx context.Context, tx pgx.Tx, account int64, workflowID string, newVersion int, host string) error {
	since := e.Now().Add(-AutoRetryWindow)
	// A run started on a chosen host retries there. Take every queue a retry may add to before any
	// run row (queue before run, as startNext), and the queues in name order.
	chosen, err := tx.Query(ctx, `SELECT DISTINCT host FROM workflow_runs
		WHERE workflow_id = $1 AND account_id = $2 AND status = $3 AND (host_chosen OR host_named IS TRUE) AND finished_at >= $4`,
		workflowID, account, Failed, since)
	if err != nil {
		return err
	}
	hosts, err := pgx.CollectRows(chosen, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if host != "" {
		hosts = append(hosts, host)
	}
	if hosts, err = retryQueues(ctx, tx, account, hosts); err != nil {
		return err
	}
	if err := lockQueues(ctx, tx, hosts...); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT r.id::text
		FROM workflow_runs r
		WHERE r.workflow_id = $1 AND r.account_id = $2
		  AND r.status = $3
		  AND r.orchestrator_id = ''
		  AND r.fixed_action = ''
		  AND NOT EXISTS (SELECT 1 FROM workflow_direct_runs dr WHERE dr.run_id = r.id AND dr.builder_agent_id <> '')
		  AND r.version < $4
		  AND r.finished_at >= $5
		  AND NOT EXISTS (SELECT 1 FROM workflow_runs r2 WHERE r2.retried_from_run_id = r.id)
		  AND NOT EXISTS (SELECT 1 FROM workflow_run_answers a WHERE a.run_id = r.id AND a.checked)
		  AND NOT EXISTS (SELECT 1 FROM workflow_run_answer_resolutions s WHERE s.run_id = r.id)
		  AND NOT `+SavedWorkWaits+`
		ORDER BY r.created_at, r.id
		FOR UPDATE OF r`, workflowID, account, Failed, newVersion, since)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", id))
		if err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
			_, err := e.retryRunLocked(ctx, sp, account, r, true)
			return err
		})
		if err != nil {
			var ref *Refusal
			var disabled *fleet.DisabledProviderError
			var unchecked *repositoryUnchecked // GitHub is not asked while the save holds its locks: Retry on the run's page asks
			if errors.As(err, &ref) || errors.As(err, &disabled) || errors.As(err, &unchecked) {
				log.Printf("workflow auto-retry %s: %v", id, err)
				continue
			}
			return err
		}
	}
	return nil
}
