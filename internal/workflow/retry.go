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

const (
	// StartRetryLimit is how many times a failed or expired start is tried again.
	StartRetryLimit = 3
	// RetryWaitLimit is how long past due a start retry may wait, for its host to be ready or for
	// room in its host's queue. Then it is sent if the host is ready and has room (its run kept
	// its reservation). A run that has started no agent goes back in the queue, unspent, if the host
	// is ready without room (roomWait); otherwise the run fails, saying why.
	RetryWaitLimit = 5 * time.Minute
	// ReconnectWaitLimit is how long past due a start retry may wait for its host to reconnect
	// (online, with a connected Paseo daemon) when the run has started no agent. It waits in its
	// place in the queue, its retry unspent, and the run fails only if the host has not reconnected
	// by then. hostwatch alerts through it before 10 minutes have passed: on a host that stops reporting
	// (silent), and on one that keeps reporting with its Paseo daemon disconnected (daemon).
	ReconnectWaitLimit = 60 * time.Minute
	// StartReplaceGrace is how long past due a start retry waits for its host to reconnect before
	// it is re-placed, once, on another connected host with its repository and room
	// (replaceAwayRetry), when nothing has started and no one pinned the run to its host.
	StartReplaceGrace = 5 * time.Minute
)

// retryStart schedules a retry and makes it eligible for the host's capacity queue
// when the backoff has elapsed and the host is ready. The caller holds the queue
// and run locks. A false handled result means the caller should fail the run.
func (e *Engine) retryStart(ctx context.Context, tx pgx.Tx, r run, c fleet.Command, msg, workspaceID string, at time.Time) (handled bool, _ string, _ error) {
	retries, due := r.StartRetries, r.StartRetryAt
	if retries >= StartRetryLimit {
		return false, msg, nil
	}
	if due == nil {
		failedAt := at
		// An offline host cannot report expiry. Count the recovery wait from
		// the command's actual expiry, even after a long server outage.
		if c.Status == hostclient.CommandExpired && c.ExpiresAt.Before(at) {
			failedAt = c.ExpiresAt
		}
		nextAt := failedAt.Add(15 * time.Second * time.Duration(1<<retries))
		text := fmt.Sprintf("Retry %d of %d at %s. %s", retries+1, StartRetryLimit, nextAt.UTC().Format(time.RFC3339), msg)
		if err := e.event(ctx, tx, r, "start_retry", nil, nil, text); err != nil {
			return true, msg, err
		}
		_, err := tx.Exec(ctx, "UPDATE workflow_runs SET error=$2, start_retry_at=$3, updated_at=$4, workspace_id=$5 WHERE id=$1", r.ID, msg, nextAt, at, workspaceID)
		return true, msg, err
	}
	if at.Before(*due) {
		return true, msg, nil
	}
	// Nothing has started: a run that may not use its burst devbox retries on its own host.
	if left, hold, err := e.offDevbox(ctx, tx, r); err != nil || left || hold != "" {
		return true, msg, err
	}
	overdue := !at.Before(due.Add(RetryWaitLimit))
	ready, err := retryHostReady(ctx, tx, r.Host, at)
	if overdue && errors.Is(err, pgx.ErrNoRows) {
		ready, err = false, nil // a host that is gone cannot take it: fail the run below
	}
	if err != nil {
		return true, msg, err
	}
	passed := ""
	if !ready {
		var moved run
		var ok bool
		if moved, ok, passed, err = e.replaceAwayRetry(ctx, tx, r, *due, at); err != nil {
			return true, msg, err
		}
		if ok {
			// Due now on its new host, which is ready: the same retry, sent or queued there.
			return e.retryStart(ctx, tx, moved, c, msg, workspaceID, at)
		}
	}
	if !ready && (overdue || r.ReconnectWaitDueAt != nil) {
		// A host that comes and goes (a laptop) and is away has not failed the run: it sleeps. The
		// retry waits, unspent, however long: it is due again now, so once the host is back and
		// reporting it has the whole RetryWaitLimit for room, as a fresh retry has.
		away, err := e.hostAway(ctx, tx, r.Host)
		if err != nil {
			return true, msg, err
		}
		if away != "" {
			_, err := tx.Exec(ctx, `UPDATE workflow_runs SET start_retry_queued=false, queue_reason='', start_retry_at=$2
				WHERE id=$1`, r.ID, at)
			return true, msg, err
		}
		waiting, failure, err := reconnectWait(ctx, tx, r, *due, at, msg, passed)
		if err != nil || waiting {
			return true, msg, err
		}
		if failure != "" {
			return false, failure, nil
		}
	}
	if ready && r.skipsQueue() {
		// Started by hand or immediate, ahead of the queue and whatever the load: its retry is too.
		why, admitReason, priorityReason := "started by hand: retrying ahead of the queue", "started by hand", PriorityReasonStartedByHand
		if !r.StartedByHand {
			why, admitReason, priorityReason = "immediate priority retry, ahead of the queue", "immediate priority", PriorityReasonImmediate
		}
		// The retry already holds its place, even below a reserve. Leave it
		// due for the next pass if we cannot claim the build it needs yet.
		capacity, err := e.admissionCapacity(ctx, tx, r.Host, r.WorkflowID)
		if err != nil {
			return true, msg, err
		}
		k := r.candidate(at)
		if capacity.waitsForSetup(k) {
			return true, msg, nil
		}
		r.yieldSetup = capacity.needsSetupMemory(k, true)
		_, err = e.dequeueRetry(ctx, tx, r, "retry", why, admitReason, priorityReason)
		return true, msg, err
	}
	if overdue {
		// The retry has waited RetryWaitLimit past its time. Send it if the host is ready and
		// has room (its own reservation was kept). Ready without room, a run that has started no
		// agent goes back in the queue at its place (roomWait); otherwise fail the run saying why:
		// it must not start beyond the host's capacity.
		var why, admitReason string
		if ready {
			rk, rkErr := runQueueRankTx(ctx, tx, r.ID)
			if rkErr != nil {
				return true, msg, rkErr
			}
			if why, admitReason, r.yieldSetup, err = e.roomDecision(ctx, tx, r.Host, r.ID, r.WorkflowID, r.Repo, r.estimate(), rk.Tier); err != nil {
				return true, msg, err
			}
			if why == "" {
				_, err := e.dequeueRetry(ctx, tx, r, "retry", r.Host+" has room for the retry ("+admitReason+")", admitReason, rk.Reason)
				return true, msg, err
			}
			if r.nothingRan() {
				return true, msg, e.roomWait(ctx, tx, r, at, why)
			}
			why = r.Host + " still had no room (" + why + ")"
		} else if why, err = retryHostNotReady(ctx, tx, r.Host); err != nil {
			return true, msg, err
		}
		return false, fmt.Sprintf("Start retry %d of %d was due at %s, but %s %s after it was due. Last start error: %s",
			retries+1, StartRetryLimit, due.UTC().Format(time.RFC3339), why, waitLimitWords(), msg), nil
	}
	// Preserve the run's original place in the queue when it becomes eligible again. A retry that
	// waited in the queue for its host to reconnect stays there, and loses that reason.
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET start_retry_queued=$2, queue_reason=''
		WHERE id=$1 AND (start_retry_queued IS DISTINCT FROM $2 OR $2 AND starts_with(queue_reason, $3))`, r.ID, ready, reconnectReason(r.Host))
	return true, msg, err
}

// nothingRan says whether r has started no agent: no project finder and no orchestrator.
func (r run) nothingRan() bool { return r.ProjectAgent == "" && r.Orchestrator == "" }

// roomEvent is the kind of the event that says a start retry went back in the queue for room.
const roomEvent = "start_retry_room_wait"

// roomWait puts r's overdue start retry back in its host's queue, when its host is ready but has
// no room (why, the queue's reason) and r has started no agent: nothing has run, so the run must
// not fail for a busy host and have to be filed again by hand (2026-12-02). It goes back at its
// original place (the queue orders it by when the run was made), unspent, and due again at: the
// queue sends it when room returns, and should the host still be full RetryWaitLimit from now,
// reconciliation puts it back again, however long that takes. The first time, it says so.
func (e *Engine) roomWait(ctx context.Context, tx pgx.Tx, r run, at time.Time, why string) error {
	var last string
	err := tx.QueryRow(ctx, "SELECT kind FROM workflow_run_events WHERE run_id=$1 ORDER BY id DESC LIMIT 1", r.ID).Scan(&last)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if last != roomEvent {
		text := fmt.Sprintf("Retry %d of %d is waiting in the queue for room on %s: nothing has run yet, so it waits rather than fail. It starts when %s has room.",
			r.StartRetries+1, StartRetryLimit, r.Host, r.Host)
		if err := e.event(ctx, tx, r, roomEvent, nil, nil, text); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET start_retry_queued=true, queue_reason=$3, start_retry_at=$2, updated_at=$2
		WHERE id=$1`, r.ID, at, why)
	return err
}

