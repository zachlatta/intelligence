package workflow

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// How a V1 run's work leaves a burst devbox (docs/architecture.md; the host's side is
// internal/hostclient/handover.go). The box is asked to save the run's branch (SaveDevboxWork) and
// stores it here as a git bundle (StoreHandover), sealed in run_handover_chunks. Only then does the
// run go home (EvacuateFromDevbox), where its worktree starts from the bundle (handoverForStart).
// The bundle is deleted once the home host confirms its worktree has the branch's head
// (collectHandover). Nothing is pushed to any remote, and no run starts from the default branch in
// place of work that was saved or should have been.

const (
	handoverChunk = 1 << 20
	// handoverRetryAfter is how long after a failed save the box is asked again.
	handoverRetryAfter = 15 * time.Second
	// handoverKeep is how long a run's saved work is kept after the run ended without it.
	handoverKeep = 7 * 24 * time.Hour
	// handoverAbandoned is how long an upload may take before what arrived of it is deleted.
	handoverAbandoned = time.Hour
)

// What the server says of a bundle beside its bytes.
const (
	HandoverBranchHeader = "X-Handover-Branch"
	HandoverHeadHeader   = "X-Handover-Head"
	HandoverSumHeader    = "X-Handover-Sha256"
)

// ErrHandoverTooLarge refuses a bundle over the limit.
var ErrHandoverTooLarge = errors.New("the run's branch is over the size limit of what can be moved off a devbox")

// SaveRequest asks for run RunID's work on Host, a burst devbox, to be saved: by Deadline at the
// box's teardown. Without one the run is leaving the box since Since, which stays up meanwhile: it has
// devboxSaveTime from the first save asked for since then, and before that no limit but the box's end.
type SaveRequest struct {
	Account                          int64
	RunID, Host, WorkspaceID, Branch string
	Since, Deadline                  time.Time
}

// SaveState is how far a run's save is. Saved: the run may go home. Failed says why it was not
// saved in time, and where the work is.
type SaveState struct {
	Saved  bool
	Failed string
}

