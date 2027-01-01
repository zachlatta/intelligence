package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// The land service (README, V2 workflow runs, Land service; doc 04 §2.3 c), for the V2 runs whose change does
// not go in the merge queue (land_route.go).
//
//   - At its land step (id land) a V2 run's orchestrator asks to land with `intelligence workflow
//     land`: a repo_land_requests row for the run's HEAD (from the host, which adds it to the move)
//     and the newest commit of the run whose required checks passed (attested). After a gate, the
//     request is refused unless every gate's review and sign-off before the step decided on that
//     HEAD or the same change, and its checks passed (landAttested): an edit made after a review
//     or a sign-off never lands.
//   - A repository's requests wait in order for its land lease (repo_land_leases). The server gives
//     the lease to the oldest waiting request and queues run_container_land on its run's host,
//     which lands the commit under it: fetch, rebase on the base branch, the required checks again
//     unless the rebased tree is the attested one (or, with rebase_recheck: disjoint, main's new
//     commits touch none of the change's paths), the public-repository checks on the rebased range,
//     and a push with a token scoped to the repository's land route and minted for this land only.
//     A push rejected because the branch moved tries again, up to 5 times with a jittered backoff.
//   - The outcome ends the request and releases the lease, and the next request gets it, so the
//     runs of one repository land one at a time. Landed tells the orchestrator to carry on; a
//     conflict, a failing check or a failing public check sends the run back to its build step with
//     the text (a base branch that moved under the approved change may need the review again:
//     land_rule.go), and only the third send-back for the same reason has the orchestrator ask Zach.
//
// The grant runs in a transaction of its own, never inside a move's: it writes rows that reference
// other runs, whose own moves may hold their rows.

// LandStepID is the id of the step whose landing the land service does for a V2 run.
const LandStepID = "land"

// landTTL bounds a run_container_land, and its lease: every check's timeout, the tries, and time
// to start.
const landTTL = runner.MaxGateTotal + time.Hour

// maxLandSendBacks is how many times one reason sends a run back to Build before its orchestrator
// asks Zach instead.
const maxLandSendBacks = 2

// Land request statuses (repo_land_requests.status).
const (
	landWaiting  = "waiting"
	landLanding  = "landing"
	landLanded   = "landed"
	landFailed   = "failed"
	landCanceled = "canceled"
	// landUncertain: the push may have happened and nothing proves it (runner.LandUncertain, a result
	// the server cannot take as a land, or none at all from a host that received the command). It is
	// never landed and never retried on its own.
	landUncertain = "uncertain"
	// landEquivalent: the base branch already has every change of the commit, from other commits
	// (runner.LandEquivalent). Nothing was pushed, and landing again would only say so again: the
	// run's checkout is reset to the base branch instead, which the delivery check accepts.
	landEquivalent = "equivalent"
)

func onLandStep(r run) bool {
	return r.Step >= 0 && r.Step < len(r.Def.Steps) && r.Def.Steps[r.Step].ID == LandStepID
}

// landApplies says r's step is a land step the land service lands: a V2 run with a repository.
func landApplies(r run) bool {
	return r.Runtime == RuntimeContainer && r.Repo != "" && onLandStep(r)
}

var (
	landOwnerRe = regexp.MustCompile(`^[a-z0-9-]{1,39}$`)
	landNameRe  = regexp.MustCompile(`^[a-z0-9._-]{1,100}$`)
	landHostRe  = regexp.MustCompile(`^[a-z0-9.-]+$`)
	landBadName = regexp.MustCompile(`[^a-z0-9._-]+`)
)

// landRepoKey is r's repository as the land lease names it: github.com/<owner>/<repo> in lower case
// for an https repository, and local/<hash of its path>/<name> for a file one (tests, mirrors).
func landRepoKey(repo string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(repo))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) == 2 {
			host, owner, name := strings.ToLower(u.Hostname()), strings.ToLower(parts[0]), strings.ToLower(strings.TrimSuffix(parts[1], ".git"))
			if landHostRe.MatchString(host) && landOwnerRe.MatchString(owner) && landNameRe.MatchString(name) {
				return host + "/" + owner + "/" + name, nil
			}
		}
	case "file":
		sum := sha256.Sum256([]byte(u.Path))
		name := landBadName.ReplaceAllString(strings.ToLower(strings.TrimSuffix(u.Path[strings.LastIndex(u.Path, "/")+1:], ".git")), "-")
		if name == "" {
			name = "repo"
		}
		if len(name) > 100 {
			name = name[:100]
		}
		return "local/" + hex.EncodeToString(sum[:6]) + "/" + name, nil
	}
	return "", fmt.Errorf("%s is not a repository the land service can land on", repo)
}

// landRequest: a run has at most one open (waiting or landing) at a time.
type landRequest struct {
	ID                                  int64
	RunID, Repo, Sha, Attested, Status  string
	Kind                                string // land, or revert (verify.go)
	Step, Attempts                      int
	Rechecked, SentBack                 bool
	BaseSha, LandedSha, Detail, Command string
	LeaseID                             *string
	Pushed                              *bool // nil: not known (uncertain, or from before receipts)
	Requested                           time.Time
	Started                             *time.Time
}

const landRequestCols = `id, run_id::text, repo, sha, attested, status, step, attempts, rechecked, sent_back, base_sha, landed_sha, detail,
	coalesce(command_id::text, ''), lease_id::text, requested_at, started_at, kind, pushed`

func scanLandRequest(row pgx.Row) (landRequest, error) {
	var q landRequest
	err := row.Scan(&q.ID, &q.RunID, &q.Repo, &q.Sha, &q.Attested, &q.Status, &q.Step, &q.Attempts, &q.Rechecked, &q.SentBack,
		&q.BaseSha, &q.LandedSha, &q.Detail, &q.Command, &q.LeaseID, &q.Requested, &q.Started, &q.Kind, &q.Pushed)
	return q, err
}

