package devbox

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/repolimit"
	"github.com/zachlatta/intelligence/internal/webpush"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const (
	// DetectEvery is how often the queue pressure detector checks for burst demand (60 s).
	DetectEvery = 60 * time.Second
	// DefaultQueueMinRuns is the queued-run count threshold paired with DefaultQueueShortWait.
	DefaultQueueMinRuns = 2
	// DefaultQueueShortWait is the wait threshold when at least DefaultQueueMinRuns are queued (5 min).
	DefaultQueueShortWait = 5 * time.Minute
	// DefaultQueueLongWait is the wait threshold when at least 1 run is queued (10 min).
	DefaultQueueLongWait = 10 * time.Minute
	// DefaultMaxActiveBoxes caps concurrent active burst boxes for accounts that saved no count.
	DefaultMaxActiveBoxes = 1
	// DefaultProposalTTL is how long a quoted auction proposal stays valid before expiring.
	DefaultProposalTTL = 30 * time.Minute
	// DefaultDenyCooldown suppresses re-proposing for the same denied runs until this much time elapses.
	DefaultDenyCooldown = 30 * time.Minute
	// DefaultMinRAMGiB is the default burst box RAM request (64 GiB NVMe auction tier).
	DefaultMinRAMGiB = 64
	// DefaultHeavyRAMGiB is requested when the queue has at least DefaultHeavyQueueRuns waiting.
	DefaultHeavyRAMGiB = 128
	// DefaultHeavyQueueRuns switches the quote target from 64 GiB to 128 GiB.
	DefaultHeavyQueueRuns = 6
	// DefaultMinCPUs is the minimum CPU count requested for a burst box.
	DefaultMinCPUs = 4
	// DefaultEstWorkHours is the estimated active burst work hours used for cost previews.
	DefaultEstWorkHours = 3.0

	// MinIdleTimeoutMin and MaxIdleTimeoutMin bound user-edited idle teardown caps.
	MinIdleTimeoutMin = 5
	MaxIdleTimeoutMin = 1440
	// MinHardLifetimeMin and MaxHardLifetimeMin bound user-edited hard lifetime caps.
	MinHardLifetimeMin = 15
	MaxHardLifetimeMin = 2880
)

var (
	// ErrProposalNotFound is returned when a devbox proposal does not exist in the account.
	ErrProposalNotFound = errors.New("devbox proposal not found")
	// ErrProposalNotPending is returned when a proposal was already approved, denied, or superseded.
	ErrProposalNotPending = errors.New("devbox proposal is no longer pending")
	// ErrProposalExpired is returned when a pending proposal's quote window has elapsed.
	ErrProposalExpired = errors.New("devbox proposal has expired")
	// ErrMaxActiveBoxes is returned when approving would exceed the account's active box limit.
	ErrMaxActiveBoxes = errors.New("maximum active burst devboxes already running")
	// ErrProposalPending is returned when a proposal by hand meets one still pending.
	ErrProposalPending = errors.New("a devbox proposal is already pending")
	// ErrInvalidCaps is returned when user-edited idle, hard-lifetime, or spend caps are out of range.
	ErrInvalidCaps = errors.New("invalid devbox cap settings")
)

// Proposal is a human-only (or guarded auto-approved) record created by Detector in devbox_proposals.
type Proposal struct {
	ID              string
	AccountID       int64
	Status          string
	Runtime         string
	Pool            string
	AutoApproved    bool
	Provider        string
	Spec            Spec
	HourlyUSD       float64
	EstHours        float64
	EstTotalUSD     float64
	IdleTimeoutMin  int
	HardLifetimeMin int
	SpendCapUSD     float64
	TriggerReason   string
	QueuedRunIDs    []string
	Repos           []RepoSpec
	CreatedAt       time.Time
	ExpiresAt       time.Time
}

// ProposeOpts carries optional caller-specified fields when proposing a devbox by hand.
type ProposeOpts struct {
	Runtime string // paseo (default), container, or both
	Pool    string // target V2 container pool when Runtime is container or both
	Repos   []RepoSpec
	// Quote overrides the account's saved quote defaults (and the env's) for this one proposal.
	Quote QuoteOverrides
	// Reason is why they want one, as typed (normalizeReason): needed when nothing waits for a box and
	// no machine is full (ErrReasonRequired).
	Reason string
}

// ApprovalOpts carries optional human-edited guardrails and repositories submitted when approving a proposal.
type ApprovalOpts struct {
	// ShownVersion binds a review card to one row and permits only lower limits.
	ShownVersion    string
	IdleTimeoutMin  *int
	HardLifetimeMin *int
	SpendCapUSD     *float64
	Repos           []RepoSpec // nil keeps proposal's repos; non-nil replaces them
}

// Detector watches primary-host workflow queues and proposes an on-demand auction devbox when
// sustained queue pressure builds, leaving provisioning to explicit human approval.
type Detector struct {
	DB           *pgxpool.Pool
	Reconciler   *Reconciler
	ProviderName string // default "hetzner_auction"
	Push         webpush.Sender
	// RepositoryLimit is the queue's switch: a run that waits for its repository is no reason for a box.
	RepositoryLimit bool
	Every           time.Duration // default DetectEvery (60 s)
	QueueMinRuns    int           // default DefaultQueueMinRuns (2)
	QueueShortWait  time.Duration // default DefaultQueueShortWait (5 min)
	QueueLongWait   time.Duration // default DefaultQueueLongWait (10 min)
	ProposalTTL     time.Duration // default DefaultProposalTTL (30 min)
	DenyCooldown    time.Duration // default DefaultDenyCooldown (30 min)
	MinRAMGiB       int           // default DefaultMinRAMGiB (64)
	HeavyRAMGiB     int           // default DefaultHeavyRAMGiB (128)
	HeavyQueueRuns  int           // default DefaultHeavyQueueRuns (6)
	MinCPUs         int           // default DefaultMinCPUs (4)
	EstWorkHours    float64       // default DefaultEstWorkHours (3.0)
	PrimaryHosts    []string      // optional allowlist; empty means all non-ephemeral hosts
	// ContainerRuntime is the runtime provisioned for V2 container pool pressure: "container"
	// (default) or "both".
	ContainerRuntime string
	// HostNamePrefix starts each box's name, <prefix>-YYYYMMDD-<6 hex> (NewHostName); default
	// DefaultHostNamePrefix. Keep it the same as the provider's, whose shared-account sweep matches it.
	HostNamePrefix string
	Now            func() time.Time
	// QueueLimits say when a machine is full, as they do for the workflow queue; nil is
	// workflow.DefaultLimits.
	QueueLimits *workflow.Limits
}