// reconnectReason is the queue reason of a start retry waiting for host to reconnect.
func reconnectReason(host string) string { return "waiting for " + host + " to reconnect" }

// reconnectWait keeps r's due start retry waiting for its host to reconnect, when the host is not
// ready only because it is offline or its Paseo daemon is not connected (a dropped daemon link) and
// r has started no agent: nothing has run, so the run should not fail on a short outage and have
// to be filed again by hand. The retry waits in the queue at its original place (the queue orders
// it by when the run was made), saying why, and unspent: it is due again now, so once the host is
// back it has the whole RetryWaitLimit for room, as a fresh retry has. The wait is counted from
// when the retry was first due (reconnect_wait_due_at), and once ReconnectWaitLimit has passed
// the run fails, saying why (failure). passed, when not empty, says which hosts with room now the retry
// was kept from, and is said too. waiting is false and failure empty when it does not apply.
func reconnectWait(ctx context.Context, tx pgx.Tx, r run, due, at time.Time, msg, passed string) (waiting bool, failure string, _ error) {
	if !r.nothingRan() {
		return false, "", nil
	}
	if reconnecting, err := hostReconnecting(ctx, tx, r.Host); err != nil || !reconnecting {
		return false, "", err
	}
	since := due
	if r.ReconnectWaitDueAt != nil {
		since = *r.ReconnectWaitDueAt
	}
	if !at.Before(since.Add(ReconnectWaitLimit)) {
		why, err := retryHostNotReady(ctx, tx, r.Host)
		return false, fmt.Sprintf("Start retry %d of %d was due at %s, but %s %d minutes after it was due. Last start error: %s",
			r.StartRetries+1, StartRetryLimit, since.UTC().Format(time.RFC3339), why, int(ReconnectWaitLimit.Minutes()), msg), err
	}
	why := reconnectReason(r.Host)
	if passed != "" {
		why += "; it stays there: " + passed
	}
	_, err := tx.Exec(ctx, `UPDATE workflow_runs SET start_retry_queued=true, queue_reason=$3, start_retry_at=$2,
		reconnect_wait_due_at=coalesce(reconnect_wait_due_at, $4) WHERE id=$1`, r.ID, at, why, since)
	return err == nil, "", err
}