// latestLandRequest is r's newest land request, or nil.
func latestLandRequest(ctx context.Context, tx pgx.Tx, runID string) (*landRequest, error) {
	q, err := scanLandRequest(tx.QueryRow(ctx, `SELECT `+landRequestCols+` FROM repo_land_requests WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, runID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &q, nil
}

func (q *landRequest) open() bool { return q.Status == landWaiting || q.Status == landLanding }

// attestedCommit is the newest commit of r whose required checks all passed, preferring head.
func attestedCommit(ctx context.Context, tx pgx.Tx, runID, head string) (string, error) {
	var sha string
	err := tx.QueryRow(ctx, `SELECT sha FROM gate_attestations WHERE run_id = $1 AND kind = 'check' AND command_id IS NOT NULL
		GROUP BY command_id, sha HAVING bool_and(NOT required OR result = 'pass')
		ORDER BY (sha = $2) DESC, max(id) DESC LIMIT 1`, runID, head).Scan(&sha)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return sha, err
}

// gatesBefore is the gate steps of d before step i, in order.
func gatesBefore(d Definition, i int) []int {
	var gates []int
	for j := 0; j < i && j < len(d.Steps); j++ {
		if d.Steps[j].Kind == KindGate {
			gates = append(gates, j)
		}
	}
	return gates
}

// landReturnStep is the step a land step with gates before it sends an edit back to: its build
// step, else its first gate.
func landReturnStep(d Definition, land int, gates []int) string {
	if to := buildStepBefore(d, land); to >= 0 {
		return d.Steps[to].ID
	}
	return d.Steps[gates[0]].ID
}

// rebasesOf is the commits of r that git proved head an ordinary rebase of when its checks ran
// (gate_attestations.rebase_of, runner.RebaseOf).
func rebasesOf(ctx context.Context, tx pgx.Tx, runID, head string) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT unnest(rebase_of) FROM gate_attestations WHERE run_id = $1 AND sha = $2 AND kind = 'check'`, runID, head)
	if err != nil {
		return nil, err
	}
	shas, err := pgx.CollectRows(rows, pgx.RowTo[string])
	out := map[string]bool{}
	for _, s := range shas {
		out[s] = true
	}
	return out, err
}

// landProblem is a step before the land step whose decision does not cover the commit asked to land.
type landProblem struct {
	step int
	why  string
}

// landAttested checks that every review and sign-off before r's land step still covers head, the
// commit it asks to land, and returns the commit whose checks the land service may trust (attested):
//
//   - the latest review of every gate before the land step is a pass, of head or of a commit head
//     is an ordinary rebase of (runner.RebaseOf, which git proves on the whole tree when head's
//     checks run: Up to date with main's rebase is one; an edit, wherever it is, is not), and the
//     last gate's is of head itself, unless the review a land asked for again at the land step is;
//   - the latest decision of every sign-off step before it approved head or a commit head is an
//     ordinary rebase of (signoff_reviews.sha; one recorded before that was kept counts as the
//     commit of the run's last review before it);
//   - the latest run of the required checks at head passed.
//
// So an edit made after a gate's review or a sign-off never lands, even when a later gate passed
// it: the run goes back to the first step that did not see it, and every decision from there is
// made again. A run with no gate before its land step has no reviewed commit to keep: it lands what
// it has committed, its checks run before the push.
func landAttested(ctx context.Context, tx pgx.Tx, r run, head string) (string, error) {
	gates := gatesBefore(r.Def, r.Step)
	if len(gates) == 0 {
		return attestedCommit(ctx, tx, r.ID, head)
	}
	rebases, err := rebasesOf(ctx, tx, r.ID, head)
	if err != nil {
		return "", err
	}
	// covers says a decision made at sha holds for head: the same commit, or one git proved head an
	// ordinary rebase of. Anything else needs the decision made again.
	covers := func(sha string) bool { return sha == head || rebases[sha] }
	// The base branch moved under the approved change and the review ran again at this step, of head
	// itself (land_rule.go): that is the last gate's review of it.
	again, err := landReviewedAgain(ctx, tx, r, head)
	if err != nil {
		return "", err
	}
	g, err := latestGateRun(ctx, tx, r.ID, head)
	if err != nil {
		return "", err
	}
	if g != nil && !g.finished() {
		return "", runWaits("Waiting for a required gate. The mechanical checks are still running.")
	}
	if again && g == nil {
		return "", conflict("Not landed yet: the review ran again and passed at %s, and its mechanical checks are still running. Run intelligence workflow land --run %s again in a few minutes.",
			shortSha(head), r.ID)
	}
	var problems []landProblem
	last := gates[len(gates)-1]
	for i := 0; i < r.Step; i++ {
		switch r.Def.Steps[i].Kind {
		case KindGate:
			var sha, result string
			err := tx.QueryRow(ctx, `SELECT sha, result FROM gate_attestations WHERE run_id = $1 AND step = $2 AND kind = 'review'
				ORDER BY id DESC LIMIT 1`, r.ID, i).Scan(&sha, &result)
			if errors.Is(err, pgx.ErrNoRows) {
				problems = append(problems, landProblem{i, "no review is recorded"})
				continue
			}
			if err != nil {
				return "", err
			}
			switch {
			case result != runner.GatePass:
				problems = append(problems, landProblem{i, fmt.Sprintf("its latest review is %s, at %s", result, shortSha(sha))})
			case i == last && sha != head && !again:
				problems = append(problems, landProblem{i, fmt.Sprintf("its latest review passed %s, not this commit", shortSha(sha))})
			case !covers(sha):
				problems = append(problems, landProblem{i, fmt.Sprintf("its latest review passed %s, a different change (not this commit, nor one it is a clean rebase of)", shortSha(sha))})
			}
		case KindSignoff:
			why, err := signoffCovers(ctx, tx, r, i, covers)
			if err != nil {
				return "", err
			}
			if why != "" {
				problems = append(problems, landProblem{i, why})
			}
		}
	}
	if g == nil || !g.passed() {
		problems = append(problems, landProblem{last, "the required mechanical checks have not passed at this commit"})
	}
	if len(problems) == 0 {
		return head, nil
	}
	first := problems[0].step
	var b strings.Builder
	fmt.Fprintf(&b, "Not landed: %s is not the change the run's gates reviewed and its sign-off approved, so nothing was queued.\n", shortSha(head))
	for _, p := range problems {
		first = min(first, p.step)
		fmt.Fprintf(&b, "\n- step %d (%s): %s.", p.step+1, r.Def.Steps[p.step].Title, p.why)
	}
	fmt.Fprintf(&b, "\n\nDo not commit at the land step. Land the commit the last gate reviewed, or send the run back so each step from the first "+
		"of these decides again at this commit: intelligence workflow back --run %s %s --why '<what changed>'.", r.ID, r.Def.Steps[first].ID)
	return "", conflict("%s", b.String())
}

// signoffCovers says why sign-off step i of r does not cover the commit covers is about, "" when
// it does.
func signoffCovers(ctx context.Context, tx pgx.Tx, r run, i int, covers func(string) bool) (string, error) {
	var decision string
	var sha *string
	var created time.Time
	err := tx.QueryRow(ctx, `SELECT decision, sha, created_at FROM signoff_reviews WHERE run_id = $1 AND step = $2 ORDER BY id DESC LIMIT 1`,
		r.ID, i).Scan(&decision, &sha, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		return "no sign-off decision is recorded", nil
	}
	if err != nil {
		return "", err
	}
	if decision != reviewAuto && decision != reviewHuman {
		return "its sign-off was not decided (" + decision + ")", nil
	}
	if sha == nil {
		// Decided before the commit was kept: it decided on the commit the run's last review before
		// it passed, which the run left that gate at.
		var before string
		err := tx.QueryRow(ctx, `SELECT sha FROM gate_attestations WHERE run_id = $1 AND kind = 'review' AND created_at <= $2
			ORDER BY created_at DESC, id DESC LIMIT 1`, r.ID, created).Scan(&before)
		if errors.Is(err, pgx.ErrNoRows) {
			return "its sign-off recorded no commit", nil
		}
		if err != nil {
			return "", err
		}
		sha = &before
	}
	if covers(*sha) {
		return "", nil
	}
	return fmt.Sprintf("its sign-off decided on %s, a different change (not this commit, nor one it is a clean rebase of)", shortSha(*sha)), nil
}

// land is the land move: it asks the land service to land the run's HEAD, or says where its land
// stands.
func (e *Engine) land(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	if m.Train {
		return "", conflict("A train requires an explicit handover.")
	}
	if m.Tag != nil {
		return e.landTag(ctx, tx, r, m)
	}
	if msg, status, err := trainStanding(ctx, tx, r); status != "" || err != nil {
		return msg, err
	}
	if r.Runtime != RuntimeContainer {
		return e.landV1(ctx, tx, r, m) // land_rule.go: its worker pushes
	}
	if !onLandStep(r) {
		return "", conflict("land runs at a step with id %q; this run is at step %d.", LandStepID, r.Step+1)
	}
	if r.Repo == "" {
		return "", conflict("This run has no repository: there is nothing to land.")
	}
	key, err := landRepoKey(r.Repo)
	if err != nil {
		return "", conflict("%s", err)
	}
	if said, err := pushedStanding(ctx, tx, r.ID); err != nil || said != "" {
		return said, err
	}
	q, err := latestLandRequest(ctx, tx, r.ID)
	if err != nil {
		return "", err
	}
	if q != nil && q.open() {
		return e.landStanding(ctx, tx, r, *q)
	}
	v, err := latestVerification(ctx, tx, r.ID)
	if err != nil {
		return "", err
	}
	if v != nil && v.Status == verifyVerifying {
		held, err := deployHeld(ctx, tx, *v)
		if err != nil {
			return "", err
		}
		return verificationStanding(r, *v) + held, nil
	}
	head := runnerReportFrom(ctx).Head
	if head == "" {
		return "", conflict("Not landed: Intelligence could not read this V2 run's HEAD from its container. Run land with " +
			"`intelligence workflow` inside the run's container (through its agent socket), and try again.")
	}
	if q != nil && q.Status == landLanded && q.Sha == head && q.Step == r.Step {
		if v != nil && v.LandRequestID == q.ID {
			return verificationStanding(r, *v), nil
		}
		return landedMessage(r, *q), nil
	}
	if err := mustPush(ctx, tx, r, head); err != nil {
		return "", err
	}
	attested, err := landAttested(ctx, tx, r, head)
	if err != nil {
		return "", err
	}
	msg, direct, err := e.routeLand(ctx, tx, queueRepo{r.Account, key}, r, head, attested)
	if err != nil || msg != "" {
		return msg, err
	}
	nq, err := scanLandRequest(tx.QueryRow(ctx, `INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, attested, requested_at, direct_why)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+landRequestCols, r.Account, r.ID, key, r.Step, head, attested, e.Now(), direct))
	if err != nil {
		return "", err
	}
	text := "Asked to land " + shortSha(head) + " on " + key + "."
	if attested == "" {
		text += " No commit of this run has passing checks: they run before the push."
	} else if attested != head {
		text += " Its checks passed at " + shortSha(attested) + "."
	}
	if err := e.event(ctx, tx, r, "land_requested", ptr(r.Step), nil, text); err != nil {
		return "", err
	}
	return e.landStanding(ctx, tx, r, nq)
}

// landStanding says where r's open request q stands.
func (e *Engine) landStanding(ctx context.Context, tx pgx.Tx, r run, q landRequest) (string, error) {
	tail := "\n\nEnd your turn when you have nothing else to do for this step: a message will say when it lands, or why not " +
		"(a conflict or a failing check sends the run back to its build step with the text). `intelligence workflow land --run " +
		r.ID + "` again only says where it stands."
	if q.Kind == landKindRevert {
		return fmt.Sprintf("Reverting: the deploy failed its verification, and the land service is landing %s, its revert, on %s (%s). "+
			"End your turn: a message will say how it went.", shortSha(q.Sha), q.Repo, q.Status), nil
	}
	if q.Status == landLanding && q.Started != nil {
		return fmt.Sprintf("Landing %s on %s: under the repository's land lease since %s, the runner fetches the base branch, rebases this "+
			"commit on it, runs the required checks again unless the tree is one whose checks passed, runs the public-repository checks on "+
			"the rebased range and pushes, never with a force.%s", shortSha(q.Sha), q.Repo, q.Started.UTC().Format(time.RFC3339), tail), nil
	}
	var ahead int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM repo_land_requests WHERE account_id = $1 AND repo = $2 AND status IN ('waiting', 'landing') AND id < $3`,
		r.Account, q.Repo, q.ID).Scan(&ahead); err != nil {
		return "", err
	}
	k, turn := queueRepo{r.Account, q.Repo}, ""
	if a, gate, err := e.ordinaryGate(ctx, tx, k); err != nil {
		return "", err
	} else if gate == ReleasesLand {
		if turn, _, err = e.ordinaryTurn(ctx, tx, k, a, r.ID); err != nil {
			return "", err
		}
		if turn != "" {
			turn = " " + turn
		}
	}
	return fmt.Sprintf("Landing %s on %s: waiting for the repository's land lease (%d %s ahead).%s The runs of one repository land "+
		"one at a time, each rebased on what the last one pushed.%s", shortSha(q.Sha), q.Repo, ahead, plural(ahead, "land", "lands"), turn, tail), nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func landedMessage(r run, q landRequest) string {
	if q.Pushed != nil && !*q.Pushed {
		return fmt.Sprintf("Landed %s on %s: the base branch already had this very commit (at %s), so this land pushed nothing, and there is "+
			"no deploy of it to verify. Carry on with the rest of this step, then intelligence workflow next --run %s.",
			shortSha(q.Sha), q.Repo, shortSha(q.BaseSha), r.ID)
	}
	how := fmt.Sprintf("as %s, rebased on %s", shortSha(q.LandedSha), shortSha(q.BaseSha))
	if q.LandedSha == q.Sha {
		how = "as it was"
	}
	return fmt.Sprintf("Landed %s on %s %s (%d %s). Its commits are on the base branch: carry on with the rest of this step "+
		"(deploy and verify, as its instructions say), then intelligence workflow next --run %s.",
		shortSha(q.Sha), q.Repo, how, q.Attempts, plural(q.Attempts, "try", "tries"), r.ID)
}

// refuseLeavingLand refuses leaving r's land step while its land is in flight, and after a release that
// failed, but to go back, or to finish on what the server reads now (release_finish.go).
func (e *Engine) refuseLeavingLand(ctx context.Context, tx pgx.Tx, r run, move string) error {
	msg, status, err := trainStanding(ctx, tx, r)
	if err != nil {
		return err
	}
	switch {
	case status != verifyFailed && deliveryReadingFrom(ctx) != nil:
		// It left the step, or stands on something else now: this move was for what it stood on before.
		return conflict("Not moved: the run or its delivery changed while it was read. See where the run is, then go on from there.")
	case status == verifyFailed && move == "next":
		if err := e.finishOnReading(ctx, tx, r, msg); err != nil {
			return err
		}
	case status == verifyVerifying || status == verifyFailed && move != "back":
		return conflict("%s", msg)
	}
	if !landApplies(r) {
		return nil
	}
	q, err := latestLandRequest(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	if q != nil && q.open() {
		return conflict("Not moved: this run's land of %s is %s. Wait for the message that says how it went.", shortSha(q.Sha), q.Status)
	}
	v, err := latestVerification(ctx, tx, r.ID)
	if err != nil || v == nil || v.Status != verifyVerifying {
		return err
	}
	return conflict("Not moved: Intelligence is verifying the deploy of %s. Wait for the message that says how it went.", shortSha(v.Sha))
}

// ReconcileLand gives each repository's free land lease to its oldest waiting request, ends the
// requests whose lease expired, and follows land commands that finished unheard.
func (e *Engine) ReconcileLand(ctx context.Context) error {
	at := e.Now()
	rows, err := e.p.Query(ctx, `SELECT q.command_id::text FROM repo_land_requests q JOIN commands c ON c.id = q.command_id
		WHERE q.status = 'landing' AND (c.status IN ('failed', 'expired', 'succeeded') OR c.expires_at <= $1)
		ORDER BY q.id LIMIT 100`, at)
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
				c.Error = "the host did not land it in time"
			}
		}
		var res hostclient.CommandResult
		if len(c.Result) > 0 {
			_ = json.Unmarshal(c.Result, &res)
		}
		if err := e.finishLand(ctx, c, res); err != nil {
			errs = append(errs, err)
		}
	}
	if err := e.reconcileFinishedContainerTrains(ctx, at); err != nil {
		errs = append(errs, err)
	}
	if err := e.reconcileReleases(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := e.reconcileVerifications(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := e.reconcileMerges(ctx); err != nil {
		errs = append(errs, err)
	}
	rows, err = e.p.Query(ctx, `SELECT DISTINCT account_id, repo FROM repo_land_requests WHERE status IN ('waiting', 'landing') LIMIT 500`)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	type repoKey struct {
		account int64
		repo    string
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (repoKey, error) {
		var k repoKey
		return k, row.Scan(&k.account, &k.repo)
	})
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, k := range keys {
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error { return e.grantLand(ctx, tx, k.account, k.repo) }); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, e.callLandTurns(ctx))...)
}

func (e *Engine) reconcileLandBestEffort(ctx context.Context) {
	if err := e.ReconcileLand(ctx); err != nil && ctx.Err() == nil {
		log.Printf("workflow land reconcile: %v", err)
	}
}

// grantLand gives repo's land lease to its oldest waiting request whose turn it is (ordinaryTurn) when
// the lease is free, and queues the land on that request's run's host. It holds the repository's advisory lock, so two
// grants never give it twice (repo_land_leases_one_live would refuse the second anyway).
func (e *Engine) grantLand(ctx context.Context, tx pgx.Tx, account int64, repo string) error {
	k := queueRepo{account, repo}
	bound, _, err := e.authority(ctx, tx, k)
	if err != nil {
		return err
	}
	boundLane := bound.lane(k)
	if err := lockLandRepo(ctx, tx, k); err != nil {
		return err
	}
	var waiting bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_requests WHERE account_id = $1 AND repo = $2 AND status = 'waiting')`,
		account, repo).Scan(&waiting); err != nil || !waiting {
		return err
	}
	if stopped, err := mergingStopped(ctx, tx, account); err != nil {
		return err
	} else if stopped { // the one switch holds V2 landings; no V1 run has such a request
		_, err := tx.Exec(ctx, `UPDATE repo_land_requests SET detail = $3 WHERE account_id = $1 AND repo = $2 AND status = 'waiting' AND detail <> $3`, account, repo, switchedOff)
		return err
	}
	if boundLane != "" {
		if err := lockLandLane(ctx, tx, k, boundLane); err != nil {
			return err
		}
	}
	if err := e.endLeases(ctx, tx, k, boundLane); err != nil {
		return err
	}
	a, gate, err := e.ordinaryGate(ctx, tx, k)
	if err != nil {
		return err
	}
	var lane *string // shared with the queue's releases
	at := e.Now()
	if gate != ReleasesOff {
		aLane := a.lane(k)
		if busy, err := e.ordinaryBusy(ctx, tx, k, aLane); err != nil || busy {
			return err
		}
		lane = &aLane
	} else if _, err := tx.Exec(ctx, `UPDATE repo_land_leases SET released_at = $3 WHERE account_id = $1 AND repo = $2 AND worker_run_id IS NOT NULL AND released_at IS NULL`,
		account, repo, at); err != nil { // a worktree's reservation counts only beside releases
		return err
	}
	var held bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_leases WHERE account_id = $1 AND repo = $2 AND released_at IS NULL)`,
		account, repo).Scan(&held); err != nil || held {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT `+landRequestCols+` FROM repo_land_requests
		WHERE account_id = $1 AND repo = $2 AND status = 'waiting' ORDER BY id`, account, repo)
	if err != nil {
		return err
	}
	requests, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (landRequest, error) { return scanLandRequest(row) })
	if err != nil {
		return err
	}
	for _, q := range requests {
		// Read, not locked: the run's own move may hold its row, and never waits on this grant.
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", q.RunID))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err != nil || r.Step != q.Step || !landApplies(r) || (r.Status != Running && r.Status != Stalled && r.Status != WaitingGateway && r.Status != WaitingQuota) {
			if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status = 'canceled', finished_at = $2,
				detail = 'the run left its land step before the land lease was free' WHERE id = $1`, q.ID, at); err != nil {
				return err
			}
			continue
		}
		var ahead string
		if inLine, err := e.lineHolds(ctx, tx, k, gate); err != nil {
			return err
		} else if inLine {
			wait, before, err := e.ordinaryTurn(ctx, tx, k, a, q.RunID)
			if err != nil {
				return err
			}
			if wait != "" { // one behind it may still go: its change was taken out of the queue
				if err := e.noteLandTurn(ctx, tx, r, q, wait); err != nil {
					return err
				}
				continue
			}
			ahead = before
		}
		var lease string
		if err := tx.QueryRow(ctx, `INSERT INTO repo_land_leases (account_id, repo, run_id, acquired_at, expires_at, release_lane)
			VALUES ($1, $2, $3, $4, $5, $6) RETURNING id::text`, account, repo, q.RunID, at, at.Add(landTTL), lane).Scan(&lease); err != nil {
			return err
		}
		// The land is bound to the run's container generation and repository: a host whose container
		// is another runs nothing.
		var gen *int
		var g int
		if err := tx.QueryRow(ctx, `SELECT generation FROM containers WHERE run_id = $1 AND current`, q.RunID).Scan(&g); err == nil {
			gen = &g
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		approval, err := landServiceApproval(ctx, tx, r, q)
		if err != nil {
			return err
		}
		args, err := json.Marshal(hostclient.RunContainerLandArgs{RunID: q.RunID, Sha: q.Sha, Attested: q.Attested, RequestID: q.ID,
			Generation: gen, Repo: r.Repo, Approval: approval})
		if err != nil {
			return err
		}
		c, err := fleet.EnqueueTx(ctx, tx, r.Host, hostclient.RunContainerLandKind, args, landTTL, at)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status = 'landing', lease_id = $2, command_id = $3, started_at = $4, detail = '' WHERE id = $1`,
			q.ID, lease, c.ID, at); err != nil {
			return err
		}
		if err := e.event(ctx, tx, r, "land_started", ptr(q.Step), nil,
			fmt.Sprintf("Landing %s on %s: the run holds the repository's land lease.", shortSha(q.Sha), repo)+ahead); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
		return err
	}
	return nil
}

