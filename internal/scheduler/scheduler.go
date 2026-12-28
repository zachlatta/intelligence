// Package scheduler is V2's pool scheduler: it places container runs (workflow_runs.runtime
// 'container') on the hosts of their account's pool, and places them again when their host is lost.
//
// A run waits in its pool, not on a host (Enqueue). Each pass, per account and pool under one
// transaction-scoped advisory lock, it filters the pool's container hosts (hosts.runtime container or
// both, lifecycle ready, available, with a container engine, the run's labels, architecture, OCI
// runtime and GPUs), books what each placed run asked for against its host's allocatable capacity
// (host_capacity), takes the tighter of that and what the host's newest minute measured, scores the
// hosts that fit, and places the run on the best one. Every decision and every host weighed is in
// scheduler_decisions; a run that waits says why (queue_reason).
//
// A non-intermittent container host whose stream has been gone for LostAfter becomes lost. The runs
// it held are placed again, from the step they were on, on another host of the pool: once. A run that
// loses a second host fails. Their run credentials are revoked (host_lost) either way.
//
// V1 (paseo) runs and hosts are never touched: the V1 queue still places those.
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/repolimit"
)

// Defaults for a request that leaves a number out, and for the scheduler's settings.
const (
	DefaultPool      = "default"
	DefaultCPUs      = 1.0
	DefaultMem       = int64(4) << 30
	DefaultDisk      = int64(20) << 30
	DefaultLostAfter = 5 * time.Minute
	// DefaultMaxLosses is how many lost hosts a run survives: placed again after the first, failed
	// after the next.
	DefaultMaxLosses = 1
	// Every is how often the server runs a pass when no Changes listener is wired.
	Every = 15 * time.Second
	// FallbackEvery is the safety fallback ticker interval when event-driven Changes are wired.
	FallbackEvery = 60 * time.Second
	// safetyShare of a host's allocatable memory is kept free of what its newest minute measured.
	safetyShare = 0.05
)

var (
	// ErrNoEligibleHost refuses a run no host of the pool could ever take, however idle.
	ErrNoEligibleHost = errors.New("no host in the pool can take this run")
	// ErrNotContainer refuses a run that is not on the container runtime: V1's queue places those.
	ErrNotContainer = errors.New("not a container run: the V1 queue places it")
	// ErrBadRequest refuses a request with a negative number.
	ErrBadRequest = errors.New("bad placement request")
	// ErrNotHeld is EnqueueHeld's answer for a run with no request kept for it (Hold).
	ErrNotHeld = errors.New("no placement request is held for this run")
)

// Request is what a container run needs of a host. Zero numbers take the defaults.
type Request struct {
	Pool string `json:"pool,omitempty"`
	// Host pins the run to one host of the pool (hard affinity); "" or "auto" is any host.
	Host       string            `json:"host,omitempty"`
	CPUs       float64           `json:"cpus,omitempty"`
	Mem        int64             `json:"mem,omitempty"`
	Disk       int64             `json:"disk,omitempty"`
	GPUs       int               `json:"gpus,omitempty"`
	GPUMinVRAM int64             `json:"gpu_min_vram,omitempty"`
	GPUModel   string            `json:"gpu_model,omitempty"` // a path.Match glob
	Labels     map[string]string `json:"labels,omitempty"`
	Arch       string            `json:"arch,omitempty"`
	OCIRuntime string            `json:"oci_runtime,omitempty"`

	// services is the memory of the services the run's pinned environment starts beside it
	// (BookServices): the host needs room for both, and only Mem limits the run's own container.
	services int64
}

// memory is what the run takes of its host in all.
func (r Request) memory() int64 { return r.Mem + r.services }

func (r Request) withDefaults() (Request, error) {
	if r.CPUs < 0 || r.Mem < 0 || r.Disk < 0 || r.GPUs < 0 || r.GPUMinVRAM < 0 {
		return r, ErrBadRequest
	}
	if _, err := path.Match(r.GPUModel, ""); err != nil {
		return r, fmt.Errorf("%w: gpu model glob: %v", ErrBadRequest, err)
	}
	if r.Pool == "" {
		r.Pool = DefaultPool
	}
	if r.Host == "auto" {
		r.Host = ""
	}
	if r.CPUs == 0 {
		r.CPUs = DefaultCPUs
	}
	if r.Mem == 0 {
		r.Mem = DefaultMem
	}
	if r.Disk == 0 {
		r.Disk = DefaultDisk
	}
	if r.Labels == nil {
		r.Labels = map[string]string{}
	}
	return r, nil
}

// Weights weigh each scoring term; they are recorded with each decision.
type Weights struct {
	Fit         float64 `json:"fit"`          // free memory left after placing, of allocatable: spread on owned hosts, pack on ephemeral ones
	Owned       float64 `json:"owned"`        // an owned host (sunk cost) over a paid burst host
	Pressure    float64 `json:"pressure"`     // the newest minute's CPU or memory pressure (PSI some), less
	GPUHoarding float64 `json:"gpu_hoarding"` // a run that needs no GPU on a host with free GPUs, less
	Sticky      float64 `json:"sticky"`       // the host of the workflow's last succeeded container run
}