func (d *Detector) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d *Detector) providerName() string {
	if d.ProviderName != "" {
		return d.ProviderName
	}
	return ProviderHetznerAuction
}

func (d *Detector) provider() (Provider, error) {
	if d.Reconciler == nil {
		return nil, errors.New("devbox reconciler is not configured")
	}
	name := d.providerName()
	if p, ok := d.Reconciler.Providers[name]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("devbox provider %q is not configured", name)
}

func (d *Detector) queueMinRuns() int {
	if d.QueueMinRuns > 0 {
		return d.QueueMinRuns
	}
	return DefaultQueueMinRuns
}

func (d *Detector) queueShortWait() time.Duration {
	if d.QueueShortWait > 0 {
		return d.QueueShortWait
	}
	return DefaultQueueShortWait
}

func (d *Detector) queueLongWait() time.Duration {
	if d.QueueLongWait > 0 {
		return d.QueueLongWait
	}
	return DefaultQueueLongWait
}

func (d *Detector) proposalTTL() time.Duration {
	if d.ProposalTTL > 0 {
		return d.ProposalTTL
	}
	return DefaultProposalTTL
}

func (d *Detector) denyCooldown() time.Duration {
	if d.DenyCooldown > 0 {
		return d.DenyCooldown
	}
	return DefaultDenyCooldown
}

func (d *Detector) minRAMGiB() int {
	if d.MinRAMGiB > 0 {
		return d.MinRAMGiB
	}
	return DefaultMinRAMGiB
}

func (d *Detector) heavyRAMGiB() int {
	if d.HeavyRAMGiB > 0 {
		return d.HeavyRAMGiB
	}
	return DefaultHeavyRAMGiB
}

func (d *Detector) heavyQueueRuns() int {
	if d.HeavyQueueRuns > 0 {
		return d.HeavyQueueRuns
	}
	return DefaultHeavyQueueRuns
}

func (d *Detector) minCPUs() int {
	if d.MinCPUs > 0 {
		return d.MinCPUs
	}
	return DefaultMinCPUs
}

func (d *Detector) estWorkHours() float64 {
	if d.EstWorkHours > 0 {
		return d.EstWorkHours
	}
	return DefaultEstWorkHours
}

func (d *Detector) idleTimeoutMin() int {
	if d.Reconciler != nil {
		return max(int(d.Reconciler.idleTimeout()/time.Minute), 1)
	}
	return int(DefaultIdleTimeout / time.Minute)
}

func (d *Detector) hardLifetimeMin() int {
	if d.Reconciler != nil {
		return max(int(d.Reconciler.hardLifetime()/time.Minute), 1)
	}
	return int(DefaultHardLifetime / time.Minute)
}

func (d *Detector) spendLimits(ctx context.Context, q queryRunner, accountID int64) (SpendLimits, error) {
	if d.Reconciler != nil {
		return d.Reconciler.spendLimits(ctx, q, accountID)
	}
	return (&Reconciler{}).spendLimits(ctx, q, accountID)
}