// landCommandUpdated follows a finished run_container_land: it ends its request, releases the
// lease, tells the orchestrator (sending the run back to Build when the land cannot go on) and
// gives the lease to the next waiting request.
func (e *Engine) landCommandUpdated(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	if c.Status != hostclient.CommandSucceeded && c.Status != hostclient.CommandFailed && c.Status != hostclient.CommandExpired {
		return nil // still running
	}
	return e.finishLand(ctx, c, res)
}

func (e *Engine) finishLand(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	var account int64
	var repo string
	var notice *landNotice
	ctx, flushEnded := e.collectEndedRuns(ctx)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx, c.Host); err != nil {
			return err
		}
		var runID string
		if err := tx.QueryRow(ctx, `SELECT run_id::text FROM repo_land_requests WHERE command_id = $1 AND status = 'landing'`, c.ID).Scan(&runID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		// The run's row first, as a move takes it, then the request's.
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", runID))
		if err != nil {
			return err
		}
		q, err := scanLandRequest(tx.QueryRow(ctx, `SELECT `+landRequestCols+` FROM repo_land_requests WHERE command_id = $1 AND status = 'landing' FOR UPDATE`, c.ID))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		account, repo = r.Account, q.Repo
		at := e.Now()
		var args hostclient.RunContainerLandArgs
		_ = json.Unmarshal(c.Args, &args)
		var l *runner.LandResult
		if c.Status == hostclient.CommandSucceeded && res.RunContainer != nil && res.RunContainer.Land != nil {
			l = res.RunContainer.Land
		}
		v := judgeLand(c, q, args, l)
		_, gate, err := e.releases(ctx, tx, queueRepo{account, repo})
		if err != nil {
			return err
		}
		if q.LeaseID != nil && !v.holdLease && (gate != ReleasesLand || v.status != landUncertain) {
			if _, err := tx.Exec(ctx, `UPDATE repo_land_leases SET released_at = $2 WHERE id = $1 AND released_at IS NULL`, *q.LeaseID, at); err != nil {
				return err
			}
		}
		if stopped, err := mergingStopped(ctx, tx, account); err != nil {
			return err
		} else if stopped && v.status == landFailed && !v.holdLease && r.Step == q.Step && serviceCanTell(r) {
			// Nothing was pushed, as merging was switched off meanwhile: it keeps its place, and lands once that is on again.
			_, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status = 'waiting', lease_id = NULL, command_id = NULL, started_at = NULL, detail = $2 WHERE id = $1`, q.ID, switchedOff)
			return err
		}
		status, detail := v.status, v.detail
		q.Status, q.Detail, q.Pushed = status, detail, v.pushed
		var checks, deploy, receipt []byte
		var rng, branch, skipped *string
		var files *int
		if l != nil && l.Sha == q.Sha {
			// Only what the verdict took is kept, and only values the table accepts: a result taken as
			// uncertain keeps its receipt and tries, nothing it claimed.
			q.Attempts, q.Rechecked = max(l.Attempts, 0), l.Rechecked && status != landUncertain
			if commitRe.MatchString(l.Base) {
				q.BaseSha = l.Base
			}
			if status == landLanded {
				q.LandedSha = l.Landed
			}
			if l.Receipt != nil {
				receipt, _ = json.Marshal(l.Receipt)
			}
			if l.Protocol >= runner.LandProtocol && status != landUncertain {
				// What a current runner proved, its checks' outputs left out (detail has the failing ones).
				kept := make([]runner.GateOutcome, 0, len(l.Checks))
				for _, ck := range l.Checks {
					ck.Output = ""
					ck.Tests = nil
					kept = append(kept, ck)
				}
				checks, _ = json.Marshal(kept)
				b, sk := l.Branch, l.RecheckSkipped
				if runner.ValidBranch(b) {
					branch = &b
				}
				skipped = &sk
				empty, n := "", 0
				rng, files = &empty, &n
				if v.pushed != nil && *v.pushed && l.Files >= 0 {
					rg, f := l.Range, l.Files
					rng, files = &rg, &f
					if l.Deploy != nil {
						deploy, _ = json.Marshal(l.Deploy)
					}
				}
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status = $2, detail = $3, attempts = $4, rechecked = $5, base_sha = $6,
			landed_sha = $7, finished_at = $8, pushed = $9, land_range = $10, files = $11, branch = $12, recheck_skipped = $13, checks = $14,
			deploy = $15, receipt = $16 WHERE id = $1`, q.ID, q.Status, q.Detail, q.Attempts, q.Rechecked, q.BaseSha, q.LandedSha, at,
			q.Pushed, rng, files, branch, skipped, checks, deploy, receipt); err != nil {
			return err
		}
		saveLandTests(ctx, tx, account, q, l)
		pushed := v.pushed != nil && *v.pushed
		if status == landLanded && pushed && l != nil && commitRe.MatchString(q.BaseSha) && q.LandedSha != q.BaseSha {
			// main moved by this land's own push: the other live runs on the repository are told once this commits
			notice = &landNotice{account: r.Account, runID: r.ID, title: r.TaskSummary, repo: r.Repo, host: r.Host, base: q.BaseSha,
				landed: q.LandedSha, files: l.Files, renamed: l.Renamed, filesUnknown: l.Files == 0, revert: q.Kind == landKindRevert}
			if strings.TrimSpace(notice.title) == "" {
				notice.title = r.Title
			}
		}
		text := landEventText(q)
		if q.Kind == landKindRevert {
			text = "Revert (auto_revert): " + text
		}
		if err := e.event(ctx, tx, r, "land_"+landEventKind(status), ptr(q.Step), nil, text); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID)); err != nil {
			return err
		}
		if !serviceCanTell(r) || r.Step != q.Step {
			return nil // the run moved on or ended: nothing to tell
		}
		if err := e.wakeForService(ctx, tx, &r, "Resumed: the land service finished."); err != nil {
			return err
		}
		if q.Kind == landKindRevert {
			return e.finishRevert(ctx, tx, r, q) // verify.go: never a send-back
		}
		if l != nil && l.Check != nil && (status == runner.LandReviewNeeded || status == runner.LandPatchChanged || (status == landLanded && pushed)) {
			told, err := e.landCompared(ctx, tx, r, *l.Check)
			if err != nil || told {
				return err
			}
		}
		switch status {
		case runner.LandReviewNeeded, runner.LandPatchChanged:
			// The approval it was compared with no longer stands: a new land compares again.
			return e.sendInput(ctx, tx, r, "message", "Land did not finish", fmt.Sprintf("Landing %s pushed nothing: the approval it was compared "+
				"with changed meanwhile. Run intelligence workflow land --run %s again.", shortSha(q.Sha), r.ID), nil)
		case landLanded:
			if pushed && l != nil && l.Deploy != nil && l.Deploy.VersionURL != "" && commitRe.MatchString(q.LandedSha) {
				// The deploy is verified before the orchestrator carries on (verify.go).
				if err := e.startVerification(ctx, tx, r, q, *l.Deploy); err != nil {
					return err
				}
				return e.sendInput(ctx, tx, r, "message", "Landed: verifying the deploy", verifyingMessage(r, q, *l.Deploy), nil)
			}
			return e.sendInput(ctx, tx, r, "message", "Landed", landedMessage(r, q), nil)
		case landFailed:
			return e.sendInput(ctx, tx, r, "message", "Land did not finish", fmt.Sprintf("Landing %s did not finish: %s\n\nThis land "+
				"pushed nothing. Run intelligence workflow land --run %s again to retry it.", shortSha(q.Sha), strings.TrimSpace(detail), r.ID), nil)
		case landUncertain:
			return e.sendInput(ctx, tx, r, "message", "Land outcome unknown", uncertainMessage(r, q), nil)
		case landEquivalent:
			base := "main"
			if l != nil && runner.ValidBranch(l.Branch) {
				base = l.Branch
			}
			return e.sendInput(ctx, tx, r, "message", "Already on the base branch", equivalentMessage(r, q, base), nil)
		}
		return e.sendBackFromLand(ctx, tx, r, q)
	})
	if err != nil {
		return err
	}
	flushEnded()
	if repo == "" {
		return nil
	}
	if notice != nil {
		e.tellSiblingsBestEffort(ctx, *notice)
	}
	return e.landNext(ctx, queueRepo{account, repo}, true)
}