// SaveDevboxWork has the run's devbox save its branch on the server, and asks again after a failure
// until its time (SaveRequest) is over. Callers run it on every pass until it is Saved or Failed. A box
// whose client cannot do it yet is asked for nothing (above all not to push): the run waits for its
// update, saying so once, until a teardown's deadline.
func SaveDevboxWork(ctx context.Context, tx pgx.Tx, req SaveRequest, now time.Time) (SaveState, error) {
	var err error
	if req.WorkspaceID, err = workspaceOnBox(ctx, tx, req.Host, req.WorkspaceID, req.Branch); err != nil {
		return SaveState{}, err
	}
	if req.Branch == "" || req.WorkspaceID == "" {
		return SaveState{Saved: true}, nil // no branch, or nothing ran on it here yet
	}
	var ready bool
	deadline, first := req.Deadline, now
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT 'run_handovers' = ANY (features) FROM hosts WHERE name = $1), false),
		coalesce((SELECT min(created_at) FROM commands WHERE host = $1 AND kind = $2 AND args->>'runId' = $3 AND created_at >= $4), $5)`,
		req.Host, hostclient.DevboxSaveBranchKind, req.RunID, req.Since, now).Scan(&ready, &first); err != nil {
		return SaveState{}, err
	}
	if deadline.IsZero() && ready {
		deadline = first.Add(devboxSaveTime)
	}
	late := !deadline.IsZero() && !now.Before(deadline)
	// The teardown and a missing login's return may both ask: one at a time.
	var mine, saved bool
	if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('run handover ' || $1, 0))", req.RunID).Scan(&mine); err != nil {
		return SaveState{}, err
	}
	if !mine && !late {
		return SaveState{}, nil
	}
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM run_handovers WHERE run_id = $1 AND from_host = $2 AND "+handoverOpen+")",
		req.RunID, req.Host).Scan(&saved); err != nil || saved {
		return SaveState{Saved: saved}, err
	}

	var id, status, cmdErr string
	var created, expires time.Time
	var finished *time.Time
	var result []byte
	var attempts int
	err = tx.QueryRow(ctx, `SELECT id::text, status, error, created_at, expires_at, finished_at, result, count(*) OVER ()
		FROM commands WHERE host = $1 AND kind = $2 AND args->>'runId' = $3 AND (created_at >= $4 OR status IN ('queued', 'sent', 'running'))
		ORDER BY created_at DESC, id LIMIT 1`,
		req.Host, hostclient.DevboxSaveBranchKind, req.RunID, req.Since).Scan(&id, &status, &cmdErr, &created, &expires, &finished, &result, &attempts)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return SaveState{}, err
	}
	unfinished := status == hostclient.CommandQueued || status == hostclient.CommandSent || status == hostclient.CommandRunning
	if unfinished && !late && now.Before(expires) {
		return SaveState{}, nil
	}
	if unfinished {
		cmdErr, finished = "the devbox did not answer in time", &now
		if _, err := tx.Exec(ctx, "UPDATE commands SET status = 'expired', error = $2, finished_at = $3 WHERE id = $1", id, cmdErr, now); err != nil {
			return SaveState{}, err
		}
	} else if status == hostclient.CommandSucceeded {
		cmdErr = "the devbox said it was saved, but it is not here"
	}

	if late {
		if status != hostclient.CommandFailed { // an earlier attempt may have said more than the one that hung
			var saidErr string
			var said []byte
			err := tx.QueryRow(ctx, `SELECT error, result FROM commands WHERE host = $1 AND kind = $2 AND args->>'runId' = $3 AND status = 'failed'
				AND created_at >= $4 ORDER BY created_at DESC LIMIT 1`, req.Host, hostclient.DevboxSaveBranchKind, req.RunID, req.Since).Scan(&saidErr, &said)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return SaveState{}, err
			}
			if err == nil {
				cmdErr, result = saidErr, said
			}
		}
		why := oneLine(cmdErr)
		if id == "" && !ready {
			why = "its host client is older than the server and did not update in time"
		} else if id == "" {
			why = "there was no time left to ask"
		}
		return SaveState{Failed: fmt.Sprintf("its work could not be saved from %s (%s). %s", req.Host, why, unsavedWork(req, result))}, nil
	}
	if !ready {
		text := fmt.Sprintf("Waiting for %s's host client to update: this version cannot hand this run's work to Intelligence yet. %s "+
			"The run waits for the update, with the end of that devbox as its only limit; nothing is pushed to any remote.", req.Host, unsavedWork(req, nil))
		return SaveState{}, eventOnce(ctx, tx, req, "devbox_save", text, now)
	}
	if id != "" {
		text := fmt.Sprintf("Attempt %d to save this run's work from %s failed: %s. Trying again until %s; nothing is pushed to any remote.",
			attempts, req.Host, oneLine(cmdErr), deadline.UTC().Format(time.RFC3339))
		if err := eventOnce(ctx, tx, req, "devbox_save", text, now); err != nil {
			return SaveState{}, err
		}
		if finished != nil && now.Before(finished.Add(handoverRetryAfter)) {
			return SaveState{}, nil
		}
	}
	args, err := json.Marshal(hostclient.DevboxSaveBranchArgs{RunID: req.RunID, WorkspaceID: req.WorkspaceID, Branch: req.Branch})
	if err != nil {
		return SaveState{}, err
	}
	// Half of what is left, so an attempt that hangs leaves time for another.
	left := deadline.Sub(now)
	ttl := min(max(left/2, min(left, time.Minute)), 5*time.Minute)
	_, err = fleet.EnqueueTx(ctx, tx, req.Host, hostclient.DevboxSaveBranchKind, args, ttl, now)
	return SaveState{}, err
}

// workspaceOnBox is the workspace on host that has a run's work: the run's own, or, when its agent there
// was lost (loseOrchestrator) and no other has started, the one that the host reports on its branch.
func workspaceOnBox(ctx context.Context, tx pgx.Tx, host, workspace, branch string) (string, error) {
	if workspace != "" || branch == "" {
		return workspace, nil
	}
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT id FROM workspaces WHERE host = $1 AND branch = $2 ORDER BY activity_at DESC NULLS LAST, id LIMIT 1), '')`,
		host, branch).Scan(&workspace)
	return workspace, err
}

