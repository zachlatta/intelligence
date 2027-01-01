package workflow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// An uncertain land of a single run keeps the land lease, for its push may have happened (land.go). It is
// settled here by what the branch holds, once nothing can push for it any more:
//
//   - its command is over, and succeeded: what a failed one left is no evidence (finishLand);
//   - the host's answer is one judgeLand takes as it is: bound to this very land, and not contradicting itself;
//   - the host settled its receipt (runner.LandReceipt.Settled, or a replay), and does not say that something of
//     it may still run (InFlight), so no delivery of it, late, queued or lost, runs anything on that host any more;
//   - every token its run could push with ended landPushOver ago. A push goes through the gateway, which
//     takes it only with a live token of the land route; the land's process may still run, and cannot push.
//
// Then the branch is read, after all of that. It has the land when it has the run's commit itself, or the
// very commit whose push had no clear outcome (runner.LandResult.Candidate): a rebased form is known by its
// id alone, never by a likeness. It does not have the land when it has neither, and one of these holds:
//
//   - the commit that may have been pushed is known;
//   - no token that could push was live at any time since the lease was given;
//   - the branch is at a commit that was known before the rebase, which therefore cannot have the rebased
//     commit in its history.
//
// Anything else proves nothing, and the lease stays until it expires or the owner clears it (/queue).

const (
	// landPushOver is how long after its token's end a push is over. It is also longer than GitHub's
	// answer about a branch may be old (90 seconds), so the reading is of after the push.
	landPushOver = 5 * time.Minute
	// A reading that failed is tried again after landLookRetry, and one that proved nothing after
	// landLookAgain: GitHub answers only a few tries an hour.
	landLookRetry = 10 * time.Minute
	landLookAgain = time.Hour
	// landLooksAtOnce bounds the readings of one pass of the watchdog, which has 30 seconds in all.
	landLooksAtOnce = 2
	// landTipStands is how long /queue shows a reading of the branch, or that there is none.
	landTipStands = time.Minute
)

// heldLandSQL is every lease of a single run that holds the lane at $4 (leaseHolds), with the land it is
// for. Its tokens are those of the land route alone: the broker's own GitHub tokens never leave the server.
const heldLandSQL = `SELECT l.id::text, l.account_id, l.repo, coalesce(l.run_id, l.worker_run_id)::text, l.worker_run_id IS NOT NULL,
	coalesce(nullif(btrim(r.task_summary), ''), r.title), r.host, l.acquired_at, l.expires_at,
	coalesce(q.id, 0), coalesce(q.status, ''), coalesce(q.detail, ''), coalesce(q.sha, ''), coalesce(q.attested, ''), coalesce(q.base_sha, ''),
	coalesce(q.command_id::text, ''), coalesce(c.status IN ('failed', 'expired', 'succeeded') AND c.finished_at IS NOT NULL, false), coalesce(c.status = 'succeeded', false), c.args, c.result,
	p.possible, p.live
	FROM repo_land_leases l
	JOIN workflow_runs r ON r.id = coalesce(l.run_id, l.worker_run_id)
	LEFT JOIN repo_land_requests q ON q.lease_id = l.id AND q.run_id = l.run_id AND q.train_id IS NULL
	LEFT JOIN commands c ON c.id = q.command_id
	CROSS JOIN LATERAL (SELECT coalesce(bool_or(t.ends IS NULL OR t.ends > l.acquired_at), false) AS possible,
			coalesce(bool_or(t.ends IS NULL OR t.ends > $4), false) AS live
		FROM (SELECT least(d.revoked_at, d.expires_at) + $5::interval AS ends FROM derived_credentials d
			JOIN run_credentials rc ON rc.id = d.run_credential_id
			WHERE rc.run_id = l.run_id AND d.kind = 'gateway' AND 'land' = ANY(d.routes)) t) p
	WHERE l.train_id IS NULL AND ` + leaseHolds + ` AND ($1 = 0 OR l.account_id = $1) AND ($2 = '' OR l.repo = $2) AND ($3 = '' OR l.id::text = $3)`

