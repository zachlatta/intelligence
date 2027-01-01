package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/signoff"
)

// What a sign-off shows of a change to the repository's environment file (README, Repository
// environments, A commit that changes the file). Every later run starts with that file, so a person who
// signs sees all that the run's commits do to it, or that they do nothing, before they can approve, and
// only what they saw lands (runner, LandSignoffEnv).
//
// The runner reads it at the checkpoint of the move that enters the step. Under the risk policy the
// review waits for that checkpoint anyway; any other is decided at once, and gets it a moment later
// (recordEnvironmentChange). It is written once: no later checkpoint changes what was shown.

const olderRunnerReason = "this run's container started before Intelligence read this file for a sign-off. No added or modified version of it can land from this run on an approval; " +
	"a removal of it can, and is not shown here"

// reviewedEnvironment is what a review of r's that decision decides knows of the file, from the change
// it was given, nil for none.
func reviewedEnvironment(r run, decision string, change *signoff.Diff) signoff.EnvironmentChange {
	switch {
	case change != nil && change.Environment != nil:
		return *change.Environment
	case change != nil:
		return signoff.EnvironmentChange{State: signoff.EnvironmentUnavailable, Reason: olderRunnerReason}
	case r.Repo == "":
		return signoff.EnvironmentChange{State: signoff.EnvironmentUnavailable, Reason: "this run has no repository"}
	case decision == reviewAuto:
		return signoff.EnvironmentChange{State: signoff.EnvironmentUnavailable, Reason: "no person signs this workflow's changes"}
	}
	return signoff.EnvironmentChange{State: signoff.EnvironmentUnread}
}

// setupNeedsPerson has a person decide on a change whose commits change the environment file, or in which
// it could not be read, whatever else was found of the change.
func setupNeedsPerson(d signoff.Decision, change *signoff.Diff) signoff.Decision {
	if change == nil || change.Environment == nil {
		return d
	}
	switch {
	case change.Environment.State == signoff.EnvironmentChanged:
		if !d.Human {
			d = signoff.Decision{Human: true}
		}
		d.Reasons = append(d.Reasons, "setup: the commits change "+runner.EnvironmentFile+", which every later run starts with")
	case !d.Human && change.Environment.State == signoff.EnvironmentUnread:
		return signoff.Decision{Human: true, Reasons: []string{"setup: " + runner.EnvironmentFile + " could not be read: " + change.Environment.Reason}}
	}
	return d
}

// recordEnvironmentChange keeps what a finished checkpoint read of the file with the review of the
// sign-off step its run is on, when that is a person's and has none yet, and why it read none.
func (e *Engine) recordEnvironmentChange(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	var args hostclient.RunContainerCheckpointArgs
	if err := json.Unmarshal(c.Args, &args); err != nil {
		return err
	}
	env, head := signoff.EnvironmentChange{State: signoff.EnvironmentUnread}, ""
	switch {
	case c.Status != hostclient.CommandSucceeded:
		env.Reason = "the checkpoint that reads it did not finish: " + c.Error
	case res.RunContainer == nil || res.RunContainer.Checkpoint == nil || res.RunContainer.Checkpoint.Change == nil:
		env.Reason = "the runner could not tell the run's own change from its base branch"
	default:
		head = res.RunContainer.Checkpoint.Head
		env = reviewedEnvironment(run{}, reviewHuman, res.RunContainer.Checkpoint.Change)
	}
	// The run's latest review, of the step it is on, while nothing was read for it.
	const review = ` FROM workflow_runs r WHERE r.id = s.run_id AND r.host = $2 AND r.step = s.step AND s.id = (SELECT max(id) FROM signoff_reviews WHERE run_id = $1::uuid)
		AND s.decision = 'human' AND s.environment_state = 'unread'`
	// A checkpoint that says nothing of any commit, such as a late one that failed, leaves what the commits
	// are known to need fixed.
	done, err := e.p.Exec(ctx, `UPDATE signoff_reviews s SET environment_reason = $4, environment_change = $5, environment_full = $6,
		environment_from = $7, environment_fingerprint = $8, environment_scripts = $9, environment_fix = $11,
		environment_state = CASE WHEN $3::text = 'unread' AND NOT $11::boolean AND s.environment_readings >= $12 THEN 'unreadable' ELSE $3::text END`+
		review+` AND CASE $10::text WHEN '' THEN NOT s.environment_fix ELSE coalesce(s.sha, $10) = $10 END`,
		args.RunID, c.Host, env.State, env.Reason, env.Diff, env.Full, env.From, env.To, append([]string{}, env.Scripts...), head, env.Fix, moreReadings)
	if err != nil {
		return err
	}
	if done.RowsAffected() == 0 && head != "" {
		done, err = e.p.Exec(ctx, `UPDATE signoff_reviews s SET environment_fix = true, environment_reason = 'the run is at ' || left($3::text, 12)
			|| ' now, and this sign-off is of ' || left(s.sha, 12)`+review+` AND s.sha <> $3::text`, args.RunID, c.Host, head)
		if err != nil {
			return err
		}
	}
	if done.RowsAffected() == 0 {
		return nil
	}
	_, err = e.p.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(args.RunID)) // its page shows the new state
	return err
}

