package devbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/subbroker"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	// Every is the reconciler tick interval (30 s).
	Every = 30 * time.Second
	// OrphanEvery is the provider orphan-sweep interval (10 min).
	OrphanEvery = 10 * time.Minute

	// DefaultIdleTimeout is the default idle teardown threshold (1 h).
	DefaultIdleTimeout = time.Hour
	// DefaultDrainLead is how long before idle teardown the host begins draining (5 min).
	DefaultDrainLead = 5 * time.Minute
	// DefaultHardLifetime is the default unconditional hard cap (8 h).
	DefaultHardLifetime = 8 * time.Hour
	// DefaultHardCapWarnLead is how long before the hard-cap teardown the warning is pushed (15 min).
	DefaultHardCapWarnLead = 15 * time.Minute
	// DefaultBoxSpendCapUSD is the default per-box spend cap ($2.50).
	DefaultBoxSpendCapUSD = 2.50
	// DefaultMonthlyBudgetUSD is the default monthly spend ceiling ($50.00).
	DefaultMonthlyBudgetUSD = 50.00
	// DefaultWipeTimeout is the Rescue hardware-wipe budget before falling back to crypto_erase_only (120 s).
	DefaultWipeTimeout = 120 * time.Second

	// Provisioning timeouts before an unready box is auto-canceled. An auction box's covers a
	// Robot delivery that can take over 15 minutes (nothing is billed until it lands), the install
	// and unlock after it, and the readiness checks once the host connects.
	AuctionProvisionTimeout = 45 * time.Minute
	CloudProvisionTimeout   = 10 * time.Minute
	// ProvisionMargin is how long before the provisioning timeout Provision gives up on Create,
	// so the provider cancels its own server before the reconciler tears the row down.
	ProvisionMargin = 2 * time.Minute
	// OrphanHardGrace is how far past hard_expires_at a provider instance is swept as an orphan.
	OrphanHardGrace = 10 * time.Minute
)

var (
	// ErrMonthlyBudgetExceeded is returned when an account has reached its monthly devbox spend ceiling.
	ErrMonthlyBudgetExceeded = errors.New("monthly devbox budget ceiling reached")
	// ErrBoxSpendCapExceeded is returned when a box's minimum hourly cost already exceeds its per-box spend cap.
	ErrBoxSpendCapExceeded = errors.New("devbox hourly cost exceeds per-box spend cap")
)

const (
	activeRunStatuses  = `('queued','finding_project','starting','running','waiting','parked_signoff','stalled')`
	startedRunStatuses = `('finding_project','starting','running','waiting','parked_signoff','stalled')`
)

// RunCanceler ends an active workflow run through the workflow engine (satisfied by *workflow.Engine).
type RunCanceler interface {
	CancelWithReason(ctx context.Context, account int64, runID, reason string) error
}

// RunEvacuator moves a started V1 workflow run off an expiring devbox back to its
// home host, keeping its step and the branch the box saved (satisfied by *workflow.Engine).
type RunEvacuator interface {
	EvacuateFromDevbox(ctx context.Context, account int64, runID, reason string) error
}

// ProvisionOpts overrides default per-box guardrails when provisioning an instance.
type ProvisionOpts struct {
	ProposalID   string
	Runtime      string        // paseo (default), container, or both
	Pool         string        // target V2 container pool when Runtime is container or both
	IdleTimeout  time.Duration // default DefaultIdleTimeout (1 h)
	HardLifetime time.Duration // default DefaultHardLifetime (8 h)
	SpendCapUSD  float64       // default the account's limit per box; never above SpendLimits' ceiling
	Repos        []RepoSpec    // repositories to clone and register before ready (ignored for container-only)
	AutoApproved bool          // true when approved by guarded auto-approve (audited in devbox_instance_events)
	Again        bool          // the provider would not sell the box of this approval before (orderAgain)
}

// Instance is a provisioned devbox row returned by Provision.
type Instance struct {
	ID                 string
	AccountID          int64
	HostName           string
	Runtime            string
	Pool               string
	Provider           string
	ProviderInstanceID string
	ProviderIP         string
	HourlyUSD          float64
	MonthlyUSD         float64
	State              string
	CreatedAt          time.Time
	HardExpiresAt      time.Time
	SpendCapUSD        float64
}

