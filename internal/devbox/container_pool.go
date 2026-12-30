package devbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/repolimit"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// containerReserveCPUs and containerReserveRAMGiB match the default hosts.system_reserved floor
// (1 CPU, 2 GiB RAM) so a burst box quoted for waiting container runs has enough allocatable room.
const (
	containerReserveCPUs   = 1
	containerReserveRAMGiB = 2
)

type containerCandidate struct {
	ID       string
	Pool     string
	CPUs     float64
	MemBytes int64
	QueuedAt time.Time
}

type poolPressure struct {
	Pool       string
	Runs       []containerCandidate
	NeedCPUs   int
	NeedRAMGiB int
}

// waitingContainerRuns returns unplaced V2 container runs in run_placements (host IS NULL) for
// accountID that a CPU burst devbox can serve: no host affinity pin, no GPU requirement, not
// waiting on a model group quota, and not held by repository limits.
func (d *Detector) waitingContainerRuns(ctx context.Context, q queryRunner, accountID int64, now time.Time) ([]containerCandidate, error) {
	rows, err := q.Query(ctx, `SELECT p.run_id::text, p.pool, p.req_cpus, (p.req_mem + p.services_mem)::bigint, p.queued_at
		FROM run_placements p
		JOIN workflow_runs r ON r.id = p.run_id
		WHERE p.account_id = $1
		  AND p.host IS NULL
		  AND r.status = 'queued'
		  AND r.runtime = 'container'
		  AND p.affinity = ''
		  AND p.gpus = 0
		  AND NOT r.start_retry_queued AND r.start_retry_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM workflow_model_waits w WHERE w.run_id = r.id AND w.role <> '' AND w.resolved_at IS NULL)
		ORDER BY p.queued_at ASC, p.run_id ASC`, accountID)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (containerCandidate, error) {
		var c containerCandidate
		return c, row.Scan(&c.ID, &c.Pool, &c.CPUs, &c.MemBytes, &c.QueuedAt)
	})
	if err != nil {
		return nil, err
	}
	if d.RepositoryLimit {
		held, err := repolimit.Held(ctx, q, now)
		if err != nil {
			return nil, err
		}
		all = slices.DeleteFunc(all, func(c containerCandidate) bool { _, ok := held[c.ID]; return ok })
	}
	return all, nil
}

// checkContainerPoolPressure checks whether any V2 container pool of accountID has sustained
// placement backlog warranting a burst container devbox, returning the highest-priority pool
// (oldest qualifying run, tie-broken by pool name) and the capacity required to drain its queue.
func (d *Detector) checkContainerPoolPressure(ctx context.Context, q queryRunner, accountID int64, now time.Time) (poolPressure, bool, error) {
	if err := d.checkGuards(ctx, q, accountID, now); err != nil {
		if errors.Is(err, ErrMaxActiveBoxes) || errors.Is(err, ErrProposalPending) || errors.Is(err, ErrMonthlyBudgetExceeded) {
			return poolPressure{}, false, nil
		}
		return poolPressure{}, false, err
	}
	if paused, err := ordersPaused(ctx, q, d.providerName(), now); err != nil || paused {
		return poolPressure{}, false, err
	}
	deniedRunIDs, err := d.recentDeniedRunIDs(ctx, q, accountID, now)
	if err != nil {
		return poolPressure{}, false, err
	}
	waiting, err := d.waitingContainerRuns(ctx, q, accountID, now)
	if err != nil || len(waiting) == 0 {
		return poolPressure{}, false, err
	}

	byPool := map[string][]containerCandidate{}
	var pools []string
	for _, c := range waiting {
		if _, ok := byPool[c.Pool]; !ok {
			pools = append(pools, c.Pool)
		}
		byPool[c.Pool] = append(byPool[c.Pool], c)
	}
	slices.Sort(pools)

	shortWait := d.queueShortWait()
	longWait := d.queueLongWait()
	var best *poolPressure
	var bestOldest time.Time

	for _, pool := range pools {
		runs := byPool[pool]
		shortCount, longCount := 0, 0
		var oldestQualifying time.Time
		for _, c := range runs {
			if deniedRunIDs[c.ID] {
				continue
			}
			age := now.Sub(c.QueuedAt)
			if age >= shortWait {
				shortCount++
				if oldestQualifying.IsZero() || c.QueuedAt.Before(oldestQualifying) {
					oldestQualifying = c.QueuedAt
				}
			}
			if age >= longWait {
				longCount++
			}
		}
		if shortCount < d.queueMinRuns() && longCount < 1 {
			continue
		}
		if best == nil || oldestQualifying.Before(bestOldest) {
			pp := computePoolCapacity(pool, runs, d.minCPUs(), d.minRAMGiB(), d.heavyQueueRuns(), d.heavyRAMGiB())
			best = &pp
			bestOldest = oldestQualifying
		}
	}
	if best == nil {
		return poolPressure{}, false, nil
	}
	return *best, true, nil
}

