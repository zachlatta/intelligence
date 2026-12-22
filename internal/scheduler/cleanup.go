package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

const (
	// CleanupReasonMoved is recorded when a lost host's run was verified placed on another host.
	CleanupReasonMoved = "moved"
	// CleanupReasonTerminalLoss is recorded when a run ended terminally after losing a host.
	CleanupReasonTerminalLoss = "terminal_loss"

	// DefaultCleanupMaxAttempts bounds how many scoped cleanup commands are dispatched for one
	// abandoned guest before marking incomplete cleanup failed.
	DefaultCleanupMaxAttempts = 5

	cleanupCommandTTL     = 15 * time.Minute
	cleanupRetryBaseDelay = 15 * time.Second
	cleanupRetryMaxDelay  = 15 * time.Minute
	cleanupBatchLimit     = 100
)

var cleanupSHARe = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// ArmAbandonedCleanupTx records durable, strictly scoped cleanups for every container generation
// of runID that may still survive on host (from run_containers and run_credentials). If no
// container identity was ever recorded for (runID, host), nothing is armed.
func ArmAbandonedCleanupTx(ctx context.Context, tx pgx.Tx, accountID int64, runID, host, reason string, at time.Time) error {
	if host == "" || runID == "" {
		return nil
	}
	if reason != CleanupReasonMoved && reason != CleanupReasonTerminalLoss {
		return fmt.Errorf("invalid cleanup reason %q", reason)
	}
	// Any generation strictly below the highest generation already confirmed in run_containers on
	// this host was already removed by Create before Create reported creating; arm every
	// generation at or above that floor so a minted-but-unstarted newer generation never masks a
	// live older guest.
	rows, err := tx.Query(ctx, `WITH confirmed AS (
			SELECT coalesce(max(generation), 0) AS min_gen
			FROM run_containers
			WHERE run_id = $1::uuid AND host = $2
		)
		SELECT DISTINCT t.container_id, t.generation FROM (
			SELECT container_id, generation
			FROM run_containers
			WHERE run_id = $1::uuid AND host = $2 AND phase <> 'removed'
			UNION
			SELECT container_id, generation
			FROM run_credentials
			WHERE run_id = $1::uuid AND host = $2
		) t, confirmed
		WHERE t.generation >= confirmed.min_gen
		ORDER BY t.generation ASC`, runID, host)
	if err != nil {
		return err
	}
	type target struct {
		containerID string
		generation  int
	}
	targets, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (target, error) {
		var t target
		return t, row.Scan(&t.containerID, &t.generation)
	})
	if err != nil {
		return err
	}
	for _, t := range targets {
		wantContainer, err := runner.ContainerName(runID, t.generation)
		if err != nil || t.containerID != wantContainer {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO run_container_cleanups
			(account_id, run_id, host, container_id, generation, reason, status, max_attempts, created_at, updated_at, next_attempt_at)
			VALUES ($1, $2::uuid, $3, $4, $5, $6, 'pending', $7, $8, $8, $8)
			ON CONFLICT (run_id, host, container_id, generation) DO NOTHING`,
			accountID, runID, host, t.containerID, t.generation, reason, DefaultCleanupMaxAttempts, at); err != nil {
			return err
		}
	}
	return nil
}

// supersedeHostCleanupsTx marks any pending abandoned-guest cleanups for (runID, host) as
// superseded when the run is placed back onto host (e.g. first pinned retry), so they never
// interfere with the replacement container on the same host.
func supersedeHostCleanupsTx(ctx context.Context, tx pgx.Tx, runID, host string, at time.Time) error {
	if runID == "" || host == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE run_container_cleanups
		SET status = 'superseded', last_error = '', updated_at = $3, completed_at = $3
		WHERE run_id = $1::uuid AND host = $2 AND status = 'pending'`,
		runID, host, at)
	return err
}

// RecordCleanupResult updates a run_container_cleanups row from a finished run_container_remove
// command, including late success replies from earlier expired attempts. It is idempotent and a
// no-op for non-cleanup commands.
func RecordCleanupResult(ctx context.Context, db *pgxpool.Pool, c fleet.Command, res hostclient.CommandResult, at time.Time) error {
	if c.Kind != hostclient.RunContainerRemoveKind || !c.Finished() {
		return nil
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		return recordCleanupResultTx(ctx, tx, c, res, at)
	})
}