// Reconciler enforces idle teardown, unconditional hard caps, per-box and monthly spend ceilings,
// Web Push budget/warning alerts, restart-safe wipe-before-delete teardown, and 10 min orphan sweeps.
type Reconciler struct {
	DB               *pgxpool.Pool
	Providers        map[string]Provider
	Images           *Images // the devbox image catalog; nil: images come from the env only
	Runs             RunCanceler
	Push             webpush.Sender
	AlertAccountID   int64         // fallback account for Web Push alerts on orphans with no DB row
	MonthlyBudgetUSD float64       // for accounts that saved none (SpendLimits); default DefaultMonthlyBudgetUSD ($50.00)
	BoxSpendCapUSD   float64       // likewise; default DefaultBoxSpendCapUSD ($2.50)
	MaxActiveBoxes   int           // likewise; default DefaultMaxActiveBoxes (1)
	IdleTimeout      time.Duration // default DefaultIdleTimeout (1 h)
	HardLifetime     time.Duration // default DefaultHardLifetime (8 h)
	// WipeTimeout is the wipe budget: after it (or at the hard cap) a teardown records
	// crypto_erase_only and cancels. Default: the provider's WipeBudget (a Robot wipe needs
	// minutes), else DefaultWipeTimeout (120 s). Hard-cap teardowns start one budget early.
	WipeTimeout time.Duration
	OrphanEvery time.Duration // default OrphanEvery (10 min)
	// LeaseRenewEvery is how often a running Create renews its lease; default createLeaseRenew (10 s).
	LeaseRenewEvery time.Duration
	// HeaderWipeWait bounds HostHeaderWipe: how long the box's host client has to run
	// devbox_header_wipe; default DefaultHeaderWipeWait (2 min).
	HeaderWipeWait time.Duration
	// SSHAuthorizedKeys are extra OpenSSH public keys authorized on every provisioned/verified
	// devbox in addition to fleet hosts' reported ssh_public_key values.
	SSHAuthorizedKeys []string
	// SessionUploads: the server gives boxes PDW's upload-only key, so a box once ready is wiped
	// early only when PDW has its sessions or it says it has none, and its uploader is watched
	// (sessionupload.go).
	SessionUploads bool
	// SessionRelay: without that key, boxes send their session files through this server to a permanent
	// host, wherever the account has one that collects them (sessionrelay.go).
	SessionRelay bool
	// RunCreds and GatewayProviders, when both are set, mint a host-scoped client gateway token
	// for each V1/both devbox at provisioning (revoked on teardown or failure) and omit those
	// providers from the devbox's broker_lease_hosts entry so traffic stays on the gateway.
	RunCreds         *runcreds.Store
	GatewayProviders []string
	Now              func() time.Time

	mu              sync.Mutex
	lastOrphanSweep time.Time
	jobs            map[string]*reconcileJob // running wipe jobs, by provider/id
	provisions      sync.WaitGroup           // background Creates (StartProvision)
	runCtx          context.Context          // Run's context: jobs end with it
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func (r *Reconciler) idleTimeout() time.Duration {
	if r.IdleTimeout > 0 {
		return r.IdleTimeout
	}
	return DefaultIdleTimeout
}

func (r *Reconciler) hardLifetime() time.Duration {
	if r.HardLifetime > 0 {
		return r.HardLifetime
	}
	return DefaultHardLifetime
}

func (r *Reconciler) orphanEvery() time.Duration {
	if r.OrphanEvery > 0 {
		return r.OrphanEvery
	}
	return OrphanEvery
}

// Run ticks every 30 s until ctx is canceled.
func (r *Reconciler) Run(ctx context.Context) {
	r.mu.Lock()
	r.runCtx = ctx
	r.mu.Unlock()
	var watches sync.WaitGroup
	defer watches.Wait()
	for _, p := range r.Providers {
		if w, ok := p.(MarketWatcher); ok {
			watches.Go(func() { w.WatchMarket(ctx) })
		}
	}
	tick := time.NewTicker(Every)
	defer tick.Stop()
	for {
		bounded, cancel := context.WithTimeout(ctx, 25*time.Second)
		err := r.Reconcile(bounded)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("devbox reconciler: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// AccruedCost computes Hetzner-style hourly billing (1 h minimum, partial hours rounded up,
// capped at monthlyUSD when monthlyUSD > 0).
func AccruedCost(createdAt, endAt time.Time, hourlyUSD, monthlyUSD float64) float64 {
	if hourlyUSD <= 0 {
		return 0
	}
	elapsed := endAt.Sub(createdAt)
	if elapsed < 0 {
		elapsed = 0
	}
	hours := math.Ceil(elapsed.Hours())
	if hours < 1 {
		hours = 1
	}
	cost := hours * hourlyUSD
	if monthlyUSD > 0 && cost > monthlyUSD {
		cost = monthlyUSD
	}
	return math.Round(cost*10000) / 10000
}

// ComputeHardExpiresAt returns min(createdAt + hardLifetime, createdAt + floor(spendCapUSD / hourlyUSD)).
func ComputeHardExpiresAt(createdAt time.Time, hardLifetime time.Duration, spendCapUSD, hourlyUSD float64) time.Time {
	byLifetime := createdAt.Add(hardLifetime)
	if hourlyUSD > 0 && spendCapUSD > 0 {
		maxHours := int(math.Floor(spendCapUSD / hourlyUSD))
		bySpend := createdAt.Add(time.Duration(maxHours) * time.Hour)
		if bySpend.Before(byLifetime) {
			return bySpend
		}
	}
	return byLifetime
}

func utcMonthStart(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func utcMonthKey(t time.Time) string {
	return t.UTC().Format("2006-01")
}

// MonthlySpend returns the account's total accrued devbox spend in the current UTC month.
func (r *Reconciler) MonthlySpend(ctx context.Context, accountID int64, at time.Time) (float64, error) {
	monthStart := utcMonthStart(at)
	monthEnd := monthStart.AddDate(0, 1, 0)
	var spent float64
	err := r.DB.QueryRow(ctx, `SELECT coalesce(sum(accrued_usd), 0)
		FROM devbox_instances
		WHERE account_id = $1 AND created_at >= $2 AND created_at < $3`,
		accountID, monthStart, monthEnd).Scan(&spent)
	return spent, err
}

// CheckBudget returns ErrMonthlyBudgetExceeded if the account has reached or exceeded
// its monthly limit (SpendLimits).
func (r *Reconciler) CheckBudget(ctx context.Context, accountID int64, at time.Time) error {
	spent, err := r.MonthlySpend(ctx, accountID, at)
	if err != nil {
		return err
	}
	limits, err := r.SpendLimits(ctx, accountID)
	if err != nil {
		return err
	}
	return limits.checkMonth(spent)
}

// Provision enforces the monthly budget ceiling and per-box spend cap, orders the server
// from the configured Provider, and records the host and devbox_instances rows in Postgres. It
// returns once Create does; StartProvision returns before it.
func (r *Reconciler) Provision(ctx context.Context, accountID int64, hostName string, spec Spec, opts ProvisionOpts) (Instance, error) {
	inst, job, err := r.reserve(ctx, accountID, hostName, spec, opts)
	if err != nil {
		return Instance{}, err
	}
	return r.create(ctx, inst, job)
}

// StartProvision makes the same checks and rows as Provision, returns the provisioning instance at
// once, and runs Create in the background under the reconciler's own context (Run's), never ctx:
// a caller that goes away (a closed browser tab) does not cancel the box. done, if set, gets
// Create's outcome. WaitProvisions waits for every background Create.
func (r *Reconciler) StartProvision(ctx context.Context, accountID int64, hostName string, spec Spec, opts ProvisionOpts, done func(Instance, error)) (Instance, error) {
	inst, job, err := r.reserve(ctx, accountID, hostName, spec, opts)
	if err != nil {
		return Instance{}, err
	}
	r.background(r.jobBase(ctx), inst, job, done)
	return inst, nil
}

// WaitProvisions is for tests: a background Create outlives its request, so nothing else knows
// when it has finished writing its outcome.
func (r *Reconciler) WaitProvisions() { r.provisions.Wait() }

// reserve checks the budget and spend cap, mints the box's host key and records its hosts,
// host_keys and devbox_instances rows (state provisioning), all before any order.
func (r *Reconciler) reserve(ctx context.Context, accountID int64, hostName string, spec Spec, opts ProvisionOpts) (Instance, createJob, error) {
	now := r.now()
	if err := r.CheckBudget(ctx, accountID, now); err != nil {
		return Instance{}, createJob{}, err
	}
	idle := opts.IdleTimeout
	if idle <= 0 {
		idle = r.idleTimeout()
	}
	hardLife := opts.HardLifetime
	if hardLife <= 0 {
		hardLife = r.hardLifetime()
	}
	prov, ok := r.Providers[spec.Provider]
	if !ok {
		return Instance{}, createJob{}, fmt.Errorf("unknown devbox provider %q", spec.Provider)
	}
	initialAccrued := AccruedCost(now, now, spec.HourlyUSD, spec.MonthlyUSD)

	// Mint the ephemeral host's key: its hash goes in host_keys (teardown revokes it), and the key
	// itself only to the provider, which installs it on the box so the host client signs in with it.
	hostKey, keyHash, err := newHostKey()
	if err != nil {
		return Instance{}, createJob{}, err
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return Instance{}, createJob{}, err
	}

	runtime, pool, err := normalizeRuntimeAndPool(opts.Runtime, opts.Pool)
	if err != nil {
		return Instance{}, createJob{}, err
	}
	hostPool := pool
	if hostPool == "" {
		hostPool = DefaultContainerPool
	}

	var normRepos []RepoSpec
	if runtime != RuntimeContainer {
		normRepos, err = NormalizeRepoSpecs(opts.Repos)
		if err != nil {
			return Instance{}, createJob{}, err
		}
	} else {
		normRepos = []RepoSpec{}
	}
	reposJSON, err := json.Marshal(normRepos)
	if err != nil {
		return Instance{}, createJob{}, err
	}

	var inst Instance
	var token string
	var spendCap float64
	var hardExpires time.Time
	err = pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		// Re-check the limits under the per-account advisory lock to serialize concurrent
		// provisions, and limits saved since the box was approved.
		if err := lockAccountTx(ctx, tx, accountID); err != nil {
			return err
		}
		monthStart := utcMonthStart(now)
		monthEnd := monthStart.AddDate(0, 1, 0)
		var spent float64
		if err := tx.QueryRow(ctx, `SELECT coalesce(sum(accrued_usd), 0) FROM devbox_instances
			WHERE account_id = $1 AND created_at >= $2 AND created_at < $3`,
			accountID, monthStart, monthEnd).Scan(&spent); err != nil {
			return err
		}
		limits, err := r.spendLimits(ctx, tx, accountID)
		if err != nil {
			return err
		}
		if err := limits.checkMonth(spent); err != nil {
			return err
		}
		spendCap = limits.capFor(opts.SpendCapUSD)
		if spec.HourlyUSD > spendCap {
			return fmt.Errorf("%w ($%.2f/h > $%.2f cap)", ErrBoxSpendCapExceeded, spec.HourlyUSD, spendCap)
		}
		hardExpires = ComputeHardExpiresAt(now, hardLife, spendCap, spec.HourlyUSD)

		if _, err := tx.Exec(ctx, `INSERT INTO hosts (name, last_seen, ephemeral, draining, runtime, pool)
			VALUES ($1, $2, true, false, $3, $4)
			ON CONFLICT (name) DO UPDATE SET ephemeral = true, draining = false, runtime = $3, pool = $4`,
			hostName, now, runtime, hostPool); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO host_keys (host, account_id, key_hash, created_at)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (host) DO UPDATE SET account_id = EXCLUDED.account_id, key_hash = EXCLUDED.key_hash`,
			hostName, accountID, keyHash, now); err != nil {
			return err
		}
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt: now, AccountID: audit.AccountID(accountID), Action: "host_key.create", ObjectType: "host_key", ObjectID: hostName,
			Summary: map[string]any{"for": "devbox", "devbox_proposal_id": opts.ProposalID, "runtime": runtime, "pool": pool},
		}); err != nil {
			return err
		}
		var propID any
		if opts.ProposalID != "" {
			propID = opts.ProposalID
		}
		if err := tx.QueryRow(ctx, `INSERT INTO devbox_instances
			(account_id, proposal_id, host_name, runtime, pool, provider, hourly_usd, monthly_usd, state, created_at,
			 idle_timeout_min, hard_expires_at, spend_cap_usd, accrued_usd, repos, spec_json, create_token, create_lease_until)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'provisioning', $9, $10, $11, $12, $13, $14, $15, gen_random_uuid(), now() + $16::interval)
			RETURNING id, account_id, host_name, runtime, pool, provider, hourly_usd, monthly_usd, state, created_at, hard_expires_at, spend_cap_usd, create_token::text`,
			accountID, propID, hostName, runtime, pool, spec.Provider, spec.HourlyUSD, spec.MonthlyUSD, now,
			int(idle/time.Minute), hardExpires, spendCap, initialAccrued, reposJSON, specJSON, createLease).
			Scan(&inst.ID, &inst.AccountID, &inst.HostName, &inst.Runtime, &inst.Pool, &inst.Provider, &inst.HourlyUSD, &inst.MonthlyUSD,
				&inst.State, &inst.CreatedAt, &inst.HardExpiresAt, &inst.SpendCapUSD, &token); err != nil {
			return err
		}
		if opts.AutoApproved {
			if _, err := tx.Exec(ctx, `INSERT INTO devbox_instance_events (instance_id, account_id, at, state, detail)
				VALUES ($1, $2, $3, 'provisioning', $4)`,
				inst.ID, accountID, now, fmt.Sprintf("auto-approved within account spend and active-box limits (runtime=%s pool=%s)", runtime, pool)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Instance{}, createJob{}, err
	}

	return inst, createJob{prov: prov, spec: spec, hostKey: hostKey, spendCap: spendCap, hardUntil: hardExpires, token: token, again: opts.Again}, nil
}

// recordStep sets the box's provisioning step and adds it to its history, in one statement, while
// the box is still provisioning or bootstrapping (a step reported after its timeout took it over
// changes nothing). The devbox_instances trigger announces the change (fleet.DevboxTopic).
func (r *Reconciler) recordStep(ctx context.Context, id, step, detail string) error {
	if !slices.Contains(Steps, step) {
		return fmt.Errorf("unknown provisioning step %q", step)
	}
	_, err := r.DB.Exec(ctx, `WITH s AS (
			UPDATE devbox_instances SET step = $2, step_at = $3
			WHERE id = $1 AND state IN ('provisioning', 'bootstrapping')
			RETURNING id, account_id, state)
		INSERT INTO devbox_instance_events (instance_id, account_id, at, state, step, detail)
		SELECT id, account_id, $3, state, $2, $4 FROM s`, id, step, r.now(), truncate([]byte(detail), 500))
	return err
}

// neverOrdered: no order or server is recorded for the box, so it costs nothing. reserve counts its
// first hour from the start, to hold that much of the budget while the order is placed. A box left at
// step order by a process that died is the exception: its order may have been taken.
const neverOrdered = `provider_order_id = '' AND provider_instance_id = ''`

// failProvision marks a box whose Create failed as failed and removes its ephemeral hosts and
// host_keys rows (reserve made them for the box to sign in with). A box the reconciler already
// took over (its provisioning timeout started a teardown) is left to that teardown, and one whose
// Create moved to another process (another token) to that process.
func (r *Reconciler) failProvision(ctx context.Context, inst Instance, token string, cause error) error {
	return pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE devbox_instances
			SET state = 'failed', delete_reason = 'provision_failed', last_error = $2, create_lease_until = NULL,
			    accrued_usd = CASE WHEN `+neverOrdered+` AND NOT $4 THEN 0 ELSE accrued_usd END,
			    not_sold_at = CASE WHEN `+neverOrdered+` AND $5 THEN $6::timestamptz END
			WHERE id = $1 AND create_token = $3 AND state IN ('provisioning', 'bootstrapping')`, inst.ID, cause.Error(), token,
			errors.Is(cause, ErrMaybeOrdered), notSold(cause), r.now())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		now := r.now()
		if err := endHostKeyTx(ctx, tx, inst.AccountID, inst.HostName, "devbox_provision_failed", now); err != nil {
			return err
		}
		if _, err := runcreds.RevokeHostGatewaysTx(ctx, tx, inst.HostName, now); err != nil {
			return err
		}
		if _, err := subbroker.RevokeHostTx(ctx, tx, inst.HostName, "teardown", now); err != nil {
			return err
		}
		tag, err = tx.Exec(ctx, `DELETE FROM hosts WHERE name = $1 AND ephemeral`, inst.HostName)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt: now, AccountID: audit.AccountID(inst.AccountID), Action: "host.remove", ObjectType: "host", ObjectID: inst.HostName,
			Summary:       map[string]any{"reason": "devbox_provision_failed"},
			DeletedCounts: map[string]int64{"hosts": 1},
		})
	})
}