// DefaultWeights are the design's weights for the terms there is a signal for yet.
var DefaultWeights = Weights{Fit: 25, Owned: 15, Pressure: 20, GPUHoarding: 30, Sticky: 5}

// Candidate is one host weighed for a run, as scheduler_decisions.candidates keeps it.
type Candidate struct {
	Host     string             `json:"host"`
	Eligible bool               `json:"eligible"`
	Reason   string             `json:"reason,omitempty"`
	Score    float64            `json:"score,omitempty"`
	Scores   map[string]float64 `json:"scores,omitempty"`
	FreeMem  int64              `json:"free_mem"`
	FreeCPUs float64            `json:"free_cpus"`
}

// Placement is a run the scheduler just put on a host, as Launch sees it.
type Placement struct {
	RunID     string
	AccountID int64
	Title     string
	Pool      string
	Host      string
	CPUs      float64
	Mem, Disk int64
	GPUs      []string // host_gpus.uuid
	// LostHost is the host the run was on before it was lost; "" for a first placement. The run
	// goes on from its current step.
	LostHost string
}

// Scheduler places V2 container runs. Only DB is required.
type Scheduler struct {
	DB      *pgxpool.Pool
	Now     func() time.Time
	Changes *fleet.Changes // when set, Run wakes immediately on scheduling/run/host events
	Weights *Weights
	// LostAfter is how long a non-intermittent host's stream may be gone before it is lost.
	LostAfter time.Duration
	// MaxLosses is how many lost hosts a run survives (0: DefaultMaxLosses; negative: none).
	MaxLosses int
	// Launch, when set, starts a placed run on its host inside the placing transaction (the
	// container lifecycle's container_create). An error rolls that run's placement back; it waits
	// for the next pass.
	Launch func(context.Context, pgx.Tx, Placement) error
	// QueueFailure records the workflow effects of a permanent refusal in the
	// pool transaction. Its notifications run only after the transaction commits.
	QueueFailure func(context.Context, pgx.Tx, string, string) (afterCommit func(), err error)
	Logf         func(format string, args ...any)
	// RepositoryLimit makes new runs that agents launch wait while their repository has as many open
	// runs as it lands in a day. Off, which of them would have waited is only recorded (repolimit).
	RepositoryLimit bool
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Scheduler) weights() Weights {
	if s.Weights != nil {
		return *s.Weights
	}
	return DefaultWeights
}

func (s *Scheduler) lostAfter() time.Duration {
	if s.LostAfter > 0 {
		return s.LostAfter
	}
	return DefaultLostAfter
}

func (s *Scheduler) maxLosses() int {
	switch {
	case s.MaxLosses < 0:
		return 0
	case s.MaxLosses == 0:
		return DefaultMaxLosses
	}
	return s.MaxLosses
}

