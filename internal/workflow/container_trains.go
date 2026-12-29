package workflow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/scheduler"
)

// Devbox-native V2 container merge queue trains:
//
//   - Placement (advanceContainerTrain, wired into ReconcileLand): coalesces ready handovers,
//     selects 1..runner.DefaultMaxBatch items (respecting priority and solo), picks ANY online
//     available V2 container host (permanent or ephemeral burst devbox, preferring most free
//     RAM/CPU in host_capacity), reads the newest published runtime_images.image_ref, inserts
//     repo_merge_trains(runtime='container', state='releasing', release_phase='checking'), and
//     enqueues hostclient.RunContainerTrainKind with sealed runner.ReleaseRules.
//   - Host routes (MintTrainCredentials, AuthorizeTrainBundle, AcquireTrainLease,
//     RevokeTrainCredentials): called by internal/web's 4 V2 train routes.
//   - Completion (finishContainerTrain, wired into CommandUpdated and ReconcileLand): handles
//     pushed, triage_ejected, conflict, base_moved, policy_mismatch, checks_failed, not_run, and
//     uncertain (failing closed on uncertain pushes so no train ever double-pushes).

const (
	containerTrainTTL       = landTTL
	containerTrainPushTTL   = 15 * time.Minute
	containerTrainPidsLimit = 4096
	// Merge trains are single-flight per repo on the landing critical path (running cold
	// linters/tests in a fresh container), so give them up to 4 CPUs / 8 GiB when the host
	// has the capacity rather than starving them at scheduler.DefaultCPUs (1 CPU).
	containerTrainCPUs     = 4.0
	containerTrainMemoryMB = 8192
)

func containerTrainResources(allocCPUs float64, allocMem int64) (float64, int) {
	cpus := scheduler.DefaultCPUs
	if allocCPUs > cpus {
		cpus = min(containerTrainCPUs, allocCPUs)
	}
	defaultMemMB := int(scheduler.DefaultMem >> 20)
	memMB := defaultMemMB
	if allocMemMB := int(allocMem >> 20); allocMemMB > memMB {
		memMB = min(containerTrainMemoryMB, allocMemMB)
	}
	return cpus, memMB
}

// BundleBlobRef identifies a verified bundle object in object storage for streaming to a train
// host (serving both V2 run_artifacts and V1 repo_change_bundles).
type BundleBlobRef struct {
	ObjectKey     string
	ExpectedSHA   string
	ExpectedBytes int64
}