type pushItem struct {
	accountID int64
	msg       webpush.Message
}

type runToEnd struct {
	accountID  int64
	runID      string
	reason     string
	evacuate   bool
	wipeBudget time.Duration
	// holds is the box (instance id) whose wipe waits another tick when evacuate fails: its
	// deadline has not come. Empty: the run is canceled instead.
	holds string
}

type teardownStart struct {
	accountID int64
	id        string
	hostName  string
	reason    string
}

type teardownRow struct {
	id                 string
	accountID          int64
	hostName           string
	provider           string
	providerInstanceID string
	state              string
	hardExpiresAt      time.Time
	wipingStartedAt    *time.Time
	wipeMethod         string
	wipeVerifiedAt     *time.Time
}

// Reconcile runs one restart-safe reconciliation pass:
//  1. Per account under pg_try_advisory_xact_lock(AccountLockKey(accountID)) followed by per-box
//     locks (BoxLockKey(boxID) in ascending id order): accrues cost, expires proposals, enforces
//     provisioning timeouts, per-box spend cap, unconditional hard lifetime cap, 1 h idle timer,
//     and 50/80/100% monthly budget alerts.
//  2. Executes restart-safe teardown transitions (wiping -> deleting -> deleted), committing
//     wipe_method and wipe_verified_at under BoxLockKey(boxID) before calling Provider.Delete.
//  3. Every 10 minutes, runs the orphan sweep across all registered providers under
//     OrphanSweepLockKey.
func (r *Reconciler) Reconcile(ctx context.Context) error {
	now := r.now()
	var pushes []pushItem
	var runsToEnd []runToEnd
	var boxesToTeardown []teardownStart

	if err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		return r.publishServerLimitsTx(ctx, tx, now)
	}); err != nil {
		return err
	}

	monthStart := utcMonthStart(now)
	monthEnd := monthStart.AddDate(0, 1, 0)
	acctRows, err := r.DB.Query(ctx, `SELECT DISTINCT account_id FROM (
			SELECT account_id FROM devbox_instances WHERE state NOT IN ('deleted', 'failed')
			UNION
			SELECT account_id FROM devbox_proposals WHERE status = 'pending' AND expires_at <= $1
			UNION
			SELECT account_id FROM devbox_instances WHERE created_at >= $2 AND created_at < $3
		) a ORDER BY account_id`, now, monthStart, monthEnd)
	if err != nil {
		return err
	}
	accounts, err := pgx.CollectRows(acctRows, pgx.RowTo[int64])
	if err != nil {
		return err
	}

	for _, accountID := range accounts {
		err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
			locked, err := tryLockAccountTx(ctx, tx, accountID)
			if err != nil || !locked {
				return err
			}
			phasePushes, phaseRuns, phaseTeardowns, err := r.reconcileAccountTx(ctx, tx, accountID, now)
			if err != nil {
				return err
			}
			pushes = append(pushes, phasePushes...)
			runsToEnd = append(runsToEnd, phaseRuns...)
			boxesToTeardown = append(boxesToTeardown, phaseTeardowns...)

			budgetPushes, err := r.checkMonthlyBudgetAlertsAccountTx(ctx, tx, accountID, now)
			if err != nil {
				return err
			}
			pushes = append(pushes, budgetPushes...)
			return nil
		})
		if err != nil {
			return err
		}
	}
	// Sent however this pass ends: what they say is committed, and is not said again.
	defer func() { r.sendPushes(ctx, pushes) }()

	// Evacuate started V1 runs whose work is saved (or that have no branch) back to their home host;
	// cancel runs whose work could not be saved in time, or whose evacuation still fails then.
	held := map[string]bool{}
	if r.Runs != nil {
		evac, hasEvac := r.Runs.(RunEvacuator)
		for _, item := range runsToEnd {
			reason := item.reason
			if item.evacuate && hasEvac {
				budget := item.wipeBudget
				if budget <= 0 {
					budget = DefaultWipeTimeout
				}
				evacCtx, cancel := context.WithTimeout(ctx, budget)
				eerr := evac.EvacuateFromDevbox(evacCtx, item.accountID, item.runID, item.reason)
				cancel()
				if eerr == nil {
					continue
				}
				// No host can take it, which another try does not change: the run says which and why.
				var refused *workflow.Refusal
				if item.holds != "" && !errors.As(eerr, &refused) {
					log.Printf("devbox reconciler evacuate run %s failed (%v); trying again", item.runID, eerr)
					held[item.holds] = true
					continue
				}
				if ctx.Err() == nil {
					log.Printf("devbox reconciler evacuate run %s failed (%v); falling back to cancel", item.runID, eerr)
				}
				reason += ": it could not move to its own host in time." // the cancel says where its work is
				if errors.As(eerr, &refused) && agenttext.Validate(refused.Msg) == nil {
					reason = item.reason + "; " + refused.Msg + "."
				}
			}
			if cerr := r.Runs.CancelWithReason(ctx, item.accountID, item.runID, reason); cerr != nil && ctx.Err() == nil {
				log.Printf("devbox reconciler cancel run %s: %v", item.runID, cerr)
			}
		}
	}

	// Start teardown (last session upload, then revoke broker leases + enter wiping) for boxes whose
	// runs have finished evacuating or canceling, locked per account -> box in deterministic order.
	if len(boxesToTeardown) > 0 {
		byAccount := map[int64][]teardownStart{}
		var tdAccts []int64
		for _, b := range boxesToTeardown {
			if held[b.id] {
				continue
			}
			if _, ok := byAccount[b.accountID]; !ok {
				tdAccts = append(tdAccts, b.accountID)
			}
			byAccount[b.accountID] = append(byAccount[b.accountID], b)
		}
		slices.Sort(tdAccts)
		var notices []pushItem
		for _, acct := range tdAccts {
			list := byAccount[acct]
			sort.Slice(list, func(i, j int) bool { return list[i].id < list[j].id })
			if err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
				tdLocked, err := tryLockAccountTx(ctx, tx, acct)
				if err != nil || !tdLocked {
					return err
				}
				for _, b := range list {
					if err := lockBoxTx(ctx, tx, b.id); err != nil {
						return err
					}
					if err := r.beginTeardownTx(ctx, tx, &notices, b.id, b.hostName, b.reason, now); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		pushes = append(pushes, notices...)
	}

	// Phase 1.5: automatic readiness verification (SSH trust sync, requested repo clones, readiness checks).
	if err := r.processVerifications(ctx, now); err != nil {
		return err
	}

	if err := r.watchUploaders(ctx, now); err != nil && ctx.Err() == nil {
		log.Printf("devbox session uploads: %v", err)
	}
	r.sweepSessionCopies(ctx, now)

	// Boxes whose Create a restart interrupted: go on with them. Neither this nor the clones below
	// may keep the teardowns, which stop the billing, from running.
	if err := r.resumeInterrupted(ctx); err != nil && ctx.Err() == nil {
		log.Printf("devbox reconciler: %v", err)
	}

	// Give ready boxes the repositories of the runs still queued elsewhere.
	if err := r.cloneQueuedRepos(ctx, now); err != nil && ctx.Err() == nil {
		log.Printf("devbox reconciler: repositories of queued runs: %v", err)
	}

	// Phase 2: restart-safe teardown (wiping -> deleting -> deleted), each wipe in its own job.
	if err := r.processTeardowns(ctx, now); err != nil {
		return err
	}

	// Phase 3: 10-minute orphan sweep (serialized across replicas by OrphanSweepLockKey).
	if r.shouldSweepOrphans(now) {
		swept, err := r.sweepOrphansLocked(ctx, now)
		if err != nil {
			return err
		}
		if swept {
			r.markOrphanSwept(now)
		}
	}

	return nil
}

func (r *Reconciler) sweepOrphansLocked(ctx context.Context, now time.Time) (bool, error) {
	conn, err := r.DB.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, OrphanSweepLockKey).Scan(&locked); err != nil || !locked {
		return false, err
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, OrphanSweepLockKey)
	}()
	return true, r.sweepOrphans(ctx, now)
}