func (s *Scheduler) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Enqueue asks the scheduler to place container run runID, which waits (queued) in req's pool from
// at until a pass finds it a host. It refuses a run no host of the pool could take however idle
// (ErrNoEligibleHost) and a run not on the container runtime (ErrNotContainer). Asking again
// replaces the request.
func Enqueue(ctx context.Context, tx pgx.Tx, runID string, req Request, at time.Time) error {
	req, err := req.withDefaults()
	if err != nil {
		return err
	}
	account, err := hold(ctx, tx, runID, req, at)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = 'queued', host = '', pool = $2, queue_reason = '', updated_at = $3 WHERE id = $1`,
		runID, req.Pool, at); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.SchedulerPoolTopic(account, req.Pool))
	return err
}

// BookServices sets the memory beside the run for temporary checks.
func BookServices(ctx context.Context, tx pgx.Tx, runID string, mem int64, at time.Time) (string, error) {
	return bookEnvironment(ctx, tx, runID, Request{}, mem, at, false)
}

// BookEnvironment raises a run's placement and books its services in the transaction that
// first pins the file. Even a refusal keeps the larger request for the next placement.
// While placed, queue_reason carries that refusal for replay. Requeue and place clear it.
func BookEnvironment(ctx context.Context, tx pgx.Tx, runID string, file Request, services int64, at time.Time) error {
	_, err := bookEnvironment(ctx, tx, runID, file, services, at, true)
	return err
}

func bookEnvironment(ctx context.Context, tx pgx.Tx, runID string, file Request, services int64, at time.Time, pin bool) (string, error) {
	if services < 0 {
		return "", ErrBadRequest
	}
	if err := LockRunPool(ctx, tx, runID); err != nil {
		return "", err
	}
	var account, mem, disk, oldServices int64
	var cpus float64
	var pool, name string
	err := tx.QueryRow(ctx, `SELECT account_id, pool, coalesce(host, ''), req_cpus, req_mem, req_disk, services_mem
		FROM run_placements WHERE run_id = $1 FOR UPDATE`, runID).Scan(&account, &pool, &name, &cpus, &mem, &disk, &oldServices)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil // a run no scheduler placed
	}
	if err != nil {
		return "", err
	}
	next := Request{CPUs: max(cpus, file.CPUs), Mem: max(mem, file.Mem), Disk: max(disk, file.Disk)}
	extra := next.Mem - mem + services - oldServices
	why := ""
	if extra > 0 || next.CPUs > cpus || next.Disk > disk {
		hosts, err := loadHosts(ctx, tx, account, pool, at)
		if err != nil {
			return "", err
		}
		why = "the host is no longer in the pool"
		for _, h := range hosts {
			if h.name != name {
				continue
			}
			// loadHosts already counted the workflow's placement.
			switch {
			case extra > h.freeMem():
				why = fmt.Sprintf("they need %s memory, and %s only has %s free", gibs(extra), name, gibs(h.freeMem()))
			case next.CPUs-cpus > h.freeCPUs():
				why = fmt.Sprintf("need %g more CPUs, and %s only has %g free", next.CPUs-cpus, name, h.freeCPUs())
			case next.Disk-disk > h.freeDisk():
				why = fmt.Sprintf("need %s more disk, and %s only has %s free", gibs(next.Disk-disk), name, gibs(h.freeDisk()))
			default:
				why = ""
				if err := h.claim(ctx, tx, extra, at); err != nil {
					return "", err
				}
			}
			break
		}
	}
	_, err = tx.Exec(ctx, `UPDATE run_placements SET req_cpus = $2, req_mem = $3, req_disk = $4, services_mem = $5,
		queue_reason = CASE WHEN $6 THEN $7 ELSE queue_reason END WHERE run_id = $1`,
		runID, next.CPUs, next.Mem, next.Disk, services, pin, why)
	return why, err
}

// Requeue puts a placed run back in its pool, to be placed with what it now needs. A run no host
// of the pool could take, its services counted, is ErrNoEligibleHost.
func Requeue(ctx context.Context, tx pgx.Tx, runID string, at time.Time) error {
	req, account, _, err := request(ctx, tx, runID)
	if err != nil {
		return err
	}
	if err := checkEligible(ctx, tx, account, req, at); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE run_placements SET host = NULL, gpu_uuids = '{}', queued_at = $2, queue_reason = '' WHERE run_id = $1`, runID, at); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = 'queued', host = '', pending_command = NULL, queue_reason = '', error = '', updated_at = $2 WHERE id = $1`, runID, at); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.SchedulerPoolTopic(account, req.Pool))
	return err
}

// request is the placement request kept for runID, its account, and whether a host has it.
func request(ctx context.Context, tx pgx.Tx, runID string) (req Request, account int64, placed bool, err error) {
	var labels []byte
	err = tx.QueryRow(ctx, `SELECT account_id, host IS NOT NULL, pool, affinity, req_cpus, req_mem, services_mem, req_disk, gpus, gpu_min_vram, gpu_model,
			labels, arch, oci_runtime
		FROM run_placements WHERE run_id = $1`, runID).Scan(&account, &placed, &req.Pool, &req.Host, &req.CPUs, &req.Mem, &req.services, &req.Disk,
		&req.GPUs, &req.GPUMinVRAM, &req.GPUModel, &labels, &req.Arch, &req.OCIRuntime)
	if err == nil {
		err = json.Unmarshal(labels, &req.Labels)
	}
	return req, account, placed, err
}

func lockPool(ctx context.Context, tx pgx.Tx, account int64, pool string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('scheduler:' || $1::bigint || ':' || $2::text, 0))`, account, pool)
	return err
}

// EnqueueHeld enqueues runID with the request Hold kept for it, checked again as Enqueue checks
// it. A run with no held request is ErrNotHeld.
func EnqueueHeld(ctx context.Context, tx pgx.Tx, runID string, at time.Time) error {
	req, _, placed, err := request(ctx, tx, runID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && placed) {
		return ErrNotHeld
	}
	if err != nil {
		return err
	}
	return Enqueue(ctx, tx, runID, req, at)
}

// Hold keeps req for container run runID without putting it in its pool's queue: a run that waits
// on others first (a workflow run dependency), which no pass places and no host holds until
// EnqueueHeld. It refuses what Enqueue refuses, and leaves the run's status as it is.
func Hold(ctx context.Context, tx pgx.Tx, runID string, req Request, at time.Time) error {
	_, err := hold(ctx, tx, runID, req, at)
	return err
}