// tryContainerTrainHandover admits an eligible V2 container run calling ordinary `intelligence
// workflow land` into the merge queue handover when a walled container release authority is on.
// Changes touching .intelligence/environment.yaml or .github/workflows/ (or otherwise ineligible
// for a train) return handed=false so e.land falls back to ordinary single-run land.
func (e *Engine) tryContainerTrainHandover(ctx context.Context, tx pgx.Tx, a trainAuthority, k queueRepo, r run, head, attested string) (string, bool, error) {
	if serviceMoveFrom(ctx) {
		return "", false, nil
	}
	if caller := callerAgentIDFrom(ctx); caller != "" && r.Orchestrator != "" && caller != r.Orchestrator {
		return "", false, nil
	}
	report := runnerReportFrom(ctx)
	if report.Uncommitted != 0 {
		return "", false, nil
	}
	line, err := e.queueLine(ctx, tx, k)
	if err != nil {
		return "", false, err
	}
	h, err := trainEligibility(ctx, tx, a, k, r, line)
	if err != nil {
		var refusal *Refusal
		if errors.As(err, &refusal) {
			return "", false, nil // e.g., .intelligence/environment.yaml, .github/workflows/, no bundle
		}
		return "", false, err
	}
	if h.Item.Sha != head {
		return "", false, nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, attested, requested_at, status, handover, detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'landing', $8, 'waiting for train assembly')`,
		r.Account, r.ID, k.repo, r.Step, head, attested, e.Now(), h); err != nil {
		return "", false, err
	}
	if report.HasAgents {
		if err := recordStepAgents(ctx, tx, r); err != nil {
			return "", false, err
		}
	}
	if err := e.event(ctx, tx, r, "land_requested", ptr(r.Step), nil, "Handed the signed change to the land service."); err != nil {
		return "", false, err
	}
	return "Queued for the land service. Do not push.", true, nil
}

// pickContainerTrainHost picks any online available V2 container host for account (permanent OR
// ephemeral burst devbox), preferring the host with the most free RAM and CPU in host_capacity,
// and returns its allocatable CPU/memory bounds for sizing the train container.
func (e *Engine) pickContainerTrainHost(ctx context.Context, q rowQuerier, account int64) (string, float64, int64, error) {
	var (
		host      string
		allocCPUs float64
		allocMem  int64
	)
	err := q.QueryRow(ctx, `SELECT h.name,
		  coalesce(c.allocatable_cpus, h.cpus, 0)::double precision,
		  coalesce(c.allocatable_mem, h.mem_total, 0)::bigint
		FROM hosts h
		JOIN host_keys i ON i.host = h.name AND i.account_id = $1
		LEFT JOIN host_capacity c ON c.host = h.name
		WHERE h.runtime IN ('container', 'both')
		  AND h.archived_at IS NULL
		  AND h.connected
		  AND NOT h.draining
		  AND host_availability(h, $2) = 'available'
		  AND h.client_version = $3
		  AND h.client_version <> ''
		ORDER BY
		  coalesce(c.mem_free, c.allocatable_mem, h.mem_total, 0) DESC,
		  coalesce(c.cpus_free, c.allocatable_cpus, h.cpus, 0) DESC,
		  coalesce(c.active_runs, 0) ASC,
		  h.name ASC
		LIMIT 1`, account, e.Now(), e.Version).Scan(&host, &allocCPUs, &allocMem)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, 0, nil
	}
	return host, allocCPUs, allocMem, err
}

func (e *Engine) hasEligibleContainerTrainHost(ctx context.Context, q rowQuerier, account int64) (bool, error) {
	host, _, _, err := e.pickContainerTrainHost(ctx, q, account)
	return host != "", err
}

func (e *Engine) latestRuntimeImage(ctx context.Context, q rowQuerier) (string, error) {
	var image string
	err := q.QueryRow(ctx, `SELECT image_ref FROM runtime_images ORDER BY published_at DESC, digest LIMIT 1`).Scan(&image)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return image, err
}

// reconcileFinishedContainerTrains follows finished or expired run_container_train commands that
// have not been processed by CommandUpdated yet.
func (e *Engine) reconcileFinishedContainerTrains(ctx context.Context, at time.Time) error {
	rows, err := e.p.Query(ctx, `SELECT t.command_id::text
		FROM repo_merge_trains t
		JOIN commands c ON c.id = t.command_id
		WHERE t.runtime = 'container' AND t.state = 'releasing'
		  AND (c.status IN ('failed', 'expired', 'succeeded') OR c.expires_at <= $1)
		ORDER BY t.created_at LIMIT 100`, at)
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
				c.Error = "the host did not finish the container train in time"
			}
		}
		var res hostclient.CommandResult
		if len(c.Result) > 0 {
			_ = json.Unmarshal(c.Result, &res)
		}
		if err := e.finishContainerTrain(ctx, c, res); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// reconcileContainerTrains advances all DB-sealed container merge queue repos (skipping any repo
// that has a legacy BindReleases env binding).
func (e *Engine) reconcileContainerTrains(ctx context.Context) error {
	rows, err := e.p.Query(ctx, `SELECT DISTINCT account_id, repo FROM (
		SELECT account_id, repo FROM repo_queue_settings WHERE mode = 'land'
		UNION
		SELECT account_id, repo FROM repo_merge_trains WHERE runtime = 'container' AND state = 'releasing'
		UNION
		SELECT account_id, repo FROM repo_land_requests WHERE handover IS NOT NULL AND (status = 'landing' OR `+untoldRelease+`)
	) q ORDER BY account_id, repo LIMIT 500`)
	if err != nil {
		return err
	}
	repos, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (queueRepo, error) {
		var k queueRepo
		return k, row.Scan(&k.account, &k.repo)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, k := range repos {
		if e.hasBinding(k) {
			continue
		}
		errs = append(errs, e.advanceContainerTrain(ctx, k))
		errs = append(errs, e.tellContainerTrains(ctx, k))
	}
	return errors.Join(errs...)
}

type containerTrainCandidate struct {
	req      trainRequest
	item     runner.PlanItem
	title    string
	soloWhy  string
	priority int
}

func (e *Engine) canStartContainerTrain() bool {
	return e.ContainerReleases && (e.ContainerReleaseActive == nil || e.ContainerReleaseActive())
}

var errContainerReleaseStopped = errors.New("server stopped starting container trains")

// advanceContainerTrain coalesces waiting handovers for k, selects 1..runner.DefaultMaxBatch
// ready items (respecting priority and solo), picks an online V2 container host, and enqueues
// hostclient.RunContainerTrainKind.
func (e *Engine) advanceContainerTrain(ctx context.Context, k queueRepo) error {
	if !e.canStartContainerTrain() || e.hasBinding(k) {
		return nil
	}
	var coalesceDelay time.Duration
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`,
			fmt.Sprintf("prepare:%d:%s", k.account, k.repo)).Scan(&locked); err != nil || !locked {
			return err
		}
		settings, err := readQueueSettings(ctx, tx, k)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		a, gate, err := e.releases(ctx, tx, k)
		if err != nil || !a.container {
			return err
		}
		if gate != ReleasesLand {
			return e.dropReleases(ctx, tx, k, whyQuiet(settings))
		}
		var active bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_merge_trains WHERE account_id = $1 AND repo = $2 AND state = 'releasing')`,
			k.account, k.repo).Scan(&active); err != nil || active {
			return err
		}
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_requests WHERE account_id = $1 AND repo = $2 AND status = 'landing' AND handover IS NOT NULL AND train_id IS NULL)`,
			k.account, k.repo).Scan(&waiting); err != nil || !waiting {
			return err
		}
		if e.TrainCoalesce != nil {
			if wait, delay, err := e.shouldCoalesceWaitingHandovers(ctx, tx, k, *e.TrainCoalesce); err != nil || wait {
				coalesceDelay = delay
				return err
			}
		}

		// Select candidate unassigned handovers in priority order, then lock member runs in ID order.
		rows, err := tx.Query(ctx, `SELECT q.id, q.run_id::text, coalesce(i.priority_rank, 0),
				coalesce(nullif(i.solo_why, ''), nullif(i.alone_why, ''), '')
			FROM repo_land_requests q
			LEFT JOIN repo_queue_items i ON i.run_id = q.run_id
			WHERE q.account_id = $1 AND q.repo = $2 AND q.status = 'landing' AND q.handover IS NOT NULL AND q.train_id IS NULL
			ORDER BY i.priority_rank NULLS LAST, q.id
			LIMIT $3`, k.account, k.repo, maxQueueItems)
		if err != nil {
			return err
		}
		type candRow struct {
			ID       int64
			RunID    string
			Priority int
			SoloWhy  string
		}
		cands, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candRow])
		if err != nil || len(cands) == 0 {
			return err
		}
		byRun := make(map[string]candRow, len(cands))
		runIDs := make([]string, 0, len(cands))
		reqIDs := make([]int64, 0, len(cands))
		for _, c := range cands {
			byRun[c.RunID] = c
			runIDs = append(runIDs, c.RunID)
			reqIDs = append(reqIDs, c.ID)
		}
		slices.Sort(runIDs)
		runs := make(map[string]run, len(runIDs))
		for _, id := range runIDs {
			r, err := e.lockRun(ctx, tx, k.account, id)
			if err != nil {
				return err
			}
			runs[id] = r
		}
		rows, err = tx.Query(ctx, `SELECT q.id, q.run_id::text, q.sha, coalesce(q.lease_id::text, ''), q.step, q.handover
			FROM repo_land_requests q
			LEFT JOIN repo_queue_items i ON i.run_id = q.run_id
			WHERE q.id = ANY($1) AND q.status = 'landing' AND q.handover IS NOT NULL AND q.train_id IS NULL
			ORDER BY i.priority_rank NULLS LAST, q.id
			FOR UPDATE OF q`, reqIDs)
		if err != nil {
			return err
		}
		requests, err := pgx.CollectRows(rows, pgx.RowToStructByPos[trainRequest])
		if err != nil || len(requests) == 0 {
			return err
		}
		line, err := e.queueLine(ctx, tx, k)
		if err != nil {
			return err
		}

		var ready []containerTrainCandidate
		now := e.Now()
		for _, q := range requests {
			r := runs[q.RunID]
			cur, err := trainEligibility(ctx, tx, a, k, r, line)
			if err != nil {
				var refusal *Refusal
				if !errors.As(err, &refusal) || refusal == nil {
					return err
				}
				if refusal.HostNotReady {
					continue
				}
				if err := cancelTrainRequests(ctx, tx, now, refusal.Msg, "id = $3", q.ID); err != nil {
					return err
				}
				continue
			}
			if q.Step != cur.Step || q.SHA != cur.Item.Sha || !q.Saved.equal(cur) {
				if err := cancelTrainRequests(ctx, tx, now, "The handover no longer matches this run, approval or queue settings.", "id = $3", q.ID); err != nil {
					return err
				}
				continue
			}
			solo := cur.Item.SoloWhy
			if solo == "" {
				solo = byRun[q.RunID].SoloWhy
			}
			title := strings.TrimSpace(r.TaskSummary)
			if title == "" {
				title = r.Title
			}
			ready = append(ready, containerTrainCandidate{
				req:      q,
				item:     cur.Item,
				title:    title,
				soloWhy:  solo,
				priority: byRun[q.RunID].Priority,
			})
		}
		if len(ready) == 0 {
			return nil
		}

		// Respect DefaultMaxBatch (6) and solo isolation.
		var chosen []containerTrainCandidate
		if ready[0].soloWhy != "" {
			chosen = ready[:1]
		} else {
			for _, c := range ready {
				if c.soloWhy != "" {
					break
				}
				chosen = append(chosen, c)
				if len(chosen) >= runner.DefaultMaxBatch {
					break
				}
			}
		}

		host, allocCPUs, allocMem, err := e.pickContainerTrainHost(ctx, tx, k.account)
		if err != nil || host == "" {
			return err
		}
		trainCPUs, trainMemMB := containerTrainResources(allocCPUs, allocMem)
		image, err := e.latestRuntimeImage(ctx, tx)
		if err != nil || image == "" {
			return err
		}

		// Last, since a land that holds the lane has its run locked.
		if ok, err := e.startRelease(ctx, tx, k, a); err != nil || !ok {
			return err
		}

		branch := a.branchName()
		lane := a.lane(k)
		deadline := now.Add(containerTrainTTL)
		soloWhy := ""
		if len(chosen) == 1 {
			soloWhy = chosen[0].soloWhy
		}
		initialBuild := runner.TrainBuild{
			Host:   host,
			Remote: k.repo,
			Rules:  a.host.Rules,
		}
		// The server may have stopped leading while we waited for the runs' locks.
		if !e.canStartContainerTrain() {
			return errContainerReleaseStopped
		}
		var trainID string
		if err := tx.QueryRow(ctx, `INSERT INTO repo_merge_trains
			(account_id, repo, mode, state, host, runtime, release_phase, release_lane, release_until, release_build, solo_why, created_at)
			VALUES ($1, $2, 'land', 'releasing', $3, 'container', 'checking', $4, $5, $6, $7, $8)
			RETURNING id::text`,
			k.account, k.repo, host, lane, deadline, initialBuild, soloWhy, now).Scan(&trainID); err != nil {
			return err
		}

		trainItems := make([]runner.ContainerTrainItem, 0, len(chosen))
		for i, ch := range chosen {
			if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET train_id = $2, detail = 'running in container train' WHERE id = $1`,
				ch.req.ID, trainID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO repo_merge_train_items
				(train_id, account_id, run_id, place, sha, base_sha, tip_sha, commits, migrations)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 1, '[]'::jsonb)`,
				trainID, k.account, ch.req.RunID, i+1, ch.item.Sha, ch.item.Base, ch.item.Sha); err != nil {
				return err
			}
			trainItems = append(trainItems, runner.ContainerTrainItem{
				ReviewDigest: ch.item.ReviewDigest,
				RequestID:    ch.req.ID,
				RunID:        ch.req.RunID,
				BundleID:     ch.item.Bundle,
				BundleSHA:    ch.item.SHA256,
				BundleBytes:  ch.item.Bytes,
				BaseSHA:      ch.item.Base,
				HeadSHA:      ch.item.Sha,
				Patch:        ch.item.Patch,
				Title:        ch.title,
				SoloWhy:      ch.soloWhy,
				Priority:     ch.priority,
			})
		}

		args := runner.ContainerTrainArgs{
			TrainID:   trainID,
			Repo:      "https://" + k.repo,
			Branch:    branch,
			Image:     image,
			Rules:     a.host.Rules,
			Items:     trainItems,
			CPUs:      trainCPUs,
			MemoryMB:  trainMemMB,
			PidsLimit: containerTrainPidsLimit,
			Deadline:  deadline,
		}
		if err := args.Validate(); err != nil {
			return fmt.Errorf("building container train args: %w", err)
		}
		rawArgs, err := json.Marshal(args)
		if err != nil {
			return err
		}
		if !e.canStartContainerTrain() {
			return errContainerReleaseStopped
		}
		cmd, err := fleet.EnqueueTx(ctx, tx, host, hostclient.RunContainerTrainKind, rawArgs, containerTrainTTL, now)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE repo_merge_trains SET command_id = $2 WHERE id = $1`, trainID, cmd.ID)
		if err == nil && !e.canStartContainerTrain() {
			return errContainerReleaseStopped // roll back the train, its command and the handover assignments together
		}
		return err
	})
	if errors.Is(err, errContainerReleaseStopped) {
		return nil
	}
	if err == nil && coalesceDelay > 0 {
		e.scheduleCoalesceWake(k, coalesceDelay)
	}
	return err
}

// scheduleCoalesceWake schedules one deduplicated wakeup for k after delay so a small batch
// dispatches as soon as its TrainCoalesce MaxWait expires instead of waiting for the next 60s
// watchdog tick. Only active when e.Deferred is wired (real server runtime).
func (e *Engine) scheduleCoalesceWake(k queueRepo, delay time.Duration) {
	if e.Deferred == nil || delay <= 0 || !e.canStartContainerTrain() {
		return
	}
	e.coalesceMu.Lock()
	defer e.coalesceMu.Unlock()
	if e.coalesceTimers == nil {
		e.coalesceTimers = make(map[queueRepo]*time.Timer)
	}
	if _, exists := e.coalesceTimers[k]; exists {
		return
	}
	// Small pad so e.Now().Sub(*OldestAt) >= MaxWait when the wakeup runs.
	wait := delay + 10*time.Millisecond
	e.coalesceTimers[k] = time.AfterFunc(wait, func() {
		e.coalesceMu.Lock()
		delete(e.coalesceTimers, k)
		e.coalesceMu.Unlock()
		if !e.canStartContainerTrain() {
			return
		}
		e.Deferred(func(ctx context.Context) {
			if err := e.advanceContainerTrain(ctx, k); err != nil && ctx.Err() == nil {
				log.Printf("container train coalesce wakeup (%s): %v", k.repo, err)
			}
		})
	})
}

// MintTrainCredentials verifies that trainID is a releasing container train assigned to host with
// a published runtime image, stores containerID on the train, and mints an ephemeral train root
// credential (irt_) plus a read-only git gateway token (igt_, routes: ["git"]).
func (e *Engine) MintTrainCredentials(ctx context.Context, accountID int64, host, trainID, containerID, image string) (runner.TrainCredential, error) {
	if e.RunCreds == nil {
		return runner.TrainCredential{}, conflict("Run credentials store is not configured.")
	}
	if !uuidRe.MatchString(trainID) {
		return runner.TrainCredential{}, ErrNotFound
	}
	containerID = strings.TrimSpace(containerID)
	if host == "" || containerID == "" || !runner.ValidImageRef(image) {
		return runner.TrainCredential{}, bad("train credentials require a host, container id and digest-pinned image")
	}
	_, digest, _ := strings.Cut(image, "@")

	var repo string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var published bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runtime_images WHERE digest = $1)`, digest).Scan(&published); err != nil {
			return err
		}
		if !published {
			return forbidden("runtime image digest %s is not published", digest)
		}
		var state, runtime, trainHost, existingContainer string
		err := tx.QueryRow(ctx, `SELECT repo, state, runtime, host, container_id
			FROM repo_merge_trains WHERE id = $1::uuid AND account_id = $2 FOR UPDATE`,
			trainID, accountID).Scan(&repo, &state, &runtime, &trainHost, &existingContainer)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if trainHost != host {
			return forbidden("this merge train is assigned to another host")
		}
		if state != "releasing" || runtime != "container" {
			return conflict("this merge train is no longer releasing in a container")
		}
		if existingContainer != "" && existingContainer != containerID {
			return conflict("another container already holds credentials for this merge train")
		}
		_, gate, err := e.releases(ctx, tx, queueRepo{accountID, repo})
		if err != nil {
			return err
		}
		if gate != ReleasesLand {
			return conflict("releases are not enabled for %s", repo)
		}
		if existingContainer == "" {
			if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET container_id = $2 WHERE id = $1::uuid`, trainID, containerID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return runner.TrainCredential{}, err
	}

	owner := runcreds.Owner{TrainID: trainID}
	rootTok, _, err := e.RunCreds.Mint(ctx, runcreds.MintRequest{
		AccountID:   accountID,
		Host:        host,
		Owner:       owner,
		ContainerID: containerID,
		Generation:  1,
		HardTTL:     containerTrainTTL,
	})
	if err != nil {
		return runner.TrainCredential{}, err
	}
	gwTok, gw, err := e.RunCreds.MintGateway(ctx, rootTok.Reveal(),
		runcreds.Binding{Host: host, ContainerID: containerID, Owner: owner},
		runcreds.GatewaySpec{Routes: []string{"git", gatewayauth.RouteEgress}, TTL: containerTrainTTL})
	if err != nil {
		_ = e.RevokeTrainCredentials(ctx, accountID, host, trainID, "anomaly")
		return runner.TrainCredential{}, err
	}
	return runner.TrainCredential{
		RootToken:    rootTok.Reveal(),
		GatewayToken: gwTok.Reveal(),
		GatewayURL:   e.GatewayURL,
		ExpiresAt:    gw.ExpiresAt,
		AccountID:    accountID,
	}, nil
}

// AuthorizeTrainBundle verifies that trainID is a releasing container train on host and bundleID
// belongs to one of its items (supporting both V2 run_artifacts and V1 repo_change_bundles),
// returning the verified object storage key and expected SHA-256 / byte size.
func (e *Engine) AuthorizeTrainBundle(ctx context.Context, accountID int64, host, trainID, bundleID string) (BundleBlobRef, error) {
	if !uuidRe.MatchString(trainID) || !uuidRe.MatchString(bundleID) || host == "" {
		return BundleBlobRef{}, ErrNotFound
	}
	var ref BundleBlobRef
	err := e.p.QueryRow(ctx, `SELECT coalesce(b.object_key, p.object_key),
			coalesce(b.sha256, p.sha256),
			coalesce(b.size_bytes, p.bytes)
		FROM repo_merge_trains t
		JOIN commands c ON c.id = t.command_id
		JOIN jsonb_array_elements(c.args->'items') AS it ON it->>'bundleId' = $4
		JOIN repo_merge_train_items ti ON ti.train_id = t.id AND ti.run_id = (it->>'runId')::uuid
		LEFT JOIN repo_change_bundles b ON b.id = $4::uuid AND b.account_id = $1 AND b.run_id = ti.run_id
			AND b.repo = t.repo AND b.uploaded_at IS NOT NULL AND b.deleted_at IS NULL AND b.expires_at > $5
		LEFT JOIN run_artifacts p ON p.id = $4::uuid AND p.account_id = $1 AND p.run_id = ti.run_id
			AND p.kind = 'bundle' AND p.uploaded_at IS NOT NULL AND p.expires_at > $5
		WHERE t.id = $3::uuid
		  AND t.account_id = $1
		  AND t.host = $2
		  AND t.state = 'releasing'
		  AND t.runtime = 'container'
		  AND c.host = $2
		  AND c.kind = $6
		  AND c.expires_at > $5
		  AND coalesce(b.object_key, p.object_key) IS NOT NULL
		LIMIT 1`,
		accountID, host, trainID, bundleID, e.Now(), hostclient.RunContainerTrainKind).
		Scan(&ref.ObjectKey, &ref.ExpectedSHA, &ref.ExpectedBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return BundleBlobRef{}, ErrNotFound
	}
	return ref, err
}

// AcquireTrainLease atomically re-verifies the train root credential, DB-sealed land_rules and
// land_seal, unstopped queue state, matching req.RulesDigest, item approvals, and free land lane,
// inserts repo_land_leases(train_id=trainID), transitions the train to release_phase='pushing',
// and mints a short-lived push gateway token (routes: ["git","land"], TTL <= 15m).
func (e *Engine) AcquireTrainLease(ctx context.Context, accountID int64, host, trainID, rootToken string, req runner.TrainLeaseRequest) (runner.TrainLeaseResponse, error) {
	if e.RunCreds == nil {
		return runner.TrainLeaseResponse{}, conflict("Run credentials store is not configured.")
	}
	if !uuidRe.MatchString(trainID) {
		return runner.TrainLeaseResponse{}, ErrNotFound
	}
	if rootToken == "" {
		return runner.TrainLeaseResponse{}, forbidden("missing train root credential")
	}
	if req.ContainerID == "" || !commitRe.MatchString(req.Base) || !commitRe.MatchString(req.Tip) || req.Base == req.Tip {
		return runner.TrainLeaseResponse{}, bad("invalid train lease request")
	}

	binding := runcreds.Binding{Host: host, ContainerID: req.ContainerID, Owner: runcreds.Owner{TrainID: trainID}}
	cred, err := e.RunCreds.Authenticate(ctx, rootToken, binding)
	if err != nil {
		return runner.TrainLeaseResponse{}, forbidden("train credential is not valid: %v", err)
	}
	if cred.AccountID != accountID {
		return runner.TrainLeaseResponse{}, forbidden("train credential belongs to another account")
	}

	var repo, trainBranch string
	if err := e.p.QueryRow(ctx, `SELECT repo, coalesce(release_build->'rules'->>'branch', '')
		FROM repo_merge_trains WHERE id = $1::uuid AND account_id = $2`, trainID, accountID).Scan(&repo, &trainBranch); errors.Is(err, pgx.ErrNoRows) {
		return runner.TrainLeaseResponse{}, ErrNotFound
	} else if err != nil {
		return runner.TrainLeaseResponse{}, err
	}
	k := queueRepo{accountID, repo}

	// Check the live branch outside the database transaction before taking a push
	// lease: if main already moved past req.Base during Phase 1, refuse cleanly as
	// "base moved" with no lease created so the train restarts without hitting push.
	// On a transient broker read error, fall through: --force-with-lease and
	// base_moved self-settling remain authoritative.
	if e.CheckRepo != nil {
		branch := cmp.Or(trainBranch, "main")
		if chk, err := e.CheckRepo(ctx, accountID, repo, branch); err == nil && commitRe.MatchString(chk.BaseSHA) && chk.BaseSHA != req.Base {
			return runner.TrainLeaseResponse{
				RefusedReason: fmt.Sprintf("base moved: %s is at %s, train built on %s", branch, shortSha(chk.BaseSHA), shortSha(req.Base)),
			}, nil
		}
	}

	var (
		refused  string
		waiting  bool
		laneBusy bool
		leaseID  string
	)
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		// Canonical lock order: repo_queue_settings -> repo_merge_trains -> workflow_runs (ID order) -> repo_land_requests -> land lane.
		if _, err := readQueueSettings(ctx, tx, k); err != nil {
			return err
		}
		var state, runtime, phase, trainHost, containerID, cmdID string
		if err := tx.QueryRow(ctx, `SELECT state, runtime, coalesce(release_phase, ''), host, container_id, coalesce(command_id::text, '')
			FROM repo_merge_trains WHERE id = $1::uuid AND account_id = $2 AND repo = $3 FOR UPDATE`,
			trainID, accountID, repo).Scan(&state, &runtime, &phase, &trainHost, &containerID, &cmdID); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if trainHost != host || runtime != "container" || state != "releasing" || phase != "checking" {
			refused = "train is no longer in checking phase on this host"
			return nil
		}
		if containerID != req.ContainerID {
			refused = "container id does not match train"
			return nil
		}
		if req.CommandID != "" && cmdID != "" && req.CommandID != cmdID {
			refused = "command id does not match train"
			return nil
		}

		// Re-verify root credential is still live (not revoked, suspended, hard-expired, or idle-expired) inside the atomic tx.
		var credLive bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_credentials
			WHERE id = $1::uuid AND train_id = $2::uuid AND revoked_at IS NULL AND suspended_at IS NULL
			  AND hard_expires_at > $3 AND coalesce(last_used_at, created_at) + idle_timeout > $3)`,
			cred.ID, trainID, e.Now()).Scan(&credLive); err != nil {
			return err
		}
		if !credLive {
			refused = "train credential was revoked or expired"
			return nil
		}

		// Re-verify land_seal, NOT stopped, file_mode='land', undrifted land_rules, and req.RulesDigest.
		a, gate, err := e.releases(ctx, tx, k)
		if err != nil {
			return err
		}
		if gate != ReleasesLand || !a.container {
			refused = "release gate is not open: queue stopped, unconfirmed, or release rules changed"
			return nil
		}
		if req.RulesDigest == "" || req.RulesDigest != a.policy {
			refused = "sealed release rules policy digest mismatch"
			return nil
		}

		// Re-verify every train item is still approved, signed off, and matches its handover.
		rows, err := tx.Query(ctx, `SELECT q.run_id::text FROM repo_land_requests q
			WHERE q.train_id = $1::uuid AND q.account_id = $2 AND q.repo = $3 AND q.status = 'landing' AND q.handover IS NOT NULL
			ORDER BY q.run_id`, trainID, accountID, repo)
		if err != nil {
			return err
		}
		runIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if len(runIDs) == 0 {
			refused = "train has no active landing items"
			return nil
		}
		runs := make(map[string]run, len(runIDs))
		for _, id := range runIDs {
			r, err := e.lockRun(ctx, tx, accountID, id)
			if err != nil {
				return err
			}
			runs[id] = r
		}
		rows, err = tx.Query(ctx, `SELECT q.id, q.run_id::text, q.sha, coalesce(q.lease_id::text, ''), q.step, q.handover
			FROM repo_land_requests q
			WHERE q.train_id = $1::uuid AND q.account_id = $2 AND q.repo = $3 AND q.status = 'landing' AND q.handover IS NOT NULL
			ORDER BY q.id FOR UPDATE`, trainID, accountID, repo)
		if err != nil {
			return err
		}
		requests, err := pgx.CollectRows(rows, pgx.RowToStructByPos[trainRequest])
		if err != nil {
			return err
		}
		if len(requests) != len(runIDs) {
			refused = "train membership changed"
			return nil
		}
		line, err := e.queueLine(ctx, tx, k)
		if err != nil {
			return err
		}
		memberByRun := make(map[string]trainRequest, len(requests))
		for _, q := range requests {
			memberByRun[q.RunID] = q
		}
		appliedRuns := make(map[string]bool, len(memberByRun))
		if len(req.Items) > 0 {
			seen := make(map[string]bool, len(memberByRun))
			for _, it := range req.Items {
				q, ok := memberByRun[it.RunID]
				if !ok && (isTrainItemExcluded(it.Status) || isTrainItemDeferred(it.Status)) {
					continue // it left the release meanwhile, and none of it is in what was checked
				}
				if !ok || seen[it.RunID] || (it.HeadSHA != "" && it.HeadSHA != q.SHA) {
					refused = "lease item list does not match assigned train items"
					return nil
				}
				switch {
				case isTrainItemApplied(it.Status):
					appliedRuns[it.RunID] = true
				case isTrainItemExcluded(it.Status), isTrainItemDeferred(it.Status):
					// Phase 1 excluded this member (schema/conflict/ejected/etc.); kept
					// attached to the train so finishContainerTrain settles it atomically. One that
					// the plan left for a later train goes back in the line there.
				default:
					refused = "lease item list has unrecognized item status"
					return nil
				}
				seen[it.RunID] = true
			}
			if len(seen) != len(memberByRun) {
				refused = "lease item list does not cover all assigned train items"
				return nil
			}
			if len(appliedRuns) == 0 {
				refused = "lease item list has no applied train items"
				return nil
			}
		} else {
			for id := range memberByRun {
				appliedRuns[id] = true
			}
		}
		for _, q := range requests {
			if !appliedRuns[q.RunID] {
				continue
			}
			cur, err := trainEligibility(ctx, tx, a, k, runs[q.RunID], line)
			if err != nil {
				var no *Refusal
				if !errors.As(err, &no) || no == nil {
					return err
				}
				if no.HostNotReady {
					waiting = true
					refused = no.Msg
				} else {
					refused = "item no longer approved: " + no.Msg
				}
				return nil
			}
			if q.Step != cur.Step || q.SHA != cur.Item.Sha || !q.Saved.equal(cur) {
				refused = "item handover no longer matches run approval"
				return nil
			}
		}

		// Lock land lane and verify !landBusy.
		lane := a.lane(k)
		busy, err := e.landBusy(ctx, tx, k, lane)
		if err != nil {
			return err
		}
		if busy {
			laneBusy = true
			refused = "land lease or deployment lane is busy"
			return nil
		}

		now := e.Now()
		leaseExpires := now.Add(containerTrainPushTTL)
		if err := tx.QueryRow(ctx, `INSERT INTO repo_land_leases
			(account_id, repo, train_id, acquired_at, expires_at, release_lane)
			VALUES ($1, $2, $3::uuid, $4, $5, $6) RETURNING id::text`,
			accountID, repo, trainID, now, leaseExpires, lane).Scan(&leaseID); err != nil {
			return err
		}
		appliedIDs := make([]string, 0, len(appliedRuns))
		for id := range appliedRuns {
			appliedIDs = append(appliedIDs, id)
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET lease_id = $2::uuid, started_at = $3
			WHERE train_id = $1::uuid AND status = 'landing' AND run_id = ANY($4::uuid[])`,
			trainID, leaseID, now, appliedIDs); err != nil {
			return err
		}

		// Persist verified base/tip and rebased item details for applied survivors on the train row.
		itemByRun := make(map[string]runner.ContainerTrainItemResult, len(req.Items))
		for _, it := range req.Items {
			itemByRun[it.RunID] = it
		}
		buildItems := make([]runner.PlanOutcome, 0, len(appliedRuns))
		for _, q := range requests {
			if !appliedRuns[q.RunID] {
				continue
			}
			it := itemByRun[q.RunID]
			itBase := it.BaseSHA
			if !commitRe.MatchString(itBase) {
				itBase = req.Base
			}
			itTip := it.RebasedSHA
			if !commitRe.MatchString(itTip) {
				itTip = req.Tip
			}
			commits := max(it.Commits, 1)
			moves := it.Migrations
			if moves == nil {
				moves = []runner.MigrationMove{}
			}
			if _, err := tx.Exec(ctx, `UPDATE repo_merge_train_items
				SET base_sha = $3, tip_sha = $4, commits = $5, migrations = $6
				WHERE train_id = $1::uuid AND run_id = $2::uuid`,
				trainID, q.RunID, itBase, itTip, commits, moves); err != nil {
				return err
			}
			buildItems = append(buildItems, runner.PlanOutcome{
				RunID:      q.RunID,
				Sha:        q.SHA,
				State:      runner.PlanTrain,
				Base:       itBase,
				Tip:        itTip,
				Commits:    commits,
				Migrations: moves,
			})
		}
		build := runner.TrainBuild{
			Host:   host,
			Remote: repo,
			Rules:  a.host.Rules,
			Train: runner.PlannedTrain{
				Base:  req.Base,
				Tip:   req.Tip,
				Items: buildItems,
			},
		}
		if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains
			SET release_phase = 'pushing', base_sha = $2, tip_sha = $3, release_lease = $4::uuid,
			    release_until = $5, release_build = $6, why = 'push lease granted'
			WHERE id = $1::uuid`,
			trainID, req.Base, req.Tip, leaseID, leaseExpires, build); err != nil {
			return err
		}
		return e.auditRelease(ctx, tx, k, "merge_queue.push_grant", map[string]any{
			"host":    host,
			"train":   trainID,
			"lease":   leaseID,
			"base":    req.Base,
			"tip":     req.Tip,
			"runtime": "container",
		})
	})
	if err != nil {
		return runner.TrainLeaseResponse{}, err
	}
	if refused != "" {
		if laneBusy {
			// The checked container is still active. Refresh only after a
			// valid request was refused solely for the occupied lane.
			if _, err := e.RunCreds.Heartbeat(ctx, rootToken, binding); err != nil {
				return runner.TrainLeaseResponse{}, err
			}
		}
		return runner.TrainLeaseResponse{LaneBusy: laneBusy, Waiting: waiting, RefusedReason: refused}, nil
	}

	gwTok, gw, err := e.RunCreds.MintGateway(ctx, rootToken, binding, runcreds.GatewaySpec{
		Routes: []string{"git", "land"},
		TTL:    containerTrainPushTTL,
	})
	if err != nil {
		// Lock the train first. The conditional update rechecks the grant after
		// any concurrent reconciliation. Keep its history and never reopen it
		// for another push, even though this token was not delivered.
		cleanup := context.WithoutCancel(ctx)
		cleanupErr := pgx.BeginFunc(cleanup, e.p, func(tx pgx.Tx) error {
			tag, err := tx.Exec(cleanup, `UPDATE repo_merge_trains
				SET release_phase='uncertain', release_lease=NULL, why='push gateway token mint failed'
				WHERE id=$1 AND state='releasing' AND release_phase='pushing' AND release_lease=$2`, trainID, leaseID)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			if _, err := tx.Exec(cleanup, `UPDATE repo_land_requests SET lease_id=NULL, started_at=NULL
				WHERE train_id=$1 AND lease_id=$2 AND status='landing'`, trainID, leaseID); err != nil {
				return err
			}
			_, err = tx.Exec(cleanup, `UPDATE repo_land_leases SET released_at=$3
				WHERE train_id=$1 AND id=$2 AND released_at IS NULL`, trainID, leaseID, e.Now())
			return err
		})
		return runner.TrainLeaseResponse{}, errors.Join(err, cleanupErr)
	}
	e.afterCommit(ctx, func(ctx context.Context) { e.refreshQueueStatus(ctx, k) })
	return runner.TrainLeaseResponse{
		Acquired:         true,
		LeaseID:          leaseID,
		PushGatewayToken: gwTok.Reveal(),
		ExpiresAt:        gw.ExpiresAt,
	}, nil
}