func landEventKind(status string) string {
	switch status {
	case landLanded:
		return "landed"
	case landFailed, landUncertain:
		return "failed"
	}
	return "refused"
}

func landEventText(q landRequest) string {
	switch q.Status {
	case landLanded:
		if q.Pushed != nil && !*q.Pushed {
			return fmt.Sprintf("Landed %s on %s: the base branch already had it (at %s); this land pushed nothing.", shortSha(q.Sha), q.Repo,
				shortSha(q.BaseSha))
		}
		how := "as " + shortSha(q.LandedSha) + ", rebased"
		if q.LandedSha == q.Sha {
			how = "as it was"
		}
		checks := "the checks ran again on the result"
		if !q.Rechecked {
			checks = "its tree was the one whose checks passed"
		}
		return fmt.Sprintf("Landed %s on %s %s on %s, in %d %s; %s.", shortSha(q.Sha), q.Repo, how,
			shortSha(q.BaseSha), q.Attempts, plural(q.Attempts, "try", "tries"), checks)
	case runner.LandReviewNeeded, runner.LandPatchChanged:
		return fmt.Sprintf("Landing %s on %s pushed nothing: %s.", shortSha(q.Sha), q.Repo, strings.TrimSpace(q.Detail))
	case runner.LandConflict:
		return fmt.Sprintf("Landing %s on %s conflicts with the base branch: nothing was pushed (repo_land_requests.detail has the conflict).",
			shortSha(q.Sha), q.Repo)
	case runner.LandChecksFailed, runner.LandPublicFailed:
		return fmt.Sprintf("Landing %s on %s: %s, nothing was pushed (repo_land_requests.detail has the output).", shortSha(q.Sha), q.Repo,
			strings.ReplaceAll(q.Status, "_", " "))
	case landUncertain:
		return fmt.Sprintf("Landing %s on %s may or may not have pushed, and nothing proves which: %s", shortSha(q.Sha), q.Repo, lastLines(q.Detail, 30))
	}
	return fmt.Sprintf("Landing %s on %s: %s. %s", shortSha(q.Sha), q.Repo, strings.ReplaceAll(q.Status, "_", " "), lastLines(q.Detail, 30))
}