func hold(ctx context.Context, tx pgx.Tx, runID string, req Request, at time.Time) (int64, error) {
	req, err := req.withDefaults()
	if err != nil {
		return 0, err
	}
	var account int64
	var runtime string
	err = tx.QueryRow(ctx, `SELECT account_id, runtime FROM workflow_runs WHERE id = $1 FOR UPDATE`, runID).Scan(&account, &runtime)
	if err != nil {
		return 0, err
	}
	if runtime != "container" {
		return 0, ErrNotContainer
	}
	if err := checkEligible(ctx, tx, account, req, at); err != nil {
		return 0, err
	}
	labels, err := json.Marshal(req.Labels)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO run_placements (run_id, account_id, pool, affinity, req_cpus, req_mem, req_disk, gpus,
		gpu_min_vram, gpu_model, labels, arch, oci_runtime, queued_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (run_id) DO UPDATE SET pool = $3, affinity = $4, req_cpus = $5, req_mem = $6, req_disk = $7, gpus = $8,
			gpu_min_vram = $9, gpu_model = $10, labels = $11, arch = $12, oci_runtime = $13, queued_at = $14,
			host = NULL, gpu_uuids = '{}', queue_reason = ''`,
		runID, account, req.Pool, req.Host, req.CPUs, req.Mem, req.Disk, req.GPUs, req.GPUMinVRAM, req.GPUModel, labels,
		req.Arch, req.OCIRuntime, at); err != nil {
		return 0, err
	}
	return account, nil
}

// checkEligible refuses req (ErrNoEligibleHost) when no host of its pool could take it however idle.
func checkEligible(ctx context.Context, tx pgx.Tx, account int64, req Request, at time.Time) error {
	hosts, err := loadHosts(ctx, tx, account, req.Pool, at)
	if err != nil {
		return err
	}
	var why []string
	able := false
	for _, h := range hosts {
		if req.Host != "" && h.name != req.Host {
			continue
		}
		r := h.staticReason(req)
		if r == "" && (h.availability == "archived" || h.lifecycle == "retired") {
			r = "is " + h.lifecycle
			if h.availability == "archived" {
				r = "is archived"
			}
		}
		if r == "" {
			able = true
			break
		}
		why = append(why, h.name+" "+r)
	}
	if !able {
		switch {
		case len(why) > 0:
			return fmt.Errorf("%w: %s", ErrNoEligibleHost, strings.Join(why, "; "))
		case req.Host != "":
			return fmt.Errorf("%w: %s is not a container host of pool %q", ErrNoEligibleHost, req.Host, req.Pool)
		}
		return fmt.Errorf("%w: pool %q has no container hosts", ErrNoEligibleHost, req.Pool)
	}
	return nil
}

// Run wakes immediately on fleet.Changes (when wired) and falls back to a safety ticker until ctx ends.
func (s *Scheduler) Run(ctx context.Context, every time.Duration) {
	if every <= 0 {
		if s.Changes != nil {
			every = FallbackEvery
		} else {
			every = Every
		}
	}
	var wake <-chan struct{}
	if s.Changes != nil {
		var stop func()
		wake, stop = s.Changes.SubscribeMulti(
			[]string{fleet.SchedulerTopic(), fleet.WorkflowMapTopic()},
			[]string{"scheduler:", "wfrun:", "hostres:", "stream:"},
		)
		defer stop()
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-wake:
		}
		if err := s.Pass(ctx); err != nil && ctx.Err() == nil {
			s.logf("scheduler: %v", err)
		}
	}
}

// Pass marks lost hosts lost (and returned ones ready), takes back the runs of hosts that are gone,
// then places the waiting runs of every account's pools.
func (s *Scheduler) Pass(ctx context.Context) error {
	var errs []error
	if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error { return s.reapLost(ctx, tx) }); err != nil {
		errs = append(errs, fmt.Errorf("lost hosts: %w", err))
	}
	if err := s.endTries(ctx); err != nil {
		errs = append(errs, fmt.Errorf("environment tries: %w", err))
	}
	if err := s.endBuilds(ctx); err != nil {
		errs = append(errs, fmt.Errorf("saved setups being made: %w", err))
	}
	rows, err := s.DB.Query(ctx, `SELECT p.account_id, p.pool FROM run_placements p
		JOIN workflow_runs r ON r.id = p.run_id
		WHERE p.host IS NULL AND r.status = 'queued' AND r.runtime = 'container'
		GROUP BY 1, 2 ORDER BY 1, 2`)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	type pool struct {
		account int64
		name    string
	}
	pools, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (pool, error) {
		var p pool
		return p, row.Scan(&p.account, &p.name)
	})
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, p := range pools {
		var launchErrs []error
		var notifications []func()
		err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			var err error
			launchErrs, err = s.placePool(ctx, tx, p.account, p.name, func(send func()) {
				notifications = append(notifications, send)
			})
			return err
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("pool %q of account %d: %w", p.name, p.account, err))
		} else {
			for _, send := range notifications {
				send()
			}
		}
		errs = append(errs, launchErrs...)
	}
	if err := s.ReconcileCleanups(ctx); err != nil {
		errs = append(errs, fmt.Errorf("abandoned cleanups: %w", err))
	}
	return errors.Join(errs...)
}

// holdsRoom is the SQL condition for a run that holds its host's room (as host_capacity counts it):
// a run waiting for Zach (waiting, or parked_signoff for his sign-off) holds none.
const holdsRoom = `r.status NOT IN ('failed', 'canceled', 'succeeded', 'waiting', 'parked_signoff', 'queued', 'waiting_dependency', 'dependency_blocked')`

// hostGone is the SQL condition for a placement's host (h, left joined) that is gone: deleted, lost,
// retired, archived, or a non-intermittent host whose stream has been gone since $1.
const hostGone = `(h.name IS NULL OR h.lifecycle IN ('lost', 'retired') OR h.archived_at IS NOT NULL
		       OR (NOT h.intermittent AND NOT (h.stream_id IS NOT NULL AND h.last_seen > $1) AND h.last_seen <= $1))`

// reapLost marks a ready container host lost once its stream has been gone LostAfter (an
// intermittent host is away, not lost), a lost host ready once it is available again, and takes back
// every room-holding run placed on a host that is gone: lost, retired, archived, deleted or silent
// for LostAfter whatever its lifecycle.
func (s *Scheduler) reapLost(ctx context.Context, tx pgx.Tx) error {
	now := s.now()
	cutoff := now.Add(-s.lostAfter())
	lost, err := tx.Query(ctx, `UPDATE hosts h SET lifecycle = 'lost'
		WHERE h.lifecycle = 'ready' AND h.runtime IN ('container', 'both') AND NOT h.intermittent AND h.archived_at IS NULL
		  AND NOT (h.stream_id IS NOT NULL AND h.last_seen > $1) AND h.last_seen <= $1
		RETURNING h.name`, cutoff)
	if err != nil {
		return err
	}
	names, err := pgx.CollectRows(lost, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, n := range names {
		s.logf("scheduler: host %s is lost (no stream for %s)", n, s.lostAfter())
	}
	if _, err := tx.Exec(ctx, `UPDATE hosts h SET lifecycle = 'ready' WHERE h.lifecycle = 'lost' AND host_availability(h, $1) = 'available'`, now); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT p.run_id::text, p.account_id, p.pool, p.host, p.losses
		FROM run_placements p
		JOIN workflow_runs r ON r.id = p.run_id
		LEFT JOIN hosts h ON h.name = p.host
		WHERE p.host IS NOT NULL AND r.runtime = 'container' AND `+holdsRoom+` AND `+hostGone+`
		ORDER BY p.run_id
		FOR UPDATE OF p, r`, cutoff)
	if err != nil {
		return err
	}
	type gone struct {
		run, pool, host string
		account         int64
		losses          int
	}
	runs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (gone, error) {
		var g gone
		return g, row.Scan(&g.run, &g.account, &g.pool, &g.host, &g.losses)
	})
	if err != nil {
		return err
	}
	for _, g := range runs {
		if _, err := tx.Exec(ctx, `UPDATE run_credentials SET revoked_at = $2, revoke_reason = 'host_lost'
			WHERE run_id = $1 AND revoked_at IS NULL`, g.run, now); err != nil {
			return err
		}
		if g.losses >= s.maxLosses() {
			why := fmt.Sprintf("host %s was lost (no stream for %s), and the run had already been placed again after losing a host", g.host, s.lostAfter())
			if g.losses == 0 {
				why = fmt.Sprintf("host %s was lost (no stream for %s)", g.host, s.lostAfter())
			}
			if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = 'failed', error = $2, pending_command = NULL, finished_at = $3, updated_at = $3 WHERE id = $1`,
				g.run, why, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE run_placements SET losses = losses + 1, lost_host = $2 WHERE run_id = $1`, g.run, g.host); err != nil {
				return err
			}
			if err := ArmAbandonedCleanupTx(ctx, tx, g.account, g.run, g.host, CleanupReasonTerminalLoss, now); err != nil {
				return err
			}
			if err := event(ctx, tx, g.run, g.account, now, "host_lost", why+": failed"); err != nil {
				return err
			}
			if err := decide(ctx, tx, now, g.account, subject{run: g.run}, g.pool, "failed", g.host, why, nil, s.weights()); err != nil {
				return err
			}
			s.logf("scheduler: run %s failed: %s", g.run, why)
			continue
		}
		why := fmt.Sprintf("host %s was lost (no stream for %s): placing the run again on another host of pool %q, from its current step", g.host, s.lostAfter(), g.pool)
		if _, err := tx.Exec(ctx, `UPDATE run_placements SET host = NULL, gpu_uuids = '{}', losses = losses + 1, lost_host = $2,
			queued_at = $3, queue_reason = '' WHERE run_id = $1`, g.run, g.host, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = 'queued', host = '', pending_command = NULL, queue_reason = $2, updated_at = $3 WHERE id = $1`,
			g.run, why, now); err != nil {
			return err
		}
		if err := event(ctx, tx, g.run, g.account, now, "host_lost", why); err != nil {
			return err
		}
		if err := decide(ctx, tx, now, g.account, subject{run: g.run}, g.pool, "lost", g.host, why, nil, s.weights()); err != nil {
			return err
		}
		s.logf("scheduler: run %s: %s", g.run, why)
	}
	return nil
}

func event(ctx context.Context, tx pgx.Tx, run string, account int64, at time.Time, kind, text string) error {
	var step int
	if err := tx.QueryRow(ctx, `SELECT step FROM workflow_runs WHERE id = $1`, run).Scan(&step); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text) VALUES ($1, $2, $3, $4, $5, $6)`,
		run, account, at, kind, step, text)
	return err
}