func (r *Reconciler) reconcileAccountTx(ctx context.Context, tx pgx.Tx, accountID int64, now time.Time) ([]pushItem, []runToEnd, []teardownStart, error) {
	var pushes []pushItem
	var runsToEnd []runToEnd
	var boxesToTeardown []teardownStart

	// Expire stale pending proposals for this account.
	if _, err := tx.Exec(ctx, `UPDATE devbox_proposals SET status = 'expired'
		WHERE account_id = $1 AND status = 'pending' AND expires_at <= $2`, accountID, now); err != nil {
		return nil, nil, nil, err
	}

	if err := noteAgentsTx(ctx, tx, accountID, now); err != nil {
		return nil, nil, nil, err
	}
	uploadLead, err := r.publishUploadLeadTx(ctx, tx, accountID, now)
	if err != nil {
		return nil, nil, nil, err
	}

	// Load all non-terminal instances for this account in ascending id order so box locks are
	// always acquired in strict deterministic order after AccountLockKey(accountID).
	rows, err := tx.Query(ctx, `SELECT id, account_id, host_name, runtime, pool, provider, provider_instance_id,
		hourly_usd, monthly_usd, state, created_at, ready_at, idle_since, idle_timeout_min,
		hard_expires_at, spend_cap_usd, hard_cap_warned_at, jsonb_array_length(repos), final_upload_started_at IS NOT NULL,
		end_requested_at IS NOT NULL
		FROM devbox_instances
		WHERE account_id = $1 AND state NOT IN ('deleted', 'failed')
		ORDER BY id`, accountID)
	if err != nil {
		return nil, nil, nil, err
	}
	type instRow struct {
		id                 string
		accountID          int64
		hostName           string
		runtime            string
		pool               string
		provider           string
		providerInstanceID string
		hourlyUSD          float64
		monthlyUSD         float64
		state              string
		createdAt          time.Time
		readyAt            *time.Time
		idleSince          *time.Time
		idleTimeoutMin     int
		hardExpiresAt      time.Time
		spendCapUSD        float64
		hardCapWarnedAt    *time.Time
		repoCount          int
		lastUpload         bool
		endRequested       bool
	}
	instances, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (instRow, error) {
		var v instRow
		err := row.Scan(&v.id, &v.accountID, &v.hostName, &v.runtime, &v.pool, &v.provider, &v.providerInstanceID,
			&v.hourlyUSD, &v.monthlyUSD, &v.state, &v.createdAt, &v.readyAt, &v.idleSince, &v.idleTimeoutMin,
			&v.hardExpiresAt, &v.spendCapUSD, &v.hardCapWarnedAt, &v.repoCount, &v.lastUpload, &v.endRequested)
		return v, err
	})
	if err != nil {
		return nil, nil, nil, err
	}

	for _, inst := range instances {
		// Already tearing down: use a non-blocking box lock so a wipe job committing its wipe
		// record never stalls the account's reconciliation tick.
		tearingDown := inst.state == "wiping" || inst.state == "deleting"
		if tearingDown {
			boxLocked, err := tryLockBoxTx(ctx, tx, inst.id)
			if err != nil {
				return nil, nil, nil, err
			}
			if !boxLocked {
				continue
			}
		} else if err := lockBoxTx(ctx, tx, inst.id); err != nil {
			return nil, nil, nil, err
		}

		// Create may have settled a failure or recorded a replacement's rates and
		// cost since the read. Never overwrite either with the old estimate.
		accrued := AccruedCost(inst.createdAt, now, inst.hourlyUSD, inst.monthlyUSD)
		tag, err := tx.Exec(ctx, `UPDATE devbox_instances SET accrued_usd = $2
			WHERE id = $1 AND state <> 'failed' AND hourly_usd = $3 AND monthly_usd = $4`,
			inst.id, accrued, inst.hourlyUSD, inst.monthlyUSD)
		if err != nil {
			return nil, nil, nil, err
		}
		if tearingDown || tag.RowsAffected() == 0 {
			continue
		}

		// Its teardown has begun and waits only for its last session upload.
		if inst.lastUpload {
			if err := r.continueTeardownTx(ctx, tx, &pushes, inst.id, now); err != nil {
				return nil, nil, nil, err
			}
			continue
		}

		// Provisioning / bootstrapping: once the host connects, enter 'verifying' so the automatic
		// readiness gate runs before the box can be marked 'ready'. Container-only devboxes only
		// require the host stream (not Paseo) and skip V1 broker credential leasing and repo clones.
		if inst.state == "provisioning" || inst.state == "bootstrapping" {
			var connected bool
			if inst.runtime == RuntimeContainer {
				if err := tx.QueryRow(ctx, `SELECT EXISTS (
					SELECT 1 FROM hosts
					WHERE name = $1 AND stream_id IS NOT NULL AND last_seen > $2
				)`, inst.hostName, now.Add(-time.Minute)).Scan(&connected); err != nil {
					return nil, nil, nil, err
				}
			} else {
				if err := tx.QueryRow(ctx, `SELECT EXISTS (
					SELECT 1 FROM hosts
					WHERE name = $1 AND stream_id IS NOT NULL AND connected AND last_seen > $2
				)`, inst.hostName, now.Add(-time.Minute)).Scan(&connected); err != nil {
					return nil, nil, nil, err
				}
			}
			if connected {
				if k, ok := r.Providers[inst.provider].(KeyForgetter); ok {
					k.ForgetKey(inst.providerInstanceID) // it joined: there will be nothing to explain
				}
				nextStep := StepVerify
				if inst.runtime != RuntimeContainer && inst.repoCount > 0 {
					nextStep = StepRepos
				}
				if _, err := tx.Exec(ctx, `UPDATE devbox_instances
					SET state = 'verifying', step = $2, step_at = $3
					WHERE id = $1`, inst.id, nextStep, now); err != nil {
					return nil, nil, nil, err
				}
				if inst.runtime != RuntimeContainer {
					// Enable broker credential leasing immediately so the box receives RAM-backed
					// git credentials, PDW access, and any provider logins not routed through the
					// gateway before readiness checks run.
					if err := subbroker.EnableDevboxProvidersTx(ctx, tx, inst.accountID, inst.hostName, r.devboxLeaseProviders(), now); err != nil {
						return nil, nil, nil, err
					}
				}
				continue
			}
			if now.Sub(inst.createdAt) >= ProvisionTimeout(inst.provider) {
				if err := timeOutTx(ctx, tx, inst.id, inst.hostName, inst.provider, now); err != nil {
					return nil, nil, nil, err
				}
			}
			continue
		}

		// The owner ends it (RequestEnd): as at a cap, once no container run is on it. Those cannot move to
		// another host, so the box takes nothing new and lets them end first, at most until its own limits.
		if inst.endRequested {
			var containers int
			if err := tx.QueryRow(ctx, `SELECT count(*)::int FROM workflow_runs
				WHERE host = $1 AND runtime = 'container' AND status IN `+activeRunStatuses, inst.hostName).Scan(&containers); err != nil {
				return nil, nil, nil, err
			}
			if containers == 0 {
				ended, td, err := r.handleCapTeardownTx(ctx, tx, &pushes, inst.accountID, inst.id, inst.hostName, endedByOwner, inst.hardExpiresAt, r.wipeBudget(r.Providers[inst.provider]), now)
				if err != nil {
					return nil, nil, nil, err
				}
				runsToEnd = append(runsToEnd, ended...)
				if td != nil {
					boxesToTeardown = append(boxesToTeardown, *td)
				}
				continue
			}
		}

		// Verifying: readiness gate runs in Phase 1.5; enforce initial provisioning timeout (for boxes
		// that have never reached ready) plus spend/hard caps so an unready box cannot burn money.
		if inst.state == "verifying" {
			budget := r.wipeBudget(r.Providers[inst.provider])
			if accrued >= inst.spendCapUSD {
				ended, td, err := r.handleCapTeardownTx(ctx, tx, &pushes, inst.accountID, inst.id, inst.hostName, "spend_cap", inst.hardExpiresAt, budget, now)
				if err != nil {
					return nil, nil, nil, err
				}
				runsToEnd = append(runsToEnd, ended...)
				if td != nil {
					boxesToTeardown = append(boxesToTeardown, *td)
				}
				continue
			}
			teardownAt := inst.hardExpiresAt.Add(-budget)
			if inst.readyAt != nil {
				teardownAt = teardownAt.Add(-uploadLead)
			}
			if !now.Before(teardownAt) {
				ended, td, err := r.handleCapTeardownTx(ctx, tx, &pushes, inst.accountID, inst.id, inst.hostName, "hard_lifetime", inst.hardExpiresAt, budget, now)
				if err != nil {
					return nil, nil, nil, err
				}
				runsToEnd = append(runsToEnd, ended...)
				if td != nil {
					boxesToTeardown = append(boxesToTeardown, *td)
				}
				continue
			}
			if inst.readyAt == nil && now.Sub(inst.createdAt) >= ProvisionTimeout(inst.provider) {
				if err := timeOutTx(ctx, tx, inst.id, inst.hostName, inst.provider, now); err != nil {
					return nil, nil, nil, err
				}
			}
			continue
		}

		// Active check for ready/draining instances.
		activeRuns, hasActivity, err := hostActivityTx(ctx, tx, inst.hostName)
		if err != nil {
			return nil, nil, nil, err
		}

		// Unconditional per-box spend cap & hard lifetime cap.
		budget := r.wipeBudget(r.Providers[inst.provider])
		if accrued >= inst.spendCapUSD {
			ended, td, err := r.handleCapTeardownTx(ctx, tx, &pushes, inst.accountID, inst.id, inst.hostName, "spend_cap", inst.hardExpiresAt, budget, now)
			if err != nil {
				return nil, nil, nil, err
			}
			runsToEnd = append(runsToEnd, ended...)
			if td != nil {
				boxesToTeardown = append(boxesToTeardown, *td)
			}
			continue
		}
		// The hard-cap teardown starts one wipe budget early, so the box is cancelled by the cap, and
		// earlier still by the time its last session upload may need.
		teardownAt := inst.hardExpiresAt.Add(-budget - uploadLead)
		if !now.Before(teardownAt) {
			ended, td, err := r.handleCapTeardownTx(ctx, tx, &pushes, inst.accountID, inst.id, inst.hostName, "hard_lifetime", inst.hardExpiresAt, budget, now)
			if err != nil {
				return nil, nil, nil, err
			}
			runsToEnd = append(runsToEnd, ended...)
			if td != nil {
				boxesToTeardown = append(boxesToTeardown, *td)
			}
			continue
		}

		if inst.endRequested {
			continue // it waits for its container runs, and stays closed to new work
		}

		// 15-minute warning before the hard-cap teardown (not the cap itself: the teardown starts
		// at least one wipe budget earlier) when work is still active.
		if inst.hardCapWarnedAt == nil && hasActivity && !now.Before(teardownAt.Add(-DefaultHardCapWarnLead)) {
			if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET hard_cap_warned_at = $2 WHERE id = $1`, inst.id, now); err != nil {
				return nil, nil, nil, err
			}
			rem := teardownAt.Sub(now)
			remMin := max(int(math.Ceil(rem.Minutes())), 1)
			pushes = append(pushes, pushItem{
				accountID: inst.accountID,
				msg: webpush.Message{
					Title: fmt.Sprintf("Devbox %s hits hard cap soon", inst.hostName),
					Body:  fmt.Sprintf("%s stops for its hard cap in %d min (%d active runs).", inst.hostName, remMin, activeRuns),
					URL:   "/hosts#devboxes",
					Tag:   "devbox-hardcap-" + inst.id,
				},
			})
		}

		// Idle timer enforcement.
		if hasActivity {
			if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET last_active_at = $2, idle_since = NULL, state = 'ready' WHERE id = $1`, inst.id, now); err != nil {
				return nil, nil, nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE hosts SET draining = false WHERE name = $1`, inst.hostName); err != nil {
				return nil, nil, nil, err
			}
			continue
		}

		idleSince := now
		if inst.idleSince != nil {
			idleSince = *inst.idleSince
		} else {
			if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET idle_since = $2 WHERE id = $1`, inst.id, now); err != nil {
				return nil, nil, nil, err
			}
		}

		idleTimeout := time.Duration(inst.idleTimeoutMin) * time.Minute
		if idleTimeout <= 0 {
			idleTimeout = r.idleTimeout()
		}
		drainLead := DefaultDrainLead
		if idleTimeout <= drainLead {
			drainLead = 0
		}

		if !now.Before(idleSince.Add(idleTimeout)) {
			if err := r.beginTeardownTx(ctx, tx, &pushes, inst.id, inst.hostName, "idle", now); err != nil {
				return nil, nil, nil, err
			}
		} else if !now.Before(idleSince.Add(idleTimeout-drainLead)) && inst.state != "draining" {
			if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET state = 'draining' WHERE id = $1`, inst.id); err != nil {
				return nil, nil, nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE hosts SET draining = true WHERE name = $1`, inst.hostName); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	return pushes, runsToEnd, boxesToTeardown, nil
}