// failedChecksText is the failing checks of a land, with the tails of their output.
func failedChecksText(l *runner.LandResult) string {
	var b strings.Builder
	b.WriteString(l.Detail)
	for _, c := range l.Checks {
		if c.Result == runner.GatePass || c.Result == runner.GateSkipped {
			continue
		}
		fmt.Fprintf(&b, "\n\n- %s (%s): %s", c.Name, c.Run, c.Result)
		if tail := lastLines(strings.TrimSpace(c.Output), 20); tail != "" {
			fmt.Fprintf(&b, "\n\n```\n%s\n```", tail)
		}
	}
	return b.String()
}

// buildStep is the step a land sends a run back to: the step with id build, else the first work
// step before the land step; -1 when there is none.
func buildStep(r run) int { return buildStepBefore(r.Def, r.Step) }

// buildStepBefore is the step a land at step land of d sends the run back to: the step with id
// build, else the first work step before land; -1 when there is none.
func buildStepBefore(d Definition, land int) int {
	if i := d.Index("build"); i >= 0 && i < land {
		return i
	}
	for i := 0; i < land && i < len(d.Steps); i++ {
		if d.Steps[i].Kind == KindStep {
			return i
		}
	}
	return -1
}

// sendBackFromLand sends r back to its build step with why q did not land, or, the third time for
// the same reason, has its orchestrator ask Zach.
func (e *Engine) sendBackFromLand(ctx context.Context, tx pgx.Tx, r run, q landRequest) error {
	reason := map[string]string{runner.LandConflict: "conflicts with the base branch", runner.LandChecksFailed: "fails its required checks after the rebase",
		runner.LandPublicFailed: "fails the public-repository check on the rebased range"}[q.Status]
	var before int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM repo_land_requests WHERE run_id = $1 AND status = $2 AND sent_back`, r.ID, q.Status).Scan(&before); err != nil {
		return err
	}
	to := buildStep(r)
	detail := strings.TrimSpace(q.Detail)
	if before >= maxLandSendBacks || to < 0 {
		why := fmt.Sprintf("it has been sent back to Build %d times for this", before)
		if to < 0 {
			why = "the workflow has no build step to send it back to"
		}
		return e.sendInput(ctx, tx, r, "message", "Land needs Zach", fmt.Sprintf("Landing %s %s, and %s. Ask Zach with intelligence workflow ask "+
			"(blocked by: other), with what follows, and what you think should happen.\n\n%s", shortSha(q.Sha), reason, why, detail), nil)
	}
	why := fmt.Sprintf("the land service could not land %s: it %s. Fix it on top of the base branch (git fetch origin, then rebase on it "+
		"and resolve, or fix the check), commit, and bring the run back to its land step.\n\n%s", shortSha(q.Sha), reason, detail)
	msg, err := e.move(withServiceMove(ctx), tx, r, Move{Move: "back", Step: r.Def.Steps[to].ID, Why: why})
	if err != nil {
		return err
	}
	if err := e.checkpointContainer(ctx, tx, r, "back"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET sent_back = true WHERE id = $1`, q.ID); err != nil {
		return err
	}
	r.Step = to
	return e.sendInput(ctx, tx, r, "message", "Sent back to Build by the land service",
		fmt.Sprintf("The land service sent this run back to step %d (%s): landing %s %s (%d of %d send-backs before Zach is asked).\n\n%s",
			to+1, r.Def.Steps[to].Title, shortSha(q.Sha), reason, before+1, maxLandSendBacks+1, msg), nil)
}

