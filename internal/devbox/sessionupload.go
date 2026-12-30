package devbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	// FinalUploadLimit is how long one try of a box's last session upload may take. Where the wipe
	// has to start already (a cap reached late), one try may still take up to half the wipe budget.
	FinalUploadLimit = 2 * time.Minute
	// UploadRetryMargin is how long before the wipe has to start a hard-end teardown begins on a box
	// that uploads sessions. It fits four tries that each hang for their whole FinalUploadLimit, or
	// five that fail at once, with their pauses: enough to outlast a PDW deploy or a box's reboot,
	// for 3% of an eight-hour box.
	UploadRetryMargin = 15 * time.Minute
	// The pause after a failed try doubles from uploadRetryFirst to uploadRetryMax. No try after a
	// failed one starts with less than uploadRetryFirst left for it.
	uploadRetryFirst = time.Minute
	uploadRetryMax   = 10 * time.Minute
	// noticeAfterTries is how many tries fail before the owner is told, if there is time for more:
	// one bad answer that the next try puts right is not news.
	noticeAfterTries = 2
	// stopWait is how long the first try waits for the box's agents to stop: a stop takes at least 30
	// seconds and may take two minutes (hostclient.StopRunAgentsArgs).
	stopWait = 2*time.Minute + Every
	// unseenWait is how long after its answer a box may take to report its agents before the try counts
	// as failed. A connected one reports every 30 seconds.
	unseenWait = 2 * time.Minute
	// UploadSilence is how long a ready box's uploader may finish no pass before the box says so.
	UploadSilence = 15 * time.Minute

	// sessionFilesFresh is how long a box's word that it has no session files is good for; it gives
	// it every minute.
	sessionFilesFresh = 5 * time.Minute

	// Outcomes the server gives an upload that the box did not answer.
	uploadsOff = hostclient.SessionsSkipped + " (session uploads are turned off on the server)"
	boxOffline = hostclient.SessionsSkipped + " (the box was offline)"
	// writtenSince replaces a box's "sent" when stillWritingTx says that it may lack lines.
	writtenSince = hostclient.SessionsFailed + " (an agent on the box may have written more since)"
	// unseenSince replaces it when the box has not reported its agents since.
	unseenSince = hostclient.SessionsFailed + " (the box has not said since what its agents do)"
)

// savingBox is a devbox_instances row as its teardown sees it while its sessions may need saving.
type savingBox struct {
	id, host, provider, reason string
	account                    int64
	live                       bool // not wiping, deleted or failed
	readyAt, ranAgentAt        *time.Time
	saidEmptyAt                *time.Time // when it last said it has no session files, if that was its last word
	startedAt, retryAt, toldAt *time.Time
	createdAt, hardEnd         time.Time
	hourlyUSD, monthlyUSD, cap float64
	problem                    string // why its last try failed, as recorded
	uploads                    bool   // its sessions go somewhere before its wipe (loadSaving)
	relay                      relayed
}

func loadSavingBox(ctx context.Context, tx pgx.Tx, id string) (b savingBox, err error) {
	err = tx.QueryRow(ctx, `SELECT id::text, host_name, provider, delete_reason, account_id,
			state NOT IN ('wiping', 'deleting', 'deleted', 'failed'), ready_at, ran_agent_at,
			CASE WHEN session_files = 0 THEN session_files_at END, final_upload_started_at, final_upload_retry_at,
			session_notice_at, created_at, hard_expires_at, hourly_usd, monthly_usd, spend_cap_usd, pdw_upload_problem
		FROM devbox_instances WHERE id = $1`, id).Scan(&b.id, &b.host, &b.provider, &b.reason, &b.account,
		&b.live, &b.readyAt, &b.ranAgentAt, &b.saidEmptyAt, &b.startedAt, &b.retryAt, &b.toldAt, &b.createdAt, &b.hardEnd,
		&b.hourlyUSD, &b.monthlyUSD, &b.cap, &b.problem)
	return b, err
}

// sessions names what may be lost with b: the server does not know that a box it saw no agent on has any.
func (b savingBox) sessions() string {
	if b.ranAgentAt == nil {
		return "Any agent sessions on " + b.host
	}
	return "The agent sessions on " + b.host
}

// end is when the box must be cancelled: at its hard end, or before the first hour that would cost
// more than its spend cap.
func (b savingBox) end() time.Time {
	if b.hourlyUSD <= 0 || b.cap <= 0 || (b.monthlyUSD > 0 && b.monthlyUSD <= b.cap) {
		return b.hardEnd
	}
	paid := b.createdAt.Add(time.Duration(max(math.Floor(b.cap/b.hourlyUSD), 1)) * time.Hour)
	if paid.Before(b.hardEnd) {
		return paid
	}
	return b.hardEnd
}