// RevokeTrainCredentials revokes live run_credentials for trainID on host (cascading in Postgres
// to derived gateway/GitHub tokens and sending NOTIFY run_credential_revoked).
func (e *Engine) RevokeTrainCredentials(ctx context.Context, accountID int64, host, trainID, reason string) error {
	if !uuidRe.MatchString(trainID) || host == "" {
		return ErrNotFound
	}
	var owned bool
	if err := e.p.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_merge_trains
		WHERE id = $1::uuid AND account_id = $2 AND host = $3 AND runtime = 'container')`,
		trainID, accountID, host).Scan(&owned); err != nil {
		return err
	}
	if !owned {
		return ErrNotFound
	}
	switch reason {
	case "container_exit", "manual", "anomaly":
	default:
		reason = "container_exit"
	}
	_, err := e.p.Exec(ctx, `UPDATE run_credentials SET revoked_at = $4, revoke_reason = $5
		WHERE train_id = $1::uuid AND account_id = $2 AND host = $3 AND revoked_at IS NULL`,
		trainID, accountID, host, e.Now(), reason)
	return err
}

// finishContainerTrain processes a finished or expired run_container_train command.
func (e *Engine) finishContainerTrain(ctx context.Context, c fleet.Command, res hostclient.CommandResult) error {
	var k queueRepo
	if err := e.p.QueryRow(ctx, `SELECT account_id, repo FROM repo_merge_trains
		WHERE command_id = $1::uuid AND runtime = 'container' AND state = 'releasing'`, c.ID).Scan(&k.account, &k.repo); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}

	var tr *runner.ContainerTrainResult
	if c.Status == hostclient.CommandSucceeded && res.RunContainer != nil && res.RunContainer.Train != nil {
		tr = res.RunContainer.Train
	}

	var (
		retryClean        bool
		policyMismatch    bool
		policyMismatchWhy string
		branch            string
		checkBaseMoved    bool
		settleTrainID     string
		settleBase        string
		settleTip         string
		settleLease       string
		settleWhy         string
	)
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if _, err := readQueueSettings(ctx, tx, k); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+releaseColumns+` FROM repo_merge_trains
			WHERE command_id = $1::uuid AND runtime = 'container' AND state = 'releasing' FOR UPDATE`, c.ID)
		if err != nil {
			return err
		}
		t, err := pgx.CollectExactlyOneRow(rows, readRelease)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Only a successful not_run or verified base_moved can settle a previously
		// uncertain train. Repeated reconciliation leaves every other result to the owner.
		if t.Phase == "uncertain" && (tr == nil || (tr.Outcome != runner.TrainOutcomeNotRun && tr.Outcome != runner.TrainOutcomeBaseMoved)) {
			return nil
		}
		now := e.Now()
		branch = t.Build.Rules.Branch
		if branch == "" {
			if a, ok, _ := e.authority(ctx, tx, k); ok {
				branch = a.branchName()
			} else {
				branch = "main"
			}
		}
		// AcquireTrainLease holds this same train lock while recording a grant.
		// Read the history after locking so a grant committed while we waited
		// is visible, even if the lease has since been released.
		var (
			possiblePush bool
			storedBase   string
			storedTip    string
		)
		if tr != nil && (tr.Outcome == runner.TrainOutcomeNotRun || tr.Outcome == runner.TrainOutcomeBaseMoved || tr.Outcome == runner.TrainOutcomeLaneTimeout) {
			if err := tx.QueryRow(ctx, `SELECT coalesce(base_sha, ''), coalesce(tip_sha, ''),
				tip_sha <> '' OR EXISTS (SELECT 1 FROM repo_land_leases WHERE train_id=$1)
				FROM repo_merge_trains WHERE id=$1`, t.ID).Scan(&storedBase, &storedTip, &possiblePush); err != nil {
				return err
			}
			possiblePush = possiblePush || t.Phase == "pushing" || t.Lease != "" || tr.LeaseID != ""
			if possiblePush && tr.Outcome == runner.TrainOutcomeBaseMoved {
				canSettle, err := e.canSelfSettleBaseMoved(ctx, tx, t, storedBase, storedTip, tr, now)
				if err != nil {
					return err
				}
				if canSettle {
					checkBaseMoved = true
					settleTrainID = t.ID
					settleBase = tr.Base
					settleTip = tr.Tip
					settleLease = tr.LeaseID
					settleWhy = cmp.Or(strings.TrimSpace(tr.Detail), "base branch moved before push; retrying")
					return nil
				}
			}
			if (possiblePush || tr.Outcome == runner.TrainOutcomeBaseMoved) && t.Phase == "uncertain" {
				return nil
			}
		}

		// Record check outcomes when present.
		if tr != nil {
			for _, ck := range tr.Checks {
				if err := t.note(ctx, tx, ck.Name, ck.Result == runner.GatePass, ck.Run, now); err != nil {
					return err
				}
			}
		}

		requeueClean := func(detail string) error {
			_, err := tx.Exec(ctx, `UPDATE repo_land_requests
				SET train_id = NULL, lease_id = NULL, started_at = NULL, detail = $2
				WHERE train_id = $1::uuid AND status = 'landing'`, t.ID, detail)
			return err
		}
		markUncertain := func(why string) error {
			if why == "" {
				why = "push outcome unknown, lease retained"
			}
			base, tip := t.Build.Train.Base, t.Build.Train.Tip
			if tr != nil {
				if commitRe.MatchString(tr.Base) {
					base = tr.Base
				}
				if commitRe.MatchString(tr.Tip) {
					tip = tr.Tip
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains
				SET base_sha = coalesce(nullif($2, ''), base_sha), tip_sha = coalesce(nullif($3, ''), tip_sha)
				WHERE id = $1::uuid`, t.ID, base, tip); err != nil {
				return err
			}
			return t.step(ctx, tx, "uncertain", why, now)
		}

		if tr == nil {
			why := strings.TrimSpace(c.Error)
			if why == "" {
				why = "container train finished without a result"
			}
			// Never release lease or re-queue if Phase 2 pushing had already started!
			if t.Phase == "pushing" || t.Phase == "uncertain" || t.Lease != "" {
				return markUncertain(why + ": push may have happened, lease retained")
			}
			if err := requeueClean("container train did not complete: " + why); err != nil {
				return err
			}
			retryClean = true
			return t.step(ctx, tx, "restarted", why, now)
		}

		if possiblePush {
			return markUncertain(tr.Outcome + " after possible push: " + strings.TrimSpace(tr.Detail))
		}

		switch tr.Outcome {
		case runner.TrainOutcomeLaneTimeout:
			return t.abort(ctx, tx, cmp.Or(strings.TrimSpace(tr.Detail), "Timed out waiting for the deployment lane."), false, now)

		case runner.TrainOutcomePushed:
			if t.Lease == "" || t.Phase != "pushing" {
				return markUncertain("pushed reported without an active push lease, lease retained")
			}
			if tr.LeaseID != "" && tr.LeaseID != t.Lease {
				return markUncertain("pushed result lease id does not match train lease, lease retained")
			}
			if !commitRe.MatchString(tr.Base) || !commitRe.MatchString(tr.Tip) || tr.Base == tr.Tip {
				return markUncertain("pushed result missing valid base/tip commits, lease retained")
			}
			if (t.Build.Train.Base != "" && tr.Base != t.Build.Train.Base) || (t.Build.Train.Tip != "" && tr.Tip != t.Build.Train.Tip) {
				return markUncertain("pushed result base/tip does not match leased train commits, lease retained")
			}
			// Update train build & per-item rebased SHAs.
			itemByRun := make(map[string]runner.ContainerTrainItemResult, len(tr.Items))
			for _, it := range tr.Items {
				itemByRun[it.RunID] = it
			}
			reqRows, err := tx.Query(ctx, `SELECT id, run_id::text, step, sha FROM repo_land_requests
				WHERE train_id = $1::uuid AND status = 'landing' ORDER BY id FOR UPDATE`, t.ID)
			if err != nil {
				return err
			}
			type landedItem struct {
				ID    int64
				RunID string
				Step  int
				SHA   string
			}
			members, err := pgx.CollectRows(reqRows, pgx.RowToStructByPos[landedItem])
			if err != nil {
				return err
			}
			if len(members) == 0 {
				return markUncertain("pushed train had no landing requests")
			}
			buildItems := make([]runner.PlanOutcome, 0, len(members))
			for _, m := range members {
				it, hasItem := itemByRun[m.RunID]
				if hasItem && isTrainItemDeferred(it.Status) {
					if _, err := tx.Exec(ctx, `UPDATE repo_land_requests
						SET train_id = NULL, lease_id = NULL, started_at = NULL, detail = 'The release went without it. Waiting for the next release.' WHERE id = $1`, m.ID); err != nil {
						return err
					}
					retryClean = true
					continue
				}
				if len(tr.Items) > 0 && hasItem && !isTrainItemApplied(it.Status) {
					if err := settleExcludedTrainItem(ctx, tx, t.ID, it, tr.Detail, now); err != nil {
						return err
					}
					continue
				}
				itBase := it.BaseSHA
				if !commitRe.MatchString(itBase) {
					itBase = tr.Base
				}
				itTip := it.RebasedSHA
				if !commitRe.MatchString(itTip) {
					itTip = tr.Tip
				}
				commits := max(it.Commits, 1)
				moves := it.Migrations
				if moves == nil {
					moves = []runner.MigrationMove{}
				}
				if _, err := tx.Exec(ctx, `UPDATE repo_merge_train_items
					SET base_sha = $3, tip_sha = $4, commits = $5, migrations = $6
					WHERE train_id = $1::uuid AND run_id = $2::uuid`,
					t.ID, m.RunID, itBase, itTip, commits, moves); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE repo_land_requests
					SET status = 'landed', base_sha = $2, landed_sha = $3, land_range = $2 || '..' || $3, branch = $4,
					    pushed = true, finished_at = $5, detail = $6
					WHERE id = $1`,
					m.ID, itBase, itTip, branch, now, "landed in container train "+shortSha(tr.Tip)); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_events (account_id, run_id, kind, step, at, text)
					VALUES ($1, $2::uuid, 'land_landed', $3, $4, $5)`,
					k.account, m.RunID, m.Step, now, "Train delivered "+itTip); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE repo_queue_items SET state = 'left', updated_at = $2 WHERE run_id = $1::uuid`, m.RunID, now); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(m.RunID)); err != nil {
					return err
				}
				buildItems = append(buildItems, runner.PlanOutcome{
					RunID:      m.RunID,
					Sha:        m.SHA,
					State:      runner.PlanTrain,
					Base:       itBase,
					Tip:        itTip,
					Commits:    commits,
					Migrations: moves,
				})
			}
			if len(buildItems) == 0 {
				return markUncertain("pushed train had no applied items")
			}
			t.Build.Train = runner.PlannedTrain{Base: tr.Base, Tip: tr.Tip, Items: buildItems}
			if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains SET base_sha = $2, tip_sha = $3, release_build = $4 WHERE id = $1::uuid`,
				t.ID, tr.Base, tr.Tip, t.Build); err != nil {
				return err
			}
			if err := t.note(ctx, tx, "push", true, tr.Tip, now); err != nil {
				return err
			}
			if err := t.release(ctx, tx, now); err != nil {
				return err
			}
			return t.step(ctx, tx, "closed", "pushed "+shortSha(tr.Tip), now)

		case runner.TrainOutcomeTriageEjected:
			if err := t.release(ctx, tx, now); err != nil {
				return err
			}
			culprits := map[string]string{}
			for _, it := range tr.Items {
				if it.Culprit || it.Status == "ejected" || it.Status == "checks_failed" {
					why := strings.TrimSpace(it.Why)
					if why == "" {
						why = strings.TrimSpace(tr.Detail)
					}
					if why == "" {
						why = "failed release checks during train triage"
					}
					culprits[it.RunID] = why
				}
			}
			if tr.CulpritRunID != "" {
				if _, ok := culprits[tr.CulpritRunID]; !ok {
					why := strings.TrimSpace(tr.Detail)
					if why == "" {
						why = "failed release checks during train triage"
					}
					culprits[tr.CulpritRunID] = why
				}
			}
			for runID, why := range culprits {
				if err := recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests
					SET status = 'checks_failed', lease_id = NULL, finished_at = $3, detail = $4
					WHERE train_id = $1::uuid AND run_id = $2::uuid AND status = 'landing'`,
					t.ID, runID, now, why); err != nil {
					return err
				}
			}
			if err := requeueClean("retrying without ejected change"); err != nil {
				return err
			}
			retryClean = true
			why := strings.TrimSpace(tr.Detail)
			if why == "" {
				why = "ejected failing change; retrying remaining items"
			}
			return t.step(ctx, tx, "restarted", why, now)

		case runner.TrainOutcomeConflict:
			if err := t.release(ctx, tx, now); err != nil {
				return err
			}
			for _, it := range tr.Items {
				if it.Status != "conflict" && len(it.ConflictFiles) == 0 {
					continue
				}
				detail := strings.TrimSpace(it.Why)
				if len(it.ConflictFiles) > 0 {
					files := strings.Join(it.ConflictFiles, ", ")
					if detail != "" {
						detail = fmt.Sprintf("conflict in %s: %s", files, detail)
					} else {
						detail = "conflict in " + files
					}
				}
				if detail == "" {
					detail = strings.TrimSpace(tr.Detail)
				}
				if detail == "" {
					detail = "merge conflict on base branch"
				}
				if err := recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests
					SET status = 'conflict', lease_id = NULL, finished_at = $3, detail = $4
					WHERE train_id = $1::uuid AND run_id = $2::uuid AND status = 'landing'`,
					t.ID, it.RunID, now, detail); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE repo_queue_items
					SET state = 'conflict', why = $2, files = $3, conflicts_with = $4::uuid[], updated_at = $5
					WHERE run_id = $1::uuid`,
					it.RunID, detail, notNil(it.ConflictFiles), notNil(it.ConflictWith), now); err != nil {
					return err
				}
			}
			if err := requeueClean("retrying without conflicting change"); err != nil {
				return err
			}
			retryClean = true
			why := strings.TrimSpace(tr.Detail)
			if why == "" {
				why = "conflict detected; retrying remaining items"
			}
			return t.step(ctx, tx, "restarted", why, now)

		case runner.TrainOutcomeBaseMoved:
			if err := requeueClean("base branch moved; retrying"); err != nil {
				return err
			}
			retryClean = true
			why := strings.TrimSpace(tr.Detail)
			if why == "" {
				why = "base branch moved; retrying"
			}
			return t.step(ctx, tx, "restarted", why, now)

		case runner.TrainOutcomePolicyMismatch:
			if err := t.release(ctx, tx, now); err != nil {
				return err
			}
			why := strings.TrimSpace(tr.Detail)
			if why == "" {
				why = runner.ReleaseFile + " on the base branch differs from the confirmed rules"
			}
			// Fail closed immediately in DB so no new train starts until observed rules are refreshed
			// and re-confirmed by the owner.
			if _, err := tx.Exec(ctx, `UPDATE repo_queue_settings
				SET observed_release_rules_error = $3, observed_release_rules_at = $4
				WHERE account_id = $1 AND repo = $2`, k.account, k.repo, why, now); err != nil {
				return err
			}
			if err := requeueClean("release policy changed on base branch"); err != nil {
				return err
			}
			policyMismatch = true
			policyMismatchWhy = why
			return t.step(ctx, tx, "restarted", why, now)

		case runner.TrainOutcomeChecksFailed:
			if err := t.release(ctx, tx, now); err != nil {
				return err
			}
			why := strings.TrimSpace(tr.Detail)
			if why == "" {
				why = "release checks failed"
			}
			var count int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM repo_land_requests WHERE train_id = $1::uuid AND status = 'landing'`, t.ID).Scan(&count); err != nil {
				return err
			}
			if count == 1 {
				if err := recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests
					SET status = 'checks_failed', lease_id = NULL, finished_at = $2, detail = $3
					WHERE train_id = $1::uuid AND status = 'landing'`, t.ID, now, why); err != nil {
					return err
				}
			} else {
				ejected := false
				for _, it := range tr.Items {
					if it.Culprit || it.Status == "checks_failed" || it.Status == "ejected" {
						ejected = true
						itemWhy := strings.TrimSpace(it.Why)
						if itemWhy == "" {
							itemWhy = why
						}
						if err := recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests
							SET status = 'checks_failed', lease_id = NULL, finished_at = $3, detail = $4
							WHERE train_id = $1::uuid AND run_id = $2::uuid AND status = 'landing'`,
							t.ID, it.RunID, now, itemWhy); err != nil {
							return err
						}
					}
				}
				if err := requeueClean("retrying after check failure"); err != nil {
					return err
				}
				retryClean = ejected
			}
			return t.step(ctx, tx, "restarted", why, now)

		case runner.TrainOutcomeNotRun:
			why := strings.TrimSpace(tr.Detail)
			if why == "" {
				why = "container train did not run"
			}
			if err := refuseUnplannedItems(ctx, tx, t.ID, tr, why, now); err != nil {
				return err
			}
			if err := requeueClean(why); err != nil {
				return err
			}
			retryClean = true
			return t.step(ctx, tx, "restarted", why, now)

		default:
			// TrainOutcomeUncertain or unknown outcome: hold lease until owner or MainTip resolves.
			return markUncertain(strings.TrimSpace(tr.Detail))
		}
	})
	if err != nil {
		return err
	}
	if checkBaseMoved {
		// Read the branch outside the database transaction, then re-lock and verify
		// nothing changed before settling or marking uncertain.
		contains, tipErr := e.MainTip(ctx, k.repo, branch, settleTip)
		err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			if _, err := readQueueSettings(ctx, tx, k); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT `+releaseColumns+` FROM repo_merge_trains
				WHERE id = $1::uuid AND command_id = $2::uuid AND runtime = 'container' AND state = 'releasing' FOR UPDATE`,
				settleTrainID, c.ID)
			if err != nil {
				return err
			}
			t, err := pgx.CollectExactlyOneRow(rows, readRelease)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if t.Phase != "pushing" && t.Phase != "uncertain" {
				return nil
			}
			var storedBase, storedTip string
			if err := tx.QueryRow(ctx, `SELECT coalesce(base_sha, ''), coalesce(tip_sha, '') FROM repo_merge_trains WHERE id = $1`, t.ID).Scan(&storedBase, &storedTip); err != nil {
				return err
			}
			now := e.Now()
			canSettle, err := e.canSelfSettleBaseMoved(ctx, tx, t, storedBase, storedTip, tr, now)
			if err != nil {
				return err
			}
			if !canSettle || tipErr != nil || contains {
				if t.Phase == "uncertain" {
					return nil
				}
				why := "base_moved after possible push: " + settleWhy
				if contains {
					why = "base_moved reported, but " + shortSha(settleTip) + " is already on " + branch + "; lease retained"
				} else if tipErr != nil {
					why = "base_moved after possible push (could not verify " + branch + "): " + settleWhy
				}
				if _, err := tx.Exec(ctx, `UPDATE repo_merge_trains
					SET base_sha = coalesce(nullif($2, ''), base_sha), tip_sha = coalesce(nullif($3, ''), tip_sha)
					WHERE id = $1::uuid`, t.ID, settleBase, settleTip); err != nil {
					return err
				}
				return t.step(ctx, tx, "uncertain", why, now)
			}
			// Record check outcomes when settling a fresh push-time refusal.
			if t.Phase != "uncertain" && tr != nil {
				for _, ck := range tr.Checks {
					if err := t.note(ctx, tx, ck.Name, ck.Result == runner.GatePass, ck.Run, now); err != nil {
						return err
					}
				}
			}
			if err := t.release(ctx, tx, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE repo_land_requests
				SET train_id = NULL, lease_id = NULL, started_at = NULL, detail = $2
				WHERE train_id = $1::uuid AND status = 'landing'`,
				t.ID, "base branch moved before push; retrying"); err != nil {
				return err
			}
			if err := e.auditRelease(ctx, tx, k, "merge_queue.base_moved_settled", map[string]any{
				"train":   t.ID,
				"lease":   settleLease,
				"base":    settleBase,
				"tip":     settleTip,
				"branch":  branch,
				"runtime": "container",
			}); err != nil {
				return err
			}
			retryClean = true
			return t.step(ctx, tx, "restarted", settleWhy, now)
		})
		if err != nil {
			return err
		}
	}
	if policyMismatch {
		e.refreshObservedRulesFromBroker(ctx, k, branch, policyMismatchWhy)
	}
	e.refreshQueueStatus(ctx, k)
	if err := e.tellContainerTrains(ctx, k); err != nil && ctx.Err() == nil {
		log.Printf("container train notifications (%s): %v", k.repo, err)
	}
	if err := e.landNext(ctx, k, retryClean); err != nil && ctx.Err() == nil {
		log.Printf("ordinary land after a container train (%s): %v", k.repo, err)
	}
	return nil
}

