package scheduler

import (
	"cmp"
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

// cleanup is containers.cleanup: the removal of a run's container from a host it was lost with. How far it is
// (cleanup_status), when it is next tried (cleanup_at) and its command (cleanup_command_id) are columns.
type cleanup struct {
	Reason      string     `json:"reason"`
	Attempts    int        `json:"attempts"`
	MaxAttempts int        `json:"max_attempts"`
	Error       string     `json:"error,omitempty"`
	Recovery    *recovery  `json:"recovery,omitempty"`
	Transcripts int        `json:"transcripts,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

// recovery is the work that no checkpoint had, kept on the host. Dir is relative to its runner's state directory.
type recovery struct {
	Kept        bool   `json:"kept"`
	Dir         string `json:"dir"`
	Head        string `json:"head"`
	Uncommitted bool   `json:"uncommitted"`
	Detail      string `json:"detail"`
}

// keep adds what a removal says it kept. Whatever its outcome, a later one never erases it.
func (c *cleanup) keep(r recovery, transcripts int) {
	if !r.Kept && transcripts == 0 {
		return
	}
	c.Transcripts = max(c.Transcripts, transcripts)
	if c.Recovery == nil {
		if r == (recovery{}) {
			return
		}
		c.Recovery = &recovery{}
	}
	if r.Kept {
		c.Recovery.Kept, c.Recovery.Uncommitted = true, r.Uncommitted
	}
	c.Recovery.Dir = cmp.Or(r.Dir, c.Recovery.Dir)
	c.Recovery.Head = cmp.Or(r.Head, c.Recovery.Head)
	c.Recovery.Detail = cmp.Or(r.Detail, c.Recovery.Detail)
}

// end is c over at at, with why it failed, if it did. One that is over already keeps its time.
func (c *cleanup) end(why string, at time.Time) {
	c.Error, c.UpdatedAt = why, at
	if c.CompletedAt == nil {
		c.CompletedAt = &at
	}
}

// saveCleanupTx writes the cleanup of container id. The caller holds the row.
func saveCleanupTx(ctx context.Context, tx pgx.Tx, id, status string, c cleanup) error {
	_, err := tx.Exec(ctx, `UPDATE containers SET cleanup_status = $2, cleanup = $3 WHERE id = $1::uuid`, id, status, c)
	return err
}

// A container's row is locked after its run's, never before: a new one locks its run by the foreign key, and a move
// holds the run when it arms a cleanup.

// ArmAbandonedCleanupTx records durable, strictly scoped cleanups for every container generation
// of runID that may still survive on host (from containers and run_credentials). If no
// container identity was ever recorded for (runID, host), nothing is armed. The caller holds the run's row.
func ArmAbandonedCleanupTx(ctx context.Context, tx pgx.Tx, accountID int64, runID, host, reason string, at time.Time) error {
	if host == "" || runID == "" {
		return nil
	}
	if reason != CleanupReasonMoved && reason != CleanupReasonTerminalLoss {
		return fmt.Errorf("invalid cleanup reason %q", reason)
	}
	// Any generation strictly below the one the run has now on this host was already removed by
	// Create before Create reported creating; arm every generation at or above that floor so a
	// minted-but-unstarted newer generation never masks a live older guest.
	rows, err := tx.Query(ctx, `WITH has AS (
			SELECT container_id, generation, status FROM containers WHERE run_id = $1::uuid AND host = $2 AND current
		)
		SELECT DISTINCT t.container_id, t.generation FROM (
			SELECT container_id, generation FROM has WHERE status <> 'removed'
			UNION
			SELECT container_id, generation FROM run_credentials WHERE run_id = $1::uuid AND host = $2
		) t
		WHERE t.generation >= coalesce((SELECT generation FROM has), 0)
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
		c := cleanup{Reason: reason, MaxAttempts: DefaultCleanupMaxAttempts, CreatedAt: at, UpdatedAt: at}
		// One that only its credential tells of gets its row here. A second cleanup of one changes nothing.
		if _, err := tx.Exec(ctx, `INSERT INTO containers
			(account_id, kind, run_id, host, container_id, generation, status, created_at, updated_at, cleanup_status, cleanup_at, cleanup)
			VALUES ($1, 'run', $2::uuid, $3, $4, $5, 'creating', $6, $6, 'pending', $6, $7)
			ON CONFLICT (run_id, host, container_id, generation) WHERE kind = 'run' DO UPDATE
				SET cleanup_status = EXCLUDED.cleanup_status, cleanup_at = EXCLUDED.cleanup_at, cleanup = EXCLUDED.cleanup
				WHERE containers.cleanup_status = ''`,
			accountID, runID, host, t.containerID, t.generation, at, c); err != nil {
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
	_, err := tx.Exec(ctx, `UPDATE containers SET cleanup_status = 'superseded',
			cleanup = cleanup - 'error' || jsonb_build_object('updated_at', $3::timestamptz, 'completed_at', $3::timestamptz)
		WHERE run_id = $1::uuid AND host = $2 AND cleanup_status = 'pending'`,
		runID, host, at)
	return err
}

// RecordCleanupResult updates a container's cleanup from a finished run_container_remove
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

// cleanupOf is the container that command c removes, and its run; "" when it is no cleanup's. A late success
// of an earlier, expired attempt counts too, whatever became of the cleanup since.
func cleanupOf(ctx context.Context, tx pgx.Tx, c fleet.Command) (id, runID string, err error) {
	err = tx.QueryRow(ctx, `SELECT id::text, run_id::text FROM containers WHERE cleanup_command_id = $1::uuid AND cleanup_status = 'queued'`, c.ID).Scan(&id, &runID)
	if errors.Is(err, pgx.ErrNoRows) && c.Status == hostclient.CommandSucceeded {
		var a hostclient.RunContainerRemoveArgs
		if json.Unmarshal(c.Args, &a) != nil || !a.Abandoned || a.RunID == "" || a.ContainerID == "" || a.Generation == nil {
			return "", "", nil
		}
		err = tx.QueryRow(ctx, `SELECT id::text, run_id::text FROM containers
			WHERE kind = 'run' AND run_id = $1::uuid AND host = $2 AND container_id = $3 AND generation = $4`, a.RunID, c.Host, a.ContainerID, *a.Generation).
			Scan(&id, &runID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return id, runID, err
}

func recordCleanupResultTx(ctx context.Context, tx pgx.Tx, c fleet.Command, res hostclient.CommandResult, at time.Time) error {
	id, runID, err := cleanupOf(ctx, tx, c)
	if err != nil || id == "" {
		return err
	}
	var runStatus string
	var step int
	if err := tx.QueryRow(ctx, `SELECT status, step FROM workflow_runs WHERE id = $1::uuid FOR KEY SHARE`, runID).Scan(&runStatus, &step); err != nil {
		return err
	}
	var (
		host, containerID, status, command string
		accountID                          int64
		generation                         int
		cl                                 cleanup
	)
	err = tx.QueryRow(ctx, `SELECT account_id, host, container_id, generation, cleanup_status, coalesce(cleanup_command_id::text, ''), coalesce(cleanup, '{}')
		FROM containers WHERE id = $1::uuid FOR UPDATE`, id).Scan(&accountID, &host, &containerID, &generation, &status, &command, &cl)
	if err != nil {
		return err
	}
	if status != "queued" || command != c.ID {
		if c.Status != hostclient.CommandSucceeded || status == "" || status == "superseded" {
			return nil
		}
	}

	var rem *runner.RemoveResult
	if res.RunContainer != nil {
		rem = res.RunContainer.Remove
	}
	kept, transcripts := sanitizeCleanupEvidence(rem)
	cl.keep(kept, transcripts)
	say := func(text string) error {
		_, err := tx.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text)
			VALUES ($1::uuid, $2, $3, 'container', $4, $5)`, runID, accountID, at, step, text)
		return err
	}

	switch c.Status {
	case hostclient.CommandSucceeded:
		if rem != nil && rem.AlreadyReplaced {
			if status != "succeeded" {
				cl.end("", at)
				status = "superseded"
			}
			return saveCleanupTx(ctx, tx, id, status, cl)
		}
		cl.end("", at)
		if err := saveCleanupTx(ctx, tx, id, "succeeded", cl); err != nil || status == "succeeded" {
			return err
		}
		// The one the run has now is only removed once the run is over: a run placed again shows it
		// until the next one reports.
		var current bool
		err := tx.QueryRow(ctx, `UPDATE containers SET status = 'removed', detail = $2, updated_at = $3, removed_at = $3
			WHERE id = $1::uuid AND status <> 'removed' AND (NOT current OR $4) RETURNING current`,
			id, kept.Detail, at, isTerminalRunStatus(runStatus)).Scan(&current)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if current {
			if _, err := tx.Exec(ctx, `INSERT INTO run_container_events (run_id, account_id, at, host, container_id, generation, phase, detail)
				VALUES ($1::uuid, $2, $3, $4, $5, $6, 'removed', $7)`,
				runID, accountID, at, host, containerID, generation, kept.Detail); err != nil {
				return err
			}
		}
		msg := fmt.Sprintf("Retired abandoned container %s (generation %d) on %s", containerID, generation, host)
		var notes []string
		if transcripts > 0 {
			notes = append(notes, fmt.Sprintf("%d transcript file%s copied", transcripts, plural(transcripts)))
		}
		if kept.Kept && kept.Dir != "" {
			notes = append(notes, "uncheckpointed work "+kept.Detail)
		}
		if len(notes) > 0 {
			msg += " (" + strings.Join(notes, "; ") + ")"
		}
		return say(msg)

	case hostclient.CommandFailed, hostclient.CommandExpired:
		errMsg := strings.TrimSpace(c.Error)
		if errMsg == "" {
			errMsg = "cleanup command " + c.Status
		}
		errMsg = clip(errMsg, 1000)
		if isNonRetryableCleanupError(rem, errMsg) || cl.Attempts >= cl.MaxAttempts {
			cl.end(errMsg, at)
			if err := saveCleanupTx(ctx, tx, id, "failed", cl); err != nil {
				return err
			}
			return say(fmt.Sprintf("Incomplete cleanup of abandoned container %s (generation %d) on %s after %d attempt%s: %s",
				containerID, generation, host, cl.Attempts, plural(cl.Attempts), errMsg))
		}
		cl.Error, cl.UpdatedAt = errMsg, at
		_, err := tx.Exec(ctx, `UPDATE containers SET cleanup_status = 'pending', cleanup_command_id = NULL, cleanup_at = $2, cleanup = $3 WHERE id = $1::uuid`,
			id, at.Add(cleanupRetryDelay(cl.Attempts)), cl)
		return err
	}
	return nil
}

// sanitizeCleanupEvidence is the work that a removal says it kept and how many transcripts it copied.
func sanitizeCleanupEvidence(rem *runner.RemoveResult) (r recovery, transcripts int) {
	if rem == nil {
		return r, 0
	}
	if rem.RecoveryKept {
		d := strings.TrimSpace(rem.RecoveryDir)
		if d != "" && !strings.HasPrefix(d, "/") && !strings.Contains(d, "..") {
			r.Kept, r.Dir = true, d
		}
		if cleanupSHARe.MatchString(rem.RecoveryHead) {
			r.Head = rem.RecoveryHead
		}
		r.Uncommitted = rem.RecoveryUncommitted
		r.Detail = clip(strings.TrimSpace(rem.RecoveryDetail), 500)
	}
	return r, len(rem.Transcripts)
}

// clip is at most the first n bytes of s, cut at a whole character: Postgres refuses invalid UTF-8.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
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
	if _, err := s.DB.Exec(ctx, `UPDATE containers c SET cleanup_status = 'failed',
			cleanup = cleanup || jsonb_build_object('error', 'host is retired', 'updated_at', $1::timestamptz, 'completed_at', $1::timestamptz)
		FROM hosts h
		WHERE h.name = c.host
		  AND c.cleanup_status = 'pending'
		  AND ($2 = '' OR c.host = $2)
		  AND h.lifecycle = 'retired'`, now, onlyHost); err != nil {
		errs = append(errs, err)
	}

	// 3. Dispatch pending cleanups whose target host holds a live stream and still belongs to the
	//    same account. Draining and archived hosts still receive cleanup when connected so
	//    abandoned guests are retired; retired hosts are excluded above. Dispatch lowest
	//    generation first, one in-flight cleanup per (run_id, host) at a time.
	rows, err := s.DB.Query(ctx, `SELECT c.id::text
		FROM containers c
		JOIN hosts h ON h.name = c.host
		JOIN host_keys hk ON hk.host = c.host AND hk.account_id = c.account_id
		WHERE c.cleanup_status = 'pending'
		  AND c.cleanup_at <= $1
		  AND ($2 = '' OR c.host = $2)
		  AND h.lifecycle <> 'retired'
		  AND h.stream_id IS NOT NULL AND h.last_seen > $1 - interval '1 minute'
		  AND NOT EXISTS (
			SELECT 1 FROM containers q
			WHERE q.run_id = c.run_id AND q.host = c.host AND q.cleanup_status = 'queued'
		  )
		ORDER BY c.generation ASC, (c.cleanup ->> 'created_at')::timestamptz, c.id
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
	rows, err := s.DB.Query(ctx, `SELECT cl.cleanup_command_id::text
		FROM containers cl
		JOIN commands c ON c.id = cl.cleanup_command_id
		WHERE cl.cleanup_status = 'queued'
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
	rows, err = s.DB.Query(ctx, `SELECT cl.cleanup_command_id::text
		FROM containers cl
		JOIN commands c ON c.id = cl.cleanup_command_id
		WHERE cl.cleanup_status = 'queued'
		  AND ($1 = '' OR cl.host = $1)
		  AND c.status IN ('succeeded', 'failed', 'expired')
		ORDER BY (cl.cleanup ->> 'updated_at')::timestamptz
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
	// The run's row keeps out its placement back onto the same host and another generation's cleanup there.
	// What another transaction holds waits for the next pass.
	var (
		runID, host, containerID, runStatus, runHost, runtime string
		generation                                            int
		owned                                                 bool
	)
	err := tx.QueryRow(ctx, `SELECT c.run_id::text, c.host, c.container_id, c.generation, r.status, r.host, r.runtime,
			r.account_id = c.account_id AND EXISTS (SELECT 1 FROM host_keys k WHERE k.host = c.host AND k.account_id = c.account_id)
		FROM containers c JOIN workflow_runs r ON r.id = c.run_id
		WHERE c.id = $1::uuid
		FOR UPDATE OF r SKIP LOCKED`, id).Scan(&runID, &host, &containerID, &generation, &runStatus, &runHost, &runtime, &owned)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var cl cleanup
	err = tx.QueryRow(ctx, `SELECT cleanup FROM containers
		WHERE id = $1::uuid AND cleanup_status = 'pending' AND cleanup_at <= $2
		FOR UPDATE SKIP LOCKED`, id, now).Scan(&cl)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	fail := func(why string) error {
		cl.end(why, now)
		return saveCleanupTx(ctx, tx, id, "failed", cl)
	}
	if !owned {
		return fail("run or host no longer belongs to this account")
	}
	if runtime != "container" {
		return fail("run is not a V2 container run")
	}

	var inFlight bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM containers
			WHERE run_id = $1::uuid AND host = $2 AND cleanup_status = 'queued'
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
			var replaced bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM containers WHERE run_id = $1::uuid AND host = $2 AND current AND generation > $3)`,
				runID, host, generation).Scan(&replaced); err != nil {
				return err
			}
			if !replaced {
				return fail("ambiguous local state: run is currently active on this host at the target generation")
			}
			cl.end("", now)
			return saveCleanupTx(ctx, tx, id, "superseded", cl)
		}
	}

	args, err := json.Marshal(hostclient.RunContainerRemoveArgs{
		RunID:       runID,
		ContainerID: containerID,
		Generation:  &generation,
		Abandoned:   true,
	})
	if err != nil {
		return err
	}
	cmd, err := fleet.EnqueueTx(ctx, tx, host, hostclient.RunContainerRemoveKind, args, cleanupCommandTTL, now)
	if err != nil {
		return err
	}
	cl.Attempts, cl.UpdatedAt = cl.Attempts+1, now
	_, err = tx.Exec(ctx, `UPDATE containers SET cleanup_status = 'queued', cleanup_command_id = $2::uuid, cleanup = $3 WHERE id = $1::uuid`, id, cmd.ID, cl)
	return err
}