// subject is what a decision is about: a run.
type subject struct{ run string }

func decide(ctx context.Context, tx pgx.Tx, at time.Time, account int64, sub subject, pool, outcome, host, reason string, cands []Candidate, w Weights) error {
	if cands == nil {
		cands = []Candidate{}
	}
	cj, err := json.Marshal(cands)
	if err != nil {
		return err
	}
	wj, err := json.Marshal(w)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO scheduler_decisions (at, account_id, run_id, pool, outcome, host, reason, candidates, weights)
		VALUES ($1, $2, nullif($3, '')::uuid, $4, $5, $6, $7, $8, $9)`, at, account, sub.run, pool, outcome, host, reason, cj, wj)
	return err
}

// waiting is a run waiting in its pool for a host.
type waiting struct {
	id, title, workflow, lostHost, reason string
	repo                                  string // its clone URL ("" while its finder is to choose one)
	rescheduled                           bool
	req                                   Request
}

func (w waiting) subject() subject { return subject{run: w.id} }

// impossibleSize checks only known ceilings. A host can start measuring memory
// while a run waits, so the safety share can change after enqueue or requeue.
// Only architecture and labels can exclude a pool candidate here. Its reported
// runtimes and GPUs can change with the next probe.
func impossibleSize(hosts []*host, req Request) error {
	var why []string
	for _, h := range hosts {
		if req.Host != "" && req.Host != h.name || h.lifecycle == "retired" || h.availability == "archived" {
			continue
		}
		if !h.hasCapacity {
			return nil
		}
		if !h.matchesArch(req) || h.labelReason(req) != "" {
			continue
		}
		if h.docker == "" || req.GPUs > 0 && h.gpuReadFailed {
			return nil
		}
		reason := h.sizeReason(req)
		if reason == "" {
			return nil
		}
		why = append(why, h.name+" "+reason)
	}
	if len(why) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrNoEligibleHost, strings.Join(why, "; "))
}

// placePool places account's waiting runs of pool in order, each on the best host that fits. A run
// no host fits waits and says why; later, lighter runs may still go (backfill). It returns the
// Launch errors (each rolled back alone) apart from the transaction's.
func (s *Scheduler) placePool(ctx context.Context, tx pgx.Tx, account int64, pool string, afterCommit func(func())) ([]error, error) {
	if err := lockPool(ctx, tx, account, pool); err != nil {
		return nil, err
	}
	now := s.now()
	rows, err := tx.Query(ctx, `SELECT p.run_id::text, r.title, r.workflow_id::text, p.affinity, p.req_cpus, p.req_mem, p.services_mem, p.req_disk,
			p.gpus, p.gpu_min_vram, p.gpu_model, p.labels, p.arch, p.oci_runtime, p.lost_host,
			p.lost_host <> '' AND p.placed_at IS NOT NULL AND p.placed_at <= p.queued_at, p.queue_reason, r.repo
		FROM run_placements p JOIN workflow_runs r ON r.id = p.run_id
		WHERE p.account_id = $1 AND p.pool = $2 AND p.host IS NULL AND r.status = 'queued' AND r.runtime = 'container'
		ORDER BY r.started_by_hand DESC, (r.priority = 'immediate') DESC, (p.lost_host <> '') DESC,
			(r.resume_queued_at IS NOT NULL) DESC, coalesce(r.resume_queued_at, r.created_at), r.id
		FOR UPDATE OF p, r`, account, pool)
	if err != nil {
		return nil, err
	}
	queue, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (waiting, error) {
		var w waiting
		var labels []byte
		err := row.Scan(&w.id, &w.title, &w.workflow, &w.req.Host, &w.req.CPUs, &w.req.Mem, &w.req.services, &w.req.Disk, &w.req.GPUs,
			&w.req.GPUMinVRAM, &w.req.GPUModel, &labels, &w.req.Arch, &w.req.OCIRuntime, &w.lostHost, &w.rescheduled, &w.reason, &w.repo)
		if err == nil {
			err = json.Unmarshal(labels, &w.req.Labels)
		}
		w.req.Pool = pool
		return w, err
	})
	if err != nil {
		return nil, err
	}
	if len(queue) == 0 {
		return nil, nil
	}
	hosts, err := loadHosts(ctx, tx, account, pool, now)
	if err != nil {
		return nil, err
	}
	w := s.weights()
	var launchErrs []error
	for _, run := range queue {
		if refusal := impossibleSize(hosts, run.req); refusal != nil {
			why := refusal.Error()
			if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = 'failed', error = $2, queue_reason = '',
				pending_command = NULL, finished_at = $3, updated_at = $3 WHERE id = $1`, run.id, why, now); err != nil {
				return launchErrs, err
			}
			if _, err := tx.Exec(ctx, `UPDATE run_placements SET queue_reason = '' WHERE run_id = $1`, run.id); err != nil {
				return launchErrs, err
			}
			if run.rescheduled {
				if err := ArmAbandonedCleanupTx(ctx, tx, account, run.id, run.lostHost, CleanupReasonTerminalLoss, now); err != nil {
					return launchErrs, err
				}
			}
			if s.QueueFailure != nil {
				send, err := s.QueueFailure(ctx, tx, run.id, why)
				if err != nil {
					return launchErrs, err
				}
				if send != nil {
					afterCommit(send)
				}
			} else if err := event(ctx, tx, run.id, account, now, "error", why); err != nil {
				return launchErrs, err
			}
			if err := decide(ctx, tx, now, account, run.subject(), pool, "failed", "", why, nil, w); err != nil {
				return launchErrs, err
			}
			continue
		}
		hold, err := s.repositoryHold(ctx, tx, run, now)
		if err != nil {
			return launchErrs, err
		}
		if hold != "" {
			if hold == run.reason {
				continue
			}
			if err := s.wait(ctx, tx, now, account, run, pool, hold, nil, w); err != nil {
				return launchErrs, err
			}
			continue
		}
		sticky, err := lastHost(ctx, tx, run.workflow)
		if err != nil {
			return launchErrs, err
		}
		cands, best := weigh(hosts, run.req, sticky, w)
		if best == nil {
			reason := queueReason(run.req, hosts, cands)
			if reason == run.reason {
				continue
			}
			if err := s.wait(ctx, tx, now, account, run, pool, reason, cands, w); err != nil {
				return launchErrs, err
			}
			continue
		}
		gpus := best.takeGPUs(run.req)
		lost := ""
		if run.rescheduled {
			lost = run.lostHost
		}
		p := Placement{RunID: run.id, AccountID: account, Title: run.title, Pool: pool, Host: best.name, CPUs: run.req.CPUs,
			Mem: run.req.Mem, Disk: run.req.Disk, GPUs: gpus, LostHost: lost}
		err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
			if !s.RepositoryLimit && run.repo != "" { // in the savepoint: a run whose launch fails did not start
				if err := repolimit.Record(ctx, sp, run.id, "", run.repo, now); err != nil {
					s.logf("scheduler: recording the repository limit for run %s: %v", run.id, err)
				}
			}
			return s.place(ctx, sp, now, p, cands, w)
		})
		var lerr *launchError
		switch {
		case errors.As(err, &lerr):
			launchErrs = append(launchErrs, err)
			best.giveBack(gpus)
			continue
		case err != nil:
			return launchErrs, err
		}
		if err := best.claim(ctx, tx, run.req.memory(), now); err != nil {
			return launchErrs, err
		}
		best.book(run.req)
		s.logf("scheduler: run %s placed on %s (pool %q)", run.id, best.name, pool)
	}
	return launchErrs, nil
}