func isTrainItemApplied(status string) bool {
	return status == "" || status == "applied" || status == "pushed"
}

func isTrainItemExcluded(status string) bool {
	switch status {
	case runner.PlanSchema, runner.PlanChanged, runner.PlanEdited, runner.PlanNoCommits, runner.PlanOnMain,
		"conflict", "ejected", "checks_failed":
		return true
	default:
		return false
	}
}

// isTrainItemDeferred says that the plan refused nothing of the item and put it in none of the first
// train's places: it goes alone, or in a later train. queued is the runner's word for one that the plan
// put in its second train.
func isTrainItemDeferred(status string) bool {
	return status == runner.PlanLater || status == "queued"
}

func settleExcludedTrainItem(ctx context.Context, tx pgx.Tx, trainID string, it runner.ContainerTrainItemResult, fallbackDetail string, now time.Time) error {
	switch {
	case it.Status == "conflict" || len(it.ConflictFiles) > 0:
		detail := strings.TrimSpace(it.Why)
		if len(it.ConflictFiles) > 0 {
			files := strings.Join(it.ConflictFiles, ", ")
			if detail != "" {
				detail = fmt.Sprintf("conflict in %s: %s", files, detail)
			} else {
				detail = "conflict in " + files
			}
		}
		detail = cmp.Or(detail, strings.TrimSpace(fallbackDetail), "merge conflict on base branch")
		if err := recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests
			SET status = 'conflict', lease_id = NULL, finished_at = $3, detail = $4
			WHERE train_id = $1::uuid AND run_id = $2::uuid AND status = 'landing'`,
			trainID, it.RunID, now, detail); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE repo_queue_items
			SET state = 'conflict', why = $2, files = $3, conflicts_with = $4::uuid[], updated_at = $5
			WHERE run_id = $1::uuid`,
			it.RunID, detail, notNil(it.ConflictFiles), notNil(it.ConflictWith), now)
		return err
	case it.Status == "ejected" || it.Status == "checks_failed":
		detail := cmp.Or(strings.TrimSpace(it.Why), strings.TrimSpace(fallbackDetail), "failed release checks during train triage")
		return recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests
			SET status = 'checks_failed', lease_id = NULL, finished_at = $3, detail = $4
			WHERE train_id = $1::uuid AND run_id = $2::uuid AND status = 'landing'`,
			trainID, it.RunID, now, detail)
	default:
		detail := strings.TrimSpace(it.Status + " " + it.Why)
		if detail == "" {
			detail = cmp.Or(strings.TrimSpace(fallbackDetail), "excluded from container train")
		}
		return recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests
			SET status = 'failed', lease_id = NULL, finished_at = $3, detail = $4
			WHERE train_id = $1::uuid AND run_id = $2::uuid AND status = 'landing'`,
			trainID, it.RunID, now, detail)
	}
}

