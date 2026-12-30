package workflow

// Where an ordinary landing goes (docs/workflows.md, Merge queue, Releases). `intelligence workflow land` is one
// command for V1 and V2 runs, and routeLand decides for both of them, once the landing itself is allowed (landV1,
// landAttested): the signed change goes in the merge queue while that lands, or the run lands the ordinary way,
// with the reason kept in repo_land_requests.direct_why. A V1 run pushes itself then, so its reason waits in an
// event until it reports the push.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// landDirectEvent says why a V1 run was told to push by itself.
const landDirectEvent = "land_direct"

// queuedText answers a land that went in the queue.
const queuedText = "Queued for the land service. Do not push. The merge queue lands the signed change with its next release and checks it there. " +
	"A message says when it landed, or why not. Until then there is nothing to do: report this and end your turn."

// routeLand hands r's signed change to k's merge queue and returns what to tell the run, or returns why the run
// lands the ordinary way. head is a V2 run's commit, which must be the signed one ("" for a V1 run, whose
// worktree was rebased and compared with it). attested is the commit whose checks passed.
func (e *Engine) routeLand(ctx context.Context, tx pgx.Tx, k queueRepo, r run, head, attested string) (msg, direct string, err error) {
	a, gate, err := e.releases(ctx, tx, k)
	if err != nil {
		return "", "", err
	}
	if gate != ReleasesLand || !a.container || !a.walled {
		direct, err = whyNoQueue(ctx, tx, k, gate)
		return "", direct, err
	}
	report := runnerReportFrom(ctx)
	if report.Uncommitted != 0 {
		return "", "Its checkout has changes that are not committed.", nil
	}
	if who, why, err := takenOut(ctx, tx, k, r.ID); err != nil {
		return "", "", err
	} else if who != "" {
		return "", fmt.Sprintf("%s took it out of the merge queue: %s", who, cmp.Or(why, "no reason given")), nil
	}
	if direct, err = queueGaveBack(ctx, tx, r); err != nil || direct != "" {
		return "", direct, err
	}
	if can, err := e.canRelease(ctx, tx, k); err != nil {
		return "", "", err
	} else if !can {
		return "", noReleaseHost, nil
	}
	line, err := e.queueLine(ctx, tx, k)
	if err != nil {
		return "", "", err
	}
	h, err := trainEligibility(ctx, tx, a, k, r, line)
	var refusal *Refusal
	if errors.As(err, &refusal) {
		return "", refusal.Msg, nil // such as a change of .intelligence/environment.yaml, or commits that did not come
	}
	if err != nil {
		return "", "", err
	}
	if head != "" && h.Item.Sha != head {
		return "", fmt.Sprintf("The run is at %s, and %s was signed.", shortSha(head), shortSha(h.Item.Sha)), nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, attested, requested_at, status, handover, detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'landing', $8, 'waiting for train assembly')`,
		r.Account, r.ID, k.repo, r.Step, h.Item.Sha, attested, e.Now(), h); err != nil {
		return "", "", err
	}
	if report.HasAgents {
		if err := recordStepAgents(ctx, tx, r); err != nil {
			return "", "", err
		}
	}
	return queuedText, "", e.event(ctx, tx, r, "land_requested", ptr(r.Step), nil, "Handed the signed change to the land service.")
}

const noReleaseHost = "No computer can take a release of the merge queue now."

// canRelease says whether a computer of k's account can take a container release soon. One that was heard from
// lately and is still on another version counts: it updates itself after a deploy, which every landing brings,
// and the change waits for it (waitForReleaseHost).
func (e *Engine) canRelease(ctx context.Context, tx pgx.Tx, k queueRepo) (bool, error) {
	var found bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hosts h JOIN host_keys i ON i.host = h.name AND i.account_id = $1
		WHERE h.runtime IN ('container', 'both') AND h.archived_at IS NULL AND NOT h.draining AND h.last_seen > $2)`,
		k.account, e.Now().Add(-releaseHostSeen)).Scan(&found); err != nil || !found {
		return false, err
	}
	image, err := e.latestRuntimeImage(ctx, tx)
	return image != "", err
}

// noHostEvent says since when a handed-over change waits for a computer to take its release.
const noHostEvent = "release_no_host"

// releaseHostWait is how long a handed-over change waits for one. A deploy has every host update itself, which
// takes minutes. After it the change goes back to its run, which lands the ordinary way.
const releaseHostWait = releaseHoldLimit

// releaseHostSeen is how lately a computer must have been heard from for a change to wait for it.
const releaseHostSeen = 5 * time.Minute