// unsavedWork says where the work is that never left its devbox, from its last attempt's result.
func unsavedWork(req SaveRequest, result []byte) string {
	at := ""
	var res hostclient.CommandResult
	if json.Unmarshal(result, &res) == nil && commitRe.MatchString(res.HandoverHead) {
		at = fmt.Sprintf(" at commit %.12s", res.HandoverHead)
	}
	return fmt.Sprintf("It is only on %s, in the run's worktree on branch %s%s, and goes when that devbox is deleted.", req.Host, req.Branch, at)
}

func eventOnce(ctx context.Context, tx pgx.Tx, req SaveRequest, kind, text string, now time.Time) error {
	tag, err := tx.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, text)
		SELECT $1, $2, $3, $4, $5 WHERE NOT EXISTS (SELECT 1 FROM workflow_run_events WHERE run_id = $1 AND kind = $4 AND text = $5)`,
		req.RunID, req.Account, now, kind, text)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(req.RunID))
	return err
}

// handoverOpen is a run_handovers row whose bundle is here and not yet at home.
const handoverOpen = "stored_at IS NOT NULL AND collected_at IS NULL AND dropped_at IS NULL"

// SavedWorkWaits says whether run r (workflow_runs) has saved work that no home has collected yet.
// Only a permanent host may read it, so the run goes to no other burst devbox before that.
const SavedWorkWaits = "EXISTS (SELECT 1 FROM run_handovers h WHERE h.run_id = r.id AND h.head <> '' AND " + handoverOpen + ")"

// savedWorkFirst picks the run_handovers row a run goes on from: its newest saved work (storing one
// closes those before it), and a row without any only when it has none. So a later box on which it
// started nothing never hides what an earlier one saved.
const savedWorkFirst = "ORDER BY head <> '' DESC, stored_at DESC LIMIT 1"

// savedWorkWaits is SavedWorkWaits of run runID, unless it ended: a retry of it starts afresh.
func savedWorkWaits(ctx context.Context, q rowQuerier, runID string) (waits bool, _ error) {
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_runs r WHERE r.id = NULLIF($1, '')::uuid
		AND r.status NOT IN ('succeeded', 'failed', 'canceled') AND `+SavedWorkWaits+")", runID).Scan(&waits)
	return waits, err
}

func handoverAAD(id string, seq int) string { return fmt.Sprintf("run-handover:%s:%d", id, seq) }