func (e *Engine) canSelfSettleBaseMoved(ctx context.Context, tx pgx.Tx, t releaseTrain, storedBase, storedTip string, tr *runner.ContainerTrainResult, now time.Time) (bool, error) {
	if e.MainTip == nil || tr == nil || tr.Outcome != runner.TrainOutcomeBaseMoved {
		return false, nil
	}
	if !commitRe.MatchString(tr.Base) || !commitRe.MatchString(tr.Tip) || tr.Base == tr.Tip || tr.LeaseID == "" {
		return false, nil
	}
	wantBase := cmp.Or(storedBase, t.Build.Train.Base)
	wantTip := cmp.Or(storedTip, t.Build.Train.Tip)
	if wantBase == "" || wantTip == "" || tr.Base != wantBase || tr.Tip != wantTip {
		return false, nil
	}
	if t.Lease != "" {
		if tr.LeaseID != t.Lease {
			return false, nil
		}
	} else {
		var leaseMatch bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_land_leases WHERE id = $1::uuid AND train_id = $2::uuid)`,
			tr.LeaseID, t.ID).Scan(&leaseMatch); err != nil {
			return false, err
		}
		if !leaseMatch {
			return false, nil
		}
	}
	var hasCreds, livePushCred bool
	if err := tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM run_credentials WHERE train_id = $1::uuid),
		EXISTS (
			SELECT 1 FROM derived_credentials d
			JOIN run_credentials r ON r.id = d.run_credential_id
			WHERE r.train_id = $1::uuid
			  AND (d.kind = 'github_installation' OR 'land' = ANY(d.routes))
			  AND d.revoked_at IS NULL
			  AND (d.expires_at IS NULL OR d.expires_at > $2)
			  AND r.revoked_at IS NULL
			  AND (r.hard_expires_at IS NULL OR r.hard_expires_at > $2)
		)`, t.ID, now).Scan(&hasCreds, &livePushCred); err != nil {
		return false, err
	}
	if hasCreds {
		return !livePushCred, nil
	}
	return t.Until != nil && !now.Before(*t.Until), nil
}