// approvalWaits refuses an approval of r's sign-off while it has not been read what the change does to the
// environment file. It is never for good: what the commits hold is put right by going back, and anything
// else is read again moreReadings times and then said to be unreadable.
func approvalWaits(ctx context.Context, tx pgx.Tx, r run) error {
	if r.Runtime != RuntimeContainer {
		return nil
	}
	var state, reason string
	var fix bool
	err := tx.QueryRow(ctx, `SELECT environment_state, environment_reason, environment_fix FROM signoff_reviews WHERE run_id = $1 AND step = $2 ORDER BY id DESC LIMIT 1`,
		r.ID, r.Step).Scan(&state, &reason, &fix)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || state != signoff.EnvironmentUnread {
		return err
	}
	if fix {
		return conflict("Not approved: %s cannot be shown as the run has it (%s). Reply to send the run back to fix that: it is read again when the run comes back to this sign-off.",
			audit.Words(runner.EnvironmentFile), reason)
	}
	if reason != "" {
		reason = " (" + reason + ")"
	}
	return conflict("Not approved: Intelligence has not read yet whether this change changes %s%s. It reads it again by itself, at most %d more times, and says so when it could not: "+
		"look again in a few minutes.", audit.Words(runner.EnvironmentFile), reason, moreReadings)
}

const (
	// moreReadings is how many more checkpoints are taken to read what the first did not.
	moreReadings = 3
	// readAgainEvery is how long after a checkpoint of a run the next is.
	readAgainEvery = "5 minutes"
)

// readEnvironmentsAgain takes another checkpoint of each run whose sign-off a person cannot approve because
// no checkpoint has read the file for it, and ends the wait of one that had them all: whether they failed,
// or its host never said. One whose own commits are what is wrong is left alone.
func (e *Engine) readEnvironmentsAgain(ctx context.Context) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT s.id, r.id::text, r.host, r.step, s.environment_readings FROM signoff_reviews s JOIN workflow_runs r ON r.id = s.run_id AND r.step = s.step
			WHERE s.decision = 'human' AND s.environment_state = 'unread' AND NOT s.environment_fix AND r.runtime = 'container'
			  AND r.status NOT IN ('succeeded', 'failed', 'canceled')
			  AND s.id = (SELECT max(l.id) FROM signoff_reviews l WHERE l.run_id = r.id)
			  AND s.created_at <= $2::timestamptz - interval '`+readAgainEvery+`'
			  AND NOT EXISTS (SELECT 1 FROM commands c WHERE c.kind = $1 AND c.args->>'runId' = r.id::text AND c.created_at > $2::timestamptz - interval '`+readAgainEvery+`')
			ORDER BY s.id LIMIT 50 FOR UPDATE OF s SKIP LOCKED`, hostclient.RunContainerCheckpointKind, e.Now())
		if err != nil {
			return err
		}
		type unread struct {
			review    int64
			run, host string
			step, had int
		}
		all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (unread, error) {
			var u unread
			return u, row.Scan(&u.review, &u.run, &u.host, &u.step, &u.had)
		})
		if err != nil {
			return err
		}
		for _, u := range all {
			if u.had >= moreReadings {
				_, err = tx.Exec(ctx, `UPDATE signoff_reviews SET environment_state = 'unreadable',
					environment_reason = CASE environment_reason WHEN '' THEN 'no checkpoint of the run finished' ELSE environment_reason END WHERE id = $1`, u.review)
			} else {
				err = e.readEnvironmentAgain(ctx, tx, u.review, u.run, u.host, u.step)
			}
			if err == nil {
				_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(u.run))
			}
			if err != nil {
				return fmt.Errorf("the setup file of run %s: %w", u.run, err)
			}
		}
		return nil
	})
}

// readEnvironmentAgain counts one more reading for review, and asks run's host for it. A host that cannot be
// asked is a reading that failed: it is not asked for ever.
func (e *Engine) readEnvironmentAgain(ctx context.Context, tx pgx.Tx, review int64, run, host string, step int) error {
	args, err := json.Marshal(hostclient.RunContainerCheckpointArgs{RunID: run, Reason: "manual", Step: &step})
	if err != nil {
		return err
	}
	asked := pgx.BeginFunc(ctx, tx, func(tx pgx.Tx) error {
		_, err := fleet.EnqueueTx(ctx, tx, host, hostclient.RunContainerCheckpointKind, args, replyTTL, e.Now())
		return err
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	reason := ""
	if asked != nil {
		reason = "its host could not be asked: " + asked.Error()
	}
	_, err = tx.Exec(ctx, `UPDATE signoff_reviews SET environment_readings = environment_readings + 1,
		environment_reason = CASE $2::text WHEN '' THEN environment_reason ELSE $2::text END WHERE id = $1`, review, reason)
	return err
}