// HeldLand is a single run's hold of the branch.
type HeldLand struct {
	Lease, Repo, Run, Title string
	Worktree                bool // a worktree's reservation, whose run pushes by itself
	Since, Until            time.Time
	Status, Detail          string // of its land request, "" for a worktree's
	Over                    bool   // its command is over
	MayPush                 bool   // a token it could push with is live, or was a moment ago

	account          int64
	request          int64
	host             string
	sha, base        string
	attested         string
	command          string
	succeeded        bool // its command did
	args, result     []byte
	couldPush        bool // a token it could push with was live at some time since Since
	candidate        string
	branch           string // that it goes to, "" for the default one
	OtherBranch      bool   // the answer's branches contradict each other: it is not known which
	settledOnTheHost bool   // and the answer is one to settle by
}

func scanHeldLand(row pgx.CollectableRow) (HeldLand, error) {
	var u HeldLand
	if err := row.Scan(&u.Lease, &u.account, &u.Repo, &u.Run, &u.Worktree, &u.Title, &u.host, &u.Since, &u.Until, &u.request, &u.Status, &u.Detail,
		&u.sha, &u.attested, &u.base, &u.command, &u.Over, &u.succeeded, &u.args, &u.result, &u.couldPush, &u.MayPush); err != nil {
		return u, err
	}
	var res hostclient.CommandResult
	if len(u.result) == 0 || json.Unmarshal(u.result, &res) != nil || res.RunContainer == nil || res.RunContainer.Land == nil {
		return u, nil
	}
	l := res.RunContainer.Land
	rc := l.Receipt
	bound := rc != nil && l.Sha == u.sha && u.boundTo(*rc)
	if l.Branch != "" || rc != nil && rc.Branch != "" {
		if u.OtherBranch = !runner.ValidBranch(l.Branch) || rc != nil && (!bound || rc.Branch != l.Branch); u.OtherBranch {
			return u, nil
		}
		u.branch = l.Branch
	}
	if !bound || l.Protocol < runner.LandProtocol || l.Outcome != runner.LandUncertain || runner.LandEvidenceProblem(*l) != "" {
		return u, nil
	}
	u.candidate = l.Candidate
	if !rc.Settled && l.Attempts != 1 {
		u.base = "" // an older host's last try: its base may have an earlier one's commit
	}
	// An older host's replay may leave out that the run has a base branch of its own.
	u.settledOnTheHost = u.succeeded && !l.InFlight && (rc.Settled || rc.Replayed && u.branch != "")
	return u, nil
}

// boundTo says that rc is of u's land (landBound).
func (u HeldLand) boundTo(rc runner.LandReceipt) bool {
	var args hostclient.RunContainerLandArgs
	return json.Unmarshal(u.args, &args) == nil &&
		landBound(rc, u.command, landRequest{ID: u.request, RunID: u.Run, Sha: u.sha, Attested: u.attested}, args)
}

// unknown says that u's land is over with an outcome nobody knows: the one kind that can be settled.
func (u HeldLand) unknown() bool { return !u.Worktree && u.Status == landUncertain && u.Over }

// settles says that nothing can push for u any more, so that the branch as it is now decides.
func (u HeldLand) settles() bool {
	return u.unknown() && u.settledOnTheHost && !u.MayPush && strings.HasPrefix(u.Repo, "github.com/") && commitRe.MatchString(u.sha)
}

type heldLandReader interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func heldLands(ctx context.Context, q heldLandReader, now time.Time, account int64, repo, lease, lock string) ([]HeldLand, error) {
	rows, err := q.Query(ctx, heldLandSQL+" ORDER BY l.acquired_at, l.id LIMIT 100"+lock, account, repo, lease, now, landPushOver)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanHeldLand)
}

// HeldLands are the single runs that hold repo's branch now, as pool may read them.
func HeldLands(ctx context.Context, pool *pgxpool.Pool, repo string, now time.Time) ([]HeldLand, error) {
	return heldLands(ctx, pool, now, 0, repo, "", "")
}