type serviceMoveKey struct{}

// withServiceMove marks a move Intelligence makes itself (the land service sending a run back), not
// an agent through the run's agent socket: there is no host report of its agents. It drops the
// report and calling agent ctx carries, which belong to whichever run's move led here.
func withServiceMove(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, runnerReportKey{}, RunnerReport{})
	ctx = context.WithValue(ctx, callerAgentKey{}, "")
	return context.WithValue(ctx, serviceMoveKey{}, true)
}

func serviceMoveFrom(ctx context.Context) bool {
	v, _ := ctx.Value(serviceMoveKey{}).(bool)
	return v
}

// landVerdict is what the server makes of a land command's outcome.
type landVerdict struct {
	status, detail string
	pushed         *bool // whether this land pushed: nil when not known
	holdLease      bool  // an earlier delivery may still be running: the lease stays held until it expires
}

// judgeLand decides what a finished run_container_land proved. Only a result bound to this very
// request and command, whose fields fit its outcome, counts: a landed one needs this land's own
// push of a commit other than its base, with the range between them and a recheck or the reason it
// skipped one. An older host's result (no receipt) counts as landed only when it is complete
// (landed apart from its base, with that range). Anything else that may have pushed is uncertain:
// never landed, and never "nothing was pushed".
func judgeLand(c fleet.Command, q landRequest, args hostclient.RunContainerLandArgs, l *runner.LandResult) landVerdict {
	v := judgeLandResult(c, q, args, l)
	// Nor may an earlier try of the same delivery have pushed. A host from before it settled its answers took git's
	// rejection of a try alone for proof, without reading the branch. Only its counted first try proves it: it also
	// left the count out (0) of a land that ended between two tries.
	if l != nil && l.Attempts != 1 && (l.Receipt == nil || !l.Receipt.Settled) && v.pushed != nil && !*v.pushed && v.status != landLanded {
		return landVerdict{status: landUncertain, detail: fmt.Sprintf("an older host answers that nothing was pushed after %s (%s), and does not "+
			"vouch for each: one may have pushed", map[bool]string{true: "an unknown number of tries", false: fmt.Sprintf("%d tries", l.Attempts)}[l.Attempts <= 0], strings.TrimSpace(v.detail))}
	}
	// A command the server sent more than once may have pushed on an earlier delivery. An answer
	// that nothing was pushed holds only for a command never sent, or as the host's word on every
	// delivery: a replay of its receipt, or an answer that it settled there (a command sent again while
	// the host still ran it has one answer, its first delivery's own). Any other is uncertain.
	if c.Attempts > 1 && (v.status == landFailed || v.status == landEquivalent) {
		sentNever := l == nil && c.SentAt.IsZero()
		recorded := l != nil && l.Receipt != nil && (l.Receipt.Replayed || l.Receipt.Settled)
		if !sentNever && !recorded {
			return landVerdict{status: landUncertain, detail: fmt.Sprintf("this land was delivered %d times, and the answer that nothing was "+
				"pushed is not the host's record of its first delivery (%s): an earlier delivery may have pushed", c.Attempts,
				strings.TrimSpace(v.detail))}
		}
	}
	return v
}