// hostReconnecting says whether host is away only until it reconnects: offline, or its Paseo daemon
// not connected, while not draining, archived or lacking retry keys. An unknown host is not.
func hostReconnecting(ctx context.Context, tx pgx.Tx, host string) (bool, error) {
	var reconnecting bool
	err := tx.QueryRow(ctx, `SELECT NOT h.draining AND h.archived_at IS NULL AND 'start_retry_keys' = ANY (h.features) AND NOT (coalesce(s.online, false) AND coalesce(s.connected, false))
		FROM hosts h LEFT JOIN host_status s USING (name) WHERE h.name=$1`, host).Scan(&reconnecting)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return reconnecting, err
}

// awayRetrySince is when r's start retry, due at due, was first due.
func awayRetrySince(r run, due time.Time) time.Time {
	if r.ReconnectWaitDueAt != nil {
		return *r.ReconnectWaitDueAt
	}
	return due
}

// awayRetryMayMove says whether replaceAwayRetry looks for another host for r at at: see there.
func (e *Engine) awayRetryMayMove(ctx context.Context, tx pgx.Tx, r run, at time.Time) (bool, error) {
	if r.StartRetryAt == nil || !r.nothingRan() || r.WorkspaceID != "" || r.pinned() || r.Runtime == RuntimeContainer {
		return false, nil
	}
	if at.Before(awayRetrySince(r, *r.StartRetryAt).Add(StartReplaceGrace)) {
		return false, nil
	}
	if away, err := hostReconnecting(ctx, tx, r.Host); err != nil || !away {
		return false, err
	}
	var replaced bool
	err := tx.QueryRow(ctx, "SELECT replaced_at IS NOT NULL FROM workflow_runs WHERE id = $1", r.ID).Scan(&replaced)
	return !replaced, err
}