// wipeBy is when b's wipe starts whether its sessions are saved or not: one wipe budget before its
// end. A teardown that began later than that gives the upload one try out of the wipe's budget, and
// never past the last tick before the hard end.
func (r *Reconciler) wipeBy(b savingBox, started time.Time) time.Time {
	budget := r.wipeBudget(r.Providers[b.provider])
	by := b.end().Add(-budget)
	if try := started.Add(min(FinalUploadLimit, budget/2)); by.Before(try) {
		by = try
	}
	if last := b.hardEnd.Add(-Every); last.Before(by) {
		by = last
	}
	return by
}

// publishUploadLeadTx is how much earlier than its wipe a hard-end teardown of accountID's boxes starts
// (UploadRetryMargin, or none where their sessions go nowhere). It keeps final_upload_lead_min current on
// the live ones, so that whoever reads when a box's teardown begins (placement, a waiting run's page)
// counts the lead.
func (r *Reconciler) publishUploadLeadTx(ctx context.Context, tx pgx.Tx, accountID int64, now time.Time) (lead time.Duration, _ error) {
	uploads, err := r.savesSessionsTx(ctx, tx, accountID, now)
	if err != nil {
		return 0, err
	}
	if uploads {
		lead = UploadRetryMargin
	}
	_, err = tx.Exec(ctx, `UPDATE devbox_instances SET final_upload_lead_min = $1
		WHERE account_id = $2 AND state NOT IN ('wiping', 'deleting', 'deleted', 'failed') AND final_upload_lead_min <> $1`,
		int(lead/time.Minute), accountID)
	return lead, err
}

// noteAgentsTx marks the ready boxes of accountID an agent is seen to have run on (ran_agent_at):
// one Paseo ran, or one that only the session files the box reports show (started by hand over
// SSH). It is kept because the evidence is not: an archived agent leaves agents, and an evacuated
// run leaves the box.
func noteAgentsTx(ctx context.Context, tx pgx.Tx, accountID int64, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE devbox_instances d SET ran_agent_at = $1
		WHERE d.account_id = $3 AND d.ran_agent_at IS NULL AND d.ready_at IS NOT NULL AND d.state NOT IN ('wiping', 'deleting', 'deleted', 'failed')
		  AND (d.session_files > 0
		    OR EXISTS (SELECT 1 FROM agents a WHERE a.host = d.host_name)
		    OR EXISTS (SELECT 1 FROM workflow_run_agents a WHERE a.host = d.host_name AND a.container_id = '')
		    OR EXISTS (SELECT 1 FROM bot_turn_agents a WHERE a.host = d.host_name AND NOT (a.agent ? 'container_turn'))
		    OR EXISTS (SELECT 1 FROM agent_minutes a WHERE a.host = d.host_name)
		    OR EXISTS (SELECT 1 FROM commands c WHERE c.host = d.host_name AND c.kind = $2 AND c.sent_at IS NOT NULL AND c.status <> 'failed'))`,
		now, hostclient.CreateAgentKind, accountID)
	return err
}

func noteAgentsForBoxTx(ctx context.Context, tx pgx.Tx, boxID string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE devbox_instances d SET ran_agent_at = $1
		WHERE d.id = $3 AND d.ran_agent_at IS NULL AND d.ready_at IS NOT NULL AND d.state NOT IN ('wiping', 'deleting', 'deleted', 'failed')
		  AND (d.session_files > 0
		    OR EXISTS (SELECT 1 FROM agents a WHERE a.host = d.host_name)
		    OR EXISTS (SELECT 1 FROM workflow_run_agents a WHERE a.host = d.host_name AND a.container_id = '')
		    OR EXISTS (SELECT 1 FROM bot_turn_agents a WHERE a.host = d.host_name AND NOT (a.agent ? 'container_turn'))
		    OR EXISTS (SELECT 1 FROM agent_minutes a WHERE a.host = d.host_name)
		    OR EXISTS (SELECT 1 FROM commands c WHERE c.host = d.host_name AND c.kind = $2 AND c.sent_at IS NOT NULL AND c.status <> 'failed'))`,
		now, hostclient.CreateAgentKind, boxID)
	return err
}