func computePoolCapacity(pool string, runs []containerCandidate, minCPUs, minRAMGiB, heavyRuns, heavyRAMGiB int) poolPressure {
	var sumCPUs float64
	var sumMem int64
	for _, c := range runs {
		sumCPUs += c.CPUs
		sumMem += c.MemBytes
	}
	needCPUs := max(minCPUs, int(math.Ceil(sumCPUs))+containerReserveCPUs)
	needRAMGiB := max(minRAMGiB, int(math.Ceil(float64(sumMem)/float64(int64(1)<<30)))+containerReserveRAMGiB)
	if len(runs) >= heavyRuns && heavyRAMGiB > needRAMGiB {
		needRAMGiB = heavyRAMGiB
	}
	return poolPressure{
		Pool:       pool,
		Runs:       runs,
		NeedCPUs:   needCPUs,
		NeedRAMGiB: needRAMGiB,
	}
}

func formatContainerTriggerReason(pp poolPressure, now time.Time) string {
	if len(pp.Runs) == 0 {
		return fmt.Sprintf("container pool %q pressure", pp.Pool)
	}
	oldest := now.Sub(pp.Runs[0].QueuedAt)
	for _, r := range pp.Runs[1:] {
		if age := now.Sub(r.QueuedAt); age > oldest {
			oldest = age
		}
	}
	oldestMin := max(int(math.Round(oldest.Minutes())), 1)
	word := "runs"
	if len(pp.Runs) == 1 {
		word = "run"
	}
	return fmt.Sprintf("%d container %s queued in pool %q (oldest %dm, needs %d CPUs, %d GiB RAM)",
		len(pp.Runs), word, pp.Pool, oldestMin, pp.NeedCPUs, pp.NeedRAMGiB)
}

func (d *Detector) containerRuntime() string {
	if d.ContainerRuntime == RuntimeBoth {
		return RuntimeBoth
	}
	return RuntimeContainer
}