// replaceAwayRetry re-places r's due start retry, once, on another host, when r's host is away
// (offline, or its Paseo daemon not connected, as reconnectWait waits for) and StartReplaceGrace has
// passed since the retry was first due: a daemon that stopped talking to Intelligence otherwise held
// every run made meanwhile for ReconnectWaitLimit and then failed it, while another host with the
// same repository was connected and idle. Only a run that has started nothing (no agent and no
// workspace), was never re-placed (replaced_at), and is not on a host someone named (pinned) moves, and only to a host that is ready for a retry, reports the
// run's repository and has room, now and usually, or as often as r's host (withUsualRoom, read by
// CommandUpdated). The move goes through moveRunHost (kind replace), with its reason in workflow_run_host_moves and the run's events. The caller holds r.Host's queue lock and r's
// row; another host's queue lock is only tried, never waited for (lock order is by name), so a
// busy one is left for the next pass. ok says it moved; moved is r as it is now, due at at. When it did not,
// passed says which hosts with room now it was kept from, as they usually lack it.
func (e *Engine) replaceAwayRetry(ctx context.Context, tx pgx.Tx, r run, due, at time.Time) (moved run, ok bool, passed string, _ error) {
	if may, err := e.awayRetryMayMove(ctx, tx, r, at); err != nil || !may {
		return r, false, "", err
	}
	since := awayRetrySince(r, due)
	repos, err := runPlacementRepos(ctx, tx, r)
	if err != nil || len(repos) == 0 {
		return r, false, "", err // a finder run with no repository yet: leave it to its host
	}
	hosts, err := e.eligibleHosts(ctx, tx, r.work(repos))
	if err != nil {
		return r, false, "", err
	}
	needs := runModelNeeds(r)
	others := slices.DeleteFunc(hosts, func(h string) bool { return h == r.Host })
	if others, err = capableHosts(ctx, tx, others, needs); err != nil || len(others) == 0 {
		return r, false, "", err
	}
	if others, err = e.filterDevboxLifetime(ctx, tx, others, r.Account, r.WorkflowID, at); err != nil {
		return r, false, "", err
	}
	read := usualFrom(ctx)
	if read == nil {
		return r, false, "", nil // it may move only since its caller looked: the next pass has the usual room
	}
	var candidates, kept []string // kept: ready, but no host to move to
	for _, h := range others {
		ready, err := retryHostReady(ctx, tx, h, at)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !ready {
			continue
		}
		if err != nil {
			return r, false, "", err
		}
		if read.lacking[h] != "" {
			kept = append(kept, h)
			continue
		}
		locked, err := tryLockQueue(ctx, tx, h)
		if err != nil {
			return r, false, "", err
		}
		if locked {
			candidates = append(candidates, h)
		}
	}
	if len(candidates) == 0 && len(kept) == 0 {
		return r, false, "", nil
	}
	priority := r.Priority
	if r.StartedByHand {
		priority = PriorityImmediate
	}
	rk, err := runQueueRankTx(ctx, tx, r.ID)
	if err != nil {
		return r, false, "", err
	}
	ask := r.asks(repoRef{r.Host, r.Repo}, r.ProjectSelected, priority, rk.Tier)
	to, room, err := e.mostRoom(ctx, tx, candidates, r.Def.Host, ask)
	if err != nil {
		return r, false, "", err
	}
	if to == "" {
		passed, err = e.passedOver(ctx, tx, read, kept, ask)
		return r, false, passed, err
	}
	why, err := retryHostNotReady(ctx, tx, r.Host)
	if err != nil {
		return r, false, "", err
	}
	why = strings.Replace(why, " was still ", " was ", 1)
	reason := fmt.Sprintf("%s %d minutes after its start retry was due; %s is connected, reports %s and has room (%s)",
		why, int(at.Sub(since).Minutes()), to, strings.Join(repoDirs(repos), " and "), room)
	if err := e.moveRunHost(ctx, tx, r, to, "replace", reason); err != nil {
		return r, false, "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET start_retry_at = $2, start_retry_queued = false, reconnect_wait_due_at = NULL
		WHERE id = $1`, r.ID, at); err != nil {
		return r, false, "", err
	}
	moved, err = scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", r.ID))
	return moved, err == nil, "", err
}

// A draining or archived host takes no retries, nor does a burst devbox before it is ready, and an intermittent host is ready only while available at at
// (host_availability), so a retry does not go to a draining devbox or a laptop on a dark wake.
func retryHostReady(ctx context.Context, tx pgx.Tx, host string, at time.Time) (bool, error) {
	var ready bool
	err := tx.QueryRow(ctx, `SELECT NOT h.draining AND h.archived_at IS NULL AND host_availability(h, $2) <> 'provisioning'
			AND CASE WHEN h.intermittent THEN host_availability(h, $2) = 'available' ELSE s.online END
			AND s.connected AND 'start_retry_keys' = ANY (h.features)
		FROM host_status s JOIN hosts h USING (name) WHERE name=$1`, host, at).Scan(&ready)
	return ready, err
}

// retryHostNotReady says why host cannot take a retry now, for an error: "host-1 was draining",
// "host-1 was still offline", "host-1's Paseo daemon was still not connected", or "host-1 still
// did not support retry keys".
func retryHostNotReady(ctx context.Context, tx pgx.Tx, host string) (string, error) {
	var archived, draining, online, connected, keys bool
	err := tx.QueryRow(ctx, `SELECT h.archived_at IS NOT NULL, h.draining, coalesce(s.online, false), coalesce(s.connected, false), 'start_retry_keys' = ANY (h.features)
		FROM hosts h LEFT JOIN host_status s USING (name) WHERE h.name=$1`, host).Scan(&archived, &draining, &online, &connected, &keys)
	if errors.Is(err, pgx.ErrNoRows) {
		return host + " was still unknown", nil
	}
	switch {
	case err != nil:
		return "", err
	case archived:
		return host + " was archived", nil
	case draining:
		return host + " was draining", nil
	case !online:
		return host + " was still offline", nil
	case !connected:
		return host + "'s Paseo daemon was still not connected", nil
	case !keys:
		return host + " still did not support retry keys (update its host client)", nil
	}
	return host + " was still not ready", nil
}

func waitLimitWords() string {
	return fmt.Sprintf("%d minutes", int(RetryWaitLimit.Minutes()))
}

// dequeueRetry runs only after the priority queue admits r (or an overdue retry finds room), or
// when r skips the queue (by hand or immediate priority); why says which. Lock the old command so a late success either wins before
// admission or is superseded by this delivery.
func (e *Engine) dequeueRetry(ctx context.Context, tx pgx.Tx, r run, stage, why, admitReason, priorityReason string) (bool, error) {
	var started bool
	terminal, err := e.startAttempt(ctx, tx, r, func(start pgx.Tx) error {
		var err error
		started, err = e.launchRetry(ctx, start, r, stage, why, admitReason, priorityReason)
		return err
	})
	return started || terminal, err
}

func isWorktreeCreateFailure(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	return strings.Contains(lower, "git worktree add") ||
		(strings.Contains(lower, "worktree") && strings.Contains(lower, "already exists")) ||
		(strings.Contains(lower, "git command failed") && strings.Contains(lower, "already exists"))
}

func (e *Engine) launchRetry(ctx context.Context, tx pgx.Tx, r run, stage, why, admitReason, priorityReason string) (bool, error) {
	var previous fleet.Command
	err := tx.QueryRow(ctx, `SELECT c.id::text, c.kind, c.status, c.error, c.idempotency_key
		FROM commands c JOIN workflow_runs r ON r.pending_command=c.id
		WHERE r.id=$1 AND c.status IN ('failed','expired') FOR UPDATE OF c`, r.ID).
		Scan(&previous.ID, &previous.Kind, &previous.Status, &previous.Error, &previous.IdempotencyKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // reconciliation handles a result that won the race
	}
	if err != nil {
		return false, err
	}
	if err := checkWorkflowProviders(ctx, tx, r.Def, r.Status == FindingProject); err != nil {
		return false, err
	}
	// If git worktree add itself failed (no workspace created), give the retry a fresh branch,
	// worktree slug and creation key so Paseo neither replays the cached failed creation nor
	// collides with a leftover directory or branch.
	freshWorktree := r.Status == StartingOrchestrator &&
		previous.Kind == hostclient.CreateWorkspaceKind &&
		previous.Status == hostclient.CommandFailed &&
		r.WorkspaceID == "" &&
		r.Repo != "" &&
		isWorktreeCreateFailure(previous.Error)
	if freshWorktree {
		r.Branch = retryBranch(r.ID, r.Name, r.Title, r.StartRetries+1)
	}
	// Reuse Paseo's creation key, but give this delivery a new ID: the host caches completed
	// deliveries, including failures.
	var args json.RawMessage
	if r.Status == FindingProject {
		args, err = e.projectStartArgs(ctx, tx, r)
	} else {
		args, err = e.orchestratorStartArgs(ctx, tx, r)
	}
	if err != nil {
		return false, err
	}
	at := e.Now()
	next, err := fleet.EnqueueTx(ctx, tx, r.Host, previous.Kind, args, commandTTL, at)
	if err != nil {
		return false, credentialRefusal(err)
	}
	if !freshWorktree {
		key := previous.IdempotencyKey
		if key == "" {
			key = previous.ID
		}
		if _, err := tx.Exec(ctx, "UPDATE commands SET idempotency_key=$2 WHERE id=$1", next.ID, key); err != nil {
			return false, err
		}
	}
	if err := e.carriedByStart(ctx, tx, r, next.ID); err != nil {
		return false, err
	}
	if err := e.recordDequeue(ctx, tx, r, stage, why, admitReason, priorityReason); err != nil {
		return false, err
	}
	if err := e.event(ctx, tx, r, "start_retry_sent", nil, nil, fmt.Sprintf("Retry %d of %d", r.StartRetries+1, StartRetryLimit)); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET pending_command=$2, launch_command=$2, launched_at=$3, branch=$4,
		start_retries=start_retries+1, start_retry_at=NULL, start_retry_queued=false, reconnect_wait_due_at=NULL,
		project_command=CASE WHEN status='finding_project' THEN $2 ELSE project_command END, updated_at=$3 WHERE id=$1`, r.ID, next.ID, at, r.Branch)
	return err == nil, err
}