// beginTeardownTx starts a box's teardown once its runs have ended or been evacuated. A box that
// was ever ready first sends its sessions to PDW, or says that it has none: its broker leases, and
// with them the upload key, stay until then or until no time is left (lastUploadTx). A box that was
// never ready goes straight to its wipe. So does any with uploads off, and its owner is told what
// that loses unless the box has just said it has no session files.
// The owner's notices are added to pushes, to be sent once tx commits.
func (r *Reconciler) beginTeardownTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, id, hostName, reason string, now time.Time) error {
	return r.savingStepTx(ctx, tx, pushes, id, reason, now, func(tx pgx.Tx) error {
		if err := noteAgentsForBoxTx(ctx, tx, id, now); err != nil {
			return err
		}
		b, err := r.loadSaving(ctx, tx, id, now)
		if err != nil {
			return err
		}
		if !b.live || b.readyAt == nil {
			return startTeardownTx(ctx, tx, id, hostName, reason, now)
		}
		if b.reason == "" {
			b.reason = reason
		}
		if !b.uploads {
			if b.ranAgentAt == nil && b.saidEmptyAt != nil && now.Sub(*b.saidEmptyAt) <= sessionFilesFresh {
				return startTeardownTx(ctx, tx, id, hostName, reason, now)
			}
			return r.wipeUnsavedTx(ctx, tx, pushes, b, uploadsOff, now)
		}
		if err := tx.QueryRow(ctx, `UPDATE devbox_instances
			SET state = 'draining', final_upload_started_at = coalesce(final_upload_started_at, $3), delete_reason = $2
			WHERE id = $1 RETURNING final_upload_started_at`, id, b.reason, now).Scan(&b.startedAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE hosts SET draining = true WHERE name = $1`, hostName); err != nil {
			return err
		}
		return r.lastUploadTx(ctx, tx, pushes, b, now)
	})
}

// continueTeardownTx moves on the teardown of a box that waits for its last session upload.
func (r *Reconciler) continueTeardownTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, id string, now time.Time) error {
	return r.savingStepTx(ctx, tx, pushes, id, "", now, func(tx pgx.Tx) error {
		b, err := r.loadSaving(ctx, tx, id, now)
		if err != nil {
			return err
		}
		return r.lastUploadTx(ctx, tx, pushes, b, now)
	})
}

// savingStepTx runs one box's step in a savepoint. A step that fails is logged and undone, so it
// holds up no other box, and the next tick runs it again; once the box's wipe has to start, it starts.
// reason is why the teardown began, if the row does not say yet.
func (r *Reconciler) savingStepTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, id, reason string, now time.Time, step func(pgx.Tx) error) error {
	sent := len(*pushes)
	err := pgx.BeginFunc(ctx, tx, step)
	if err == nil {
		return nil
	}
	*pushes = (*pushes)[:sent]
	if ctx.Err() != nil {
		return err
	}
	log.Printf("devbox %s: save its sessions: %v", id, err)
	err = pgx.BeginFunc(ctx, tx, func(tx pgx.Tx) error {
		b, err := r.loadSaving(ctx, tx, id, now)
		if err != nil {
			return err
		}
		if !b.live || now.Before(b.end().Add(-r.wipeBudget(r.Providers[b.provider]))) {
			return nil
		}
		if b.reason == "" {
			b.reason = reason
		}
		if b.readyAt == nil {
			return startTeardownTx(ctx, tx, b.id, b.host, b.reason, now)
		}
		return r.wipeUnsavedTx(ctx, tx, pushes, b, "failed (the server could not ask the box for them)", now)
	})
	if err != nil {
		*pushes = (*pushes)[:sent]
	}
	return err
}

// lastUploadTx moves b's last session upload on by one step: it queues devbox_upload_sessions, waits
// for the answer and records it in the box's history. Only a confirmed upload starts the wipe before
// wipeBy; any other answer is followed by a pause and another try while there is time for one. All
// of its state is in the database, so a restart goes on where it was.
func (r *Reconciler) lastUploadTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, b savingBox, now time.Time) error {
	if b.startedAt == nil {
		return fmt.Errorf("devbox %s: its last session upload has not begun", b.id)
	}
	by := r.wipeBy(b, *b.startedAt)
	over := !now.Before(by)

	var cmdID, status string
	var sent bool
	var asked, expires time.Time
	var answered *time.Time
	var raw []byte
	tries := 0
	err := tx.QueryRow(ctx, `SELECT id::text, status, sent_at IS NOT NULL, created_at, expires_at, finished_at, result, count(*) OVER ()::int FROM commands
		WHERE host = $1 AND kind = $2 AND created_at >= $3 ORDER BY created_at DESC LIMIT 1`,
		b.host, hostclient.DevboxUploadSessionsKind, *b.startedAt).Scan(&cmdID, &status, &sent, &asked, &expires, &answered, &raw, &tries)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if tries == 0 {
		if over {
			return r.wipeUnsavedTx(ctx, tx, pushes, b, "skipped (no time left before the box's end)", now)
		}
		// The agents of runs that just ended or left are still being stopped, and an upload asked for
		// now would lack their last lines and not be confirmed (stillWritingTx). It waits stopWait for them,
		// but asks anyway once the tick after this one may be too late: most lines are better than none.
		// Ticks jitter, hence a tick and a half.
		var stopping bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM commands WHERE host = $1 AND kind = ANY($2)
			AND status IN ('queued', 'sent', 'running') AND expires_at > $3)`, b.host,
			[]string{hostclient.CancelAgentKind, hostclient.StopRunAgentsKind}, now).Scan(&stopping); err != nil {
			return err
		}
		if stopping && b.uploads && now.Before(b.startedAt.Add(stopWait)) && !now.Add(Every+Every/2).After(by) {
			return nil
		}
		return r.askForSessionsTx(ctx, tx, pushes, b, by, now)
	}

	outcome := ""
	switch {
	case status == hostclient.CommandSucceeded:
		outcome = uploadOutcome(raw)
	case status == hostclient.CommandFailed:
		outcome = "failed (the box could not run it)"
	case status != hostclient.CommandExpired && now.Before(expires) && !over:
		return nil // under way
	default:
		outcome = hostclient.SessionsTimedOut
		if !sent {
			outcome = boxOffline
		}
		if _, err := tx.Exec(ctx, `UPDATE commands SET status = 'expired', error = 'no answer in the time it had', finished_at = $2
			WHERE id = $1 AND status IN ('queued', 'sent', 'running')`, cmdID, now); err != nil {
			return err
		}
	}
	empty := status == hostclient.CommandSucceeded && b.ranAgentAt == nil && saysNoSessionFiles(raw)
	if empty || outcome == hostclient.SessionsSent || strings.HasPrefix(outcome, hostclient.SessionsSent+" ") {
		writing, seen, err := stillWritingTx(ctx, tx, b.host, asked, answered)
		switch {
		case err != nil:
			return err
		case !empty && b.retryAt != nil: // it was found wanting before this pause
			outcome = hostclient.SessionsFailed + " (" + b.problem + ")"
		case writing:
			outcome = writtenSince
		case b.relay.unconfirmed(asked, empty) != "": // whatever the box says
			outcome = b.relay.unconfirmed(asked, empty)
		case empty:
			return r.wipeEmptyTx(ctx, tx, pushes, b, now)
		case seen:
			return r.wipeSavedTx(ctx, tx, pushes, b, outcome, now)
		case b.uploads && !over &&
			(answered != nil && now.Before(answered.Add(unseenWait)) || now.Add(2*uploadRetryFirst).After(by)):
			return nil // its next report says, or there is no time for another try
		default:
			outcome = unseenSince
		}
	}
	if b.retryAt != nil { // the outcome is recorded: pausing
		switch {
		case !b.uploads:
			return r.wipeUnsavedTx(ctx, tx, pushes, b, uploadsOff, now)
		case over:
			if b.relay.all() && b.relay.listedSince(asked) { // collected since the last try, which listed them all
				if writing, seen, err := stillWritingTx(ctx, tx, b.host, asked, answered); err != nil {
					return err
				} else if seen && !writing {
					return r.wipeSavedTx(ctx, tx, pushes, b, hostclient.SessionsSent, now)
				}
			}
			if b.counts() != "" { // they may have changed since the last try
				return r.wipeUnsavedTx(ctx, tx, pushes, b, outcome, now)
			}
			return r.wipeAnywayTx(ctx, tx, pushes, b, outcome, now)
		case now.Before(*b.retryAt):
			return nil
		}
		return r.askForSessionsTx(ctx, tx, pushes, b, by, now)
	}

	next := now.Add(min(uploadRetryFirst<<min(tries-1, 10), uploadRetryMax))
	if last := by.Add(-FinalUploadLimit); next.After(last) {
		next = last // the last try starts with all the time it may take
		if soon := now.Add(uploadRetryFirst); next.Before(soon) {
			next = soon
		}
	}
	hopeless, err := leftOutOnlyTx(ctx, tx, b, raw, status, asked, answered)
	if err != nil {
		return err
	}
	if hopeless || !b.uploads || next.Add(uploadRetryFirst).After(by) {
		return r.wipeUnsavedTx(ctx, tx, pushes, b, outcome, now)
	}
	if err := recordUploadTx(ctx, tx, b.id, outcome, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET final_upload_retry_at = $2, pdw_upload_problem = $3 WHERE id = $1`,
		b.id, next, plainOutcome(outcome)); err != nil {
		return err
	}
	if tries < noticeAfterTries {
		return nil
	}
	until, err := ownerTime(ctx, tx, b.account, by)
	if err != nil {
		return err
	}
	left := "what is not in PDW is lost"
	if counts := b.counts(); counts != "" {
		left = "what never reached Intelligence goes with it. So far: " + counts
	}
	return r.tellOnceTx(ctx, tx, pushes, b, b.host+": agent sessions not saved yet",
		fmt.Sprintf("%s are not confirmed %s: %s. Intelligence keeps trying until %s. After that the box is wiped, and %s.",
			b.sessions(), b.where(), plainOutcome(outcome), until, left), now)
}

// stillWritingTx reports whether an agent on host may have written to its session files after an
// upload was asked for at asked, which then lacks those lines. It may have when, since then:
//   - a run was left on the box, or an agent there is or was at work;
//   - a command that stops an agent was unfinished, or one that gives an agent work had reached the box.
//
// Without the box's word none of its agents is known to work, so seen says whether it has reported
// them, connected to its Paseo daemon, since it answered. An agent started by hand over SSH is in none
// of these: the server does not see it work.
func stillWritingTx(ctx context.Context, tx pgx.Tx, host string, asked time.Time, answered *time.Time) (writing, seen bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workflow_runs WHERE host = $1 AND status IN `+startedRunStatuses+`)
		OR EXISTS (SELECT 1 FROM agents WHERE host = $1
			AND (status IN ('running', 'initializing') OR greatest(updated_at, last_user_message_at) > $2))
		OR EXISTS (SELECT 1 FROM commands WHERE host = $1 AND coalesce(finished_at, expires_at) > $2
			AND (kind = ANY($4) OR (kind = ANY($5) AND sent_at IS NOT NULL))),
		EXISTS (SELECT 1 FROM hosts WHERE name = $1 AND connected AND report_received_at > $3)`,
		host, asked, answered, []string{hostclient.CancelAgentKind, hostclient.StopRunAgentsKind},
		[]string{hostclient.SendMessageKind, hostclient.ContinueEmailKind, hostclient.CreateAgentKind, hostclient.CreateWorkspaceKind}).Scan(&writing, &seen)
	return writing, seen, err
}

// askForSessionsTx queues one try of b's last session upload, which ends by by.
func (r *Reconciler) askForSessionsTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, b savingBox, by, now time.Time) error {
	if !b.uploads {
		return r.wipeUnsavedTx(ctx, tx, pushes, b, uploadsOff, now)
	}
	_, err := fleet.EnqueueTx(ctx, tx, b.host, hostclient.DevboxUploadSessionsKind, nil, min(FinalUploadLimit, by.Sub(now)), now)
	if errors.Is(err, fleet.ErrUnknownHost) { // nothing can be asked of it again
		return r.wipeUnsavedTx(ctx, tx, pushes, b, "skipped (the box is no longer a host)", now)
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE devbox_instances SET final_upload_retry_at = NULL WHERE id = $1`, b.id)
	return err
}

// wipeSavedTx starts the wipe of a box whose sessions are confirmed, and tells its owner so if they
// were told otherwise. Its history counts what the server has seen saved, where it has.
func (r *Reconciler) wipeSavedTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, b savingBox, outcome string, now time.Time) error {
	if counts := b.counts(); counts != "" {
		outcome = hostclient.SessionsSent + " (" + counts + ")"
	}
	if err := recordUploadTx(ctx, tx, b.id, outcome, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET sessions_confirmed_at = $2, pdw_upload_problem = '' WHERE id = $1`, b.id, now); err != nil {
		return err
	}
	if b.toldAt != nil {
		if err := r.tellTx(ctx, tx, pushes, b, b.host+": agent sessions saved",
			fmt.Sprintf("A later try worked: the agent sessions on %s are confirmed %s, and the box is being wiped.", b.host, b.where()), now); err != nil {
			return err
		}
	}
	return startTeardownTx(ctx, tx, b.id, b.host, b.reason, now)
}