// StoreHandover stores the bundle, body, that host sends of run runID's branch in answer to its
// devbox_save_branch command. Only the burst devbox that the run is on, and that was asked for it,
// may. Pieces are stored one by one, each in its own short transaction, and count only once all
// have arrived with the size and sum announced.
func (e *Engine) StoreHandover(ctx context.Context, account int64, runID, host, commandID string, m hostclient.HandoverMeta, body io.Reader) error {
	if !uuidRe.MatchString(runID) || !uuidRe.MatchString(commandID) {
		return ErrNotFound
	}
	if !commitRe.MatchString(m.Head) || m.SavedCommit != "" && !commitRe.MatchString(m.SavedCommit) ||
		len(m.Made) > runner.MaxMadeIn || slices.ContainsFunc(m.Made, func(c string) bool { return !commitRe.MatchString(c) }) ||
		m.Bytes < 0 || m.Bytes > 0 && !sha256Re.MatchString(m.SHA256) || m.Bytes == 0 && m.SHA256 != "" {
		return bad("the saved work needs its head commit, size and checksum")
	}
	if m.Bytes > hostclient.MaxHandoverBytes {
		return ErrHandoverTooLarge
	}
	if e.SecretBox == nil {
		return conflict("this server cannot keep a run's work: INTELLIGENCE_SECRETS_KEY is not set")
	}
	var branch string
	err := e.p.QueryRow(ctx, `SELECT c.args->>'branch' FROM workflow_runs r
		JOIN hosts h ON h.name = r.host AND h.ephemeral
		JOIN commands c ON c.id = $4 AND c.host = r.host AND c.kind = $5 AND c.args->>'runId' = r.id::text
		WHERE r.id = $1 AND r.account_id = $2 AND r.host = $3 AND r.status NOT IN ('succeeded', 'failed', 'canceled')`,
		runID, account, host, commandID, hostclient.DevboxSaveBranchKind).Scan(&branch)
	if errors.Is(err, pgx.ErrNoRows) {
		return forbidden("only the burst devbox a run is on may store its work, when Intelligence asks for it")
	}
	if err != nil {
		return err
	}
	var id string
	if err := e.p.QueryRow(ctx, `INSERT INTO run_handovers (account_id, run_id, command_id, from_host, branch, head, saved_commit, bytes, sha256, started_at, made_commits)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id::text`,
		account, runID, commandID, host, branch, m.Head, m.SavedCommit, m.Bytes, m.SHA256, e.Now(), append([]string{}, m.Made...)).Scan(&id); err != nil {
		return err
	}
	stored := false
	defer func() {
		if !stored { // with its pieces; what this misses, SweepHandovers deletes
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, _ = e.p.Exec(ctx, "DELETE FROM run_handovers WHERE id = $1 AND stored_at IS NULL", id)
		}
	}()
	if m.Bytes > 0 {
		w := bufio.NewWriterSize(&chunkWriter{ctx: ctx, e: e, id: id, account: account}, handoverChunk)
		err := hostclient.CopyHandover(w, body, m.Bytes, m.SHA256)
		if err == nil {
			err = w.Flush()
		}
		var db *chunkError
		if errors.As(err, &db) {
			return db.err
		}
		if err != nil {
			return bad("%s", err)
		}
	}
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		// The run may have ended while the bundle arrived: its work is kept all the same. It may not
		// have left the box.
		var status string
		err := tx.QueryRow(ctx, "SELECT status FROM workflow_runs WHERE id = $1 AND host = $2 FOR SHARE", runID, host).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return conflict("the run has left this devbox")
		}
		if err != nil {
			return err
		}
		now := e.Now()
		if _, err := tx.Exec(ctx, `DELETE FROM run_handover_chunks WHERE handover_id IN (
			SELECT id FROM run_handovers WHERE run_id = $1 AND id <> $2 AND `+handoverOpen+")", runID, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE run_handovers SET dropped_at = $3, dropped_why = 'superseded' WHERE run_id = $1 AND id <> $2 AND "+handoverOpen,
			runID, id, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE run_handovers SET stored_at = $2 WHERE id = $1", id, now); err != nil {
			return err
		}
		if status == Succeeded || status == Failed || status == Canceled {
			note, err := savedWorkNote(ctx, tx, runID)
			if err != nil {
				return err
			}
			return eventOnce(ctx, tx, SaveRequest{Account: account, RunID: runID}, "devbox_save", "The run's work arrived after it stopped. "+note, now)
		}
		return nil
	})
	stored = err == nil
	return err
}

// chunkWriter seals each write, a piece of up to handoverChunk, and stores it.
type chunkWriter struct {
	ctx     context.Context
	e       *Engine
	id      string
	account int64
	seq     int
}

// chunkError is a failure to store a piece, as opposed to one to read it from the host.
type chunkError struct{ err error }

func (c *chunkError) Error() string { return c.err.Error() }

func (c *chunkWriter) Write(p []byte) (int, error) {
	sealed, err := c.e.SecretBox.Seal(p, handoverAAD(c.id, c.seq))
	if err == nil {
		_, err = c.e.p.Exec(c.ctx, "INSERT INTO run_handover_chunks (handover_id, seq, account_id, sealed) VALUES ($1, $2, $3, $4)", c.id, c.seq, c.account, sealed)
	}
	if err != nil {
		return 0, &chunkError{err}
	}
	c.seq++
	return len(p), nil
}