// RetryStarts reconciles finished startup commands, including results missed during a
// server restart and expiries with no host update. PostgreSQL holds all retry state.
// Delivery goes through the existing fleet command queue and its host reconnect path.
func (e *Engine) RetryStarts(ctx context.Context) error {
	at := e.Now()
	rows, err := e.p.Query(ctx, `SELECT r.pending_command::text FROM workflow_runs r JOIN commands c ON c.id=r.pending_command
 WHERE r.runtime='paseo' AND (r.status IN ('finding_project','starting') OR c.kind='continue_email')
 AND (c.status IN ('failed','expired','succeeded') OR c.expires_at <= $1)
 ORDER BY r.created_at, r.id`, at)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	// A host with no stream never calls Claim. Use the same fleet transition
	// before reconciling its overdue startup commands.
	if err := e.reg.ExpireCommands(ctx, ids, at); err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := e.CommandUpdated(ctx, id); err != nil {
			failures = append(failures, fmt.Errorf("command %s: %w", id, err))
		}
	}
	if len(ids) > 0 {
		// Failed attempts can release room, and due retries can join the queue.
		// Use the same admission path as resource updates and the queue worker.
		failures = append(failures, e.StartQueued(ctx))
	}
	if err := e.SendFailureAlerts(ctx); err != nil {
		failures = append(failures, fmt.Errorf("failure alerts: %w", err))
	}
	// The worker logs the aggregate, including every bad command's ID, after all
	// other runs have been reconciled. One corrupt run cannot starve the queue.
	return errors.Join(failures...)
}