func hostActivityTx(ctx context.Context, tx pgx.Tx, hostName string) (activeRuns int, active bool, err error) {
	if err = tx.QueryRow(ctx, `SELECT count(*)::int FROM workflow_runs
		WHERE host = $1 AND status IN `+activeRunStatuses, hostName).Scan(&activeRuns); err != nil {
		return 0, false, err
	}
	if activeRuns > 0 {
		return activeRuns, true, nil
	}
	var busyAgents int
	if err = tx.QueryRow(ctx, `SELECT count(*)::int FROM agents
		WHERE host = $1 AND status IN ('running', 'initializing')`, hostName).Scan(&busyAgents); err != nil {
		return 0, false, err
	}
	return 0, busyAgents > 0, nil
}

// handleCapTeardownTx handles a hard-lifetime, spend-cap or owner's (endedByOwner) teardown for a devbox. For started V1
// runs that have a worktree branch, it holds broker lease revocation and disk wiping while the box
// saves each branch on the server (workflow.SaveDevboxWork, which asks again after a failure),
// bounded by the wipe budget. Once every branch is saved (or its time is up), it returns the runs
// to evacuate or cancel and signals that teardown (lease revocation + wiping) may proceed.
func (r *Reconciler) handleCapTeardownTx(ctx context.Context, tx pgx.Tx, pushes *[]pushItem, accountID int64, id, hostName, reason string, hardExpiresAt time.Time, budget time.Duration, now time.Time) ([]runToEnd, *teardownStart, error) {
	if _, err := tx.Exec(ctx, `UPDATE hosts SET draining = true WHERE name = $1`, hostName); err != nil {
		return nil, nil, err
	}
	type startedRun struct {
		id          string
		accountID   int64
		runtime     string
		branch      string
		workspaceID string
	}
	rows, err := tx.Query(ctx, `SELECT id::text, account_id, runtime, branch, workspace_id FROM workflow_runs
		WHERE host = $1
		  AND (status IN `+startedRunStatuses+`
		       OR (status = 'queued' AND (workspace_id <> '' OR launched_at IS NOT NULL OR resume_queued_at IS NOT NULL
		         OR branch <> '' AND EXISTS (SELECT 1 FROM workspaces w WHERE w.host = $1 AND w.branch = workflow_runs.branch))))
		ORDER BY created_at`, hostName)
	if err != nil {
		return nil, nil, err
	}
	started, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (startedRun, error) {
		var v startedRun
		return v, row.Scan(&v.id, &v.accountID, &v.runtime, &v.branch, &v.workspaceID)
	})
	if err != nil {
		return nil, nil, err
	}
	if len(started) == 0 {
		if err := r.beginTeardownTx(ctx, tx, pushes, id, hostName, reason, now); err != nil {
			return nil, nil, err
		}
		return nil, nil, nil
	}

	_, hasEvac := r.Runs.(RunEvacuator)
	if !hasEvac {
		ended := make([]runToEnd, 0, len(started))
		for _, sr := range started {
			ended = append(ended, runToEnd{
				accountID:  sr.accountID,
				runID:      sr.id,
				reason:     "devbox hit hard lifetime/spend cap",
				evacuate:   false,
				wipeBudget: budget,
			})
		}
		return ended, &teardownStart{accountID: accountID, id: id, hostName: hostName, reason: reason}, nil
	}

	// Keep the box in 'draining' while branches are saved; broker leases stay active and disk wiping
	// does not start until evacuation finishes or the wipe budget runs out.
	start := now
	if err := tx.QueryRow(ctx, `UPDATE devbox_instances
		SET state = 'draining',
		    evacuation_started_at = coalesce(evacuation_started_at, $3),
		    delete_reason = CASE WHEN delete_reason = '' THEN $2 ELSE delete_reason END
		WHERE id = $1 AND state NOT IN ('wiping', 'deleting', 'deleted', 'failed')
		RETURNING evacuation_started_at`, id, reason, now).Scan(&start); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, err
	}

	// Bound evacuation by the wipe budget and never past hard_expires_at. A hard-cap teardown that
	// started early for the last session upload ends it early too, so a save that hangs leaves a try.
	evacDeadline := hardExpiresAt
	limit := time.Duration(0)
	uploads, err := r.savesSessionsTx(ctx, tx, accountID, now)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case reason == endedByOwner:
		limit = ownerEndSave
	case reason == "spend_cap" || uploads:
		limit = budget
	}
	if limit > 0 {
		if d := start.Add(limit); d.Before(evacDeadline) {
			evacDeadline = d
		}
	}
	holds := id
	if !now.Before(evacDeadline) {
		holds = ""
	}

	why := "devbox hit hard lifetime/spend cap"
	if reason == endedByOwner {
		why = "its devbox was ended by the owner"
	}
	var ended []runToEnd
	saving := 0
	for _, sr := range started {
		end := runToEnd{accountID: sr.accountID, runID: sr.id, reason: why, wipeBudget: budget}
		if sr.runtime == "" || sr.runtime == "paseo" {
			state, err := workflow.SaveDevboxWork(ctx, tx, workflow.SaveRequest{Account: sr.accountID, RunID: sr.id, Host: hostName,
				WorkspaceID: sr.workspaceID, Branch: sr.branch, Deadline: evacDeadline}, now)
			if err != nil {
				return nil, nil, err
			}
			switch {
			case state.Saved:
				end.evacuate, end.holds = true, holds
			case state.Failed != "":
				end.reason = why + ": " + state.Failed
			default:
				saving++
				continue
			}
		}
		ended = append(ended, end)
	}

	if saving > 0 {
		return ended, nil, nil
	}
	return ended, &teardownStart{accountID: accountID, id: id, hostName: hostName, reason: reason}, nil
}

