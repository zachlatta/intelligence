package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// Post-land deploy verification (README, V2 workflow runs, Deploy verification; doc 04 §2.3 d).
// V2 runs only.
//
//   - When a land lands and the landed commit's gates.yaml names deploy_version_url, the land
//     service does not tell the orchestrator to carry on yet: it records a repo_deploy_verifications
//     row and queues run_container_verify on the run's host. The runner polls the URL until the
//     deploy reports the landed commit (or a later commit that has it), for up to deploy_timeout
//     (30 minutes by default), then runs the checks marked smoke: true against it.
//   - Verified tells the orchestrator to carry on. A failure (a timeout or a failing smoke check)
//     goes by the repository's deploy_on_failure: report (the default) has the orchestrator report
//     it to Zach with the evidence; auto_revert lands the runner's revert of the landed range
//     through the land service (a land request of kind revert, under the same lease, rechecked like
//     any land) and then fails the run with the evidence. A revert that cannot land is reported.
//   - The run cannot leave its land step while its verification or its revert is in flight.

// verifyMargin is how long past its deploy timeout and smoke checks a verification may take: the
// fetch, the scratch checkout and the time to start.
const verifyMargin = 30 * time.Minute

// Deploy verification statuses (repo_deploy_verifications.status).
const (
	verifyVerifying = "verifying"
	verifyFailed    = "failed"
)

// Land request kinds (repo_land_requests.kind).
const (
	landKindLand   = "land"
	landKindRevert = "revert"
)

type deployVerification struct {
	ID, LandRequestID, RevertRequestID             int64
	RunID, Repo, Sha, BaseSha, URL, Policy, Status string
	Command, Seen, Detail, RevertSha               string
	Step, Polls, TimeoutSeconds                    int
	Started                                        time.Time
}

const verificationCols = `id, land_request_id, coalesce(revert_request_id, 0), run_id::text, repo, sha, base_sha, version_url, policy, status,
	coalesce(command_id::text, ''), seen, detail, revert_sha, step, polls, timeout_seconds, started_at`

func scanVerification(row pgx.Row) (deployVerification, error) {
	var v deployVerification
	err := row.Scan(&v.ID, &v.LandRequestID, &v.RevertRequestID, &v.RunID, &v.Repo, &v.Sha, &v.BaseSha, &v.URL, &v.Policy, &v.Status,
		&v.Command, &v.Seen, &v.Detail, &v.RevertSha, &v.Step, &v.Polls, &v.TimeoutSeconds, &v.Started)
	return v, err
}