// As in saveAssembly, a change left out of the plan needs a new handover
// unless it was deferred. Conflicts have their own container outcome.
func refuseUnplannedItems(ctx context.Context, tx pgx.Tx, train string, result *runner.ContainerTrainResult, why string, now time.Time) error {
	for _, it := range result.Items {
		switch it.Status {
		case runner.PlanSchema, runner.PlanChanged, runner.PlanEdited, runner.PlanNoCommits, runner.PlanOnMain:
			detail := strings.TrimSpace(it.Status + " " + it.Why)
			if err := recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests
				SET status='failed', lease_id=NULL, finished_at=$3, detail=$4
				WHERE train_id=$1 AND run_id::text=$2 AND status='landing'`, train, it.RunID, now, detail); err != nil {
				return err
			}
		}
	}
	// A known wait leaves the handover open until the member is ready.
	if result.LeaseWaiting {
		return nil
	}
	// Charge a try only when no member was refused. Keep the limit per
	// handover across trains so a new arrival never inherits another's tries.
	if _, err := tx.Exec(ctx, `UPDATE repo_land_requests SET release_tries=release_tries+1
		WHERE train_id=$1 AND status='landing'
		AND NOT EXISTS (SELECT 1 FROM repo_land_requests WHERE train_id=$1 AND status='failed')`, train); err != nil {
		return err
	}
	return recordTrainRefusals(ctx, tx, `UPDATE repo_land_requests
		SET status='failed', lease_id=NULL, finished_at=$2, detail=$3
		WHERE train_id=$1 AND status='landing' AND release_tries >= $4`,
		train, now, fmt.Sprintf("Container train did not run after %d tries: %s", maxTrainRetries, why), maxTrainRetries)
}

// refreshObservedRulesFromBroker asks e.CheckRepo for the latest .intelligence/queue.txt and
// .intelligence/release.json on branch after a policy_mismatch outcome so /queue reflects both
// queue-file and release-rules drift (preventing dispatch loops when queue.txt moved off land).
func (e *Engine) refreshObservedRulesFromBroker(ctx context.Context, k queueRepo, branch, mismatchWhy string) {
	if e.CheckRepo == nil {
		return
	}
	chk, err := e.CheckRepo(ctx, k.account, k.repo, branch)
	if err != nil || chk.BaseSHA == "" {
		return
	}
	parsed, err := parseRepoConfigFiles(chk)
	if err != nil {
		return
	}
	now := e.Now()
	// If queue.txt still says land AND release.json parses identically to the sealed land_policy
	// (e.g. a non-file policy mismatch such as a missing required ancestor), retain mismatchWhy so
	// gateOf stays fail-closed instead of looping train dispatches.
	if parsed.fileMode == runner.QueueLand && parsed.obsRulesErr == "" && len(parsed.obsRulesJSON) > 0 {
		var sealedPolicy string
		if err := e.p.QueryRow(ctx, `SELECT coalesce(land_policy, '') FROM repo_queue_settings WHERE account_id = $1 AND repo = $2`,
			k.account, k.repo).Scan(&sealedPolicy); err == nil && sealedPolicy != "" {
			if rules, perr := runner.ParseReleaseRules(parsed.obsRulesJSON); perr == nil && runner.TrainDigest(rules) == sealedPolicy {
				parsed.obsRulesErr = mismatchWhy
			}
		}
	}
	var obsParam any
	if len(parsed.obsRulesJSON) > 0 {
		obsParam = string(parsed.obsRulesJSON)
	}
	_, _ = e.p.Exec(ctx, `UPDATE repo_queue_settings
		SET file_mode = $3,
		    file_error = $4,
		    observed_release_rules = $5::jsonb,
		    observed_release_rules_sha = $6,
		    observed_release_rules_error = $7,
		    observed_release_rules_at = $8
		WHERE account_id = $1 AND repo = $2`,
		k.account, k.repo, parsed.fileMode, parsed.fileError, obsParam, chk.BaseSHA, parsed.obsRulesErr, now)
}

// tellContainerTrains sends outcome messages to runs whose container train finished (reusing
// tellTrain from merge_queue_tell.go without requiring a legacy trainSampling instance).
func (e *Engine) tellContainerTrains(ctx context.Context, k queueRepo) error {
	rows, err := e.p.Query(ctx, `SELECT q.id, q.run_id::text, coalesce(q.train_id::text, ''), q.step,
			CASE WHEN q.status = 'landing' THEN 'delivered' ELSE q.status END, coalesce(q.base_sha, ''), coalesce(q.landed_sha, ''), q.detail,
			q.lease_id IS NOT NULL, coalesce(nullif(btrim(r.task_summary), ''), r.title), r.host, r.repo,
			coalesce(t.runtime = 'container', false)
		FROM (SELECT * FROM repo_land_requests WHERE account_id = $1 AND repo = $2 AND `+untoldRelease+` ORDER BY id LIMIT 200) q
		JOIN workflow_runs r ON r.id = q.run_id
		LEFT JOIN repo_merge_trains t ON t.id = q.train_id
		ORDER BY q.id`, k.account, k.repo)
	if err != nil {
		return err
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[releaseOutcome])
	if err != nil || len(all) == 0 {
		return err
	}
	var trains []string
	members := map[string][]releaseOutcome{}
	for _, o := range all {
		group := o.Train
		if group == "" {
			group = o.RunID
		}
		if members[group] == nil {
			trains = append(trains, group)
		}
		members[group] = append(members[group], o)
	}
	var errs []error
	for _, train := range trains {
		if err := e.tellTrain(ctx, k, members[train]); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
