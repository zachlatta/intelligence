package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/signoff"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// Sign-off policy for V2 runs (README, Sign-off policy; doc 04 §2.3 e). V1 runs are unchanged.
//
//   - Entering a sign-off step (next, skip or back), a V2 run's workflow policy decides: a step's
//     requireHumanSignoff, or policy always, needs Zach now; policy none approves it now; policy
//     risk (the default) has the runner read the change at the checkpoint it takes there, and the
//     decision follows when that checkpoint's command finishes (signoffChangeRead).
//   - An approval records signoff_auto with its reasons, and the run moves on to the next step
//     by itself. A sign-off that needs Zach records signoff_required with its reasons; the run
//     stays on the step, and only his Approve sign-off in Intelligence moves it past.
//   - Its orchestrator's ask there parks the run in parked_signoff: like waiting, it holds no
//     host room, so other runs start; only its own on_success dependents wait on it.
//   - SendSignoffDigests pushes one batch digest of an account's parked runs at most every 2 h,
//     instead of a push per ask.
//
// signoff_reviews keeps each decision, readable by SQL.

// ParkedSignoff is a V2 run waiting for Zach's sign-off: it holds no host room.
const ParkedSignoff = "parked_signoff"

// SignoffDigestEvery is the least time between two sign-off digests of an account.
const SignoffDigestEvery = 2 * time.Hour

// Review decisions (signoff_reviews.decision).
const (
	reviewPending = "pending"
	reviewAuto    = "auto"
	reviewHuman   = "human"
	reviewStale   = "stale"
)

func onSignoffStep(r run) bool {
	return r.Step >= 0 && r.Step < len(r.Def.Steps) && r.Def.Steps[r.Step].Kind == KindSignoff
}

// v2Signoff says r is a V2 run on a sign-off step: its sign-off policy applies.
func v2Signoff(r run) bool { return r.Runtime == RuntimeContainer && onSignoffStep(r) }

func (e *Engine) classifier() signoff.Classifier {
	if e.SignoffClassifier != nil {
		return e.SignoffClassifier
	}
	return signoff.ContentClassifier{}
}

// latestReview is the decision of r's latest review of its current step, "" when it has none.
func latestReview(ctx context.Context, tx pgx.Tx, r run) (string, error) {
	var decision string
	err := tx.QueryRow(ctx, `SELECT decision FROM signoff_reviews WHERE run_id = $1 AND step = $2 ORDER BY id DESC LIMIT 1`,
		r.ID, r.Step).Scan(&decision)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return decision, err
}

// autoApproved says the policy approved r's current visit to its sign-off step: every entry to a
// V2 run's sign-off step records a review, so the visit's is the step's latest.
func autoApproved(ctx context.Context, tx pgx.Tx, r run) (bool, error) {
	decision, err := latestReview(ctx, tx, r)
	return decision == reviewAuto, err
}

type signoffHeadKey struct{}

// withSignoffHead carries the commit a risk sign-off's checkpoint read, for recordReview.
func withSignoffHead(ctx context.Context, head string) context.Context {
	return context.WithValue(ctx, signoffHeadKey{}, head)
}

// signoffHead is the commit a sign-off decides on: the one its checkpoint read, else the run's
// HEAD the host reported on the move that entered the step; "" when neither is known.
func signoffHead(ctx context.Context) *string {
	head, _ := ctx.Value(signoffHeadKey{}).(string)
	if !commitRe.MatchString(head) {
		head = runnerReportFrom(ctx).Head
	}
	if head == "" {
		return nil
	}
	return &head
}