// SavedWork is a run's stored bundle, as LoadHandover found it for its home host.
type SavedWork struct {
	hostclient.Handover
	SavedCommit string
}

// LoadHandover is run runID's stored bundle (id, or the open one when id is empty), for host: only
// the run's home host may read it. That is the host the run is on once it left the box, or, for a
// run that stopped before it could, the one it would have gone to.
func (e *Engine) LoadHandover(ctx context.Context, account int64, runID, host, id string) (w SavedWork, _ error) {
	if !uuidRe.MatchString(runID) || id != "" && !uuidRe.MatchString(id) {
		return w, ErrNotFound
	}
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.account_id = $2", runID, account))
		if err != nil {
			return err
		}
		box, err := IsDevbox(ctx, tx, r.Host)
		if err != nil {
			return err
		}
		home := r.Host
		if box {
			home = ""
			if r.Status == Succeeded || r.Status == Failed || r.Status == Canceled {
				if home, _, err = resolveHomeHost(ctx, tx, r, r.repoRefs()); err == nil && home == "" {
					// It stopped because none has its project: the bundle still needs a reader.
					home, _, err = resolveHomeHost(ctx, tx, r, nil)
				}
				if err != nil {
					return err
				}
			}
		}
		if home != host {
			return forbidden("only the run's home host may read its saved work")
		}
		var open bool
		err = tx.QueryRow(ctx, `SELECT id::text, run_id::text, branch, head, bytes, sha256, saved_commit, `+handoverOpen+`
			FROM run_handovers WHERE run_id = $1 AND stored_at IS NOT NULL AND ($2 = '' OR id::text = $2) `+savedWorkFirst, runID, id).
			Scan(&w.ID, &w.RunID, &w.Branch, &w.Head, &w.Bytes, &w.SHA256, &w.SavedCommit, &open)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && w.Head == "" {
			return conflict("Intelligence has no saved work of this run")
		}
		if err == nil && !open {
			return conflict("this run's saved work is no longer kept: it was collected, replaced or expired")
		}
		return err
	})
	return w, err
}

// WriteHandover writes w's bundle, piece by piece, to out.
func (e *Engine) WriteHandover(ctx context.Context, w SavedWork, out io.Writer) error {
	if e.SecretBox == nil {
		return errors.New("INTELLIGENCE_SECRETS_KEY is not set")
	}
	for seq, sent := 0, int64(0); sent < w.Bytes; seq++ {
		var sealed []byte
		if err := e.p.QueryRow(ctx, "SELECT sealed FROM run_handover_chunks WHERE handover_id = $1 AND seq = $2", w.ID, seq).Scan(&sealed); err != nil {
			return err
		}
		plain, err := e.SecretBox.Open(sealed, handoverAAD(w.ID, seq))
		if err != nil {
			return err
		}
		if _, err := out.Write(plain); err != nil {
			return err
		}
		sent += int64(len(plain))
	}
	return nil
}

// savedWorkGone stops a run whose saved work is no longer here, instead of starting it without.
type savedWorkGone struct{ msg string }

func (g *savedWorkGone) Error() string { return g.msg }

// handoverForStart is what rescheduled run r's worktree at home starts from: its saved work, or
// base "" (the default branch) when it had started nothing on the box, or the branch at origin for
// a run that a server from before handovers moved.
func handoverForStart(ctx context.Context, tx pgx.Tx, r run) (h *hostclient.Handover, base string, _ error) {
	h = &hostclient.Handover{RunID: r.ID}
	var collected, dropped *time.Time
	var by, why string
	err := tx.QueryRow(ctx, `SELECT id::text, branch, head, bytes, sha256, collected_at, collected_by, dropped_at, dropped_why
		FROM run_handovers WHERE run_id = $1 AND stored_at IS NOT NULL `+savedWorkFirst, r.ID).
		Scan(&h.ID, &h.Branch, &h.Head, &h.Bytes, &h.SHA256, &collected, &by, &dropped, &why)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, "origin/" + r.Branch, nil
	case err != nil:
		return nil, "", err
	case h.Head == "":
		return nil, "", nil
	case collected != nil:
		return nil, "", &savedWorkGone{fmt.Sprintf("this run's saved work (branch %s at commit %.12s) is already in a worktree on %s: it does not start again without it", h.Branch, h.Head, by)}
	case dropped != nil:
		return nil, "", &savedWorkGone{fmt.Sprintf("this run's saved work (branch %s at commit %.12s) is no longer kept (%s): it does not start without it", h.Branch, h.Head, why)}
	}
	return h, "", nil
}