// Run ticks every DetectEvery (default 60 s) until ctx is canceled.
func (d *Detector) Run(ctx context.Context) {
	every := d.Every
	if every <= 0 {
		every = DetectEvery
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		bounded, cancel := context.WithTimeout(ctx, 25*time.Second)
		if _, err := d.Detect(bounded); err != nil && ctx.Err() == nil {
			log.Printf("devbox detector: %v", err)
		}
		if err := d.orderAgain(bounded); err != nil && ctx.Err() == nil {
			log.Printf("devbox detector: %v", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

type queuedCandidate struct {
	ID       string
	Host     string
	QueuedAt time.Time
}

// Detect evaluates every account with unlaunched queued V1 runs on primary hosts or unplaced V2
// container runs in run_placements, creating proposals (or guarded auto-approvals when opted in)
// where sustained queue pressure warrants a burst box.
func (d *Detector) Detect(ctx context.Context) ([]Proposal, error) {
	prov, err := d.provider()
	if err != nil {
		return nil, err
	}
	now := d.now()
	rows, err := d.DB.Query(ctx, `SELECT DISTINCT account_id FROM (
			SELECT r.account_id
			FROM workflow_runs r
			JOIN hosts h ON h.name = r.host
			WHERE r.status = 'queued' AND r.runtime = 'paseo'
			  AND NOT r.start_retry_queued AND r.start_retry_at IS NULL
			  AND r.launched_at IS NULL AND r.resume_queued_at IS NULL
			  AND r.workspace_id = '' AND NOT r.started_by_hand
			  AND NOT h.ephemeral
			UNION
			SELECT p.account_id
			FROM run_placements p
			JOIN workflow_runs r ON r.id = p.run_id
			WHERE p.host IS NULL AND r.status = 'queued' AND r.runtime = 'container'
			  AND p.affinity = '' AND p.gpus = 0
			  AND NOT r.start_retry_queued AND r.start_retry_at IS NULL
		) a ORDER BY account_id`)
	if err != nil {
		return nil, err
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	var created []Proposal
	var errs []error
	for _, acct := range accounts {
		p, ok, err := d.detectAccount(ctx, prov, acct, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("account %d: %w", acct, err))
			continue
		}
		if ok {
			created = append(created, p)
			continue
		}
		p, ok, err = d.proposeContainerPool(ctx, prov, acct, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("account %d (container pool): %w", acct, err))
			continue
		}
		if ok {
			created = append(created, p)
		}
	}
	return created, errors.Join(errs...)
}

func (d *Detector) detectAccount(ctx context.Context, prov Provider, accountID int64, now time.Time) (Proposal, bool, error) {
	return d.propose(ctx, prov, accountID, now, nil)
}

// byHand is a proposal a person asked for: by names them.
type byHand struct {
	by      string
	reason  string // normalized; "" when none was typed
	runtime string // normalized
	pool    string // normalized
	repos   []RepoSpec
	quote   QuoteOverrides // normalized
}

// Propose quotes and records a pending proposal now, for a person (by) who asked for one: the
// detector's quote, spend-cap, monthly-budget, active-box and one-pending checks, without its
// queue threshold or denial cooldown. Each check that fails is an error (ErrBoxSpendCapExceeded,
// ErrMonthlyBudgetExceeded, ErrMaxActiveBoxes, ErrProposalPending). It needs a reason when nothing
// waits for a box and no machine is full (ErrReasonRequired). No Web Push.
func (d *Detector) Propose(ctx context.Context, accountID int64, by, reason string) (Proposal, error) {
	return d.ProposeWithOpts(ctx, accountID, by, ProposeOpts{Reason: reason})
}

// ProposeWithOpts is Propose with optional explicit repositories to clone on the devbox.
func (d *Detector) ProposeWithOpts(ctx context.Context, accountID int64, by string, opts ProposeOpts) (Proposal, error) {
	prov, err := d.provider()
	if err != nil {
		return Proposal{}, err
	}
	runtime, pool, err := normalizeRuntimeAndPool(opts.Runtime, opts.Pool)
	if err != nil {
		return Proposal{}, err
	}
	reason, err := normalizeReason(opts.Reason)
	if err != nil {
		return Proposal{}, err
	}
	var repos []RepoSpec
	if runtime != RuntimeContainer && len(opts.Repos) > 0 {
		repos, err = NormalizeRepoSpecs(opts.Repos)
		if err != nil {
			return Proposal{}, err
		}
	}
	quote, err := opts.Quote.Normalize(prov.QuoteBounds())
	if err != nil {
		return Proposal{}, err
	}
	p, _, err := d.propose(ctx, prov, accountID, d.now(), &byHand{by: by, reason: reason, runtime: runtime, pool: pool, repos: repos, quote: quote})
	return p, err
}

// quoteRequest is what a proposal's quote asks for, resolved against the provider's bounds: the
// proposal's own overrides (by hand), else the account's saved defaults, else the env defaults
// (the detector's RAM, raised to HeavyRAMGiB once queued runs reach HeavyQueueRuns, and its CPUs).
func (d *Detector) quoteRequest(ctx context.Context, q queryRunner, b QuoteBounds, accountID int64, queued int, hand *byHand) (QuoteRequest, QuoteOverrides, bool, error) {
	ramGiB := d.minRAMGiB()
	if queued >= d.heavyQueueRuns() && d.heavyRAMGiB() > ramGiB {
		ramGiB = d.heavyRAMGiB()
	}
	req := QuoteRequest{MinRAMGiB: ramGiB, MinCPUs: d.minCPUs(), MaxHourlyUSD: b.MaxHourlyUSD, Locations: slices.Clone(b.Locations)}
	saved, ok, err := loadQuoteDefaults(ctx, q, accountID)
	if err != nil {
		return QuoteRequest{}, QuoteOverrides{}, false, err
	}
	if ok {
		// A saved value out of today's bounds (the env limit fell since) is dropped, not refused.
		for _, field := range saved.split() {
			if n, err := field.Normalize(b); err == nil {
				req = n.Apply(req)
			}
		}
	}
	if hand != nil {
		req = hand.quote.Apply(req)
	}
	return req.Resolve(b), saved, ok, nil
}

// ProposeDefaults are what a proposal by hand asks for when it sets nothing itself, and the
// bounds it may ask within: the Hosts page's propose form shows them.
type ProposeDefaults struct {
	Defaults QuoteRequest
	Saved    bool // the account has saved defaults (devbox_quote_defaults)
	// SavedFields are the saved fields alone (unset: the server's default applies), so a form can
	// save a change on top of them without pinning the rest.
	SavedFields       QuoteOverrides
	MaxHourlyLimitUSD float64
	Locations         []string
	HardLifetimeMin   int
}

// ProposeDefaults returns the account's defaults for a proposal by hand now.
func (d *Detector) ProposeDefaults(ctx context.Context, accountID int64) (ProposeDefaults, error) {
	prov, err := d.provider()
	if err != nil {
		return ProposeDefaults{}, err
	}
	b := prov.QuoteBounds()
	queued, err := d.queuedRuns(ctx, d.DB, accountID)
	if err != nil {
		return ProposeDefaults{}, err
	}
	req, fields, saved, err := d.quoteRequest(ctx, d.DB, b, accountID, len(queued), &byHand{})
	if err != nil {
		return ProposeDefaults{}, err
	}
	return ProposeDefaults{Defaults: req, Saved: saved, SavedFields: fields, MaxHourlyLimitUSD: b.MaxHourlyLimitUSD,
		Locations: slices.Clone(b.Locations), HardLifetimeMin: d.hardLifetimeMin()}, nil
}

// SaveQuoteDefaults saves the account's quote defaults (devbox_quote_defaults), each set field in
// place of the env's for every later proposal; saving none clears them. by names who saved them.
func (d *Detector) SaveQuoteDefaults(ctx context.Context, accountID int64, by string, o QuoteOverrides) error {
	prov, err := d.provider()
	if err != nil {
		return err
	}
	o, err = o.Normalize(prov.QuoteBounds())
	if err != nil {
		return err
	}
	now := d.now()
	err = pgx.BeginFunc(ctx, d.DB, func(tx pgx.Tx) error {
		before, hadBefore, err := loadQuoteDefaults(ctx, tx, accountID)
		if err != nil {
			return err
		}
		if o.Empty() {
			if _, err := tx.Exec(ctx, `DELETE FROM devbox_quote_defaults WHERE account_id = $1`, accountID); err != nil {
				return err
			}
			summary := map[string]any{"cleared": true}
			if hadBefore {
				summary["before"] = quoteOverrideSummary(before)
			}
			return audit.RecordTx(ctx, tx, audit.Entry{
				CreatedAt:  now,
				AccountID:  audit.AccountID(accountID),
				Action:     "spending_limit.clear",
				ObjectType: "spending_limit",
				ObjectID:   "devbox_quote_defaults",
				Summary:    summary,
			})
		}
		var locs []string
		if len(o.Locations) > 0 {
			locs = o.Locations
		}
		if _, err := tx.Exec(ctx, `INSERT INTO devbox_quote_defaults
			(account_id, min_ram_gib, min_cpus, max_hourly_usd, locations, prefer_fast, updated_at, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (account_id) DO UPDATE SET min_ram_gib = $2, min_cpus = $3, max_hourly_usd = $4,
				locations = $5, prefer_fast = $6, updated_at = $7, updated_by = $8`,
			accountID, o.MinRAMGiB, o.MinCPUs, o.MaxHourlyUSD, locs, o.PreferFast, now, by); err != nil {
			return err
		}
		summary := map[string]any{"after": quoteOverrideSummary(o)}
		if hadBefore {
			summary["before"] = quoteOverrideSummary(before)
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(accountID),
			Action:     "spending_limit.update",
			ObjectType: "spending_limit",
			ObjectID:   "devbox_quote_defaults",
			Summary:    summary,
		})
	})
	if err != nil {
		return err
	}
	d.notifyProposalChanged(ctx, accountID)
	return nil
}

func quoteOverrideSummary(o QuoteOverrides) map[string]any {
	m := map[string]any{}
	if o.MinRAMGiB != nil {
		m["min_ram_gib"] = *o.MinRAMGiB
	}
	if o.MinCPUs != nil {
		m["min_cpus"] = *o.MinCPUs
	}
	if o.MaxHourlyUSD != nil {
		m["max_hourly_usd"] = *o.MaxHourlyUSD
	}
	if len(o.Locations) > 0 {
		m["locations"] = o.Locations
	}
	if o.PreferFast != nil {
		m["prefer_fast"] = *o.PreferFast
	}
	return m
}

func loadQuoteDefaults(ctx context.Context, q queryRunner, accountID int64) (QuoteOverrides, bool, error) {
	var o QuoteOverrides
	var locs []string
	err := q.QueryRow(ctx, `SELECT min_ram_gib, min_cpus, max_hourly_usd, locations, prefer_fast
		FROM devbox_quote_defaults WHERE account_id = $1`, accountID).
		Scan(&o.MinRAMGiB, &o.MinCPUs, &o.MaxHourlyUSD, &locs, &o.PreferFast)
	if errors.Is(err, pgx.ErrNoRows) {
		return QuoteOverrides{}, false, nil
	}
	if err != nil {
		return QuoteOverrides{}, false, err
	}
	o.Locations = locs
	return o, true, nil
}

// split is the overrides one field each, so one out of bounds drops alone.
func (o QuoteOverrides) split() []QuoteOverrides {
	return []QuoteOverrides{{MinRAMGiB: o.MinRAMGiB}, {MinCPUs: o.MinCPUs}, {MaxHourlyUSD: o.MaxHourlyUSD},
		{Locations: o.Locations}, {PreferFast: o.PreferFast}}
}

// eligible is the check before a proposal: the queue threshold for the detector, the guards alone
// (as errors) for a proposal by hand. queued is every primary-host queued run either way.
func (d *Detector) eligible(ctx context.Context, q queryRunner, accountID int64, now time.Time, hand *byHand) (bool, []queuedCandidate, error) {
	if hand == nil {
		return d.checkQueuePressure(ctx, q, accountID, now)
	}
	if err := d.checkGuards(ctx, q, accountID, now); err != nil {
		return false, nil, err
	}
	queued, err := d.queuedRuns(ctx, q, accountID)
	return err == nil, queued, err
}

func (d *Detector) propose(ctx context.Context, prov Provider, accountID int64, now time.Time, hand *byHand) (Proposal, bool, error) {
	// Fast pre-check before quoting the provider over the network.
	eligible, queued, err := d.eligible(ctx, d.DB, accountID, now, hand)
	if err != nil || !eligible {
		return Proposal{}, false, err
	}
	// Why, as things stand at the request: work that arrives while the box is quoted or set up does
	// not change it.
	reason, err := d.requestReason(ctx, d.DB, accountID, queued, now, hand)
	if err != nil {
		return Proposal{}, false, err
	}

	bounds := prov.QuoteBounds()
	quoteReq, _, _, err := d.quoteRequest(ctx, d.DB, bounds, accountID, len(queued), hand)
	if err != nil {
		return Proposal{}, false, err
	}
	if quoteReq.Skip, err = refusedListings(ctx, d.DB, prov.Name(), now, false); err != nil {
		return Proposal{}, false, err
	}
	spec, err := prov.Quote(ctx, quoteReq)
	if errors.Is(err, ErrNoListing) && len(queued) >= d.heavyQueueRuns() {
		// The bigger box is the detector's own wish for a long queue: with none for sale, the usual
		// size drains it slower, but no box drains nothing. A size a person asked for stands, since
		// the shorter queue then asks for the same.
		usual, _, _, qerr := d.quoteRequest(ctx, d.DB, bounds, accountID, 0, hand)
		if qerr != nil {
			return Proposal{}, false, qerr
		}
		if usual.MinRAMGiB < quoteReq.MinRAMGiB {
			usual.Skip = quoteReq.Skip
			quoteReq = usual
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
	// A ceiling above the default one needs a cap that lets the box live out its hard lifetime at
	// the quoted price (never more than the ceiling's worth, nor than the account's limits allow).
	if need := math.Ceil(min(spec.HourlyUSD, spec.Limits.MaxHourlyUSD)*float64(hardMin)/60*100-1e-6) / 100; need > spendCap {
		spendCap = limits.capFor(need)
	}
	if spec.HourlyUSD > spendCap {
		if hand != nil {
			return Proposal{}, false, fmt.Errorf("%w ($%.2f/h > $%.2f cap)", ErrBoxSpendCapExceeded, spec.HourlyUSD, spendCap)
		}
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
	runIDs := make([]string, len(queued))
	for i, q := range queued {
		runIDs[i] = q.ID
	}

	var prop Proposal
	var inserted bool
	err = pgx.BeginFunc(ctx, d.DB, func(tx pgx.Tx) error {
		if err := lockAccountTx(ctx, tx, accountID); err != nil {
			return err
		}
		// Re-check eligibility atomically under AccountLockKey so concurrent ticks never duplicate proposals.
		ok, latestQueued, err := d.eligible(ctx, tx, accountID, now, hand)
		if err != nil || !ok {
			return err
		}
		runIDs = make([]string, len(latestQueued))
		for i, q := range latestQueued {
			runIDs[i] = q.ID
		}

		runtime := RuntimePaseo
		pool := ""
		if hand != nil && hand.runtime != "" {
			runtime = hand.runtime
			pool = hand.pool
		}

		// Default repos: explicit repos passed on proposal, else the repositories of the queued runs
		// and pending run proposals that triggered the box. Container-only boxes skip V1 repos.
		var propRepos []RepoSpec
		if runtime == RuntimeContainer {
			propRepos = []RepoSpec{}
		} else if hand != nil && len(hand.repos) > 0 {
			propRepos = hand.repos
		} else {
			propRepos, err = defaultProposalReposTx(ctx, tx, accountID, runIDs, now)
			if err != nil {
				return err
			}
		}
		reposJSON, err := json.Marshal(propRepos)
		if err != nil {
			return err
		}

		expiresAt := now.Add(d.proposalTTL())
		if err := tx.QueryRow(ctx, `INSERT INTO devbox_proposals
			(account_id, status, runtime, pool, provider, spec_json, hourly_usd, est_hours, est_total_usd,
			 idle_timeout_min, hard_lifetime_min, spend_cap_usd, trigger_reason, queued_run_ids, repos, created_at, expires_at)
			VALUES ($1, 'pending', $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
			RETURNING id::text`,
			accountID, runtime, pool, spec.Provider, specJSON, spec.HourlyUSD, estHours, estTotal,
			idleMin, hardMin, spendCap, reason, runIDs, reposJSON, now, expiresAt).Scan(&prop.ID); err != nil {
			return err
		}

		prop = Proposal{
			ID:              prop.ID,
			AccountID:       accountID,
			Status:          "pending",
			Runtime:         runtime,
			Pool:            pool,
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

	if hand == nil {
		if updated, autoApproved, aerr := d.maybeAutoApprove(ctx, accountID, prop, now); aerr != nil {
			log.Printf("devbox auto-approve account %d proposal %s: %v", accountID, prop.ID, aerr)
		} else if autoApproved {
			return updated, true, nil
		}
	}

	if d.Push != nil && hand == nil {
		url := "/hosts#devboxes"
		msg := webpush.Message{
			Title: "Approve burst devbox?",
			Body: fmt.Sprintf("%s · %dc · %d GB · $%.2f/h (~$%.2f est.) — %s",
				providerLabel(spec.Provider), spec.CPUs, spec.RAMGiB, spec.HourlyUSD, estTotal, formatTriggerReason(queued, now)),
			URL: url,
			Tag: "devbox-proposal-" + prop.ID,
		}
		if _, _, err := d.Push.SendAccount(ctx, accountID, msg); err != nil && ctx.Err() == nil {
			log.Printf("devbox detector push account %d: %v", accountID, err)
		}
	}

	return prop, true, nil
}

type queryRunner interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// checkGuards is every check a proposal must pass besides queue pressure: the active-box limit
// (ErrMaxActiveBoxes), no unexpired pending proposal (ErrProposalPending) and monthly budget
// headroom (ErrMonthlyBudgetExceeded).
func (d *Detector) checkGuards(ctx context.Context, q queryRunner, accountID int64, now time.Time) error {
	// 1. Active box cap.
	limits, err := d.spendLimits(ctx, q, accountID)
	if err != nil {
		return err
	}
	if err := limits.checkActive(ctx, q, accountID); err != nil {
		return err
	}

	// 2. No pending unexpired proposal already open for this account.
	var pendingCount int
	if err := q.QueryRow(ctx, `SELECT count(*)::int FROM devbox_proposals
		WHERE account_id = $1 AND status = 'pending' AND expires_at > $2`,
		accountID, now).Scan(&pendingCount); err != nil {
		return err
	}
	if pendingCount > 0 {
		return ErrProposalPending
	}

	// 3. Monthly budget headroom.
	monthStart := utcMonthStart(now)
	monthEnd := monthStart.AddDate(0, 1, 0)
	var spent float64
	if err := q.QueryRow(ctx, `SELECT coalesce(sum(accrued_usd), 0) FROM devbox_instances
		WHERE account_id = $1 AND created_at >= $2 AND created_at < $3`,
		accountID, monthStart, monthEnd).Scan(&spent); err != nil {
		return err
	}
	return limits.checkMonth(spent)
}

// queuedRuns is the account's unlaunched queued paseo runs on primary hosts that a burst devbox may
// take (devbox_allows, over the directories the queue would ask about: workflow.runPlacementRepos),
// oldest first: a run that will never move to a box, as one on a host someone named or one whose
// saved work waits for its home, is no reason for one, and neither is a V2 container run, nor one
// waiting for its model group's quota, which a box would share.
func (d *Detector) queuedRuns(ctx context.Context, q queryRunner, accountID int64) ([]queuedCandidate, error) {
	rows, err := q.Query(ctx, `SELECT r.id::text, r.host, coalesce(r.moved_at, r.created_at)
		FROM workflow_runs r
		JOIN hosts h ON h.name = r.host
		JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
		WHERE r.account_id = $1
		  AND r.status = 'queued' AND r.runtime = 'paseo'
		  AND NOT r.start_retry_queued AND r.start_retry_at IS NULL
		  AND r.launched_at IS NULL AND r.resume_queued_at IS NULL
		  AND r.workspace_id = '' AND NOT r.started_by_hand
		  AND r.host_named IS NOT TRUE
		  AND NOT h.ephemeral
		  AND NOT EXISTS (SELECT 1 FROM workflow_model_waits w WHERE w.run_id = r.id AND w.role <> '' AND w.resolved_at IS NULL)
		  AND NOT `+workflow.SavedWorkWaits+`
		  AND devbox_allows(r.account_id, r.workflow_id, r.id, ARRAY(SELECT DISTINCT btrim(d) FROM unnest(ARRAY[
			CASE WHEN v.definition->'project'->>'mode' = 'fixed' THEN v.definition->'project'->>'directory' END,
			r.requested_repo, CASE WHEN r.project_selected THEN r.repo END,
			v.definition->'project'->'treeSource'->>'directory']) d WHERE btrim(coalesce(d, '')) <> ''))
		ORDER BY coalesce(r.moved_at, r.created_at) ASC, r.id ASC`, accountID)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (queuedCandidate, error) {
		var c queuedCandidate
		return c, row.Scan(&c.ID, &c.Host, &c.QueuedAt)
	})
	if err != nil {
		return nil, err
	}
	if d.RepositoryLimit {
		held, err := repolimit.Held(ctx, q, d.now())
		if err != nil {
			return nil, err
		}
		all = slices.DeleteFunc(all, func(c queuedCandidate) bool { _, ok := held[c.ID]; return ok })
	}
	if len(d.PrimaryHosts) == 0 {
		return all, nil
	}
	return slices.DeleteFunc(all, func(c queuedCandidate) bool { return !slices.Contains(d.PrimaryHosts, c.Host) }), nil
}

func (d *Detector) checkQueuePressure(ctx context.Context, q queryRunner, accountID int64, now time.Time) (bool, []queuedCandidate, error) {
	if err := d.checkGuards(ctx, q, accountID, now); err != nil {
		if errors.Is(err, ErrMaxActiveBoxes) || errors.Is(err, ErrProposalPending) || errors.Is(err, ErrMonthlyBudgetExceeded) {
			return false, nil, nil
		}
		return false, nil, err
	}

	// The provider keeps refusing orders: another proposal a minute later would only fail too.
	if paused, err := ordersPaused(ctx, q, d.providerName(), now); err != nil || paused {
		return false, nil, err
	}

	// 4. Recent denial cooldown: runs already covered by a recently denied proposal do not
	// re-trigger a new proposal until DenyCooldown elapses, unless genuinely new queued runs
	// meet the threshold on their own.
	deniedRunIDs, err := d.recentDeniedRunIDs(ctx, q, accountID, now)
	if err != nil {
		return false, nil, err
	}

	// 5. Primary-host queued runs.
	queued, err := d.queuedRuns(ctx, q, accountID)
	if err != nil {
		return false, nil, err
	}
	shortCount := 0
	longCount := 0
	shortWait := d.queueShortWait()
	longWait := d.queueLongWait()
	for _, c := range queued {
		if deniedRunIDs[c.ID] {
			continue
		}
		age := now.Sub(c.QueuedAt)
		if age >= shortWait {
			shortCount++
		}
		if age >= longWait {
			longCount++
		}
	}
	if shortCount < d.queueMinRuns() && longCount < 1 {
		return false, nil, nil
	}
	return true, queued, nil
}

func (d *Detector) recentDeniedRunIDs(ctx context.Context, q queryRunner, accountID int64, now time.Time) (map[string]bool, error) {
	var deniedAt time.Time
	var covered []string
	err := q.QueryRow(ctx, `SELECT decided_at, queued_run_ids::text[]
		FROM devbox_proposals
		WHERE account_id = $1 AND status = 'denied' AND decided_at IS NOT NULL
		ORDER BY decided_at DESC LIMIT 1`, accountID).Scan(&deniedAt, &covered)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err == nil && now.Sub(deniedAt) < d.denyCooldown() {
		m := make(map[string]bool, len(covered))
		for _, id := range covered {
			m[id] = true
		}
		return m, nil
	}
	return nil, nil
}

// checkListing asks the provider whether the proposal's box is still for sale, before anything is
// recorded for it. If not (ErrSoldOut) the proposal is closed, so another can be made; if the
// provider cannot say (ErrAuctionUnreachable), it stays pending. ApproveProposal reports a proposal
// that cannot be approved at all.
func (d *Detector) checkListing(ctx context.Context, accountID int64, proposalID string, opts ApprovalOpts) error {
	now := d.now()
	var specRaw []byte
	var hardMin int
	req := CreateReq{}
	err := d.DB.QueryRow(ctx, `SELECT spec_json, hard_lifetime_min, spend_cap_usd FROM devbox_proposals
		WHERE id = $1 AND account_id = $2 AND status = 'pending' AND expires_at > $3
		  AND ($4 = '' OR xmin::text = $4)`, proposalID, accountID, now, opts.ShownVersion).
		Scan(&specRaw, &hardMin, &req.SpendCapUSD)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(specRaw, &req.Spec); err != nil {
		return fmt.Errorf("decode proposal spec: %w", err)
	}
	checker, ok := d.Reconciler.Providers[req.Spec.Provider].(ListingChecker)
	if !ok {
		return nil
	}
	if opts.HardLifetimeMin != nil {
		hardMin = *opts.HardLifetimeMin
	}
	if opts.SpendCapUSD != nil {
		req.SpendCapUSD = *opts.SpendCapUSD
	}
	req.HardExpiresAt = ComputeHardExpiresAt(now, time.Duration(hardMin)*time.Minute, req.SpendCapUSD, req.Spec.HourlyUSD)
	if req.Skip, err = refusedListings(ctx, d.DB, req.Spec.Provider, now, false); err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	err = checker.CheckListing(cctx, req)
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, ErrSoldOut):
		return fmt.Errorf("%w: %w", ErrAuctionUnreachable, err)
	}
	if _, uerr := d.DB.Exec(ctx, `UPDATE devbox_proposals SET status = 'superseded', decided_at = $2 WHERE id = $1 AND status = 'pending'
		AND ($3 = '' OR xmin::text = $3)`, proposalID, now, opts.ShownVersion); uerr != nil {
		return uerr
	}
	d.notifyProposalChanged(ctx, accountID)
	return err
}

// ApproveProposal checks the listing is still for sale, validates human-edited caps, marks the
// proposal approved, records the box (state provisioning) and links devbox_id on the proposal, then
// returns: Provider.Create runs in the background (Reconciler.StartProvision), and
// devbox_proposal_status shows how it went.
func (d *Detector) ApproveProposal(ctx context.Context, accountID int64, proposalID, decidedBy string, opts ApprovalOpts) (Instance, error) {
	if d.Reconciler == nil {
		return Instance{}, errors.New("devbox reconciler is not configured")
	}
	if err := d.checkListing(ctx, accountID, proposalID, opts); err != nil {
		return Instance{}, err
	}
	var now time.Time
	var spec Spec
	var runtime, pool string
	var idleMin, hardMin int
	var spendCap float64
	var finalRepos []RepoSpec
	var approved bool

	err := pgx.BeginFunc(ctx, d.DB, func(tx pgx.Tx) error {
		if err := lockAccountTx(ctx, tx, accountID); err != nil {
			return err
		}
		var status string
		var specRaw, reposRaw []byte
		var expiresAt time.Time
		err := tx.QueryRow(ctx, `SELECT status, runtime, pool, spec_json, repos, idle_timeout_min, hard_lifetime_min, spend_cap_usd, expires_at
			FROM devbox_proposals
			WHERE id = $1 AND account_id = $2 AND ($3 = '' OR xmin::text = $3) FOR UPDATE`, proposalID, accountID, opts.ShownVersion).
			Scan(&status, &runtime, &pool, &specRaw, &reposRaw, &idleMin, &hardMin, &spendCap, &expiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrProposalNotFound
		}
		if err != nil {
			return err
		}
		if status != "pending" {
			return ErrProposalNotPending
		}
		now = d.now()
		if opts.ShownVersion != "" && (opts.Repos != nil ||
			opts.IdleTimeoutMin != nil && *opts.IdleTimeoutMin > idleMin ||
			opts.HardLifetimeMin != nil && *opts.HardLifetimeMin > hardMin ||
			opts.SpendCapUSD != nil && !(*opts.SpendCapUSD <= spendCap)) {
			return ErrInvalidCaps
		}
		if !now.Before(expiresAt) {
			if _, err := tx.Exec(ctx, `UPDATE devbox_proposals SET status = 'expired' WHERE id = $1`, proposalID); err != nil {
				return err
			}
			return ErrProposalExpired
		}
		if err := json.Unmarshal(specRaw, &spec); err != nil {
			return fmt.Errorf("decode proposal spec: %w", err)
		}
		if runtime == RuntimeContainer {
			finalRepos = []RepoSpec{}
		} else {
			_ = json.Unmarshal(reposRaw, &finalRepos)
			if opts.Repos != nil {
				finalRepos, err = NormalizeRepoSpecs(opts.Repos)
				if err != nil {
					return err
				}
			} else {
				finalRepos, err = NormalizeRepoSpecs(finalRepos)
				if err != nil {
					return err
				}
			}
		}

		if opts.IdleTimeoutMin != nil {
			idleMin = *opts.IdleTimeoutMin
		}
		if opts.HardLifetimeMin != nil {
			hardMin = *opts.HardLifetimeMin
		}
		// The limits as they are now, not when it was proposed. A cap typed above them is refused; the
		// proposal's own is brought down to them.
		limits, err := d.spendLimits(ctx, tx, accountID)
		if err != nil {
			return err
		}
		if opts.SpendCapUSD == nil {
			spendCap = limits.capFor(spendCap)
		} else if spendCap = *opts.SpendCapUSD; spendCap > limits.maxCap() {
			return fmt.Errorf("%w: a devbox may cost at most $%.2f (Settings)", ErrInvalidCaps, limits.maxCap())
		}
		if idleMin < MinIdleTimeoutMin || idleMin > MaxIdleTimeoutMin ||
			hardMin < MinHardLifetimeMin || hardMin > MaxHardLifetimeMin ||
			idleMin > hardMin ||
			spendCap <= 0 {
			return ErrInvalidCaps
		}
		if spec.HourlyUSD > spendCap {
			return fmt.Errorf("%w ($%.2f/h > $%.2f cap)", ErrBoxSpendCapExceeded, spec.HourlyUSD, spendCap)
		}

		if err := limits.checkActive(ctx, tx, accountID); err != nil {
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
		if err := limits.checkMonth(spent); err != nil {
			return err
		}

		estHours := d.estWorkHours() + float64(idleMin)/60.0
		if hardHours := float64(hardMin) / 60.0; estHours > hardHours {
			estHours = hardHours
		}
		estTotal := math.Round(estHours*spec.HourlyUSD*100) / 100
		if spec.MonthlyUSD > 0 && estTotal > spec.MonthlyUSD {
			estTotal = spec.MonthlyUSD
		}

		finalReposJSON, err := json.Marshal(finalRepos)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE devbox_proposals
			SET status = 'approved', idle_timeout_min = $2, hard_lifetime_min = $3, spend_cap_usd = $4,
			    est_hours = $5, est_total_usd = $6, decided_at = $7, decided_by = $8, repos = $9
			WHERE id = $1`,
			proposalID, idleMin, hardMin, spendCap, estHours, estTotal, now, decidedBy, finalReposJSON); err != nil {
			return err
		}
		if err := audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(accountID),
			Action:     "devbox_proposal.approve",
			ObjectType: "devbox_proposal",
			ObjectID:   proposalID,
			Summary: map[string]any{
				"spend_cap_usd":     spendCap,
				"hourly_usd":        spec.HourlyUSD,
				"idle_timeout_min":  idleMin,
				"hard_lifetime_min": hardMin,
			},
		}); err != nil {
			return err
		}
		approved = true
		return nil
	})
	if err != nil {
		// If the proposal just expired, commit the expiry outside the rolled-back tx.
		if errors.Is(err, ErrProposalExpired) {
			_, _ = d.DB.Exec(ctx, `UPDATE devbox_proposals SET status = 'expired' WHERE id = $1 AND status = 'pending'`, proposalID)
			d.notifyProposalChanged(ctx, accountID)
		}
		return Instance{}, err
	}
	if !approved {
		return Instance{}, ErrProposalNotPending
	}

	return d.provisionApproved(ctx, accountID, proposalID, approvedBox{spec: spec, runtime: runtime, pool: pool, idleMin: idleMin, hardMin: hardMin,
		spendCap: spendCap, repos: finalRepos}, now)
}

// Wait is for tests: ApproveProposal returns before Create, which finishes on its own.
func (d *Detector) Wait() {
	if d.Reconciler != nil {
		d.Reconciler.WaitProvisions()
	}
}

// DenyProposal marks a pending devbox proposal as denied without provisioning anything.
func (d *Detector) DenyProposal(ctx context.Context, accountID int64, proposalID, decidedBy string) error {
	return d.DenyShownProposal(ctx, accountID, proposalID, decidedBy, "")
}

// DenyShownProposal checks the card's row version under the same lock as the decision.
func (d *Detector) DenyShownProposal(ctx context.Context, accountID int64, proposalID, decidedBy, version string) error {
	err := pgx.BeginFunc(ctx, d.DB, func(tx pgx.Tx) error {
		if err := lockAccountTx(ctx, tx, accountID); err != nil {
			return err
		}
		var status string
		var expiresAt time.Time
		err := tx.QueryRow(ctx, `SELECT status, expires_at
			FROM devbox_proposals WHERE id = $1 AND account_id = $2 AND ($3 = '' OR xmin::text = $3) FOR UPDATE`,
			proposalID, accountID, version).Scan(&status, &expiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrProposalNotFound
		}
		if err != nil {
			return err
		}
		if status != "pending" {
			return ErrProposalNotPending
		}
		now := d.now()
		if !now.Before(expiresAt) {
			return ErrProposalExpired
		}
		if _, err := tx.Exec(ctx, `UPDATE devbox_proposals
			SET status = 'denied', decided_at = $2, decided_by = $3
			WHERE id = $1`, proposalID, now, decidedBy); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.DevboxTopic(accountID)); err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Entry{
			CreatedAt:  now,
			AccountID:  audit.AccountID(accountID),
			Action:     "devbox_proposal.deny",
			ObjectType: "devbox_proposal",
			ObjectID:   proposalID,
		})
	})
	if errors.Is(err, ErrProposalExpired) {
		_, _ = d.DB.Exec(ctx, `UPDATE devbox_proposals SET status = 'expired' WHERE id = $1 AND status = 'pending'`, proposalID)
		d.notifyProposalChanged(ctx, accountID)
	}
	return err
}

func (d *Detector) notifyProposalChanged(ctx context.Context, accountID int64) {
	_, _ = d.DB.Exec(ctx, fleet.NotifySQL, fleet.DevboxTopic(accountID))
}

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isUUID(s string) bool { return uuidRE.MatchString(s) }

// formatTriggerReason is the queue in a proposal's reason and push; "" when nothing waits.
func formatTriggerReason(queued []queuedCandidate, now time.Time) string {
	if len(queued) == 0 {
		return ""
	}
	oldest := now.Sub(queued[0].QueuedAt)
	hosts := make([]string, 0, len(queued))
	for _, q := range queued {
		if age := now.Sub(q.QueuedAt); age > oldest {
			oldest = age
		}
		if !slices.Contains(hosts, q.Host) {
			hosts = append(hosts, q.Host)
		}
	}
	oldestMin := max(int(math.Round(oldest.Minutes())), 1)
	word := "runs"
	if len(queued) == 1 {
		word = "run"
	}
	return fmt.Sprintf("%d %s queued on %s (oldest %dm)", len(queued), word, strings.Join(hosts, ", "), oldestMin)
}

func providerLabel(name string) string {
	switch name {
	case ProviderHetznerAuction:
		return "Hetzner Auction"
	case "hetzner_cloud":
		return "Hetzner Cloud"
	default:
		return name
	}
}

// defaultProposalReposTx gathers the repositories of the queued runs and pending run proposals
// that triggered a burst devbox proposal so approval pre-selects them automatically.
// When a triggering run or proposal names a local checkout path, it resolves the GitHub
// owner/name slug from the source host's reported origin_url in host_repositories (handling
// HTTPS and SSH remotes) and falls back to path-based inference only when no origin_url is known.
func defaultProposalReposTx(ctx context.Context, tx pgx.Tx, accountID int64, runIDs []string, now time.Time) ([]RepoSpec, error) {
	return queuedWorkRepos(ctx, tx, accountID, runIDs, true, now)
}

// queuedWorkRepos is defaultProposalReposTx, with the pending run proposals only when asked. runIDs
// are queuedRuns', so each has its repository chosen.
func queuedWorkRepos(ctx context.Context, tx queryRunner, accountID int64, runIDs []string, proposals bool, now time.Time) ([]RepoSpec, error) {
	byHostDir := map[string]string{}
	byDir := map[string]string{}
	originRows, err := tx.Query(ctx, `SELECT hr.host, hr.directory, hr.origin_url
		FROM host_repositories hr
		JOIN host_keys hk ON hk.host = hr.host
		LEFT JOIN hosts h ON h.name = hr.host
		WHERE hk.account_id = $1 AND hr.origin_url <> ''
		ORDER BY coalesce(h.ephemeral, false) ASC, hr.host ASC, hr.directory ASC`, accountID)
	if err != nil {
		return nil, err
	}
	for originRows.Next() {
		var host, dir, origin string
		if err := originRows.Scan(&host, &dir, &origin); err != nil {
			originRows.Close()
			return nil, err
		}
		cleanDir := cleanRepoPath(dir)
		if cleanDir == "" {
			continue
		}
		key := host + "\x00" + cleanDir
		if _, exists := byHostDir[key]; !exists {
			byHostDir[key] = origin
		}
		if _, exists := byDir[cleanDir]; !exists {
			byDir[cleanDir] = origin
		}
	}
	originRows.Close()
	if err := originRows.Err(); err != nil {
		return nil, err
	}

	var raw []RepoSpec
	addCandidate := func(host, cand string) {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			return
		}
		if strings.HasPrefix(cand, "/") || strings.HasPrefix(cand, "~/") {
			cleanDir := cleanRepoPath(cand)
			origin := byHostDir[host+"\x00"+cleanDir]
			if origin == "" {
				origin = byDir[cleanDir]
			}
			if origin != "" {
				if slug, ok := hostclient.ParseGitHubOriginSlug(origin); ok {
					if spec, err := NormalizeRepoSpec(RepoSpec{Repo: slug, Directory: cleanDir}); err == nil {
						raw = append(raw, spec)
						return
					}
				}
			}
		}
		if spec, err := ParseRepoSpecString(cand); err == nil {
			raw = append(raw, spec)
		}
	}

	if len(runIDs) > 0 {
		rows, err := tx.Query(ctx, `SELECT coalesce(r.host, ''), coalesce(r.requested_repo, ''), coalesce(r.repo, ''),
			coalesce(CASE WHEN v.definition->'project'->>'mode' = 'fixed' THEN v.definition->'project'->>'directory' ELSE '' END, '')
			FROM workflow_runs r
			LEFT JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
			WHERE r.account_id = $1 AND r.id = ANY($2::uuid[])
			ORDER BY r.created_at ASC, r.id ASC`, accountID, runIDs)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var host, reqRepo, repo, fixedDir string
			if err := rows.Scan(&host, &reqRepo, &repo, &fixedDir); err != nil {
				rows.Close()
				return nil, err
			}
			addCandidate(host, cmp.Or(reqRepo, repo, fixedDir))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	if !proposals {
		return NormalizeRepoSpecs(raw)
	}

	// Also include the account's pending run proposals, oldest first, that a box could take.
	rows, err := tx.Query(ctx, `SELECT coalesce(nullif(p.host, ''), coalesce(v.definition->>'host', '')),
		coalesce(p.repo, ''), coalesce(p.input, ''), p.workflow_id::text,
		coalesce(CASE WHEN v.definition->'project'->>'mode' = 'fixed' THEN v.definition->'project'->>'directory' ELSE '' END, '')
		FROM workflow_proposals p
		LEFT JOIN workflows w ON w.id = p.workflow_id
		LEFT JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE p.account_id = $1 AND p.operation = 'run' AND p.status = 'pending' AND p.expires_at > $2
		ORDER BY p.created_at ASC, p.id ASC`, accountID, now)
	if err != nil {
		return nil, err
	}
	type proposed struct{ host, workflow, dir string }
	pending, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (p proposed, err error) {
		var repo, input, fixedDir string
		err = row.Scan(&p.host, &repo, &input, &p.workflow, &fixedDir)
		p.dir = strings.TrimSpace(cmp.Or(repo, fixedDir, extractInputRepoPrefix(input)))
		return p, err
	})
	if err != nil {
		return nil, err
	}
	for _, p := range pending {
		var ok bool
		if err := tx.QueryRow(ctx, "SELECT devbox_allows($1, $2, NULL, ARRAY[$3])", accountID, p.workflow, p.dir).Scan(&ok); err != nil {
			return nil, err
		}
		if ok {
			addCandidate(p.host, p.dir)
		}
	}
	return NormalizeRepoSpecs(raw)
}

func cleanRepoPath(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if strings.HasPrefix(dir, "~/") {
		return "~/" + strings.TrimPrefix(path.Clean(strings.TrimPrefix(dir, "~/")), "/")
	}
	return path.Clean(dir)
}

func extractInputRepoPrefix(input string) string {
	for _, line := range strings.Split(strings.TrimSpace(input), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(line) >= 5 && strings.EqualFold(line[:5], "repo:") {
			rest := strings.TrimSpace(line[5:])
			// Trim trailing parenthetical notes like "Repo: /path/org/repo (burst devbox)".
			if idx := strings.IndexAny(rest, " \t("); idx > 0 {
				rest = strings.TrimSpace(rest[:idx])
			}
			return rest
		}
		break
	}
	return ""
}
