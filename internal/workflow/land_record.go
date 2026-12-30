package workflow

// One row for each landing (docs/workflows.md, Where a landing goes). The queue's and the land service's landings
// are their own requests. A V1 run pushes by itself, and its row is written as it is told to push, with the reason
// it goes around the queue then (recordTold): uncertain, since nobody follows the push. It is settled when the push
// is seen, whichever comes first: the run's report (landed), or what Git says of the run's commits as it finishes
// (settleFinish). Both hold the repository's land lock, and look for the landing before they write it.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// Reasons of a V1 run's push for which no other is known.
const (
	landUntold     = "It pushed without asking to land."
	landToldBefore = "It was told to push before reasons were kept."
	landUnknown    = "On the base branch as the run finished; nothing says who pushed it."
)

// onBranch says that the land request q has a landing: a release that failed after it landed is on the branch too.
const onBranch = `(q.status = 'landed' OR q.handover IS NOT NULL AND q.landed_sha <> '')`

// landingRepo is the repository r's landings are kept under; false when it has no address they know it by.
func landingRepo(ctx context.Context, tx pgx.Tx, r run) (queueRepo, bool, error) {
	var origin string
	if err := tx.QueryRow(ctx, "SELECT coalesce(max(origin_url),'') FROM host_repositories WHERE host=$1 AND directory=$2", r.Host, r.Repo).Scan(&origin); err != nil {
		return queueRepo{}, false, err
	}
	repo, _ := repoIdentity(r.Repo, r.Host, origin)
	return queueRepo{r.Account, repo}, queueRepoRe.MatchString(repo), nil
}