// proposeContainerPool quotes and records a burst devbox proposal targeting the highest-pressure
// V2 container pool of accountID (from run_placements where host IS NULL), auto-approving it when
// guarded auto-approve is enabled and all spend/active-box checks pass.
func (d *Detector) proposeContainerPool(ctx context.Context, prov Provider, accountID int64, now time.Time) (Proposal, bool, error) {
	pp, ok, err := d.checkContainerPoolPressure(ctx, d.DB, accountID, now)
	if err != nil || !ok {
		return Proposal{}, false, err
	}
	runtime := d.containerRuntime()
	bounds := prov.QuoteBounds()
	quoteReq, _, _, err := d.quoteRequest(ctx, d.DB, bounds, accountID, len(pp.Runs), nil)
	if err != nil {
		return Proposal{}, false, err
	}
	if pp.NeedCPUs > quoteReq.MinCPUs {
		quoteReq.MinCPUs = pp.NeedCPUs
	}
	if pp.NeedRAMGiB > quoteReq.MinRAMGiB {
		quoteReq.MinRAMGiB = pp.NeedRAMGiB
	}
	if quoteReq.Skip, err = refusedListings(ctx, d.DB, prov.Name(), now, false); err != nil {
		return Proposal{}, false, err
	}
	spec, err := prov.Quote(ctx, quoteReq)
	if errors.Is(err, ErrNoListing) {
		// If no listing fits the full combined backlog at once, fall back to a smaller box that
		// still fits at least the largest single waiting run so the pool makes progress.
		var maxRunCPUs float64
		var maxRunMem int64
		for _, r := range pp.Runs {
			if r.CPUs > maxRunCPUs {
				maxRunCPUs = r.CPUs
			}
			if r.MemBytes > maxRunMem {
				maxRunMem = r.MemBytes
			}
		}
		fallback, _, _, qerr := d.quoteRequest(ctx, d.DB, bounds, accountID, 0, nil)
		if qerr != nil {
			return Proposal{}, false, qerr
		}
		minSingleCPUs := max(d.minCPUs(), int(math.Ceil(maxRunCPUs))+containerReserveCPUs)
		minSingleRAM := max(d.minRAMGiB(), int(math.Ceil(float64(maxRunMem)/float64(int64(1)<<30)))+containerReserveRAMGiB)
		if minSingleCPUs > fallback.MinCPUs {
			fallback.MinCPUs = minSingleCPUs
		}
		if minSingleRAM > fallback.MinRAMGiB {
			fallback.MinRAMGiB = minSingleRAM
		}
		if fallback.MinRAMGiB < quoteReq.MinRAMGiB || fallback.MinCPUs < quoteReq.MinCPUs {
			fallback.Skip = quoteReq.Skip
			quoteReq = fallback
			spec, err = prov.Quote(ctx, quoteReq)
		}
	}
	if err != nil {
		if errors.Is(err, ErrNoListing) {
			return Proposal{}, false, fmt.Errorf("quote %s: %w", prov.Name(), err)
		}
		return Proposal{}, false, fmt.Errorf("%w (%s): %w", ErrAuctionUnreachable, prov.Name(), err)
	}
	if spec.Provider == "" {
		spec.Provider = prov.Name()
	}
	if spec.Limits == nil {
		spec.Limits = &quoteReq
	}
	hardMin := d.hardLifetimeMin()
	limits, err := d.spendLimits(ctx, d.DB, accountID)
	if err != nil {
		return Proposal{}, false, err
	}
	spendCap := limits.capFor(0)
	if need := math.Ceil(min(spec.HourlyUSD, spec.Limits.MaxHourlyUSD)*float64(hardMin)/60*100-1e-6) / 100; need > spendCap {
		spendCap = limits.capFor(need)
	}
	if spec.HourlyUSD > spendCap {
		return Proposal{}, false, nil
	}

	idleMin := d.idleTimeoutMin()
	estHours := d.estWorkHours() + float64(idleMin)/60.0
	if hardHours := float64(hardMin) / 60.0; estHours > hardHours {
		estHours = hardHours
	}
	estTotal := math.Round(estHours*spec.HourlyUSD*100) / 100
	if spec.MonthlyUSD > 0 && estTotal > spec.MonthlyUSD {
		estTotal = spec.MonthlyUSD
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return Proposal{}, false, err
	}
	reason := formatContainerTriggerReason(pp, now)
	if machines, _, merr := d.machinesNow(ctx, d.DB, accountID, now); merr == nil && len(machines) > 0 {
		reason += ", while " + sentenceList(machines)
	}
	reason += "."

	var prop Proposal
	var inserted bool
	err = pgx.BeginFunc(ctx, d.DB, func(tx pgx.Tx) error {
		if err := lockAccountTx(ctx, tx, accountID); err != nil {
			return err
		}
		latest, stillEligible, err := d.checkContainerPoolPressure(ctx, tx, accountID, now)
		if err != nil || !stillEligible {
			return err
		}
		runIDs := make([]string, len(latest.Runs))
		for i, r := range latest.Runs {
			runIDs[i] = r.ID
		}
		propRepos := []RepoSpec{}
		reposJSON := []byte("[]")
		expiresAt := now.Add(d.proposalTTL())
		if err := tx.QueryRow(ctx, `INSERT INTO devbox_proposals
			(account_id, status, runtime, pool, provider, spec_json, hourly_usd, est_hours, est_total_usd,
			 idle_timeout_min, hard_lifetime_min, spend_cap_usd, trigger_reason, queued_run_ids, repos, created_at, expires_at)
			VALUES ($1, 'pending', $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
			RETURNING id::text`,
			accountID, runtime, latest.Pool, spec.Provider, specJSON, spec.HourlyUSD, estHours, estTotal,
			idleMin, hardMin, spendCap, reason, runIDs, reposJSON, now, expiresAt).Scan(&prop.ID); err != nil {
			return err
		}
		prop = Proposal{
			ID:              prop.ID,
			AccountID:       accountID,
			Status:          "pending",
			Runtime:         runtime,
			Pool:            latest.Pool,
			Provider:        spec.Provider,
			Spec:            spec,
			HourlyUSD:       spec.HourlyUSD,
			EstHours:        estHours,
			EstTotalUSD:     estTotal,
			IdleTimeoutMin:  idleMin,
			HardLifetimeMin: hardMin,
			SpendCapUSD:     spendCap,
			TriggerReason:   reason,
			QueuedRunIDs:    runIDs,
			Repos:           propRepos,
			CreatedAt:       now,
			ExpiresAt:       expiresAt,
		}
		if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.DevboxTopic(accountID)); err != nil {
			return err
		}
		inserted = true
		return nil
	})
	if err != nil || !inserted {
		return Proposal{}, false, err
	}

	if updated, autoApproved, aerr := d.maybeAutoApprove(ctx, accountID, prop, now); aerr != nil {
		log.Printf("devbox auto-approve account %d proposal %s: %v", accountID, prop.ID, aerr)
	} else if autoApproved {
		return updated, true, nil
	}

	if d.Push != nil {
		msg := webpush.Message{
			Title: "Approve burst container devbox?",
			Body: fmt.Sprintf("%s · %dc · %d GB · $%.2f/h (~$%.2f est.) — %s",
				providerLabel(spec.Provider), spec.CPUs, spec.RAMGiB, spec.HourlyUSD, estTotal, formatContainerTriggerReason(pp, now)),
			URL: "/hosts#devboxes",
			Tag: "devbox-proposal-" + prop.ID,
		}
		if _, _, err := d.Push.SendAccount(ctx, accountID, msg); err != nil && ctx.Err() == nil {
			log.Printf("devbox detector push account %d: %v", accountID, err)
		}
	}
	return prop, true, nil
}