// SettleUncertainLands ends each uncertain land of a single run that the branch decides, and frees its
// lease. Every server may do it at once: only what is still held and still uncertain under lock is ended.
func (e *Engine) SettleUncertainLands(ctx context.Context) error {
	if e.Delivery.Tip == nil {
		return nil
	}
	held, err := heldLands(ctx, e.p, e.Now(), 0, "", "", "")
	if err != nil {
		return err
	}
	var errs []error
	looks := 0
	for _, u := range held {
		if !u.settles() || looks >= landLooksAtOnce {
			continue
		}
		if at, ok := e.landLooks.Load(u.request); ok && e.Now().Before(at.(time.Time)) {
			continue
		}
		looks++
		end, err := e.landEnd(ctx, u)
		if err != nil || end.status == "" {
			again := landLookAgain
			if err != nil {
				again = landLookRetry
			}
			e.landLooks.Store(u.request, e.Now().Add(again))
			continue
		}
		if err := e.settleLand(ctx, u, end); err != nil {
			errs = append(errs, err)
			continue
		}
		e.landLooks.Delete(u.request)
		// As after any other land: whoever is next in the line goes now (land_line.go).
		if err := e.landNext(ctx, queueRepo{u.account, u.Repo}, true); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// settledLand is what the branch says of an uncertain land; no status when it proves nothing.
type settledLand struct {
	status, landed, tip, branch, why string
}

// landEnd reads the branch for u, for which nothing can push any more.
func (e *Engine) landEnd(ctx context.Context, u HeldLand) (settledLand, error) {
	at, err := e.Delivery.Tip(ctx, u.Repo, u.branch, u.sha)
	if err != nil {
		return settledLand{}, err
	}
	if !commitRe.MatchString(at.Tip) {
		return settledLand{}, errNoObservation
	}
	end := settledLand{tip: at.Tip, branch: at.Branch}
	there := func(at BranchTip, commit string) (settledLand, error) {
		end.tip, end.status, end.landed = at.Tip, landLanded, commit
		end.why = fmt.Sprintf("%s has %s (read at %s, once nothing could push it any more)", at.Branch, shortSha(commit), shortSha(at.Tip))
		return end, nil
	}
	gone := func(how string) (settledLand, error) {
		end.status = landFailed
		end.why = fmt.Sprintf("%s does not have it (read at %s, once nothing could push it any more): %s", at.Branch, shortSha(at.Tip), how)
		return end, nil
	}
	if at.Contains {
		return there(at, u.sha)
	}
	if u.candidate != "" {
		again, err := e.Delivery.Tip(ctx, u.Repo, at.Branch, u.candidate)
		if err != nil {
			return settledLand{}, err
		}
		switch {
		case !commitRe.MatchString(again.Tip) || again.Branch != at.Branch:
			return settledLand{}, errNoObservation
		case again.Contains:
			return there(again, u.candidate)
		case again.Tip != at.Tip: // it moved in between: that it has neither is not known of either tip
			return settledLand{}, errNoObservation
		}
		return gone("nor " + shortSha(u.candidate) + ", the commit it may have pushed")
	}
	if !u.couldPush {
		return gone("the run had no token to push with while it held the lease")
	}
	before, err := e.knownBefore(ctx, u, at.Tip)
	if err != nil {
		return settledLand{}, err
	}
	if before {
		return gone("the branch is where it was before the push could come")
	}
	return settledLand{}, nil
}

// knownBefore says whether the server knew the commit tip before u's land rebased anything: it was the base
// of that land, or in a record from before the lease. A commit made later is never in such a one's history.
func (e *Engine) knownBefore(ctx context.Context, u HeldLand, tip string) (known bool, err error) {
	if tip == u.base {
		return true, nil
	}
	err = e.p.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_leases WHERE account_id = $1 AND repo = $2 AND acquired_at < $3 AND $4 IN (worker_base, worker_head))
		OR EXISTS (SELECT 1 FROM repo_land_requests WHERE account_id = $1 AND repo = $2 AND finished_at < $3 AND $4 IN (base_sha, landed_sha))
		OR EXISTS (SELECT 1 FROM repo_merge_trains WHERE account_id = $1 AND repo = $2 AND ended_at < $3 AND $4 IN (base_sha, tip_sha))`,
		u.account, u.Repo, u.Since, tip).Scan(&known)
	return known, err
}

// lockHeldLand locks u's land and lease and reads them again; false when they are not as they were read,
// or somebody else settles them now.
func (e *Engine) lockHeldLand(ctx context.Context, tx pgx.Tx, u HeldLand) (bool, error) {
	again, err := heldLands(ctx, tx, e.Now(), u.account, u.Repo, u.Lease, " FOR UPDATE OF l SKIP LOCKED")
	if err != nil || len(again) != 1 || again[0].request != u.request {
		return false, err
	}
	var same bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_requests WHERE id = $1 AND status = 'uncertain' AND lease_id = $2::uuid FOR UPDATE SKIP LOCKED)`,
		u.request, u.Lease).Scan(&same)
	return same && again[0].unknown() && !again[0].MayPush && string(again[0].result) == string(u.result), err
}