// latestVerification is r's newest deploy verification, or nil.
func latestVerification(ctx context.Context, tx pgx.Tx, runID string) (*deployVerification, error) {
	v, err := scanVerification(tx.QueryRow(ctx, `SELECT `+verificationCols+` FROM repo_deploy_verifications WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, runID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// startVerification records the deploy verification of the land q and queues it on r's host.
func (e *Engine) startVerification(ctx context.Context, tx pgx.Tx, r run, q landRequest, d runner.DeployConfig) error {
	timeout := d.Timeout
	if timeout <= 0 || timeout > runner.MaxDeployTimeout {
		timeout = runner.DefaultDeployTimeout
	}
	policy := d.OnFailure
	if policy != runner.DeployAutoRevert {
		policy = runner.DeployReport
	}
	at := e.Now()
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO repo_deploy_verifications (account_id, run_id, land_request_id, repo, step, sha, base_sha,
		version_url, timeout_seconds, policy, started_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id`,
		r.Account, r.ID, q.ID, q.Repo, q.Step, q.LandedSha, q.BaseSha, d.VersionURL, int(timeout/time.Second), policy, at).Scan(&id); err != nil {
		return err
	}
	base := q.BaseSha
	if !commitRe.MatchString(base) {
		base = ""
	}
	args, err := json.Marshal(hostclient.RunContainerVerifyArgs{RunID: r.ID, Sha: q.LandedSha, Base: base, VerificationID: id})
	if err != nil {
		return err
	}
	c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerVerifyKind, args, timeout+d.SmokeTimeout+verifyMargin, at)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE repo_deploy_verifications SET command_id = $2 WHERE id = $1`, id, c.ID); err != nil {
		return err
	}
	return e.event(ctx, tx, r, "deploy_verifying", ptr(q.Step), nil, fmt.Sprintf("Verifying the deploy of %s: waiting up to %s for %s to report it, "+
		"then the smoke checks (on failure: %s).", shortSha(q.LandedSha), shortDuration(timeout), d.VersionURL, strings.ReplaceAll(policy, "_", " ")))
}

func verifyingMessage(r run, q landRequest, d runner.DeployConfig) string {
	policy := "the run's orchestrator reports it"
	if d.OnFailure == runner.DeployAutoRevert {
		policy = "the land service reverts what landed and the run fails (auto_revert)"
	}
	return fmt.Sprintf("Landed %s on %s %s. Intelligence now verifies the deploy: it waits for %s to report %s, then runs the "+
		"repository's smoke checks. If the deploy fails, %s.\n\nEnd your turn: a message will say how the deploy went. "+
		"`intelligence workflow land --run %s` only says where it stands.", shortSha(q.Sha), q.Repo, landedHow(q), d.VersionURL,
		shortSha(q.LandedSha), policy, r.ID)
}

func landedHow(q landRequest) string {
	if q.LandedSha == q.Sha {
		return "as it was"
	}
	return fmt.Sprintf("as %s, rebased on %s", shortSha(q.LandedSha), shortSha(q.BaseSha))
}

// verificationStanding says where r's verification v stands, for the land move.
func verificationStanding(r run, v deployVerification) string {
	switch v.Status {
	case verifyVerifying:
		return fmt.Sprintf("Landed %s on %s; verifying its deploy since %s: waiting for %s to report it (up to %ds), then the smoke checks. "+
			"End your turn: a message will say how it went.", shortSha(v.Sha), v.Repo, v.Started.UTC().Format(time.RFC3339), v.URL, v.TimeoutSeconds)
	case runner.VerifyVerified:
		return fmt.Sprintf("Landed %s on %s, and its deploy is verified: %s. Carry on with the rest of this step, then intelligence workflow next --run %s.",
			shortSha(v.Sha), v.Repo, v.Detail, r.ID)
	}
	return fmt.Sprintf("Landed %s on %s, but its deploy failed verification (%s): %s", shortSha(v.Sha), v.Repo,
		strings.ReplaceAll(v.Status, "_", " "), v.Detail)
}

// deployHeld is what holds up the deploy that v waits for, after a space: the server's own new version waits
// for a database dump, or gave up on one. It is "" when nothing does, or nobody here can say.
func deployHeld(ctx context.Context, tx pgx.Tx, v deployVerification) (string, error) {
	if v.URL != runner.SelfDeployURL {
		return "", nil
	}
	held, err := db.DeployWait(ctx, tx, v.Started)
	if held != "" {
		held = " " + held
	}
	return held, err
}

// verifyCommandUpdated follows a finished run_container_verify.
func (e *Engine) verifyCommandUpdated(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	if c.Status != hostclient.CommandSucceeded && c.Status != hostclient.CommandFailed && c.Status != hostclient.CommandExpired {
		return nil // still running
	}
	return e.finishVerify(ctx, c, res)
}

// finishVerify ends the verification c ran, and tells the orchestrator; under auto_revert a failed
// deploy's revert is asked of the land service, whose lease it then grants.
func (e *Engine) finishVerify(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	var account int64
	var repo string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, c.Host); err != nil {
			return err
		}
		var runID string
		if err := tx.QueryRow(ctx, `SELECT run_id::text FROM repo_deploy_verifications WHERE command_id = $1 AND status = 'verifying'`, c.ID).Scan(&runID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", runID))
		if err != nil {
			return err
		}
		v, err := scanVerification(tx.QueryRow(ctx, `SELECT `+verificationCols+` FROM repo_deploy_verifications WHERE command_id = $1 AND status = 'verifying' FOR UPDATE`, c.ID))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var out *runner.VerifyResult
		if c.Status == hostclient.CommandSucceeded && res.RunContainer != nil && res.RunContainer.Verify != nil && res.RunContainer.Verify.Sha == v.Sha {
			out = res.RunContainer.Verify
		}
		checks := []runner.GateOutcome{}
		switch {
		case out == nil:
			v.Status, v.Detail = verifyFailed, c.Error
			if v.Detail == "" {
				v.Detail = "the host reported no result"
			}
			if c.Status == hostclient.CommandExpired {
				v.Detail = "the host did not verify the deploy in time: " + v.Detail
			}
		case out.Outcome == runner.VerifyVerified, out.Outcome == runner.VerifyTimedOut, out.Outcome == runner.VerifySmokeFailed:
			v.Status, v.Detail, v.Seen, v.Polls = out.Outcome, out.Detail, out.Seen, out.Polls
			if out.Checks != nil {
				checks = out.Checks
			}
			if v.Status == runner.VerifyTimedOut {
				held, err := deployHeld(ctx, tx, v)
				if err != nil {
					return err
				}
				if held != "" {
					v.Detail = strings.TrimSuffix(v.Detail, ".") + "." + held
				}
			}
		case out.Outcome == runner.VerifyNone:
			// The landed commit's gates.yaml changed its mind: nothing to verify.
			v.Status, v.Detail = runner.VerifyVerified, out.Detail
		default:
			v.Status, v.Detail = verifyFailed, out.Detail
		}
		cj, err := json.Marshal(checks)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_deploy_verifications SET status = $2, detail = $3, seen = $4, polls = $5, checks = $6, finished_at = $7
			WHERE id = $1`, v.ID, v.Status, v.Detail, v.Seen, v.Polls, cj, e.Now()); err != nil {
			return err
		}
		evidence := verifyEvidence(v, checks)
		kind := "deploy_verified"
		if v.Status != runner.VerifyVerified {
			kind = "deploy_failed"
		}
		if err := e.event(ctx, tx, r, kind, ptr(v.Step), nil, evidence); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID)); err != nil {
			return err
		}
		if !serviceCanTell(r) || r.Step != v.Step {
			return nil // the run moved on or ended: nothing to tell
		}
		if err := e.wakeForService(ctx, tx, &r, "Resumed: the deploy verification finished."); err != nil {
			return err
		}
		switch {
		case v.Status == runner.VerifyVerified:
			return e.sendInput(ctx, tx, r, "message", "Deploy verified", fmt.Sprintf("The deploy of %s is verified: %s. Carry on with the "+
				"rest of this step, then intelligence workflow next --run %s.", shortSha(v.Sha), v.Detail, r.ID), nil)
		case v.Status == verifyFailed:
			return e.sendInput(ctx, tx, r, "message", "Deploy verification did not finish", fmt.Sprintf("Verifying the deploy of %s did not "+
				"finish: %s\n\nCheck the deploy yourself (%s should report %s). If you cannot confirm it is healthy, ask Zach with intelligence "+
				"workflow ask (blocked by: other), with what you found.", shortSha(v.Sha), strings.TrimSpace(v.Detail), v.URL, shortSha(v.Sha)), nil)
		case v.Policy == runner.DeployAutoRevert && out != nil && commitRe.MatchString(out.Revert):
			at := e.Now()
			var reqID int64
			if err := tx.QueryRow(ctx, `INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, kind, requested_at, direct_why)
				VALUES ($1, $2, $3, $4, $5, 'revert', $6, 'It takes back a deploy that failed.') RETURNING id`, r.Account, r.ID, v.Repo, v.Step, out.Revert, at).Scan(&reqID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE repo_deploy_verifications SET revert_sha = $2, revert_request_id = $3 WHERE id = $1`,
				v.ID, out.Revert, reqID); err != nil {
				return err
			}
			if err := e.event(ctx, tx, r, "land_requested", ptr(v.Step), nil, fmt.Sprintf("Asked to land %s, the revert of %s, on %s (auto_revert).",
				shortSha(out.Revert), out.Reverts, v.Repo)); err != nil {
				return err
			}
			account, repo = r.Account, v.Repo
			return e.sendInput(ctx, tx, r, "message", "Deploy failed: reverting", fmt.Sprintf("The deploy of %s failed its verification, and "+
				"this repository reverts a failed deploy (auto_revert): the land service is landing %s, which reverts %s. The run fails "+
				"once the revert lands; a message will say how it went. End your turn.\n\n%s", shortSha(v.Sha), shortSha(out.Revert),
				out.Reverts, evidence), nil)
		}
		note := ""
		if v.Policy == runner.DeployAutoRevert && out != nil && out.NoRevert != "" {
			note = "\n\nNothing was reverted: " + out.NoRevert + "."
		}
		return e.sendInput(ctx, tx, r, "message", "Deploy failed verification", fmt.Sprintf("The deploy of %s failed its verification. "+
			"Report it: ask Zach with intelligence workflow ask --run %s (blocked by: other), with this evidence and what you think should "+
			"happen (the change is on the base branch).%s\n\n%s", shortSha(v.Sha), r.ID, note, evidence), nil)
	})
	if err != nil || repo == "" {
		return err
	}
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.grantLand(ctx, tx, account, repo) })
}

// verifyEvidence is a verification's outcome as Markdown: what the deploy reported and the failing
// smoke checks with the tails of their output.
func verifyEvidence(v deployVerification, checks []runner.GateOutcome) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Deploy verification of %s on %s: %s. %s", shortSha(v.Sha), v.Repo, strings.ReplaceAll(v.Status, "_", " "), strings.TrimSpace(v.Detail))
	for _, c := range checks {
		fmt.Fprintf(&b, "\n\n- smoke check %s (%s): %s", c.Name, c.Run, c.Result)
		if c.Result == runner.GatePass || c.Result == runner.GateSkipped {
			continue
		}
		if tail := lastLines(strings.TrimSpace(c.Output), 20); tail != "" {
			fmt.Fprintf(&b, "\n\n```\n%s\n```", tail)
		}
	}
	return b.String()
}

// verifySummary is a verification's outcome as one plain paragraph, for a run's error: what the
// deploy reported, and each failing smoke check with the last lines of its output.
func verifySummary(v deployVerification, checks []runner.GateOutcome) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Deploy verification of %s: %s. %s.", shortSha(v.Sha), strings.ReplaceAll(v.Status, "_", " "),
		strings.TrimSuffix(strings.TrimSpace(v.Detail), "."))
	for _, c := range checks {
		if c.Result == runner.GatePass || c.Result == runner.GateSkipped {
			continue
		}
		fmt.Fprintf(&b, " Smoke check %s: %s", c.Name, c.Result)
		if tail := strings.Join(strings.Fields(lastLines(strings.TrimSpace(c.Output), 3)), " "); tail != "" {
			fmt.Fprintf(&b, " (%s)", tail)
		}
		b.WriteString(".")
	}
	return b.String()
}

// shortDuration is d without its trailing zero units: 30m, 1h30m, 5s.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// serviceCanTell says r's orchestrator is there to hear what the land service has to say.
func serviceCanTell(r run) bool {
	return r.Status == Running || r.Status == Stalled || r.Status == WaitingGateway || r.Status == WaitingQuota
}

// wakeForService brings r back to running when the land service has something to tell it.
func (e *Engine) wakeForService(ctx context.Context, tx pgx.Tx, r *run, why string) error {
	if r.Status == Stalled {
		if err := e.unstall(ctx, tx, *r, why); err != nil {
			return err
		}
		r.Status = Running
	}
	if r.Status == WaitingGateway || r.Status == WaitingQuota {
		if err := e.setContainerWait(ctx, tx, *r, Running); err != nil {
			return err
		}
		r.Status = Running
	}
	return nil
}

// finishRevert follows the land of a revert (kind revert): landed fails the run with the evidence;
// anything else has the orchestrator ask Zach, since the failing change is still on the base branch.
func (e *Engine) finishRevert(ctx context.Context, tx pgx.Tx, r run, q landRequest) error {
	v, err := scanVerification(tx.QueryRow(ctx, `SELECT `+verificationCols+` FROM repo_deploy_verifications WHERE revert_request_id = $1`, q.ID))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var checks []runner.GateOutcome
	if err == nil {
		_ = tx.QueryRow(ctx, `SELECT checks FROM repo_deploy_verifications WHERE id = $1`, v.ID).Scan(&checks)
	}
	evidence := verifyEvidence(v, checks)
	if q.Status != landLanded {
		return e.sendInput(ctx, tx, r, "message", "Revert did not land", fmt.Sprintf("The deploy of %s failed its verification, and the "+
			"land service could not land its revert %s (%s): the failing change is still on the base branch. Ask Zach now with intelligence "+
			"workflow ask --run %s (blocked by: other), with what follows.\n\n%s\n\nThe revert: %s", shortSha(v.Sha), shortSha(q.Sha),
			strings.ReplaceAll(q.Status, "_", " "), r.ID, evidence, strings.TrimSpace(q.Detail)), nil)
	}
	reverted := fmt.Sprintf("The deploy failed its verification, and the land service reverted it: %s landed as %s on %s.",
		shortSha(q.Sha), shortSha(q.LandedSha), q.Repo)
	if err := e.sendInput(ctx, tx, r, "message", "Deploy failed: reverted", reverted+"\n\n"+evidence+"\n\nThe run is marked failed. "+
		"Archive any sub-agents you started, then end your turn.", nil); err != nil {
		return err
	}
	_, err = e.move(withServiceMove(ctx), tx, r, Move{Move: "fail", Why: reverted + " " + verifySummary(v, checks)})
	return err
}

// reconcileVerifications follows verify commands that finished unheard or outlived their command.
func (e *Engine) reconcileVerifications(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT v.command_id::text FROM repo_deploy_verifications v JOIN commands c ON c.id = v.command_id
		WHERE v.status = 'verifying' AND (c.status IN ('failed', 'expired', 'succeeded') OR c.expires_at <= $1)
		ORDER BY v.id LIMIT 100`, e.Now())
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		c, err := e.reg.Command(ctx, id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if c.Status != hostclient.CommandSucceeded && c.Status != hostclient.CommandFailed {
			c.Status = hostclient.CommandExpired
			if c.Error == "" {
				c.Error = "the host did not verify the deploy in time"
			}
		}
		var res hostclient.CommandResult
		if len(c.Result) > 0 {
			_ = json.Unmarshal(c.Result, &res)
		}
		if err := e.finishVerify(ctx, c, res); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