// recordReview records r's review of its current step: a new one when id is 0, else it decides
// pending review id. d is nil while pending; change is what was classified. Either way it keeps
// the commit decided on (signoff_reviews.sha), which a land checks still is the one it lands.
func (e *Engine) recordReview(ctx context.Context, tx pgx.Tx, r run, id int64, decision string, d *signoff.Decision, change *signoff.Diff, command *string) error {
	reasons := []string{}
	at := e.Now()
	var decided *time.Time
	if d != nil {
		reasons, decided = d.Reasons, &at
	}
	reasonsJSON, _ := json.Marshal(reasons)
	var files []byte
	truncated := false
	env := reviewedEnvironment(r, decision, change)
	if change != nil {
		files, _ = json.Marshal(change.Files)
		truncated = change.Truncated
	}
	if id != 0 {
		_, err := tx.Exec(ctx, `UPDATE signoff_reviews SET decision = $2, reasons = $3, files = $4, truncated = $5, decided_at = $6,
			sha = coalesce($7, sha), environment_state = $8, environment_reason = CASE WHEN $9 = '' THEN environment_reason ELSE $9 END,
			environment_change = $10, environment_full = $11, environment_from = $12, environment_fingerprint = $13, environment_scripts = $14, environment_fix = $15
			WHERE id = $1 AND decision = 'pending'`,
			id, decision, reasonsJSON, files, truncated, decided, signoffHead(ctx),
			env.State, env.Reason, env.Diff, env.Full, env.From, env.To, append([]string{}, env.Scripts...), env.Fix)
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO signoff_reviews (account_id, run_id, step, policy, decision, reasons, files, truncated, command_id, created_at, decided_at, sha,
			environment_state, environment_reason, environment_change, environment_full, environment_from, environment_fingerprint, environment_scripts, environment_fix)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::uuid, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)`,
		r.Account, r.ID, r.Step, r.Def.SignoffPolicy(), decision, reasonsJSON, files, truncated, command, at, decided, signoffHead(ctx),
		env.State, env.Reason, env.Diff, env.Full, env.From, env.To, append([]string{}, env.Scripts...), env.Fix)
	return err
}

// enterSignoff follows V2 run r (already moved onto its sign-off step, running) entering the step
// by move (next, skip or back). before is what the orchestrator is told first ("Step 2 is done.").
func (e *Engine) enterSignoff(ctx context.Context, tx pgx.Tx, r run, move, before string) (string, error) {
	step := r.Def.Steps[r.Step]
	policy := r.Def.SignoffPolicy()
	if step.RequireHumanSignoff || policy != signoff.PolicyRisk {
		d := signoff.Decide(ctx, policy, step.RequireHumanSignoff, nil, e.classifier())
		return e.decideSignoff(ctx, tx, r, 0, d, nil, before)
	}
	// Risk: the runner reads the change at a checkpoint of the step the run left.
	from := r.Step - 1
	if move == "back" {
		from = r.Step
	}
	args, _ := json.Marshal(hostclient.RunContainerCheckpointArgs{RunID: r.ID, Reason: move, Step: &from})
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerCheckpointKind, args, replyTTL, e.Now())
	if err != nil {
		return "", err
	}
	if err := e.recordReview(ctx, tx, r, 0, reviewPending, nil, nil, &c.ID); err != nil {
		return "", err
	}
	if err := e.event(ctx, tx, r, "signoff_review", ptr(r.Step), nil, "Reading the change to decide whether this sign-off needs Zach."); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s\n\nStep %d (%s) is a sign-off. Intelligence is reading the change to decide whether it needs Zach "+
		"(signoff: risk). End your turn now: a message will say whether it was approved automatically, with the next step, "+
		"or needs Zach.", before, r.Step+1, step.Title), nil
}

// decideSignoff applies decision d to V2 run r on its sign-off step (deciding pending review id,
// or a new review when 0), change being what was classified (nil when nothing was). Approved, the run moves on to its next step (or ends) as by
// next, and the message says so; else it says to ask Zach.
func (e *Engine) decideSignoff(ctx context.Context, tx pgx.Tx, r run, id int64, d signoff.Decision, change *signoff.Diff, before string) (string, error) {
	why := strings.Join(d.Reasons, "; ")
	if !d.Human {
		if err := e.recordReview(ctx, tx, r, id, reviewAuto, &d, change, nil); err != nil {
			return "", err
		}
		event, err := e.eventID(ctx, tx, r, "signoff_auto", ptr(r.Step), nil, why)
		if err != nil {
			return "", err
		}
		var approved SignoffChange
		if head := signoffHead(ctx); head != nil {
			approved.Head = *head
		}
		if change != nil {
			approved.Base = change.Base
		}
		if err := e.approveChange(ctx, tx, r, event, approved); err != nil {
			return "", err
		}
		msg, err := e.move(ctx, tx, r, Move{Move: "next", Summary: "Sign-off approved automatically: " + why})
		var undelivered *deliveryRefusal
		if errors.As(err, &undelivered) {
			// Approved, but its evidence does not show the run's work delivered (delivery.go): the run
			// stays on the step, and its orchestrator moves on itself once it is.
			msg, err = fmt.Sprintf("%s\n\nThe sign-off is approved and stays approved, but the run did not move on. When the above is "+
				"done, intelligence workflow next --run %s.", undelivered.Msg, r.ID), nil
		}
		if err != nil {
			return "", err
		}
		return strings.TrimLeft(fmt.Sprintf("%s\n\nStep %d (%s) is a sign-off, approved automatically: %s.\n\n%s",
			before, r.Step+1, r.Def.Steps[r.Step].Title, why, msg), "\n"), nil
	}
	if err := e.recordReview(ctx, tx, r, id, reviewHuman, &d, change, nil); err != nil {
		return "", err
	}
	if err := e.event(ctx, tx, r, "signoff_required", ptr(r.Step), nil, why); err != nil {
		return "", err
	}
	dm, err := e.fillModels(ctx, tx, r, r.Step)
	if err != nil {
		return "", err
	}
	v, err := e.runVars(ctx, tx, r)
	if err != nil {
		return "", err
	}
	stepMsg, err := StepMessage(dm, r.Step, v)
	if err != nil {
		return "", bad("%s", err)
	}
	setup := ""
	if change != nil && change.Environment != nil && change.Environment.State == signoff.EnvironmentChanged {
		setup = " The change also changes how the repository is set up (" + runner.EnvironmentFile + "): Intelligence shows Zach its diff beside your ask; " +
			"say in the ask what it changes and why."
	}
	return strings.TrimLeft(fmt.Sprintf("%s\n\n%s\n\nThis sign-off needs Zach: %s.%s Ask him with intelligence workflow ask; "+
		"only his Approve sign-off in Intelligence moves the run past this step.%s", before, stepMsg, why, setup, sameTurnReminder), "\n"), nil
}

// signoffChangeRead follows a finished checkpoint command that a pending sign-off review waits
// on: it classifies the change the runner read (none when the command failed, which needs Zach)
// and tells the run's orchestrator. It says whether the command was a review's.
func (e *Engine) signoffChangeRead(ctx context.Context, c fleet.Command, res hostclient.CommandResult) (bool, error) {
	ctx, flushEnded := e.collectEndedRuns(ctx)
	handled := false
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, c.Host); err != nil {
			return err
		}
		var reviewID int64
		var runID string
		var step int
		err := tx.QueryRow(ctx, `SELECT id, run_id::text, step FROM signoff_reviews WHERE command_id = $1 AND decision = 'pending' FOR UPDATE`,
			c.ID).Scan(&reviewID, &runID, &step)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		handled = true
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", runID))
		if err != nil {
			return err
		}
		switch {
		case r.Step != step || !onSignoffStep(r),
			r.Status != Running && r.Status != Stalled && r.Status != WaitingGateway && r.Status != WaitingQuota:
			_, err := tx.Exec(ctx, `UPDATE signoff_reviews SET decision = 'stale', decided_at = $2 WHERE id = $1`, reviewID, e.Now())
			return err
		}
		var change *signoff.Diff
		decideCtx := ctx
		if c.Status == hostclient.CommandSucceeded && res.RunContainer != nil && res.RunContainer.Checkpoint != nil {
			change = res.RunContainer.Checkpoint.Change
			decideCtx = withSignoffHead(ctx, res.RunContainer.Checkpoint.Head) // the commit whose change was read
			// What the checkpoint held past the base branch: an approval that ends the run needs it.
			decideCtx = withCheckpointDelivery(decideCtx, res.RunContainer.Checkpoint)
		}
		d := signoff.Decide(ctx, signoff.PolicyRisk, false, change, e.classifier())
		if !d.Human && (change == nil || !commitRe.MatchString(change.Base) || !commitRe.MatchString(change.Head) || change.Head != res.RunContainer.Checkpoint.Head) {
			d = signoff.Decision{Human: true, Reasons: []string{"the checkpoint must identify the committed range reviewed separately from the working tree"}}
		}
		d = setupNeedsPerson(d, change)
		if change == nil && c.Error != "" {
			d.Reasons = append(d.Reasons, "the checkpoint failed: "+c.Error)
		}
		if r.Status == Stalled {
			if err := e.unstall(ctx, tx, r, "Resumed: the sign-off's change was read."); err != nil {
				return err
			}
			r.Status = Running
		}
		msg, err := e.decideSignoff(decideCtx, tx, r, reviewID, d, change, "Intelligence read the change.")
		if err != nil {
			return err
		}
		what := "Sign-off needs Zach"
		if !d.Human {
			what = "Sign-off approved automatically"
		}
		if r.Status == WaitingGateway || r.Status == WaitingQuota {
			r.Status = Running // the approval's move set it running
		}
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM workflow_runs WHERE id = $1`, r.ID).Scan(&status); err != nil {
			return err
		}
		if status == Succeeded {
			return nil // the sign-off was the last step: the run is over
		}
		return e.sendInput(ctx, tx, r, "message", what, msg, nil)
	})
	if err == nil {
		flushEnded()
	}
	return handled, err
}