func (e *Engine) settleLand(ctx context.Context, u HeldLand, end settledLand) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		// The order finishLand has: the host's queue, the run, then its land.
		if err := lockQueue(ctx, tx, u.host); err != nil {
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", u.Run))
		if err != nil {
			return err
		}
		if ok, err := e.lockHeldLand(ctx, tx, u); err != nil || !ok {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_land_leases SET released_at = $2 WHERE id = $1 AND released_at IS NULL`, u.Lease, e.Now()); err != nil {
			return err
		}
		pushed := new(bool) // false: nothing was pushed
		if end.status == landLanded {
			pushed = nil // the branch has it, and nobody saw whose push that was
		}
		detail := end.why + ". Before that: " + strings.TrimSpace(u.Detail)
		q, err := scanLandRequest(tx.QueryRow(ctx, `UPDATE repo_land_requests SET status = $2, landed_sha = $3, pushed = $4, branch = coalesce(nullif(branch, ''), $5), detail = $6
			WHERE id = $1 RETURNING `+landRequestCols, u.request, end.status, end.landed, pushed, end.branch, detail))
		if err != nil {
			return err
		}
		word, kind := "did not land, and nothing was pushed", "failed"
		if end.status == landLanded {
			word, kind = "landed as "+shortSha(end.landed), "landed"
		}
		text := fmt.Sprintf("The landing of %s on %s, whose result was not known, %s: %s. The land lease is free.", shortSha(q.Sha), q.Repo, word, end.why)
		if err := e.event(ctx, tx, r, "land_"+kind, ptr(q.Step), nil, text); err != nil {
			return err
		}
		if err := e.auditRelease(ctx, tx, queueRepo{u.account, u.Repo}, "merge_queue.land_settled", map[string]any{"run_id": u.Run, "lease": u.Lease,
			"request": u.request, "outcome": end.status, "sha": u.sha, "landed": end.landed, "tip": end.tip, "branch": end.branch, "why": end.why}); err != nil {
			return err
		}
		newest, err := latestLandRequest(ctx, tx, u.Run)
		if err != nil || newest == nil || newest.ID != q.ID || q.Kind == landKindRevert || !serviceCanTell(r) || r.Step != q.Step {
			return err // it asked again, moved on or ended: its next land says where it stands
		}
		if err := e.wakeForService(ctx, tx, &r, "Resumed: the land service settled a landing."); err != nil {
			return err
		}
		if end.status == landLanded {
			return e.sendInput(ctx, tx, r, "message", "Landed", text+" Nobody verified its deploy: check it yourself. Then carry on with the rest of "+
				"this step, and intelligence workflow next --run "+r.ID+".", nil)
		}
		return e.sendInput(ctx, tx, r, "message", "Land did not finish", text+" Run intelligence workflow land --run "+r.ID+" again to retry it.", nil)
	})
}

// HeldTip is where the branch that u holds is now, for the owner who clears it; "" when it cannot be read.
func (e *Engine) HeldTip(ctx context.Context, u HeldLand) string {
	type reading struct {
		tip string
		at  time.Time
	}
	if e.Delivery.Tip == nil || !u.unknown() || u.OtherBranch {
		return ""
	}
	if r, ok := e.landTips.Load(u.Lease); ok && e.Now().Sub(r.(reading).at) < landTipStands {
		return r.(reading).tip
	}
	at, err := e.Delivery.Tip(ctx, u.Repo, u.branch, u.sha)
	if err != nil {
		at.Tip = ""
	}
	e.landTips.Store(u.Lease, reading{at.Tip, e.Now()})
	return at.Tip
}

// cannotClear is why the owner cannot clear u whoever reads the branch, nil when they can.
func (u HeldLand) cannotClear() error {
	switch {
	case u.MayPush:
		return conflict("The push of this landing may still be accepted. Nothing was changed. Try again in a few minutes.")
	case u.OtherBranch:
		return conflict("The host's answer contradicts itself about the branch, so it is not known which one to look at. Nothing was changed. "+
			"The branch is free at %s at the latest.", u.Until.UTC().Format(time.RFC3339))
	}
	return nil
}

// releaseHostCanClear is cannotClear of the single run that has lease, where a release host reads the branch,
// which is always read. A lease that holds nothing any more has nothing to look at.
func (e *Engine) releaseHostCanClear(ctx context.Context, q heldLandReader, k queueRepo, lease, read string) error {
	held, err := heldLands(ctx, q, e.Now(), k.account, k.repo, lease, "")
	if err != nil || len(held) != 1 {
		return err
	}
	if err := held[0].cannotClear(); err != nil {
		return err
	}
	if held[0].branch != "" && held[0].branch != read {
		return conflict("This landing goes to %s, and the release host reads %s. Nothing was changed.", held[0].branch, read)
	}
	return nil
}

// clearHeldLand is resolveLandLease where no release host is set up: container releases have none, so the
// server reads the branch itself. Only the lease of a single run's land whose result nobody knows is
// cleared so. The land itself stays uncertain: the owner's word frees the branch, and proves nothing.
func (e *Engine) clearHeldLand(ctx context.Context, actor QueueActor, k queueRepo, a trainAuthority, c QueueSettingsChange, why string) error {
	held, err := heldLands(ctx, e.p, e.Now(), k.account, k.repo, c.ResolveLease, "")
	if err != nil {
		return err
	}
	if len(held) != 1 || !held[0].unknown() {
		return conflict("Only the lease of a landing that is over with an unknown result can be cleared here. Nothing was changed.")
	}
	u := held[0]
	if err := u.cannotClear(); err != nil {
		return err
	}
	if e.Delivery.Tip == nil {
		return conflict("This server cannot read the branch. Nothing was changed.")
	}
	at, err := e.Delivery.Tip(ctx, k.repo, u.branch, u.sha)
	if err != nil {
		return conflict("The branch could not be read. Nothing was changed. Try again in a minute.")
	}
	if at.Tip != c.ObservedTip {
		return conflict("The branch moved to %s since you looked at it. Nothing was changed. Reload the page.", shortSha(at.Tip))
	}
	saw := "did not have"
	if at.Contains {
		saw = "had"
	}
	text := fmt.Sprintf("Owner confirmed senders stopped for lease %s at %s. %s (%s at %s %s the run's commit %s.)", c.ResolveLease, c.ObservedTip, why,
		cmp.Or(at.Branch, "The branch"), shortSha(at.Tip), saw, shortSha(u.sha))
	return e.clearLease(ctx, k, actor, text, withoutWhy(text, why), func(tx pgx.Tx, s queueSettings) error {
		if err := leaseOver(ctx, tx, k, c.ResolveLease); err != nil {
			return err
		}
		if !s.stopped {
			return conflict("Stop the queue before resolving a land lease.")
		}
		if err := lockLandLane(ctx, tx, k, a.lane(k)); err != nil {
			return err
		}
		if ok, err := e.lockHeldLand(ctx, tx, u); err != nil {
			return err
		} else if !ok {
			return conflict("The landing changed meanwhile. Nothing was changed. Reload the page.")
		}
		_, err := tx.Exec(ctx, "UPDATE repo_land_leases SET released_at = $2 WHERE id = $1 AND released_at IS NULL", c.ResolveLease, e.Now())
		return err
	})
}

// clearLease has the owner clear a lease as clear does, and the branch go to the next in line at once.
func (e *Engine) clearLease(ctx context.Context, k queueRepo, actor QueueActor, text string, resolution audit.Words, clear func(tx pgx.Tx, s queueSettings) error) error {
	if err := e.changeQueue(ctx, k, actor, "merge_queue.resolve_lease", "settings", "", text, resolution, clear); err != nil {
		return err
	}
	e.reconcileLandBestEffort(ctx) // the queue is stopped, so ordinary landings are next: V2 lands, V1 is called
	return nil
}