func recordCleanupResultTx(ctx context.Context, tx pgx.Tx, c fleet.Command, res hostclient.CommandResult, at time.Time) error {
	var (
		id, runID, host, containerID, prevStatus string
		accountID                                int64
		generation, attempts, maxAtt             int
	)
	err := tx.QueryRow(ctx, `SELECT id::text, account_id, run_id::text, host, container_id, generation, status, attempts, max_attempts
		FROM run_container_cleanups
		WHERE command_id = $1::uuid AND status = 'queued'
		FOR UPDATE`, c.ID).Scan(&id, &accountID, &runID, &host, &containerID, &generation, &prevStatus, &attempts, &maxAtt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Accept late succeeded replies from earlier expired attempts (including after the row
		// moved back to pending, failed, or was already succeeded without recovery metadata).
		if c.Status != hostclient.CommandSucceeded {
			return nil
		}
		var a hostclient.RunContainerRemoveArgs
		if json.Unmarshal(c.Args, &a) != nil || !a.Abandoned || a.RunID == "" || a.ContainerID == "" || a.Generation == nil {
			return nil
		}
		err = tx.QueryRow(ctx, `SELECT id::text, account_id, run_id::text, host, container_id, generation, status, attempts, max_attempts
			FROM run_container_cleanups
			WHERE run_id = $1::uuid AND host = $2 AND container_id = $3 AND generation = $4
			  AND status IN ('pending', 'queued', 'failed', 'succeeded')
			FOR UPDATE`, a.RunID, c.Host, a.ContainerID, *a.Generation).
			Scan(&id, &accountID, &runID, &host, &containerID, &generation, &prevStatus, &attempts, &maxAtt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
	}
	if err != nil {
		return err
	}

	var rem *runner.RemoveResult
	if res.RunContainer != nil {
		rem = res.RunContainer.Remove
	}
	recKept, recDir, recHead, recUncommitted, recDetail, txCount := sanitizeCleanupEvidence(rem)

	switch c.Status {
	case hostclient.CommandSucceeded:
		if rem != nil && rem.AlreadyReplaced {
			if prevStatus == "succeeded" {
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE run_container_cleanups
				SET status = 'superseded', last_error = '', updated_at = $2, completed_at = coalesce(completed_at, $2)
				WHERE id = $1::uuid`, id, at); err != nil {
				return err
			}
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE run_container_cleanups
			SET status = 'succeeded', last_error = '',
				recovery_kept = CASE WHEN $2 THEN true ELSE recovery_kept END,
				recovery_dir = CASE WHEN $3 <> '' THEN $3 ELSE recovery_dir END,
				recovery_head = CASE WHEN $4 <> '' THEN $4 ELSE recovery_head END,
				recovery_uncommitted = CASE WHEN $2 THEN $5 ELSE recovery_uncommitted END,
				recovery_detail = CASE WHEN $6 <> '' THEN $6 ELSE recovery_detail END,
				transcript_count = GREATEST(transcript_count, $7),
				updated_at = $8, completed_at = coalesce(completed_at, $8)
			WHERE id = $1::uuid`,
			id, recKept, recDir, recHead, recUncommitted, recDetail, txCount, at); err != nil {
			return err
		}
		if prevStatus == "succeeded" {
			return nil
		}
		// Only mark run_containers removed if the run is terminal AND run_containers still points
		// to this exact (host, container_id, generation) — never overwrite a replacement guest.
		var runStatus string
		var step int
		if err := tx.QueryRow(ctx, `SELECT status, step FROM workflow_runs WHERE id = $1::uuid`, runID).Scan(&runStatus, &step); err != nil {
			return err
		}
		if isTerminalRunStatus(runStatus) {
			tag, err := tx.Exec(ctx, `UPDATE run_containers
				SET phase = 'removed', detail = $5, updated_at = $6, removed_at = $6
				WHERE run_id = $1::uuid AND host = $2 AND container_id = $3 AND generation = $4 AND phase <> 'removed'`,
				runID, host, containerID, generation, recDetail, at)
			if err != nil {
				return err
			}
			if tag.RowsAffected() > 0 {
				if _, err := tx.Exec(ctx, `INSERT INTO run_container_events (run_id, account_id, at, host, container_id, generation, phase, detail)
					VALUES ($1::uuid, $2, $3, $4, $5, $6, 'removed', $7)`,
					runID, accountID, at, host, containerID, generation, recDetail); err != nil {
					return err
				}
			}
		}
		msg := fmt.Sprintf("Retired abandoned container %s (generation %d) on %s", containerID, generation, host)
		var notes []string
		if txCount > 0 {
			notes = append(notes, fmt.Sprintf("%d transcript file%s copied", txCount, plural(txCount)))
		}
		if recKept && recDir != "" {
			notes = append(notes, "uncheckpointed work "+recDetail)
		}
		if len(notes) > 0 {
			msg += " (" + strings.Join(notes, "; ") + ")"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text)
			VALUES ($1::uuid, $2, $3, 'container', $4, $5)`, runID, accountID, at, step, msg); err != nil {
			return err
		}
		return nil

	case hostclient.CommandFailed, hostclient.CommandExpired:
		errMsg := strings.TrimSpace(c.Error)
		if errMsg == "" {
			errMsg = "cleanup command " + c.Status
		}
		if len(errMsg) > 1000 {
			errMsg = errMsg[:1000]
		}
		terminal := isNonRetryableCleanupError(rem, errMsg) || attempts >= maxAtt
		if terminal {
			if _, err := tx.Exec(ctx, `UPDATE run_container_cleanups
				SET status = 'failed', last_error = $2,
					recovery_kept = CASE WHEN $3 THEN true ELSE recovery_kept END,
					recovery_dir = CASE WHEN $4 <> '' THEN $4 ELSE recovery_dir END,
					recovery_head = CASE WHEN $5 <> '' THEN $5 ELSE recovery_head END,
					recovery_uncommitted = CASE WHEN $3 THEN $6 ELSE recovery_uncommitted END,
					recovery_detail = CASE WHEN $7 <> '' THEN $7 ELSE recovery_detail END,
					transcript_count = GREATEST(transcript_count, $8),
					updated_at = $9, completed_at = $9
				WHERE id = $1::uuid`,
				id, errMsg, recKept, recDir, recHead, recUncommitted, recDetail, txCount, at); err != nil {
				return err
			}
			var step int
			if err := tx.QueryRow(ctx, `SELECT step FROM workflow_runs WHERE id = $1::uuid`, runID).Scan(&step); err != nil {
				return err
			}
			msg := fmt.Sprintf("Incomplete cleanup of abandoned container %s (generation %d) on %s after %d attempt%s: %s",
				containerID, generation, host, attempts, plural(attempts), errMsg)
			_, err := tx.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text)
				VALUES ($1::uuid, $2, $3, 'container', $4, $5)`, runID, accountID, at, step, msg)
			return err
		}
		delay := cleanupRetryDelay(attempts)
		_, err := tx.Exec(ctx, `UPDATE run_container_cleanups
			SET status = 'pending', command_id = NULL, last_error = $2,
				recovery_kept = CASE WHEN $3 THEN true ELSE recovery_kept END,
				recovery_dir = CASE WHEN $4 <> '' THEN $4 ELSE recovery_dir END,
				recovery_head = CASE WHEN $5 <> '' THEN $5 ELSE recovery_head END,
				recovery_uncommitted = CASE WHEN $3 THEN $6 ELSE recovery_uncommitted END,
				recovery_detail = CASE WHEN $7 <> '' THEN $7 ELSE recovery_detail END,
				transcript_count = GREATEST(transcript_count, $8),
				updated_at = $9, next_attempt_at = $10
			WHERE id = $1::uuid`,
			id, errMsg, recKept, recDir, recHead, recUncommitted, recDetail, txCount, at, at.Add(delay))
		return err
	}
	return nil
}

func sanitizeCleanupEvidence(rem *runner.RemoveResult) (kept bool, dir, head string, uncommitted bool, detail string, txCount int) {
	if rem == nil {
		return false, "", "", false, "", 0
	}
	txCount = len(rem.Transcripts)
	if rem.RecoveryKept {
		d := strings.TrimSpace(rem.RecoveryDir)
		if d != "" && !strings.HasPrefix(d, "/") && !strings.Contains(d, "..") {
			kept = true
			dir = d
		}
		if cleanupSHARe.MatchString(rem.RecoveryHead) {
			head = rem.RecoveryHead
		}
		uncommitted = rem.RecoveryUncommitted
		detail = strings.TrimSpace(rem.RecoveryDetail)
		if len(detail) > 500 {
			detail = detail[:500]
		}
	}
	return kept, dir, head, uncommitted, detail, txCount
}

func isTerminalRunStatus(status string) bool {
	return status == "succeeded" || status == "failed" || status == "canceled"
}

// isNonRetryableCleanupError prefers the host's typed FailureKind so temporary engine errors are
// always retried while real identity ambiguity fails closed. Legacy client refusals ("unknown
// field") remain retryable with bounded backoff so self-updating hosts complete cleanup once
// upgraded.
func isNonRetryableCleanupError(rem *runner.RemoveResult, errMsg string) bool {
	if rem != nil {
		switch rem.FailureKind {
		case runner.RemoveFailureAmbiguous:
			return true
		case runner.RemoveFailureTransient:
			return false
		}
	}
	lower := strings.ToLower(errMsg)
	for _, needle := range []string{
		"ambiguous local state",
		"containerid does not match",
		"container engine does not support container-scoped removal",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func cleanupRetryDelay(attempts int) time.Duration {
	if attempts <= 1 {
		return cleanupRetryBaseDelay
	}
	shift := min(attempts-1, 6)
	d := cleanupRetryBaseDelay << shift
	if d > cleanupRetryMaxDelay {
		return cleanupRetryMaxDelay
	}
	return d
}

// ReconcileCleanups settles finished or expired abandoned-guest cleanup commands and dispatches
// scoped cleanup commands for pending abandoned guests whose hosts hold a live stream.
func (s *Scheduler) ReconcileCleanups(ctx context.Context) error {
	return s.reconcileCleanups(ctx, "")
}

// ReconcileCleanupsForHost reconciles abandoned-guest cleanups only for host (e.g. when host
// reconnects its stream).
func (s *Scheduler) ReconcileCleanupsForHost(ctx context.Context, host string) error {
	if host == "" {
		return nil
	}
	return s.reconcileCleanups(ctx, host)
}

func (s *Scheduler) reconcileCleanups(ctx context.Context, onlyHost string) error {
	now := s.now()
	var errs []error

	// 1. Settle any queued cleanups whose command finished or expired.
	if err := s.settleQueuedCleanups(ctx, onlyHost, now); err != nil {
		errs = append(errs, err)
	}

	// 2. Explicitly fail pending cleanups for permanently retired hosts so incomplete cleanup is
	//    observable rather than stuck pending forever.
	if _, err := s.DB.Exec(ctx, `UPDATE run_container_cleanups cl
		SET status = 'failed', last_error = 'host is retired', updated_at = $1, completed_at = $1
		FROM hosts h
		WHERE h.name = cl.host
		  AND cl.status = 'pending'
		  AND ($2 = '' OR cl.host = $2)
		  AND h.lifecycle = 'retired'`, now, onlyHost); err != nil {
		errs = append(errs, err)
	}

	// 3. Dispatch pending cleanups whose target host holds a live stream and still belongs to the
	//    same account. Draining and archived hosts still receive cleanup when connected so
	//    abandoned guests are retired; retired hosts are excluded above. Dispatch lowest
	//    generation first, one in-flight cleanup per (run_id, host) at a time.
	rows, err := s.DB.Query(ctx, `SELECT cl.id::text
		FROM run_container_cleanups cl
		JOIN hosts h ON h.name = cl.host
		JOIN host_keys hk ON hk.host = cl.host AND hk.account_id = cl.account_id
		WHERE cl.status = 'pending'
		  AND cl.next_attempt_at <= $1
		  AND ($2 = '' OR cl.host = $2)
		  AND h.lifecycle <> 'retired'
		  AND h.stream_id IS NOT NULL AND h.last_seen > $1 - interval '1 minute'
		  AND NOT EXISTS (
			SELECT 1 FROM run_container_cleanups q
			WHERE q.run_id = cl.run_id AND q.host = cl.host AND q.status = 'queued'
		  )
		ORDER BY cl.generation ASC, cl.created_at, cl.id
		LIMIT $3`, now, onlyHost, cleanupBatchLimit)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, id := range ids {
		if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			return s.dispatchCleanupTx(ctx, tx, id, now)
		}); err != nil {
			errs = append(errs, fmt.Errorf("cleanup %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Scheduler) settleQueuedCleanups(ctx context.Context, onlyHost string, now time.Time) error {
	// Expire any overdue cleanup commands first so they can be retried or marked failed.
	reg := fleet.New(s.DB)
	rows, err := s.DB.Query(ctx, `SELECT cl.command_id::text
		FROM run_container_cleanups cl
		JOIN commands c ON c.id = cl.command_id
		WHERE cl.status = 'queued'
		  AND ($2 = '' OR cl.host = $2)
		  AND c.status IN ('queued', 'sent', 'running')
		  AND c.expires_at <= $1
		LIMIT $3`, now, onlyHost, cleanupBatchLimit)
	if err != nil {
		return err
	}
	overdue, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if err := reg.ExpireCommands(ctx, overdue, now); err != nil {
		return err
	}

	// Now process all queued cleanups whose commands are finished.
	rows, err = s.DB.Query(ctx, `SELECT cl.command_id::text
		FROM run_container_cleanups cl
		JOIN commands c ON c.id = cl.command_id
		WHERE cl.status = 'queued'
		  AND ($1 = '' OR cl.host = $1)
		  AND c.status IN ('succeeded', 'failed', 'expired')
		ORDER BY cl.updated_at
		LIMIT $2`, onlyHost, cleanupBatchLimit)
	if err != nil {
		return err
	}
	cmdIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, cid := range cmdIDs {
		c, err := reg.Command(ctx, cid)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var res hostclient.CommandResult
		if len(c.Result) > 0 {
			_ = json.Unmarshal(c.Result, &res)
		}
		if err := RecordCleanupResult(ctx, s.DB, c, res, now); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Scheduler) dispatchCleanupTx(ctx context.Context, tx pgx.Tx, id string, now time.Time) error {
	var (
		accountID                int64
		runID, host, containerID string
		generation               int
	)
	err := tx.QueryRow(ctx, `SELECT account_id, run_id::text, host, container_id, generation
		FROM run_container_cleanups
		WHERE id = $1::uuid AND status = 'pending' AND next_attempt_at <= $2
		FOR UPDATE SKIP LOCKED`, id, now).Scan(&accountID, &runID, &host, &containerID, &generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	// Verify account ownership of both run and host and lock the run row to prevent racing with
	// placement back onto the same host or another generation's cleanup on the same host.
	var runStatus, runHost, runtime string
	err = tx.QueryRow(ctx, `SELECT r.status, r.host, r.runtime
		FROM workflow_runs r
		JOIN host_keys hk ON hk.host = $3 AND hk.account_id = r.account_id
		WHERE r.id = $1::uuid AND r.account_id = $2
		FOR UPDATE OF r`, runID, accountID, host).Scan(&runStatus, &runHost, &runtime)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = tx.Exec(ctx, `UPDATE run_container_cleanups
			SET status = 'failed', last_error = 'run or host no longer belongs to this account', updated_at = $2, completed_at = $2
			WHERE id = $1::uuid`, id, now)
		return err
	}
	if err != nil {
		return err
	}
	if runtime != "container" {
		_, err = tx.Exec(ctx, `UPDATE run_container_cleanups
			SET status = 'failed', last_error = 'run is not a V2 container run', updated_at = $2, completed_at = $2
			WHERE id = $1::uuid`, id, now)
		return err
	}

	var inFlight bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM run_container_cleanups
			WHERE run_id = $1::uuid AND host = $2 AND status = 'queued'
		)`, runID, host).Scan(&inFlight); err != nil {
		return err
	}
	if inFlight {
		return nil
	}

	// Safety check: only dispatch after a verified move (placed on a different host) or terminal
	// loss. Never stop an active guest on the same host at the target generation.
	if !isTerminalRunStatus(runStatus) {
		if runHost == "" {
			// Run is still queued (neither moved to another host nor terminal): wait.
			return nil
		}
		if runHost == host {
			var rcGen int
			rcErr := tx.QueryRow(ctx, `SELECT generation FROM run_containers WHERE run_id = $1::uuid AND host = $2`, runID, host).Scan(&rcGen)
			if rcErr == nil && rcGen > generation {
				_, err = tx.Exec(ctx, `UPDATE run_container_cleanups
					SET status = 'superseded', last_error = '', updated_at = $2, completed_at = $2
					WHERE id = $1::uuid`, id, now)
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE run_container_cleanups
				SET status = 'failed', last_error = 'ambiguous local state: run is currently active on this host at the target generation',
					updated_at = $2, completed_at = $2
				WHERE id = $1::uuid`, id, now)
			return err
		}
	}

	gen := generation
	args, err := json.Marshal(hostclient.RunContainerRemoveArgs{
		RunID:       runID,
		ContainerID: containerID,
		Generation:  &gen,
		Abandoned:   true,
	})
	if err != nil {
		return err
	}
	cmd, err := fleet.EnqueueTx(ctx, tx, host, hostclient.RunContainerRemoveKind, args, cleanupCommandTTL, now)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE run_container_cleanups
		SET status = 'queued', command_id = $2::uuid, attempts = attempts + 1, updated_at = $3
		WHERE id = $1::uuid`, id, cmd.ID, now)
	return err
}