func startTeardownTx(ctx context.Context, tx pgx.Tx, id, hostName, reason string, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE hosts SET draining = true WHERE name = $1`, hostName); err != nil {
		return err
	}
	// its gateway tokens and broker leases end as the teardown starts
	if _, err := runcreds.RevokeHostGatewaysTx(ctx, tx, hostName, now); err != nil {
		return err
	}
	if _, err := subbroker.RevokeHostTx(ctx, tx, hostName, "teardown", now); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE devbox_instances
		SET state = 'wiping',
		    wiping_started_at = coalesce(wiping_started_at, $3),
		    delete_reason = CASE WHEN delete_reason = '' THEN $2 ELSE delete_reason END
		WHERE id = $1`, id, reason, now)
	return err
}

// timeOutTx starts the teardown of a box that never became ready in time, recording where it was
// and the last thing that went wrong.
func timeOutTx(ctx context.Context, tx pgx.Tx, id, hostName, provider string, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE devbox_instances SET last_error = left(
			format('not ready after %s min: still at %s', $2::int, CASE WHEN step = '' THEN state ELSE 'step ' || step END)
			|| CASE WHEN step = 'order' AND `+neverOrdered+` THEN ': ' || $3 ELSE '' END
			|| CASE WHEN last_error <> '' THEN ' (' || last_error || ')' ELSE '' END, 1000)
		WHERE id = $1`, id, int(ProvisionTimeout(provider)/time.Minute), ErrMaybeOrdered.Error()); err != nil {
		return err
	}
	return startTeardownTx(ctx, tx, id, hostName, "provision_failed", now)
}

// clearedError is last_error once a teardown step succeeds: empty, except that a box that never
// became ready keeps saying why (its history's last error from before the teardown).
const clearedError = `CASE WHEN delete_reason = 'provision_failed' THEN coalesce((SELECT e.error FROM devbox_instance_events e
	WHERE e.instance_id = devbox_instances.id AND e.error <> '' AND e.state IN ('provisioning', 'bootstrapping', 'verifying')
	ORDER BY e.id DESC LIMIT 1), '') ELSE '' END`

// checkMonthlyBudgetAlertsAccountTx records and returns accountID's 50, 80 and 100% alerts, once
// per month for its monthly limit. A threshold already alerted for a lower limit alerts again:
// raising the limit re-arms all three for the new amount.
func (r *Reconciler) checkMonthlyBudgetAlertsAccountTx(ctx context.Context, tx pgx.Tx, accountID int64, now time.Time) ([]pushItem, error) {
	monthStart := utcMonthStart(now)
	monthEnd := monthStart.AddDate(0, 1, 0)
	monthKey := utcMonthKey(now)

	var spent float64
	if err := tx.QueryRow(ctx, `SELECT coalesce(sum(accrued_usd), 0)
		FROM devbox_instances
		WHERE account_id = $1 AND created_at >= $2 AND created_at < $3`, accountID, monthStart, monthEnd).Scan(&spent); err != nil {
		return nil, err
	}
	if spent <= 0 {
		return nil, nil
	}

	limits, err := r.spendLimits(ctx, tx, accountID)
	if err != nil {
		return nil, err
	}
	ceiling := limits.MonthlyUSD
	var pushes []pushItem
	for _, pct := range []int{50, 80, 100} {
		threshold := ceiling * float64(pct) / 100.0
		if spent < threshold {
			continue
		}
		msg := webpush.Message{
			Title: fmt.Sprintf("Devbox budget %d%% reached", pct),
			Body:  fmt.Sprintf("Monthly devbox spend reached $%.2f of $%.2f (%d%%).", spent, ceiling, pct),
			URL:   "/hosts#devboxes",
			// The limit is in the tag: a phone replaces an alert of the same tag without a sound.
			Tag: fmt.Sprintf("devbox-budget-%s-%d-%.2f", monthKey, pct, ceiling),
		}
		if pct == 100 {
			msg.Body += " New devboxes are refused until you raise the limit in Settings."
		}
		told, err := tx.Exec(ctx, `INSERT INTO notices AS n (account_id, kind, dedupe_key, status, title, body, url, created_at, sent_at, data)
			VALUES ($1, 'devbox_budget', 'devbox_budget:' || $2::text || ':' || $3::int, 'sent', $4, $5, $6, $7, $7,
				jsonb_build_object('month', $2::text, 'percent', $3::int, 'spent_usd', $8::float8, 'ceiling_usd', $9::float8))
			ON CONFLICT (account_id, dedupe_key) DO UPDATE
			SET body = excluded.body, created_at = excluded.created_at, sent_at = excluded.sent_at, data = excluded.data
			WHERE (n.data->>'ceiling_usd')::float8 < (excluded.data->>'ceiling_usd')::float8`,
			accountID, monthKey, pct, msg.Title, msg.Body, msg.URL, now, spent, ceiling)
		if err != nil {
			return nil, err
		}
		if told.RowsAffected() == 1 {
			pushes = append(pushes, pushItem{accountID: accountID, msg: msg})
		}
	}
	return pushes, nil
}

func (r *Reconciler) recordWipe(ctx context.Context, id, method string, verifiedAt time.Time) (bool, error) {
	var recorded bool
	err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		locked, err := tryLockBoxTx(ctx, tx, id)
		if err != nil || !locked {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE devbox_instances
			SET state = 'deleting', wipe_method = $2, wipe_verified_at = $3, last_error = `+clearedError+`
			WHERE id = $1 AND state = 'wiping'`, id, method, verifiedAt)
		if err != nil {
			return err
		}
		recorded = tag.RowsAffected() == 1
		return nil
	})
	return recorded, err
}

