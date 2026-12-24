package devbox

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	// FinalUploadLimit is how long a teardown waits for the box's last session upload, or half the
	// wipe budget if that is shorter. It never goes past the last tick before hard_expires_at.
	FinalUploadLimit = 2 * time.Minute
	// UploadSilence is how long a ready box's uploader may finish no pass before the box says so.
	UploadSilence = 15 * time.Minute
)

// beginTeardownTx starts a box's teardown once its runs have ended or been evacuated. A box that
// was ever ready first sends its last agent sessions to PDW: its broker leases, and with them the
// upload key, stay until lastUploadTx is done waiting. Any other box goes straight to its wipe.
func (r *Reconciler) beginTeardownTx(ctx context.Context, tx pgx.Tx, id, hostName, reason string, now time.Time) error {
	if !r.SessionUploads {
		return startTeardownTx(ctx, tx, id, hostName, reason, now)
	}
	tag, err := tx.Exec(ctx, `UPDATE devbox_instances
		SET state = 'draining', final_upload_started_at = coalesce(final_upload_started_at, $3),
		    delete_reason = CASE WHEN delete_reason = '' THEN $2 ELSE delete_reason END
		WHERE id = $1 AND ready_at IS NOT NULL AND state NOT IN ('wiping', 'deleting', 'deleted', 'failed')`, id, reason, now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return startTeardownTx(ctx, tx, id, hostName, reason, now)
	}
	if _, err := tx.Exec(ctx, `UPDATE hosts SET draining = true WHERE name = $1`, hostName); err != nil {
		return err
	}
	return r.lastUploadTx(ctx, tx, id, hostName, now)
}

// lastUploadTx moves a box's last session upload on by one step: it queues
// devbox_upload_sessions, waits for the answer, and once there is one, or no time is left, records
// how it went in the box's history and starts the wipe. A failed, hung or offline upload costs at
// most its limit. All of its state is in the database, so a restart goes on where it was.
func (r *Reconciler) lastUploadTx(ctx context.Context, tx pgx.Tx, id, hostName string, now time.Time) error {
	var provider, reason string
	var started, hardEnd time.Time
	if err := tx.QueryRow(ctx, `SELECT provider, delete_reason, final_upload_started_at, hard_expires_at
		FROM devbox_instances WHERE id = $1`, id).Scan(&provider, &reason, &started, &hardEnd); err != nil {
		return err
	}
	limit := min(FinalUploadLimit, r.wipeBudget(r.Providers[provider])/2)
	deadline := started.Add(limit)
	// the deadline is only seen by a tick, so the last one before the hard end must be it
	if last := hardEnd.Add(-Every); last.Before(deadline) {
		deadline = last
	}
	over := !now.Before(deadline)

	var cmdID, status string
	var sent bool
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT id::text, status, sent_at IS NOT NULL, result FROM commands
		WHERE host = $1 AND kind = $2 AND created_at >= $3 ORDER BY created_at DESC LIMIT 1`,
		hostName, hostclient.DevboxUploadSessionsKind, started).Scan(&cmdID, &status, &sent, &raw)
	var outcome string
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if over {
			outcome = "skipped (no time left before the box's hard end)"
			break
		}
		// The agents of runs that just ended or left are still being stopped: the next tick's
		// upload has their last lines. One that will not stop does not hold it longer than that.
		var stopping bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM commands WHERE host = $1 AND kind = ANY($2)
			AND status IN ('queued', 'sent', 'running') AND expires_at > $3)`, hostName,
			[]string{hostclient.CancelAgentKind, hostclient.StopRunAgentsKind}, now).Scan(&stopping); err != nil {
			return err
		}
		if stopping && now.Before(started.Add(limit/5)) {
			return nil
		}
		_, err := fleet.EnqueueTx(ctx, tx, hostName, hostclient.DevboxUploadSessionsKind, nil, deadline.Sub(now), now)
		if !errors.Is(err, fleet.ErrUnknownHost) {
			return err
		}
		outcome = "skipped (the box is no longer a host)" // and must not hold up the other boxes
	case err != nil:
		return err
	case status == hostclient.CommandSucceeded:
		outcome = uploadOutcome(raw)
	case status == hostclient.CommandFailed:
		outcome = "failed (the box could not run it)"
	case status != hostclient.CommandExpired && !over:
		return nil
	default:
		outcome = hostclient.SessionsTimedOut
		if !sent {
			outcome = "skipped (the box was offline)"
		}
		if _, err := tx.Exec(ctx, `UPDATE commands SET status = 'expired', error = 'no answer before the box had to be wiped', finished_at = $2
			WHERE id = $1 AND status IN ('queued', 'sent', 'running')`, cmdID, now); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO devbox_instance_events (instance_id, account_id, at, state, detail)
		SELECT id, account_id, $2, state, $3 FROM devbox_instances WHERE id = $1`, id, now, "last session upload: "+outcome); err != nil {
		return err
	}
	return startTeardownTx(ctx, tx, id, hostName, reason, now)
}

// uploadOutcome is a box's answer to devbox_upload_sessions in plain words.
func uploadOutcome(raw []byte) string {
	var res hostclient.CommandResult
	if json.Unmarshal(raw, &res) != nil || res.SessionUpload == nil {
		return "failed (unreadable answer from the box)"
	}
	u := res.SessionUpload
	switch u.Outcome {
	case hostclient.SessionsSent, hostclient.SessionsFailed, hostclient.SessionsTimedOut, hostclient.SessionsSkipped:
	default:
		return "failed (unreadable answer from the box)"
	}
	if u.Detail == "" {
		return u.Outcome
	}
	return u.Outcome + " (" + truncate([]byte(u.Detail), 200) + ")"
}

// watchUploaders keeps pdw_upload_problem current on ready boxes from what each reports in its
// lease sync (pdw_upload_running, pdw_upload_last_pass_at), and adds each change to the box's
// history. It says only that sessions are not arriving: the box stays ready.
func (r *Reconciler) watchUploaders(ctx context.Context, now time.Time) error {
	if !r.SessionUploads {
		return nil
	}
	_, err := r.DB.Exec(ctx, `WITH box AS (
			SELECT id, CASE
				WHEN pdw_upload_running = false THEN 'the PDW session uploader is not running'
				WHEN greatest(pdw_upload_last_pass_at, ready_at) <= $2 THEN 'no successful session upload to PDW for 15 minutes'
				ELSE '' END AS problem
			FROM devbox_instances
			WHERE state IN ('ready', 'draining') AND final_upload_started_at IS NULL
		), changed AS (
			UPDATE devbox_instances d SET pdw_upload_problem = box.problem
			FROM box WHERE d.id = box.id AND d.pdw_upload_problem <> box.problem
			RETURNING d.id, d.account_id, d.state, d.pdw_upload_problem
		)
		INSERT INTO devbox_instance_events (instance_id, account_id, at, state, detail, error)
		SELECT id, account_id, $1, state,
			CASE WHEN pdw_upload_problem = '' THEN 'session uploads to PDW are working again' ELSE '' END, pdw_upload_problem
		FROM changed`, now, now.Add(-UploadSilence))
	return err
}
