package workflow

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
)

// What became of a run at a check (admission_checks.outcome).
const (
	checkAdmitted = "admitted"
	checkWaited   = "waited"
)

// admissionCheck is a row of admission_checks: what the static and the dynamic check each say of one
// run on one host, and what they read.
type admissionCheck struct {
	Run           string     `json:"run_id"`
	Host          string     `json:"host"`
	Outcome       string     `json:"outcome"`
	DecidedBy     string     `json:"decided_by"`
	StaticAdmits  bool       `json:"static_admits"`
	StaticReason  string     `json:"static_reason"`
	DynamicAdmits bool       `json:"dynamic_admits"`
	DynamicReason string     `json:"dynamic_reason"`
	Basis         string     `json:"basis"`
	Score         *int       `json:"score"`
	MeasuredAt    *time.Time `json:"measured_at"`
	CPUPressure   *float64   `json:"cpu_pressure"`
	CPUPct        *float64   `json:"cpu_pct"`
	LoadPerCPU    *float64   `json:"load_per_cpu"`
	MemUsedPct    *float64   `json:"mem_used_pct"`
	SwapGrowthPct *float64   `json:"swap_growth_pct"`
	ActiveRuns    int        `json:"active_runs"`
	StartingRuns  int        `json:"starting_runs"`
	MaxRuns       *int       `json:"max_concurrent_runs"`
}

// check is what both checks say of k on c's host. skips is why k skips the queue ("" when it does
// not): then neither holds it, only the host's own floors and cap.
func (c *capacity) check(k candidate, skips, outcome string) admissionCheck {
	a := admissionCheck{Run: k.ID, Host: c.host, Outcome: outcome, DecidedBy: c.decidedBy(), Basis: c.basis()}
	said := func(block, admit string) (bool, string) {
		if block != "" {
			return false, block
		}
		return true, admit
	}
	if skips != "" {
		a.DecidedBy = decidedPriority
		a.StaticAdmits, a.StaticReason = said(c.fitsHard(k), skips)
		a.DynamicAdmits, a.DynamicReason = a.StaticAdmits, a.StaticReason
	} else {
		block, admit := c.fitsStatic(k, false)
		a.StaticAdmits, a.StaticReason = said(c.withHeavyChecks(k, false, block, admit))
		block, admit = c.fitsDynamic(k, false)
		a.DynamicAdmits, a.DynamicReason = said(c.withHeavyChecks(k, false, block, admit))
	}
	if c.capped() {
		a.MaxRuns = &c.limits.MaxConcurrentRuns
	}
	for _, r := range c.runs {
		if r.ID != k.ID && r.Active {
			a.ActiveRuns++
			if r.Starting {
				a.StartingRuns++
			}
		}
	}
	if !c.m.At.IsZero() {
		a.MeasuredAt = &c.m.At
	}
	if a.Basis == basisNone {
		return a
	}
	score := c.score(k)
	load := c.m.Load1 / float64(c.m.CPUs)
	a.Score, a.CPUPct, a.LoadPerCPU, a.SwapGrowthPct = &score, c.m.CPU, &load, &c.swapGrowth
	a.MemUsedPct = share(float64(c.m.MemTotal-c.m.MemMin), float64(c.m.MemTotal))
	a.CPUPressure = c.cpuPressure
	return a
}

// recordWaits records the checks of the runs that the queue passes over. A pass finds most of them as
// the one before did, so only what changed is a new row.
func (e *Engine) recordWaits(ctx context.Context, tx pgx.Tx, checks []admissionCheck) {
	if len(checks) == 0 {
		return
	}
	e.recording(ctx, tx, "the runs that wait on "+checks[0].Host, func(sp pgx.Tx) error { return insertChecks(ctx, sp, e.Now(), checks) })
}

// recordAdmitted records the checks of run id, which its host lets start or go on now. Call it holding
// the host's queue lock.
func (e *Engine) recordAdmitted(ctx context.Context, tx pgx.Tx, id string) {
	e.recording(ctx, tx, "run "+id, func(sp pgx.Tx) error {
		r, err := scanRun(sp.QueryRow(ctx, runSelect+"WHERE r.id = $1", id))
		if err != nil || r.Runtime == RuntimeContainer { // a V2 run asks the pool scheduler, not this queue
			return err
		}
		c, err := e.loadCapacity(ctx, sp, r.Host, r.WorkflowID)
		if err != nil {
			return err
		}
		skips := ""
		if r.skipsQueue() {
			skips = r.skipReason()
		}
		return insertChecks(ctx, sp, e.Now(), []admissionCheck{c.check(r.candidate(e.Now()), skips, checkAdmitted)})
	})
}

// recording does a record in a savepoint: one that fails is logged, and never stops a start.
func (e *Engine) recording(ctx context.Context, tx pgx.Tx, of string, record func(pgx.Tx) error) {
	if err := pgx.BeginFunc(ctx, tx, record); err != nil && ctx.Err() == nil {
		logf := e.Logf
		if logf == nil {
			logf = log.Printf
		}
		logf("admission checks: recording %s: %v", of, err)
	}
}

// insertChecks never waits for a run's row: one it finds locked is for the next pass.
func insertChecks(ctx context.Context, tx pgx.Tx, now time.Time, checks []admissionCheck) error {
	rows, err := json.Marshal(checks)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO admission_checks (account_id, at, run_id, host, outcome, decided_by, static_admits, static_reason,
			dynamic_admits, dynamic_reason, basis, score, measured_at, cpu_pressure, cpu_pct, load_per_cpu, mem_used_pct, swap_growth_pct,
			active_runs, starting_runs, max_concurrent_runs)
		SELECT r.account_id, $1, r.id, x.host, x.outcome, x.decided_by, x.static_admits, x.static_reason,
			x.dynamic_admits, x.dynamic_reason, x.basis, x.score, x.measured_at, x.cpu_pressure, x.cpu_pct, x.load_per_cpu, x.mem_used_pct, x.swap_growth_pct,
			x.active_runs, x.starting_runs, x.max_concurrent_runs
		FROM jsonb_to_recordset($2::jsonb) AS x(run_id uuid, host text, outcome text, decided_by text, static_admits boolean, static_reason text,
			dynamic_admits boolean, dynamic_reason text, basis text, score integer, measured_at timestamptz, cpu_pressure real, cpu_pct real,
			load_per_cpu real, mem_used_pct real, swap_growth_pct real, active_runs integer, starting_runs integer, max_concurrent_runs integer)
		JOIN workflow_runs r ON r.id = x.run_id
		WHERE x.outcome = 'admitted' OR (x.host, x.outcome, x.decided_by, x.static_admits, x.dynamic_admits) IS DISTINCT FROM
			(SELECT (a.host, a.outcome, a.decided_by, a.static_admits, a.dynamic_admits) FROM admission_checks a WHERE a.run_id = x.run_id ORDER BY a.id DESC LIMIT 1)
		FOR KEY SHARE OF r SKIP LOCKED`, now, string(rows))
	return err
}