// recordOrphanWipe records an orphan's wipe on its row, and says whether it was the one to. It waits
// for the box lock: nothing takes an orphan up again before the next sweep.
func (r *Reconciler) recordOrphanWipe(ctx context.Context, id, method string, verifiedAt time.Time) (bool, error) {
	var recorded bool
	err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		if err := lockBoxTx(ctx, tx, id); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE devbox_instances
			SET wipe_method = $2, wipe_verified_at = $3
			WHERE id = $1 AND wipe_verified_at IS NULL`, id, method, verifiedAt)
		if err != nil {
			return err
		}
		recorded = tag.RowsAffected() == 1
		return nil
	})
	return recorded, err
}

func (r *Reconciler) markDeleted(ctx context.Context, id, hostName string, now time.Time) (bool, error) {
	var updated bool
	err := pgx.BeginFunc(ctx, r.DB, func(tx pgx.Tx) error {
		locked, err := tryLockBoxTx(ctx, tx, id)
		if err != nil || !locked {
			return err
		}
		if err := endHostKeyTx(ctx, tx, 0, hostName, "devbox_deleted", now); err != nil {
			return err
		}
		if _, err := runcreds.RevokeHostGatewaysTx(ctx, tx, hostName, now); err != nil {
			return err
		}
		if _, err := subbroker.RevokeHostTx(ctx, tx, hostName, "teardown", now); err != nil {
			return err
		}
		var account int64
		var archives bool
		err = tx.QueryRow(ctx, `WITH old AS (SELECT name, archived_at FROM hosts WHERE name = $1 FOR UPDATE)
			UPDATE hosts h SET draining = true, archived_at = coalesce(h.archived_at, $2) FROM old WHERE h.name = old.name
			RETURNING old.archived_at IS NULL, (SELECT account_id FROM devbox_instances WHERE id = $3)`, hostName, now, id).Scan(&archives, &account)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if archives {
			if err := audit.RecordTx(ctx, tx, audit.Entry{
				CreatedAt: now, AccountID: audit.AccountID(account), Actor: audit.Actor{Kind: audit.ActorServer},
				Action: "host.archive", ObjectType: "host", ObjectID: hostName,
				Summary: map[string]any{"reason": "devbox_deleted", "before": map[string]any{"archived": false}, "after": map[string]any{"archived": true}},
			}); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE devbox_instances
			SET state = 'deleted', deleted_at = $2, last_error = `+clearedError+`,
			    accrued_usd = CASE WHEN `+neverOrdered+` AND step <> 'order' THEN 0 ELSE accrued_usd END
			WHERE id = $1 AND state <> 'deleted'`, id, now)
		if err != nil {
			return err
		}
		updated = tag.RowsAffected() == 1
		return nil
	})
	return updated, err
}

// ProvisionTimeout is how long a box of provider may stay provisioning or bootstrapping.
func ProvisionTimeout(provider string) time.Duration {
	if provider == "hetzner_cloud" {
		return CloudProvisionTimeout
	}
	return AuctionProvisionTimeout
}

func (r *Reconciler) shouldSweepOrphans(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastOrphanSweep.IsZero() {
		return true
	}
	return !now.Before(r.lastOrphanSweep.Add(r.orphanEvery()))
}

func (r *Reconciler) markOrphanSwept(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastOrphanSweep = now
}

// SweepOrphansNow runs the orphan sweep immediately (outside its 10-minute schedule). Each
// orphan's job sends its own alert when it has cancelled the server.
func (r *Reconciler) SweepOrphansNow(ctx context.Context) error {
	now := r.now()
	if err := r.sweepOrphans(ctx, now); err != nil {
		return err
	}
	r.markOrphanSwept(now)
	return nil
}