// wipeEmptyTx starts the wipe of a box that says it has no session files and that no agent was seen
// on. That is no news, unless its owner was told that something might be lost.
func (r *Reconciler) wipeEmptyTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, b savingBox, now time.Time) error {
	if err := recordUploadTx(ctx, tx, b.id, "skipped (the box has no session files)", now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET pdw_upload_problem = '', final_upload_retry_at = NULL WHERE id = $1`, b.id); err != nil {
		return err
	}
	if b.toldAt != nil {
		if err := r.tellTx(ctx, tx, pushes, b, b.host+": no agent sessions to save",
			b.host+" answered: it has no session files, so nothing is lost. The box is being wiped.", now); err != nil {
			return err
		}
	}
	return startTeardownTx(ctx, tx, b.id, b.host, b.reason, now)
}

// wipeUnsavedTx records why b's sessions are not confirmed and starts its wipe all the same: there
// is no time left, or waiting cannot help.
func (r *Reconciler) wipeUnsavedTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, b savingBox, outcome string, now time.Time) error {
	if err := recordUploadTx(ctx, tx, b.id, b.withCounts(outcome), now); err != nil {
		return err
	}
	return r.wipeAnywayTx(ctx, tx, pushes, b, outcome, now)
}

// wipeAnywayTx starts the wipe of a box whose sessions are not confirmed, telling its owner unless
// they know.
func (r *Reconciler) wipeAnywayTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, b savingBox, outcome string, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET pdw_upload_problem = $2, final_upload_retry_at = NULL WHERE id = $1`, b.id, plainOutcome(outcome)); err != nil {
		return err
	}
	title, body := b.host+": wiped with agent sessions not "+b.where(),
		fmt.Sprintf("%s are not confirmed %s: %s. They can no longer be saved: the box is being wiped now.", b.sessions(), b.where(), plainOutcome(outcome))
	if counts := b.counts(); b.relay.all() {
		title = b.host + ": wiped, the last lines of its agent sessions not confirmed"
		body = fmt.Sprintf("%s may have grown since they were saved: %s. At last count, %s. The box is being wiped now.", b.sessions(), plainOutcome(outcome), counts)
	} else if counts != "" {
		title = b.host + ": wiped with agent sessions not all saved"
		body = fmt.Sprintf("%s are not all confirmed on a permanent host: %s. %s. The box is being wiped now.", b.sessions(), plainOutcome(outcome), counts)
	}
	if err := r.tellOnceTx(ctx, tx, pushes, b, title, body, now); err != nil {
		return err
	}
	return startTeardownTx(ctx, tx, b.id, b.host, b.reason, now)
}