// wait records why run stays in its pool.
func (s *Scheduler) wait(ctx context.Context, tx pgx.Tx, now time.Time, account int64, run waiting, pool, reason string, cands []Candidate, w Weights) error {
	if _, err := tx.Exec(ctx, `UPDATE run_placements SET queue_reason = $2 WHERE run_id = $1`, run.id, reason); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET queue_reason = $2 WHERE id = $1`, run.id, reason); err != nil {
		return err
	}
	return decide(ctx, tx, now, account, run.subject(), pool, "queued", "", reason, cands, w)
}

// repositoryHold is why run waits for its repository, or "": only the switch makes it wait. Each run
// placed is open for the next one asked.
func (s *Scheduler) repositoryHold(ctx context.Context, tx pgx.Tx, run waiting, now time.Time) (string, error) {
	if !s.RepositoryLimit {
		return "", nil
	}
	h, err := repolimit.At(ctx, tx, run.id, "", run.repo, now)
	if err != nil || h == nil {
		return "", err
	}
	return h.Reason(), nil
}

type launchError struct {
	run string
	err error
}

func (e *launchError) Error() string { return fmt.Sprintf("launch run %s: %v", e.run, e.err) }
func (e *launchError) Unwrap() error { return e.err }

func (s *Scheduler) place(ctx context.Context, tx pgx.Tx, now time.Time, p Placement, cands []Candidate, w Weights) error {
	gpus := p.GPUs
	if gpus == nil {
		gpus = []string{}
	}
	if _, err := tx.Exec(ctx, `UPDATE run_placements SET host = $2, gpu_uuids = $3, placed_at = $4, queue_reason = '' WHERE run_id = $1`,
		p.RunID, p.Host, gpus, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status = 'starting', host = $2, pool = $3, queue_reason = '', updated_at = $4 WHERE id = $1`,
		p.RunID, p.Host, p.Pool, now); err != nil {
		return err
	}
	reason := fmt.Sprintf("best of %d eligible hosts", eligibleCount(cands))
	if p.LostHost != "" {
		reason = fmt.Sprintf("placed again after %s was lost; %s", p.LostHost, reason)
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_host_moves (run_id, account_id, at, from_host, to_host, kind, reason)
			VALUES ($1, $2, $3, $4, $5, 'reschedule', $6)`, p.RunID, p.AccountID, now, p.LostHost, p.Host,
			fmt.Sprintf("%s was lost", p.LostHost)); err != nil {
			return err
		}
		if p.Host != p.LostHost {
			if err := ArmAbandonedCleanupTx(ctx, tx, p.AccountID, p.RunID, p.LostHost, CleanupReasonMoved, now); err != nil {
				return err
			}
		}
	}
	if err := supersedeHostCleanupsTx(ctx, tx, p.RunID, p.Host, now); err != nil {
		return err
	}
	if err := decide(ctx, tx, now, p.AccountID, subject{run: p.RunID}, p.Pool, "placed", p.Host, reason, cands, w); err != nil {
		return err
	}
	if s.Launch != nil {
		if err := s.Launch(ctx, tx, p); err != nil {
			return &launchError{run: p.RunID, err: err}
		}
	}
	return nil
}

func eligibleCount(cands []Candidate) int {
	n := 0
	for _, c := range cands {
		if c.Eligible {
			n++
		}
	}
	return n
}

// lastHost is the host of workflow's newest succeeded container run, "" without one.
func lastHost(ctx context.Context, tx pgx.Tx, workflow string) (string, error) {
	var h string
	err := tx.QueryRow(ctx, `SELECT host FROM workflow_runs WHERE workflow_id = $1 AND runtime = 'container' AND status = 'succeeded'
		ORDER BY finished_at DESC NULLS LAST LIMIT 1`, workflow).Scan(&h)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return h, err
}

// weigh checks every host for req and scores those it fits on; best is the highest score (ties by
// name), nil when none fits.
func weigh(hosts []*host, req Request, sticky string, w Weights) ([]Candidate, *host) {
	var cands []Candidate
	var best *host
	bestScore := 0.0
	for _, h := range hosts {
		if req.Host != "" && h.name != req.Host {
			continue
		}
		c := Candidate{Host: h.name, FreeMem: h.freeMem(), FreeCPUs: h.freeCPUs()}
		if c.Reason = h.reason(req); c.Reason == "" {
			c.Eligible = true
			c.Score, c.Scores = h.score(req, sticky, w)
			if best == nil || c.Score > bestScore {
				best, bestScore = h, c.Score
			}
		}
		cands = append(cands, c)
	}
	return cands, best
}

// queueReason says why req waits: the binding constraint on the roomiest host that could take it
// were it free, or why no host of the pool can.
func queueReason(req Request, hosts []*host, cands []Candidate) string {
	needs := fmt.Sprintf("needs %s memory and %s CPUs", gibs(req.memory()), cpus(req.CPUs))
	if req.GPUs > 0 {
		needs += fmt.Sprintf(" and %d GPU%s", req.GPUs, plural(req.GPUs))
	}
	var best *host
	for _, h := range hosts {
		if req.Host != "" && h.name != req.Host {
			continue
		}
		if h.staticReason(req) != "" || h.lifecycle != "ready" || h.availability != "available" {
			continue
		}
		if best == nil || h.freeMem() > best.freeMem() {
			best = h
		}
	}
	if best != nil {
		return fmt.Sprintf("%s; best host %s %s (%d run%s going)", needs, best.name, best.reason(req), best.activeRuns, plural(best.activeRuns))
	}
	var why []string
	for _, c := range cands {
		why = append(why, c.Host+" "+c.Reason)
	}
	if len(why) == 0 {
		return fmt.Sprintf("%s; pool %q has no container host for it", needs, req.Pool)
	}
	return fmt.Sprintf("%s; no host of pool %q can take it now: %s", needs, req.Pool, strings.Join(why, "; "))
}

func gibs(b int64) string { return fmt.Sprintf("%.1f GiB", float64(b)/float64(int64(1)<<30)) }
func cpus(c float64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.2f", c), "0"), ".")
}
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