// waitForReleaseHost notes that no computer can take requests, which are in no release, and gives back those that
// waited long enough.
func (e *Engine) waitForReleaseHost(ctx context.Context, tx pgx.Tx, requests []trainRequest) error {
	for _, q := range requests {
		var since *time.Time // of the wait that goes on: a release that was tried ends one
		if err := tx.QueryRow(ctx, `SELECT (SELECT w.at FROM workflow_run_events w WHERE w.run_id = q.run_id AND w.kind = $2 AND w.at >= greatest(q.requested_at,
				(SELECT max(t.ended_at) FROM repo_merge_train_items i JOIN repo_merge_trains t ON t.id = i.train_id WHERE i.run_id = q.run_id)) ORDER BY w.id LIMIT 1)
			FROM repo_land_requests q WHERE q.id = $1`, q.ID, noHostEvent).Scan(&since); err != nil {
			return err
		}
		if since != nil && e.Now().Sub(*since) >= releaseHostWait {
			if err := cancelTrainRequests(ctx, tx, e.Now(), noReleaseHost, "id=$3", q.ID); err != nil {
				return err
			}
			continue
		}
		if since == nil {
			if _, err := tx.Exec(ctx, `WITH q AS (UPDATE repo_land_requests SET detail=$2 WHERE id=$1 RETURNING account_id, run_id, step)
				INSERT INTO workflow_run_events (account_id, run_id, step, kind, at, text) SELECT account_id, run_id, step, $3, $4, $2 FROM q`,
				q.ID, noReleaseHost, noHostEvent, e.Now()); err != nil {
				return err
			}
		}
	}
	return nil
}

// whyNoQueue is why k's merge queue takes no landing at gate.
func whyNoQueue(ctx context.Context, tx pgx.Tx, k queueRepo, gate ReleaseGate) (string, error) {
	var mode, reason string
	var stopped bool
	err := tx.QueryRow(ctx, "SELECT mode, stopped, stopped_reason FROM repo_queue_settings WHERE account_id=$1 AND repo=$2", k.account, k.repo).Scan(&mode, &stopped, &reason)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "This repository has no merge queue.", nil
	case err != nil:
		return "", err
	case gate == ReleasesLand:
		return "The merge queue's release host takes a change only with --train.", nil
	case stopped:
		return strings.TrimSuffix("The merge queue is stopped: "+strings.TrimSpace(reason), ": "), nil
	case mode != runner.QueueLand:
		return "The merge queue does not land: its mode is " + mode + ".", nil
	}
	return "The merge queue does not land: the owner's confirmation does not stand.", nil
}

// queueGaveBack is why r's change, approved as it is now, does not go in the queue again: the queue could not
// come to a verdict on it, or a V2 run's review has to run again, which the land service sees to.
func queueGaveBack(ctx context.Context, tx pgx.Tx, r run) (string, error) {
	var status, detail string
	var tries int
	err := tx.QueryRow(ctx, `SELECT q.status, q.release_tries, q.detail FROM repo_land_requests q JOIN land_approvals a ON a.run_id = q.run_id
		WHERE q.run_id = $1 AND q.handover IS NOT NULL AND (q.handover->>'Change')::bigint = a.change_id ORDER BY q.id DESC LIMIT 1`, r.ID).Scan(&status, &tries, &detail)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	case status == landFailed && tries >= maxTrainRetries:
		return "The merge queue came to no verdict on it: " + detail, nil
	case status == runner.LandReviewNeeded && r.Runtime == RuntimeContainer:
		return "Its review has to run again before it lands: " + detail, nil
	}
	return "", nil
}

// toldToPush says whether r may be about to push what it was told to before: its reservation is open, or it was
// let go without one for this very range. The queue takes no change that its run may be pushing.
func toldToPush(ctx context.Context, tx pgx.Tx, r run, c runner.LandCheck, now time.Time) (told bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_leases WHERE worker_run_id = $1 AND released_at IS NULL AND expires_at > $3)
		OR coalesce((SELECT u.kind = 'land_unshared' AND strpos(u.text, $2) > 0 FROM workflow_run_events u
			WHERE u.run_id = $1 AND u.kind IN ('land_reserved', 'land_unshared', 'landed', 'back') ORDER BY u.id DESC LIMIT 1), false)`,
		r.ID, c.Base+".."+c.Head, now).Scan(&told)
	return told, err
}

// recordDirectPush keeps V1 run r's own push l beside the queue's landings, with the reason it was told. A
// repository with no address that landings know it by has no such row.
func (e *Engine) recordDirectPush(ctx context.Context, tx pgx.Tx, r run, l LandReport) error {
	var origin string
	if err := tx.QueryRow(ctx, "SELECT coalesce(max(origin_url),'') FROM host_repositories WHERE host=$1 AND directory=$2", r.Host, r.Repo).Scan(&origin); err != nil {
		return err
	}
	repo, _ := repoIdentity(r.Repo, r.Host, origin)
	if !queueRepoRe.MatchString(repo) {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, status, base_sha, landed_sha, land_range, files, pushed,
			attempts, requested_at, finished_at, detail, direct_why)
		SELECT $1, $2, $3, $4, $6, 'landed', $5, $6, $5::text || '..' || $6::text, $7, true, 1, $8, $8, 'pushed by the run from its worktree',
			coalesce((SELECT d.text FROM workflow_run_events d WHERE d.run_id = $2 AND d.kind = '`+landDirectEvent+`'
				AND d.id > coalesce((SELECT max(p.id) FROM workflow_run_events p WHERE p.run_id = $2 AND p.kind = 'landed'), 0) ORDER BY d.id DESC LIMIT 1),
				'It pushed without asking to land.')
		WHERE NOT EXISTS (SELECT 1 FROM repo_land_requests WHERE run_id = $2 AND land_range = $5::text || '..' || $6::text AND handover IS NULL)`,
		r.Account, r.ID, repo, r.Step, l.Base, l.Landed, l.Files, e.Now())
	return err
}