func recordUploadTx(ctx context.Context, tx pgx.Tx, id, outcome string, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO devbox_instance_events (instance_id, account_id, at, state, detail)
		SELECT id, account_id, $2, state, $3 FROM devbox_instances WHERE id = $1`, id, now, "last session upload: "+outcome)
	return err
}

// plainOutcome is why an upload that ended with outcome is not confirmed, for the owner.
func plainOutcome(outcome string) string {
	switch outcome {
	case hostclient.SessionsTimedOut:
		return "the box did not finish sending them in time"
	case boxOffline:
		return "the box is offline"
	}
	if _, why, ok := strings.Cut(outcome, " ("); ok {
		return strings.TrimSuffix(why, ")")
	}
	return "the upload " + outcome
}

// leftOutOnlyTx says whether a try of b's failed only for files that no other try can save either (over a
// limit, say), and no agent on it may still write: waiting cannot help then. The box says so, and by what it
// listed, and counted since, the server knows of no other file that is not saved.
func leftOutOnlyTx(ctx context.Context, tx pgx.Tx, b savingBox, raw []byte, status string, asked time.Time, answered *time.Time) (bool, error) {
	var res hostclient.CommandResult
	if status != hostclient.CommandSucceeded || json.Unmarshal(raw, &res) != nil || res.SessionUpload == nil || res.SessionUpload.LeftOut == 0 ||
		!b.relay.listedSince(asked) || b.relay.open+b.relay.waiting > 0 {
		return false, nil
	}
	writing, seen, err := stillWritingTx(ctx, tx, b.host, asked, answered)
	return seen && !writing, err
}

func saysNoSessionFiles(raw []byte) bool {
	var res hostclient.CommandResult
	return json.Unmarshal(raw, &res) == nil && res.SessionUpload != nil && res.SessionUpload.NoSessionFiles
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