// handoverHold says why queued run r waits when its host's client is too old to start it from its
// saved work, or "". It waits in the queue for the update, its work safe here meanwhile.
func handoverHold(ctx context.Context, tx pgx.Tx, r run) (string, error) {
	var waits bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_handovers WHERE run_id = $1 AND head <> '' AND `+handoverOpen+`)
		AND NOT coalesce((SELECT 'run_handovers' = ANY (features) FROM hosts WHERE name = $2), false)`, r.ID, r.Host).Scan(&waits)
	if err != nil || !waits {
		return "", err
	}
	return fmt.Sprintf("waiting for %s's host client to update: this version cannot start a run from its saved work, which Intelligence keeps meanwhile", r.Host), nil
}

// collectHandover ends run r's open handover, if it has one, once its home host confirmed that the
// run's worktree has its head, and deletes the bundle. ok is false when the host confirmed another
// commit or none: then the bundle stays, and the run must not go on.
func collectHandover(ctx context.Context, tx pgx.Tx, r run, head string, now time.Time) (ok bool, _ error) {
	var id, want string
	err := tx.QueryRow(ctx, "SELECT id::text, head FROM run_handovers WHERE run_id = $1 AND head <> '' AND "+handoverOpen, r.ID).Scan(&id, &want)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil || head != want {
		return false, err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM run_handover_chunks WHERE handover_id = $1", id); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, "UPDATE run_handovers SET collected_at = $2, collected_by = $3 WHERE id = $1", id, now, r.Host)
	return err == nil, err
}

// savedWorkNote says where a run's saved work is, for the message of a run that stops without it
// ("" when nothing is kept).
func savedWorkNote(ctx context.Context, tx pgx.Tx, runID string) (string, error) {
	var branch, head string
	var bytes int64
	err := tx.QueryRow(ctx, "SELECT branch, head, bytes FROM run_handovers WHERE run_id = $1 AND head <> '' AND "+handoverOpen, runID).Scan(&branch, &head, &bytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if bytes == 0 {
		return fmt.Sprintf("Its branch %s had nothing beyond commit %.12s of the default branch.", branch, head), nil
	}
	return fmt.Sprintf("Its work is saved in Intelligence (branch %s at commit %.12s) until %d days after the run ended. On the run's home host: "+
		"intelligence workflow saved-work --run %s --out saved.bundle", branch, head, int(handoverKeep/(24*time.Hour)), runID), nil
}

// SweepHandovers deletes uploads that never finished, and the bundles of runs that ended
// handoverKeep ago without collecting them. A run that is still going keeps its own however long it
// takes to get home.
func (e *Engine) SweepHandovers(ctx context.Context) error {
	now := e.Now()
	if _, err := e.p.Exec(ctx, "DELETE FROM run_handovers WHERE stored_at IS NULL AND started_at < $1", now.Add(-handoverAbandoned)); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `WITH expired AS (UPDATE run_handovers h SET dropped_at = $1, dropped_why = 'expired'
			FROM workflow_runs r WHERE r.id = h.run_id AND r.status IN ('succeeded', 'failed', 'canceled') AND r.finished_at < $2
			  AND h.stored_at < $2 AND h.collected_at IS NULL AND h.dropped_at IS NULL RETURNING h.id)
			DELETE FROM run_handover_chunks WHERE handover_id IN (SELECT id FROM expired)`, now, now.Add(-handoverKeep))
		return err
	})
}