// landBound says that rc is of this very request and command, for the commit, container and repository the server
// granted it for.
func landBound(rc runner.LandReceipt, command string, q landRequest, args hostclient.RunContainerLandArgs) bool {
	return rc.RequestID == q.ID && rc.CommandID == command && rc.RunID == q.RunID && rc.Sha == q.Sha && rc.Attested == q.Attested &&
		(args.Generation == nil || rc.Generation == *args.Generation) && (args.Repo == "" || rc.Repo == args.Repo)
}

func judgeLandResult(c fleet.Command, q landRequest, args hostclient.RunContainerLandArgs, l *runner.LandResult) landVerdict {
	yes, no := true, false
	unsure := func(why string) landVerdict { return landVerdict{status: landUncertain, detail: why} }
	if l == nil {
		why := strings.TrimSpace(c.Error)
		if why == "" {
			why = "the host reported no result"
		}
		if c.Status == hostclient.CommandExpired && c.SentAt.IsZero() {
			// Never sent to the host: nothing ran.
			return landVerdict{status: landFailed, detail: "the host was not connected to receive the land before it expired: " + why, pushed: &no}
		}
		if c.Status == hostclient.CommandExpired {
			why = "the host did not land it in time: " + why
		}
		return unsure(why + ": the land may or may not have pushed")
	}
	if l.Sha != q.Sha {
		return unsure(fmt.Sprintf("the host reported a land of %s, not %s: the land may or may not have pushed", shortSha(l.Sha), shortSha(q.Sha)))
	}
	if l.Receipt == nil && l.Protocol >= runner.LandProtocol {
		// A current runner's result reaches the server through a current host, which binds it: one with
		// no receipt is not bound to this request, whatever it says.
		return unsure("the host's result carries no receipt binding it to this land: the land may or may not have pushed")
	}
	if l.Receipt == nil {
		// An older host: its landed result did not say whether it pushed, and binds nothing.
		if l.Files < 0 || l.Attempts < 0 {
			return unsure("the host's result has a negative count: the land may or may not have pushed")
		}
		switch l.Outcome {
		case runner.LandLanded:
			if commitRe.MatchString(l.Base) && commitRe.MatchString(l.Landed) && l.Landed != l.Base && l.Range == l.Base+".."+l.Landed {
				return landVerdict{status: landLanded, detail: l.Detail, pushed: &yes}
			}
			return unsure(fmt.Sprintf("the host's landed result has no push of its own (base %s, landed %s, range %q): the land may or may not "+
				"have pushed, and an earlier delivery of it may have", shortSha(l.Base), shortSha(l.Landed), l.Range))
		case runner.LandConflict:
			return landVerdict{status: runner.LandConflict, detail: l.Conflict, pushed: &no}
		case runner.LandChecksFailed, runner.LandPublicFailed:
			return landVerdict{status: l.Outcome, detail: failedChecksText(l), pushed: &no}
		}
		// A failed push is unsure too: that host did not prove that it was refused.
		return unsure(strings.TrimSpace(l.Detail + ": the land may or may not have pushed"))
	}
	if !landBound(*l.Receipt, c.ID, q, args) {
		return unsure("the host's result is bound to another request, command, commit, container or repository than this land's: " +
			"the land may or may not have pushed")
	}
	incomplete := func(why string) landVerdict {
		return unsure("the host's landed result is incomplete (" + why + "), so it is not taken as landed: the land may or may not have pushed")
	}
	if l.Protocol < runner.LandProtocol {
		return incomplete("a receipt with no current land result")
	}
	if why := runner.LandEvidenceProblem(*l); why != "" {
		return unsure("the host's result contradicts itself (" + why + "): it is not taken as it says, and the land may or may not have pushed")
	}
	switch l.Outcome {
	case runner.LandLanded:
		switch {
		case !l.Pushed:
			return incomplete("no push of its own")
		case !commitRe.MatchString(l.Base) || !commitRe.MatchString(l.Landed) || l.Landed == l.Base:
			return incomplete("no landed commit apart from its base")
		case l.Range != l.Base+".."+l.Landed:
			return incomplete(fmt.Sprintf("its range %q is not base..landed", l.Range))
		case !runner.ValidBranch(l.Branch):
			return incomplete("no base branch")
		}
		return landVerdict{status: landLanded, detail: l.Detail, pushed: &yes}
	case runner.LandAlreadyLanded:
		if l.Pushed || l.Landed != q.Sha || l.Range != "" || !commitRe.MatchString(l.Base) {
			return incomplete("a no-op with a push or a range")
		}
		return landVerdict{status: landLanded, detail: l.Detail, pushed: &no}
	case runner.LandConflict:
		return landVerdict{status: runner.LandConflict, detail: l.Conflict, pushed: &no}
	case runner.LandChecksFailed, runner.LandPublicFailed:
		return landVerdict{status: l.Outcome, detail: failedChecksText(l), pushed: &no}
	case runner.LandReviewNeeded, runner.LandPatchChanged:
		return landVerdict{status: l.Outcome, detail: l.Detail, pushed: &no}
	case runner.LandEquivalent:
		return landVerdict{status: landEquivalent, detail: l.Detail, pushed: &no}
	case runner.LandPushFailed, runner.LandNotRun:
		return landVerdict{status: landFailed, detail: l.Detail, pushed: &no}
	case runner.LandUncertain:
		return landVerdict{status: landUncertain, detail: l.Detail, holdLease: l.InFlight}
	}
	return unsure(fmt.Sprintf("the host reported an outcome Intelligence does not know (%q): the land may or may not have pushed", l.Outcome))
}