// ReconcileSignoffReviews decides the pending sign-off reviews whose checkpoint command finished
// or expired without the server hearing of it (a restart, a host gone): an expired one needs Zach.
func (e *Engine) ReconcileSignoffReviews(ctx context.Context) error {
	return errors.Join(e.decideReadSignoffs(ctx), e.readEnvironmentsAgain(ctx))
}

func (e *Engine) decideReadSignoffs(ctx context.Context) error {
	at := e.Now()
	rows, err := e.p.Query(ctx, `SELECT s.command_id::text FROM signoff_reviews s JOIN commands c ON c.id = s.command_id
		WHERE s.decision = 'pending' AND (c.status IN ('failed', 'expired', 'succeeded') OR c.expires_at <= $1)
		ORDER BY s.id LIMIT 200`, at)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := e.reg.ExpireCommands(ctx, ids, at); err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := e.CommandUpdated(ctx, id); err != nil {
			failures = append(failures, fmt.Errorf("sign-off review command %s: %w", id, err))
		}
	}
	return errors.Join(failures...)
}

func lockSignoffDigest(ctx context.Context, tx pgx.Tx, account int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('signoff_digest:' || $1::bigint, 0))`, account)
	return err
}

// SendSignoffDigests pushes, to each account with runs parked for sign-off, one notification
// listing them, unless it had one in the last SignoffDigestEvery. It records each in
// notices, sharded per account_id so unrelated accounts do not serialize.
func (e *Engine) SendSignoffDigests(ctx context.Context) error {
	if e.Push == nil {
		return nil
	}
	now := e.Now()
	rows, err := e.p.Query(ctx, `SELECT DISTINCT r.account_id
		FROM workflow_runs r
		WHERE r.status = 'parked_signoff'
		  AND NOT EXISTS (SELECT 1 FROM notices g WHERE g.account_id = r.account_id AND g.kind = 'signoff_digest' AND g.created_at > $1)
		ORDER BY r.account_id`, now.Add(-SignoffDigestEvery))
	if err != nil {
		return err
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	var out []pendingPush
	for _, acct := range accounts {
		err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			// One sender per account at a time: a second server waits, then sees the first one's digest.
			if err := lockSignoffDigest(ctx, tx, acct); err != nil {
				return err
			}
			now := e.Now()
			rows, err := tx.Query(ctx, `SELECT r.id::text,
					CASE WHEN r.task_summary <> '' THEN r.task_summary ELSE r.title END
				FROM workflow_runs r
				WHERE r.account_id = $1
				  AND r.status = 'parked_signoff'
				  AND NOT EXISTS (SELECT 1 FROM notices g WHERE g.account_id = $1 AND g.kind = 'signoff_digest' AND g.created_at > $2)
				ORDER BY r.updated_at, r.id`, acct, now.Add(-SignoffDigestEvery))
			if err != nil {
				return err
			}
			type cand struct {
				id    string
				label string
			}
			cands, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (cand, error) {
				var c cand
				return c, row.Scan(&c.id, &c.label)
			})
			if err != nil {
				return err
			}
			var ids, labels []string
			for _, c := range cands {
				r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", c.id))
				if err != nil {
					return err
				}
				target, err := EvaluateRunWaitTarget(ctx, tx, r.ID, e.Now())
				if err != nil {
					return err
				}
				if !target.NeedsOwner {
					continue
				}
				ids = append(ids, c.id)
				labels = append(labels, c.label)
			}
			if len(ids) == 0 {
				return nil
			}
			p := signoffDigestPush(acct, ids, labels)
			var id int64
			if err := tx.QueryRow(ctx, `INSERT INTO notices (account_id, kind, status, title, body, url, created_at, sent_at, data)
				VALUES ($1, 'signoff_digest', 'sent', $2, $3, $4, $5, $5, jsonb_build_object('run_ids', $6::text[])) RETURNING id`,
				acct, p.msg.Title, p.msg.Body, p.msg.URL, now, ids).Scan(&id); err != nil {
				return err
			}
			p.msg.CardKey = fmt.Sprintf("digest:%d", id)
			out = append(out, p)
			return nil
		})
		if err != nil {
			return err
		}
	}
	for _, p := range out {
		e.pushBestEffort(ctx, p)
	}
	return nil
}

func signoffDigestPush(account int64, ids, labels []string) pendingPush {
	title := "1 run waits for your sign-off"
	url := "/workflow-runs/" + ids[0]
	if len(ids) > 1 {
		title = fmt.Sprintf("%d runs wait for your sign-off", len(ids))
		url = "/workflows?status=waiting" // the Needs you tab
	}
	return pendingPush{accountID: account, msg: webpush.Message{
		Title: clipRunes(title, 60),
		Body:  clipRunes(strings.Join(labels, " · "), 200),
		URL:   url,
		Tag:   "signoff-digest",
	}}
}