func (r *Reconciler) sweepOrphans(ctx context.Context, now time.Time) error {
	names := make([]string, 0, len(r.Providers))
	for name := range r.Providers {
		names = append(names, name)
	}
	sort.Strings(names)

	var started []*reconcileJob
	base := r.jobBase(ctx)
	for _, provName := range names {
		prov := r.Providers[provName]
		if prov == nil {
			continue
		}
		if err := r.adoptLateOrders(ctx, provName, prov, now); err != nil {
			log.Printf("devbox orphan sweep %s: %v", provName, err)
		}
		active, err := prov.ListActive(ctx)
		if err != nil {
			log.Printf("devbox orphan sweep %s: %v", provName, err)
			continue
		}
		if err := r.forgetGoneDeliveries(ctx, provName, active, now); err != nil {
			return err
		}
		for _, pi := range active {
			if !pi.Managed {
				// On a shared account only a server's name shows it is ours, and one delivered after
				// its box was given up on was never named: adoptLateOrders marked its row.
				ours, err := r.lateDelivery(ctx, provName, pi, now)
				if err != nil {
					return err
				}
				if !ours {
					continue
				}
			}
			key := jobKey(provName, pi.ProviderInstanceID)
			if r.runningJob(key) != nil {
				continue // its teardown or sweep wipe is underway
			}
			row, err := r.sweepRow(ctx, provName, pi, now)
			if err != nil {
				return err
			}
			isOrphan := false
			orphanKind := ""
			switch {
			case !row.found && row.orderInFlight:
				// It may be the server that order brings: leave it alone until the order's server is
				// recorded or the order times out.
			case !row.found:
				isOrphan = true
				orphanKind = "untracked at database"
			case row.state == "deleted" || row.state == "failed":
				isOrphan = true
				orphanKind = "still active after " + row.state
			case !now.Before(row.hardExpiresAt.Add(OrphanHardGrace)):
				isOrphan = true
				orphanKind = "past hard cap grace window"
			}
			if !isOrphan {
				continue
			}

			// Wipe (best effort, within the budget), record, cancel and alert in a background
			// job: a Robot wipe takes minutes, longer than a tick.
			o := orphanJob{provName: provName, providerID: pi.ProviderInstanceID, hostName: row.hostName,
				orphanKind: orphanKind, hasRow: row.found, needsWipe: !row.found || !row.wiped,
				rowID: row.id, state: row.state, accountID: row.accountID}
			if o.hostName == "" {
				o.hostName = pi.HostName
			}
			j, ok := r.startJob(base, key, r.wipeBudget(prov), func(jctx context.Context) {
				r.runOrphanJob(jctx, base, prov, o)
			})
			if ok {
				started = append(started, j)
			}
		}
	}
	r.awaitJobs(ctx, started)
	return nil
}

// sweptRow is what the database knows of a server the provider lists: its box's row, if found, and
// whether an order that may yet bring the server is in flight.
type sweptRow struct {
	found, orderInFlight bool
	id, hostName, state  string
	accountID            int64
	hardExpiresAt        time.Time
	wiped                bool
}

// sweepRow reads pi's row and the orders in flight in one statement, so in one snapshot. An order
// in flight has no server id until Create reports its server; read apart, one recorded between the
// two reads would be in neither, and the sweep would cancel the box's own server.
func (r *Reconciler) sweepRow(ctx context.Context, provName string, pi ProviderInstance, now time.Time) (s sweptRow, err error) {
	err = r.DB.QueryRow(ctx, `SELECT d.id IS NOT NULL, coalesce(d.id::text, ''), coalesce(d.account_id, 0), coalesce(d.host_name, ''),
			coalesce(d.state, ''), coalesce(d.hard_expires_at, $4), d.wipe_verified_at IS NOT NULL,
			EXISTS (SELECT 1 FROM devbox_instances
				WHERE provider = $1 AND state IN ('provisioning', 'bootstrapping') AND created_at > $5
				  AND (provider_instance_id = '' OR ($3 <> '' AND host_name = $3)))
		FROM (VALUES (1)) AS one
		LEFT JOIN (SELECT * FROM devbox_instances
			WHERE provider = $1 AND provider_instance_id = $2
			ORDER BY created_at DESC LIMIT 1) AS d ON true`, // a provider reuses ids: the newest box has it now
		provName, pi.ProviderInstanceID, pi.HostName, now, now.Add(-ProvisionTimeout(provName))).
		Scan(&s.found, &s.id, &s.accountID, &s.hostName, &s.state, &s.hardExpiresAt, &s.wiped, &s.orderInFlight)
	return s, err
}

// lateOrderWindow is how long after a box was given up on its order may still deliver a server the
// sweep takes for ours.
const lateOrderWindow = 48 * time.Hour

// lateDeliveryGone is how long after a late delivery was found a server the provider no longer
// lists is taken for cancelled, not for one it has yet to list.
const lateDeliveryGone = time.Hour

// OrderResolver is a Provider whose orders deliver later: OrderServer is the server an order
// delivered, and false while there is none.
type OrderResolver interface {
	OrderServer(ctx context.Context, orderID string) (InstanceRef, bool, error)
}

// adoptLateOrders records the server of each order that was delivered after its box had been given
// up on, and marks the row (order_adopted_at), so the sweep finds it and cancels the server.
func (r *Reconciler) adoptLateOrders(ctx context.Context, provName string, prov Provider, now time.Time) error {
	resolver, ok := prov.(OrderResolver)
	if !ok {
		return nil
	}
	rows, err := r.DB.Query(ctx, `SELECT id::text, provider_order_id FROM devbox_instances
		WHERE provider = $1 AND provider_order_id <> '' AND provider_instance_id = '' AND state IN ('failed', 'deleted') AND created_at > $2
		ORDER BY created_at`, provName, now.Add(-lateOrderWindow))
	if err != nil {
		return err
	}
	type late struct{ id, order string }
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (late, error) {
		var l late
		return l, row.Scan(&l.id, &l.order)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, l := range list {
		ref, delivered, err := resolver.OrderServer(ctx, l.order)
		if err == nil && delivered {
			_, err = r.DB.Exec(ctx, `UPDATE devbox_instances SET provider_instance_id = $2, provider_ip = $3, order_adopted_at = $4
				WHERE id = $1 AND provider_instance_id = ''`, l.id, ref.ProviderInstanceID, ref.IP, now)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("order %s: %w", l.order, err))
		}
	}
	return errors.Join(errs...)
}

// forgetGoneDeliveries unmarks late deliveries that are no longer among active: cancelled, by us or
// by hand, so another customer may be given the number.
func (r *Reconciler) forgetGoneDeliveries(ctx context.Context, provName string, active []ProviderInstance, now time.Time) error {
	ids := make([]string, 0, len(active))
	for _, pi := range active {
		ids = append(ids, pi.ProviderInstanceID)
	}
	_, err := r.DB.Exec(ctx, `UPDATE devbox_instances SET order_adopted_at = NULL
		WHERE provider = $1 AND order_adopted_at <= $2 AND provider_instance_id <> ALL($3::text[])`, provName, now.Add(-lateDeliveryGone), ids)
	return err
}

// lateDelivery: pi is an unnamed server that its order delivered after its box was given up on, and
// that has not been cancelled since. The number alone does not show it: Robot reuses a cancelled
// server's, so an earlier box of ours may have had one that is now someone else's.
func (r *Reconciler) lateDelivery(ctx context.Context, provName string, pi ProviderInstance, now time.Time) (ours bool, err error) {
	if pi.HostName != "" {
		return false, nil
	}
	err = r.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM devbox_instances
		WHERE provider = $1 AND provider_instance_id = $2 AND order_adopted_at IS NOT NULL AND state IN ('failed', 'deleted') AND created_at > $3)`,
		provName, pi.ProviderInstanceID, now.Add(-lateOrderWindow)).Scan(&ours)
	return ours, err
}

func (r *Reconciler) sendPushes(ctx context.Context, pushes []pushItem) {
	if r.Push == nil || len(pushes) == 0 {
		return
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	for _, p := range pushes {
		if p.accountID <= 0 {
			continue
		}
		if _, _, err := r.Push.SendAccount(bounded, p.accountID, p.msg); err != nil {
			log.Printf("devbox push: %v", err)
		}
	}
}

// endHostKeyTx deletes the key of a devbox's host (account's; 0 for whoever's), so it can report
// no more, and audits it.
func endHostKeyTx(ctx context.Context, tx pgx.Tx, account int64, host, reason string, now time.Time) error {
	err := tx.QueryRow(ctx, `DELETE FROM host_keys WHERE host = $1 AND ($2::bigint = 0 OR account_id = $2) RETURNING account_id`, host, account).Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(account), Action: "host_key.revoke", ObjectType: "host_key", ObjectID: host,
		Summary:       map[string]any{"reason": reason},
		DeletedCounts: map[string]int64{"host_keys": 1},
	})
}