// maybeAutoApprove checks whether accountID has opted in to guarded auto-approve and whether prop
// fits strictly within the account's configured spend limits (monthly headroom covers full
// spendCapUSD, per-box cap respected) and active-box limit. If every check passes, it marks the
// proposal auto-approved, records audit_events, and starts provisioning (recording an audit event
// in devbox_instance_events). Otherwise the proposal stays pending for human approval.
func (d *Detector) maybeAutoApprove(ctx context.Context, accountID int64, prop Proposal, now time.Time) (Proposal, bool, error) {
	if d.Reconciler == nil {
		return prop, false, nil
	}
	limits, err := d.spendLimits(ctx, d.DB, accountID)
	if err != nil || !limits.AutoApprove {
		return prop, false, err
	}
	if err := d.checkListing(ctx, accountID, prop.ID, ApprovalOpts{}); err != nil {
		if errors.Is(err, ErrSoldOut) {
			prop.Status = "superseded"
			return prop, false, nil
		}
		return prop, false, nil
	}

	var approved bool
	err = pgx.BeginFunc(ctx, d.DB, func(tx pgx.Tx) error {
		if err := lockAccountTx(ctx, tx, accountID); err != nil {
			return err
		}
		var status string
		var expiresAt time.Time
		if err := tx.QueryRow(ctx, `SELECT status, expires_at FROM devbox_proposals
			WHERE id = $1 AND account_id = $2 FOR UPDATE`, prop.ID, accountID).Scan(&status, &expiresAt); err != nil {
			return err
		}
		if status != "pending" || !now.Before(expiresAt) {
			return nil
		}
		limits, err := d.spendLimits(ctx, tx, accountID)
		if err != nil {
			return err
		}
		if !limits.AutoApprove {
			return nil
		}
		activeNow, err := activeBoxes(ctx, tx, accountID)
		if err != nil {
			return err
		}
		if activeNow >= limits.MaxActive {
			return nil
		}
		if prop.SpendCapUSD <= 0 || prop.HourlyUSD > prop.SpendCapUSD || prop.SpendCapUSD > limits.maxCap() || prop.SpendCapUSD > limits.BoxUSD {
			return nil
		}
		monthStart := utcMonthStart(now)
		monthEnd := monthStart.AddDate(0, 1, 0)
		var spent float64
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(accrued_usd), 0) FROM devbox_instances
			WHERE account_id = $1 AND created_at >= $2 AND created_at < $3`,
			accountID, monthStart, monthEnd).Scan(&spent); err != nil {
			return err
		}
		// Strictly require remaining monthly headroom to cover the full worst-case spend cap of the box.
		if spent+prop.SpendCapUSD > limits.MonthlyUSD+1e-9 {
			return nil
		}

		if _, err := tx.Exec(ctx, `UPDATE devbox_proposals
			SET status = 'approved', decided_at = $2, decided_by = 'auto', auto_approved = true
			WHERE id = $1`, prop.ID, now); err != nil {
			return err
		}
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(accountID),
			Actor:      audit.Actor{Kind: audit.ActorServer},
			Action:     "devbox_proposal.auto_approve",
			ObjectType: "devbox_proposal",
			ObjectID:   prop.ID,
			Summary: map[string]any{
				"runtime":           prop.Runtime,
				"pool":              prop.Pool,
				"spend_cap_usd":     prop.SpendCapUSD,
				"hourly_usd":        prop.HourlyUSD,
				"idle_timeout_min":  prop.IdleTimeoutMin,
				"hard_lifetime_min": prop.HardLifetimeMin,
				"monthly_spent_usd": spent,
				"monthly_limit_usd": limits.MonthlyUSD,
				"box_limit_usd":     limits.BoxUSD,
				"active_boxes":      activeNow,
				"max_active":        limits.MaxActive,
			},
		}); err != nil {
			return err
		}
		approved = true
		return nil
	})
	if err != nil || !approved {
		return prop, false, err
	}

	hostName := NewHostName(d.HostNamePrefix, now)
	inst, err := d.Reconciler.StartProvision(ctx, accountID, hostName, prop.Spec, ProvisionOpts{
		ProposalID:   prop.ID,
		Runtime:      prop.Runtime,
		Pool:         prop.Pool,
		IdleTimeout:  time.Duration(prop.IdleTimeoutMin) * time.Minute,
		HardLifetime: time.Duration(prop.HardLifetimeMin) * time.Minute,
		SpendCapUSD:  prop.SpendCapUSD,
		Repos:        prop.Repos,
		AutoApproved: true,
	}, func(_ Instance, _ error) {
		nctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		d.notifyProposalChanged(nctx, accountID)
	})
	if err != nil {
		d.notifyProposalChanged(ctx, accountID)
		return prop, true, err
	}
	if _, err := d.DB.Exec(ctx, `UPDATE devbox_proposals SET devbox_id = $2 WHERE id = $1`, prop.ID, inst.ID); err != nil {
		return prop, true, err
	}
	d.notifyProposalChanged(ctx, accountID)
	prop.Status = "approved"
	prop.AutoApproved = true

	if d.Push != nil {
		msg := webpush.Message{
			Title: "Burst devbox auto-approved",
			Body: fmt.Sprintf("%s (%s) · %dc · %d GB · $%.2f/h (cap $%.2f) — %s",
				providerLabel(prop.Spec.Provider), hostName, prop.Spec.CPUs, prop.Spec.RAMGiB, prop.HourlyUSD, prop.SpendCapUSD, prop.TriggerReason),
			URL: "/hosts#devboxes",
			Tag: "devbox-autoapprove-" + prop.ID,
		}
		if _, _, perr := d.Push.SendAccount(ctx, accountID, msg); perr != nil && ctx.Err() == nil {
			log.Printf("devbox auto-approve push account %d: %v", accountID, perr)
		}
	}
	return prop, true, nil
}