// recordTold keeps that V1 run r was told to push base..head by itself, and why. Told the same again, it keeps
// the first reason.
func (e *Engine) recordTold(ctx context.Context, tx pgx.Tx, r run, base, head, why string) error {
	k, ok, err := landingRepo(ctx, tx, r)
	if err != nil || !ok {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, status, base_sha, landed_sha, land_range, attempts,
			requested_at, finished_at, detail, direct_why)
		SELECT $1, $2, $3, $4, $6, 'uncertain', $5, $6, $5::text || '..' || $6::text, 1, $7, $7, 'told to push; nothing has shown the push yet', $8
		WHERE NOT EXISTS (SELECT 1 FROM repo_land_requests WHERE run_id = $2 AND handover IS NULL AND landed_sha = $6)`,
		r.Account, r.ID, k.repo, r.Step, base, head, e.Now(), why)
	return err
}

// toldRange says of the range $2 ('base..head') that run $1 was told to push it, by its row or, before those were
// kept, by the event of its reservation.
const toldRange = `(EXISTS (SELECT 1 FROM repo_land_requests WHERE run_id = $1 AND handover IS NULL AND land_range = $2)
	OR EXISTS (SELECT 1 FROM workflow_run_events WHERE run_id = $1 AND kind IN ('land_reserved', 'land_unshared') AND strpos(text, $2) > 0))`

// foundOnBranch says that the queue's last word on run $1's change is that the branch has it already.
const foundOnBranch = `coalesce((SELECT status = 'failed' AND detail LIKE '` + runner.PlanOnMain + `%' FROM repo_land_requests
	WHERE run_id = $1 AND handover IS NOT NULL ORDER BY id DESC LIMIT 1), false)`

// landingKnown answers a report of commit for which r has a landing on record, "" when it has none.
func landingKnown(ctx context.Context, tx pgx.Tx, r run, commit string) (string, error) {
	var queue bool
	var landed string
	err := tx.QueryRow(ctx, `SELECT q.handover IS NOT NULL, q.landed_sha FROM repo_land_requests q WHERE q.run_id = $1 AND q.kind = 'land' AND `+onBranch+`
		AND ($2 = q.landed_sha OR q.handover IS NOT NULL AND ($2 IN (q.sha, q.attested) OR EXISTS (SELECT 1 FROM repo_merge_trains t WHERE t.id = q.train_id AND t.tip_sha = $2)))
		ORDER BY q.id DESC LIMIT 1`, r.ID, commit).Scan(&queue, &landed)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	case queue:
		return fmt.Sprintf("The merge queue landed this change, as %s: it is on record, and this run has no push of its own to report.", shortSha(landed)) + liveCheckNext(r), nil
	}
	return fmt.Sprintf("The push of %s is recorded already.", shortSha(landed)) + liveCheckNext(r), nil
}

// settlePush records that V1 run r pushed l itself, which seen shows. The row of the telling becomes the landing.
// Without one, why is the reason, or that of the last telling when it is "".
func (e *Engine) settlePush(ctx context.Context, tx pgx.Tx, r run, l LandReport, files *int, seen, why string) error {
	k, ok, err := landingRepo(ctx, tx, r)
	if err != nil || !ok {
		return err
	}
	if err := lockLandRepo(ctx, tx, k); err != nil {
		return err
	}
	// Another run may have put the very commit there: then this one pushed nothing. It is not known who did when
	// nobody was told to.
	var pushed *bool
	if err := tx.QueryRow(ctx, `SELECT CASE WHEN EXISTS (SELECT 1 FROM repo_land_requests q WHERE q.account_id = $1 AND q.repo = $2 AND q.run_id <> $3 AND q.landed_sha = $4
		AND `+onBranch+` AND q.pushed IS NOT FALSE) THEN false WHEN $5 THEN true END`, k.account, k.repo, r.ID, l.Landed, l.Base != "").Scan(&pushed); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE repo_land_requests SET status = 'landed', pushed = $3, files = $4, finished_at = $5, detail = $6
		WHERE run_id = $1 AND handover IS NULL AND landed_sha = $2 AND status IN ('uncertain', 'canceled')`, r.ID, l.Landed, pushed, files, e.Now(), seen)
	if err != nil || tag.RowsAffected() > 0 {
		return err
	}
	if why == "" {
		if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT d.text FROM workflow_run_events d WHERE d.run_id = $1 AND d.kind = '`+landDirectEvent+`'
				AND d.id > coalesce((SELECT max(p.id) FROM workflow_run_events p WHERE p.run_id = $1 AND p.kind = 'landed'), 0) ORDER BY d.id DESC LIMIT 1),
			CASE WHEN `+toldRange+` THEN $3 ELSE $4 END)`, r.ID, l.Base+".."+l.Landed, landToldBefore, landUntold).Scan(&why); err != nil {
			return err
		}
	}
	var rng *string
	if l.Base != "" {
		s := l.Base + ".." + l.Landed
		rng = &s
	}
	_, err = tx.Exec(ctx, `INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, status, base_sha, landed_sha, land_range, files, pushed,
			attempts, requested_at, finished_at, detail, direct_why)
		SELECT $1, $2, $3, $4, $6, 'landed', $5, $6, $7, $8, $9, 1, $10, $10, $11, $12
		WHERE NOT EXISTS (SELECT 1 FROM repo_land_requests WHERE run_id = $2 AND landed_sha = $6 AND status = 'landed')`,
		r.Account, r.ID, k.repo, r.Step, l.Base, l.Landed, rng, files, pushed, e.Now(), seen, why)
	return err
}

// ownLanding is a landing of a run, or a push it was told to make, as settleFinish weighs it.
type ownLanding struct {
	Queue, Landed  bool
	Base, Head     string
	Sha, Attested  string
	Reported, Told bool // from an event, with no row
}

// is says whether commit is this landing's, as the run has it or as it landed.
func (o ownLanding) is(commit string) bool {
	return commit == o.Head || o.Queue && (commit == o.Sha || commit == o.Attested) || o.Reported && strings.HasPrefix(commit, o.Head)
}

const seenAtFinish = "on the base branch as the run finished, which did not report it"

// settleFinish settles V1 run r's pushes as it finishes, by what its CLI read in Git: f. A push that it was told to
// make and that is there has landed. So has the newest commit of its own that is there and that no landing on
// record has, though nobody told it to push. What it was told to push and Git does not have is no landing.
func (e *Engine) settleFinish(ctx context.Context, tx pgx.Tx, r run, f FinishReport) error {
	k, ok, err := landingRepo(ctx, tx, r)
	if err != nil || !ok {
		return err
	}
	if err := lockLandRepo(ctx, tx, k); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT q.handover IS NOT NULL, `+onBranch+`, q.base_sha, q.landed_sha, q.sha, q.attested, false, q.status = 'uncertain'
			FROM repo_land_requests q WHERE q.run_id = $1 AND q.kind = 'land' AND (`+onBranch+` OR q.status = 'uncertain')
		UNION ALL SELECT false, true, '', substring(text from '\.\.([0-9a-f]{12}) to the base branch'), '', '', true, false
			FROM workflow_run_events WHERE run_id = $1 AND kind = 'landed' AND text ~ '\.\.[0-9a-f]{12} to the base branch'
		UNION ALL SELECT DISTINCT false, false, m[1], m[2], '', '', false, true FROM workflow_run_events, regexp_match(text, '([0-9a-f]{40,64})\.\.([0-9a-f]{40,64})') m
			WHERE run_id = $1 AND kind IN ('land_reserved', 'land_unshared') AND m IS NOT NULL`, r.ID)
	if err != nil {
		return err
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ownLanding])
	if err != nil {
		return err
	}
	there := f.Pushed
	if there == nil { // a CLI from before it said which are there as they are
		there = f.Landed
	}
	known := func(commit string) bool {
		return slices.ContainsFunc(all, func(o ownLanding) bool { return o.Landed && o.is(commit) })
	}
	for _, o := range slices.Clone(all) {
		if o.Told && slices.Contains(there, o.Head) && !known(o.Head) {
			if err := e.settlePush(ctx, tx, r, LandReport{Base: o.Base, Landed: o.Head}, nil, seenAtFinish, ""); err != nil {
				return err
			}
			all = append(all, ownLanding{Landed: true, Head: o.Head})
		}
	}
	answer, err := landingAnswerOf(ctx, tx, r.ID)
	if err != nil {
		return err
	}
	carried := answer != nil && answer.kind == landedByRun // that run has the row
	// Newest first: what is before a landing on record was pushed after it. A push of its own that this checkout
	// does not know says nothing of when the others came.
	at := slices.IndexFunc(there, known)
	ownPush := slices.ContainsFunc(all, func(o ownLanding) bool { return o.Landed && !o.Queue })
	if len(there) > 0 && !carried && (at > 0 || at < 0 && !ownPush) {
		if err := e.settlePush(ctx, tx, r, LandReport{Landed: there[0]}, nil, seenAtFinish, landUnknown); err != nil {
			return err
		}
		all = append(all, ownLanding{Landed: true, Head: there[0]})
	}
	landed := slices.ContainsFunc(all, func(o ownLanding) bool { return o.Landed })
	_, err = tx.Exec(ctx, `UPDATE repo_land_requests SET status = 'canceled', detail = 'told to push, and the base branch did not have it as the run finished'
		WHERE run_id = $1 AND handover IS NULL AND kind = 'land' AND status = 'uncertain' AND ($2 OR landed_sha = ANY($3))`, r.ID, landed, append([]string{}, f.Commits...))
	return err
}