const (
	startRetriesEvery         = 5 * time.Second
	startRetriesFallbackEvery = 30 * time.Second
)

// RunStartRetries stops with the server. More than one instance may safely run it.
// When e.Changes is wired it wakes immediately on command/stream/resource/run events
// and keeps a slower fallback ticker for safety.
func (e *Engine) RunStartRetries(ctx context.Context) {
	every := startRetriesEvery
	var wake <-chan struct{}
	if e.Changes != nil {
		every = startRetriesFallbackEvery
		var stop func()
		wake, stop = e.Changes.SubscribeMulti(
			[]string{fleet.StartRetriesTopic(), fleet.WorkflowMapTopic()},
			[]string{"command:", "stream:", "hostres:", "wfrun:"},
		)
		defer stop()
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if err := e.RetryStarts(ctx); err != nil && ctx.Err() == nil {
			log.Printf("workflow start retries: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
		}
	}
}

// RunStallWatchdog bounds each pass and coordinates through row locks in Postgres. Each pass
// checks V1 runs (ReconcileStalls), then V2 container runs (ReconcileContainerStalls), then
// moves V2 runs into and out of their gateway and quota waits (ReconcileContainerWaits), decides
// sign-off reviews whose change was read unheard (ReconcileSignoffReviews), alerts Zach of asks
// that the agent which started the run left unanswered (SendAgentAskAlerts), tells bots of their runs'
// long waits for room (TellLongWaits), tells whoever asked for
// a proposal or permission of its decision (TellAskers), ends sign-off holds that are over
// (ReconcileHolds) and pushes sign-off digests (SendSignoffDigests) and the morning list of ended runs (SendEndedRunDigests), settles uncertain lands by what their branch
// has (SettleUncertainLands), then gives free land leases to waiting land requests and follows
// lands that finished unheard (ReconcileLand), and records agent stops no host answered
// (ReconcileAgentStops) and settles fixed actions whose host was not heard (ReconcileFixedActions). Last it plans the
// merge queue's trains (ReconcileMergeQueue), and deletes the change bundles that are over (SweepChangeBundles) and
// the saved work of moved runs that nothing collected in time (SweepHandovers).
func (e *Engine) RunStallWatchdog(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	runStallWatchdog(ctx, tick.C, func(ctx context.Context) error {
		return errors.Join(e.ReconcileStalls(ctx), e.ReconcileContainerStalls(ctx), e.ReconcileContainerWaits(ctx),
			e.ReconcileSignoffReviews(ctx), e.ReconcileDirectRuns(ctx), e.ReconcileBotWaitFallbacks(ctx), e.SendAgentAskAlerts(ctx), e.TellLongWaits(ctx), e.TellAskers(ctx), e.WakePrimaryBotForAdvice(ctx), e.ReconcileHolds(ctx), e.SendSignoffDigests(ctx), e.SendEndedRunDigests(ctx), e.SettleUncertainLands(ctx), e.ReconcileLand(ctx),
			e.ReconcileAgentStops(ctx), e.ReconcileFixedActions(ctx), e.ReconcileMergeQueue(ctx), e.SweepChangeBundles(ctx), e.SweepHandovers(ctx))
	})
}

func runStallWatchdog(ctx context.Context, ticks <-chan time.Time, reconcile func(context.Context) error) {
	for {
		bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := reconcile(bounded)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("workflow stall watchdog: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// startCheckRetryEvery is how often a dependent run waiting on its host retries its start-time
// validation: the first start retry's backoff. The queue worker (QueueEvery) tries it once due.
const startCheckRetryEvery = 15 * time.Second

// startCheckWait keeps dependent run r, released but refused at start-time validation only for a
// host state that fixes itself (reason: the host reports no repositories at all, or a Git outline
// read did not come back), waiting on its dependencies, as a start retry waits: it is tried again
// every startCheckRetryEvery, says why it waits (its error), and the runs that depend on it keep
// waiting too. While the host is offline or its Paseo daemon is not connected, fail calls failStart
// once ReconnectWaitLimit has passed since the check first failed that way
// (start_check_wait_since), as reconnectWait bounds a start retry; while it is ready, once
// RetryWaitLimit has passed since this wait first saw it ready again (start_check_ready_since), so
// a host back from a long time away has the whole RetryWaitLimit, as a fresh start retry has. The caller holds
// the queue lock and r's row lock.
func (e *Engine) startCheckWait(ctx context.Context, tx pgx.Tx, r run, reason string, fail func(string) error) error {
	now := e.Now()
	var since, readySince *time.Time
	var connected bool
	err := tx.QueryRow(ctx, `SELECT r.start_check_wait_since, r.start_check_ready_since,
		coalesce((SELECT s.online AND s.connected FROM host_status s WHERE s.name = r.host), false)
		FROM workflow_runs r WHERE r.id = $1`, r.ID).Scan(&since, &readySince, &connected)
	if err != nil {
		return err
	}
	first := now
	if since != nil {
		first = *since
	}
	// Away (offline, or its daemon not connected), the host has ReconnectWaitLimit from the first
	// refusal, however often it comes and goes. Ready, it has the whole RetryWaitLimit from when
	// this wait first saw it ready again, as a start retry has once its host reconnects.
	from, limit, after := first, ReconnectWaitLimit, "it was first checked"
	var ready *time.Time // start_check_ready_since: NULL while the host is away
	if connected {
		from, limit = now, RetryWaitLimit
		if readySince != nil {
			from = *readySince
		}
		ready = &from
		if from.After(first) {
			after = r.Host + " was ready again"
		}
	}
	if !now.Before(from.Add(limit)) {
		return fail(fmt.Sprintf("start-time validation failed: %s; it was still so %d minutes after %s at %s",
			reason, int(limit.Minutes()), after, from.UTC().Format(time.RFC3339)))
	}
	deadline := from.Add(limit)
	msg := fmt.Sprintf("Start-time validation will retry until %s: %s", deadline.UTC().Format(time.RFC3339), reason)
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = $2, error = $3, queue_reason = '',
		start_check_wait_since = $4, start_check_retry_at = $5, start_check_ready_since = $7, updated_at = $6 WHERE id = $1`,
		r.ID, WaitingDependency, msg, first, now.Add(startCheckRetryEvery), now, ready); err != nil {
		return err
	}
	if since == nil || r.Status != WaitingDependency {
		r.Status = WaitingDependency
		if err := e.event(ctx, tx, r, "start_check_retry", nil, nil, msg); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
	return err
}