// uncertainMessage tells r's orchestrator its land q may or may not have pushed.
func uncertainMessage(r run, q landRequest) string {
	return fmt.Sprintf("Landing %s may or may not have pushed: %s\n\nThe land service will not retry it on its own, and no deploy was "+
		"verified for it. The run cannot leave this step until a land accounts for its commits, so find out with a new land: run "+
		"intelligence workflow land --run %s (it waits for the repository's land lease, and pushes only what the base branch lacks). "+
		"Its message says where the work is: landed (the base branch has this commit, or it just pushed it), or already on the base branch "+
		"as other commits (an earlier push of this land, rebased), with how to finish from there. Never push yourself. If what it says "+
		"does not match what this run did, ask Zach with intelligence workflow ask --run %s (blocked by: other) with what you found.",
		shortSha(q.Sha), strings.TrimSpace(q.Detail), r.ID, r.ID)
}

// equivalentMessage tells r's orchestrator the base branch already has every change of q's commit,
// and how to finish: the checkout reset to the base branch has nothing left to deliver.
func equivalentMessage(r run, q landRequest, base string) string {
	return fmt.Sprintf("%s already has every change of %s, from other commits: this land pushed nothing, and landing it again would "+
		"only find the same. That is what an earlier push of this run's land looks like (rebased, so its commits differ), or the same "+
		"change from another run.\n\nCheck that origin/%s holds what this step should deliver (git fetch origin, then git log and git diff "+
		"against origin/%s). If it does, make the checkout match it, so the run has nothing left to deliver: git fetch origin, then "+
		"git reset --hard origin/%s. Then carry on with the rest of this step (check its deploy yourself: this land verified none), and "+
		"intelligence workflow next --run %s. If it does not, ask Zach with intelligence workflow ask --run %s (blocked by: other) with what "+
		"you found.\n\n%s", base, shortSha(q.Sha), base, base, base, r.ID, r.ID, strings.TrimSpace(q.Detail))
}
