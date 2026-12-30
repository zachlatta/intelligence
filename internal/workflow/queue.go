package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/repolimit"
	"github.com/zachlatta/intelligence/internal/scheduler"
)

// HostAdmissionOverride is an alias for fleet.AdmissionOverride so queue admission and host
// management share one representation.
type HostAdmissionOverride = fleet.AdmissionOverride

// Limits are when a host is near capacity: a run queues when the host's projected load would reach
// one of them (room). Zero turns a limit off.
type Limits struct {
	CPUPct float64 // average CPU busy %
	// MemPct is the share of memory (used by the minute's least available) the host aims under:
	// what it uses now, with what the runs still starting take as they start.
	MemPct float64
	// MemPeakPct is the share of memory the host may reach should a new run reach its peak (its
	// estimate) while the MemPeaks largest peaks still to come of the runs already going (each
	// one's estimate less what it uses now) come too. A run's peak lasts minutes (a build, a test
	// suite), so the host keeps room for a few at a time, not for every run's at once.
	MemPeakPct float64
	MemPeaks   int
	LoadPerCPU float64 // the 1-minute load average per CPU
	// MaxConcurrentRuns caps the number of active workflow runs on the host (0 = unlimited).
	MaxConcurrentRuns int
	// ReservedMemoryBytes is a hard floor of free memory (in bytes) kept unallocated for
	// non-workflow workloads such as computer use (0 = off).
	ReservedMemoryBytes int64
	// ReservedCPUs is a hard floor of free logical CPUs kept unallocated for non-workflow
	// workloads (0 = off).
	ReservedCPUs float64
	// MinDiskFreeBytes is a floor of free disk space (in bytes) on the host's freshest root
	// filesystem or capacity DiskOf reading (WORKFLOW_QUEUE_MIN_DISK_FREE; 0 = off).
	MinDiskFreeBytes int64
	// Fresh is how old the newest minute may be and still say how busy the host is. With an older
	// one, runs wait for a fresh one. Once the newest is Unmonitored old, a host that is connected
	// is treated as one that never sent its resources (its monitoring stopped), whose runs start;
	// one that is away keeps holding until it reports again. A minute that is not complete
	// (fleet.CompleteMinute) measures nothing: the newest complete one counts, while it is fresh. A
	// host with a floor of its own (overrideFlags.floor) always waits for one.
	Fresh, Unmonitored time.Duration
	// MemCeilingWindow is how far back in host_minutes to look for the observed maximum mem_total
	// when a host has no explicit hosts.mem_ceiling_bytes configured. On a KVM guest whose balloon
	// idles below its maximum RAM, peak admission gates against this ceiling while steady-state
	// MemPct still gates against current mem_total (real free memory safety check).
	MemCeilingWindow time.Duration
	// LightRunMaxBytes, LightRunMinFreeBytes and LightRunMaxUsedPct admit light runs (such as
	// project finders, <= 1.5 GiB) despite an active run's unconsumed peak estimate when real free
	// memory is at least 6 GiB and current used memory is under 65%. Zero LightRunMaxBytes turns
	// the rule off.
	LightRunMaxBytes     int64
	LightRunMinFreeBytes int64
	LightRunMaxUsedPct   float64
	// ReplaceAfter is how long a run may wait queued on a named host before the queue re-places
	// it, once, on another connected, available host of the account's that has its repository and
	// room (WORKFLOW_QUEUE_REPLACE_AFTER; 0 turns it off). Runs for host "auto" move whenever
	// another such host has room and theirs has none. Server-wide: a host override does not change it.
	ReplaceAfter time.Duration
	// ScheduledBurstCap bounds how many scheduled-priority (tier 4) runs may start on a host while
	// a resumed or normal (tier 5/6) run is waiting in the queue before the oldest waiting
	// tier-5/6 run gets a fairness turn ahead of the next scheduled run (0 disables fairness promotion).
	ScheduledBurstCap int
	// HeavyStartChecks holds heavy starts (capacity.heavy: never a scheduled run, a light one or one
	// measured light) to the checks of burst.go, set by the fields below (zero turns one off). Off
	// (the default), the queue only logs which starts they would have held
	// (WORKFLOW_QUEUE_HEAVY_START_CHECKS).
	HeavyStartChecks bool
	// HeavyMemPeaks is MemPeaks for a heavy start.
	HeavyMemPeaks int
	// SpaceHeavyStarts lets one heavy run start at a time: the next waits until a minute shows it.
	SpaceHeavyStarts bool
	// A minute is short of memory when programs waited for memory PressurePct of its worst ten
	// seconds, or when swap grew by SwapGrowthPct of the host's memory within pressureWindow.
	PressurePct, SwapGrowthPct float64
	// RepositoryLimit makes new runs that agents launch wait while their repository has as many open
	// runs as it lands in a day (repository_limit.go). Off (the default), the queue only records which
	// it would have held, in repository_limit_holds (WORKFLOW_QUEUE_REPOSITORY_LIMIT).
	RepositoryLimit bool
	// DynamicAdmission lets the dynamic check (dynamic.go) decide whether a host has room, by what the
	// host reports of itself. Off (the default), the static check (fitsStatic) decides as it always
	// did, and admission_checks records what each says (WORKFLOW_QUEUE_DYNAMIC_ADMISSION).
	DynamicAdmission bool
	// CPUPressureStop is the CPU pressure (% of a minute's worst ten seconds that programs waited for a
	// processor) at which the dynamic check stops starts, and CPUPressureResume what it must fall
	// below before they go on. A zero CPUPressureStop turns it off.
	CPUPressureStop, CPUPressureResume float64
	// HoldAfter is how long a queued run may be passed by later runs that fit before the queue holds
	// for it (queue_hold.go; 0 never does).
	HoldAfter time.Duration
}

type overrideFlags struct {
	maxConcurrentRuns bool
	cpuPct            bool
	memPct            bool
	memPeakPct        bool
	loadPerCPU        bool
	reservedMemory    bool
	reservedCPUs      bool
	minDiskFree       bool
	summary           string
}

func (f overrideFlags) any() bool {
	return f.maxConcurrentRuns || f.cpuPct || f.memPct || f.memPeakPct || f.loadPerCPU || f.reservedMemory || f.reservedCPUs || f.minDiskFree
}

// floor reports whether the host has a floor of free memory or CPUs of its own, which only a fresh
// measurement can show is kept.
func (f overrideFlags) floor(l Limits) bool {
	return f.reservedMemory && l.ReservedMemoryBytes > 0 || f.cpuFloor(l)
}

func (f overrideFlags) cpuFloor(l Limits) bool { return f.reservedCPUs && l.ReservedCPUs > 0 }

// hasHardGuardrails reports whether this host has any non-bypassable headroom or concurrency
// overrides (max_concurrent_runs, reserved_memory_bytes, or reserved_cpus > 0).
func (f overrideFlags) hasHardGuardrails(l Limits) bool {
	return (f.maxConcurrentRuns && l.MaxConcurrentRuns > 0) ||
		(f.reservedMemory && l.ReservedMemoryBytes > 0) ||
		(f.reservedCPUs && l.ReservedCPUs > 0)
}

func (f overrideFlags) logSummary() string {
	if f.summary == "" {
		return "none"
	}
	return f.summary
}

// applyHostOverride merges an optional per-host override onto base limits. Non-nil override fields
// take precedence over base (including explicit 0, which disables that limit for the host); nil
// fields inherit base.
func applyHostOverride(base Limits, ov *HostAdmissionOverride) (Limits, overrideFlags) {
	if ov == nil {
		return base, overrideFlags{summary: "none"}
	}
	l := base
	f := overrideFlags{summary: ov.LogSummary()}
	if ov.MaxConcurrentRuns != nil {
		l.MaxConcurrentRuns = *ov.MaxConcurrentRuns
		f.maxConcurrentRuns = true
	}
	if ov.CPUPct != nil {
		l.CPUPct = *ov.CPUPct
		f.cpuPct = true
	}
	if ov.MemPct != nil {
		l.MemPct = *ov.MemPct
		f.memPct = true
	}
	if ov.MemPeakPct != nil {
		l.MemPeakPct = *ov.MemPeakPct
		f.memPeakPct = true
	}
	if ov.LoadPerCPU != nil {
		l.LoadPerCPU = *ov.LoadPerCPU
		f.loadPerCPU = true
	}
	if ov.ReservedMemoryBytes != nil {
		l.ReservedMemoryBytes = *ov.ReservedMemoryBytes
		f.reservedMemory = true
	}
	if ov.ReservedCPUs != nil {
		l.ReservedCPUs = *ov.ReservedCPUs
		f.reservedCPUs = true
	}
	if ov.MinDiskFreeBytes != nil {
		l.MinDiskFreeBytes = *ov.MinDiskFreeBytes
		f.minDiskFree = true
	}
	return l, f
}

func loadHostOverride(ctx context.Context, tx pgx.Tx, host string) (*HostAdmissionOverride, error) {
	var ov HostAdmissionOverride
	err := tx.QueryRow(ctx, `SELECT max_concurrent_runs, cpu_pct, mem_pct, mem_peak_pct, load_per_cpu,
		reserved_memory_bytes, reserved_cpus, min_disk_free_bytes, note
		FROM host_admission_overrides WHERE host = $1`, host).Scan(
		&ov.MaxConcurrentRuns, &ov.CPUPct, &ov.MemPct, &ov.MemPeakPct, &ov.LoadPerCPU,
		&ov.ReservedMemoryBytes, &ov.ReservedCPUs, &ov.MinDiskFreeBytes, &ov.Note)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ov, nil
}

func (e *Engine) logAdmission(host, runID, decision, reason, overrides string) {
	if runID == "" {
		runID = "(new)"
	}
	if overrides == "" {
		overrides = "none"
	}
	logf := e.Logf
	if logf == nil {
		logf = log.Printf
	}
	logf("workflow admission: host=%s run=%s decision=%s overrides=%s reason=%q", host, runID, decision, overrides, reason)
}

// DefaultLimits queue runs at 85% CPU, a load of 1.5 per CPU, 80% memory with the runs still
// starting, or 95% memory should a new run's peak meet the largest peak to come of those going
// (against the host's observed or configured memory ceiling), while admitting light runs (<= 1.5 GiB)
// when real free memory is at least 6 GiB and used is under 65%.
func DefaultLimits() Limits {
	return Limits{
		CPUPct:               85,
		MemPct:               80,
		MemPeakPct:           95,
		MemPeaks:             1,
		LoadPerCPU:           1.5,
		MinDiskFreeBytes:     10 << 30, // 10 GiB
		Fresh:                3 * time.Minute,
		Unmonitored:          30 * time.Minute,
		MemCeilingWindow:     30 * 24 * time.Hour,
		LightRunMaxBytes:     1536 << 20, // 1.5 GiB
		LightRunMinFreeBytes: 6 << 30,    // 6 GiB
		LightRunMaxUsedPct:   65,
		ReplaceAfter:         30 * time.Minute,
		ScheduledBurstCap:    3,
		HeavyMemPeaks:        2,
		SpaceHeavyStarts:     true,
		PressurePct:          10,
		SwapGrowthPct:        8,
		CPUPressureStop:      25,
		CPUPressureResume:    15,
		HoldAfter:            45 * time.Minute,
	}
}

// QueueEvery is how often queued runs are checked for room when no Changes listener is wired.
const QueueEvery = 15 * time.Second

// queueFallbackEvery is the safety fallback ticker when event-driven Changes are wired.
const queueFallbackEvery = 60 * time.Second

// lockQueueSQL is lockQueue's statement, by which QueueLockWatch knows it.
const lockQueueSQL = "SELECT pg_advisory_xact_lock(hashtextextended('workflow-queue/' || $1, 0))"

// lockQueue serializes everything that adds to or starts from host's queue, so its order holds.
// Every move and launch on the host waits for it, so what a transaction reads under it must stay
// quick whatever Postgres's statistics say (QueueLockWatch logs one that does not).
//
// Lock order: first the rows that runs or their records refer to (an account, an agent token, a
// schedule, a workflow), then queue locks, several in host name order (lockQueues), then runs. So:
//   - A transaction that holds a queue lock must not go on to lock such a row, FOR SHARE included:
//     whoever has the row may be waiting for the queue. One that is done with the queue but not
//     with its work gives the lock up first, by rolling back to a savepoint (ContinueEmailTx).
//   - A transaction that holds such a row when it takes the queue lock holds it FOR NO KEY UPDATE
//     at most, never FOR UPDATE. The queue's holder cannot help locking these rows FOR KEY SHARE,
//     as Postgres does to check a foreign key: on an insert, and on a second update of a run in one
//     transaction. Only FOR UPDATE conflicts with that.
func lockQueue(ctx context.Context, tx pgx.Tx, host string) error {
	_, err := tx.Exec(ctx, lockQueueSQL, host)
	return err
}

// tryLockQueue takes host's queue lock if it is free now, and says whether it did: for a
// transaction that holds another host's already and must not wait out of name order, or that holds a
// run or another row the queue lock comes before.
func tryLockQueue(ctx context.Context, tx pgx.Tx, host string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended('workflow-queue/' || $1, 0))", host).Scan(&ok)
	return ok, err
}

type minute struct {
	At                           time.Time
	CPUs                         int
	CPU, CPUSteal                *float64
	Load1                        float64
	MemTotal, MemCeiling, MemMin int64
	Complete                     bool // fleet.CompleteMinute
}

// unread says, in words, what the minute has no reading of.
func (m minute) unread() string {
	var out []string
	for _, v := range []struct {
		missing bool
		name    string
	}{{m.MemTotal <= 0, "total memory"}, {m.MemMin <= 0 && !m.Complete, "available memory"}, {m.CPUs <= 0, "CPU count"}, {m.CPU == nil, "CPU use"}} {
		if v.missing {
			out = append(out, v.name)
		}
	}
	return strings.Join(out, ", ")
}

// loadMinute reads host's newest minute, or with complete its newest complete one, since since.
func loadMinute(ctx context.Context, tx pgx.Tx, host string, l Limits, now, since time.Time, complete bool) (m minute, err error) {
	err = tx.QueryRow(ctx, `SELECT m.minute, m.cpus, m.cpu_avg_pct, m.cpu_steal_avg_pct, m.load1, m.mem_total, m.mem_available_min,
			CASE
				WHEN coalesce(h.mem_ceiling_bytes, 0) > 0 THEN GREATEST(h.mem_ceiling_bytes, m.mem_total)
				WHEN $2::boolean THEN GREATEST(coalesce((SELECT max(hm.mem_total) FROM host_minutes hm WHERE hm.host = $1 AND hm.minute >= $3), 0), m.mem_total)
				ELSE m.mem_total
			END, m.complete
		FROM (SELECT *, `+fleet.CompleteMinute+` AS complete FROM host_minutes
			WHERE host = $1 AND minute >= $4 AND (NOT $5 OR `+fleet.CompleteMinute+`) ORDER BY minute DESC LIMIT 1) m
		LEFT JOIN hosts h ON h.name = m.host`,
		host, l.MemCeilingWindow > 0, now.Add(-l.MemCeilingWindow), since, complete).
		Scan(&m.At, &m.CPUs, &m.CPU, &m.CPUSteal, &m.Load1, &m.MemTotal, &m.MemMin, &m.MemCeiling, &m.Complete)
	return m, err
}

// hostRun is one of a host's runs as its capacity sees it.
type hostRun struct {
	ID       string
	Workflow string
	Created  time.Time
	// Active runs take room: admitted, not waiting, not finished, and not on a failed or expired
	// launch (unless its retry is pending, which keeps the room it needs). A Waiting run waits for
	// an answer, or is an idle pause, stall or live run wait (releasedSQL).
	Active, Waiting bool
	// InTestLine: one of its agents' commands waited for the host's full-suite lock in the newest
	// minute, as the host read it from the line itself (agent_minutes.waits_for_tests).
	InTestLine bool
	// Starting: the newest minute cannot show its load yet; Reserving: starting, or a start retry
	// is pending, so its start still takes memory.
	Starting, Reserving bool
	Estimate, Resident  int64 // its memory estimate, and what its agents used in the newest minute
	// ParkedResident is the newest-minute memory of agents actually parked by a succeeded
	// park_agents command while this run is waiting. Only this portion is released from usedBytes.
	ParkedResident int64
	// Cores is the CPUs its agents used in the newest minute, for the dynamic check and withoutRuns.
	Cores float64
}

// before says whether r came before k.
func (r hostRun) before(k candidate) bool {
	return r.Created.Before(k.Created) || r.Created.Equal(k.Created) && r.ID < k.ID
}

// capacity is what a host holds, read once per decision while holding its queue lock: its newest
// minute and its runs.
type capacity struct {
	host      string
	limits    Limits
	overrides overrideFlags
	// hold is why every run waits whatever its size (no fresh complete measurement); open says there
	// is no measurement to judge by (a host without a floor of its own that never sent one, or
	// connected but no longer sending), so every run has room (subject to MaxConcurrentRuns if
	// configured).
	hold string
	open bool
	// away is why the host takes no new work at all, whatever its load or a run's priority: it
	// comes and goes (intermittent) and is not available now (hostAway).
	away     string
	diskFree *int64
	m        minute
	cores    map[string]workflowCPU // the measured CPU of each workflow with enough history (loadWorkflowCores)
	runs     []hostRun
	short    bool // the host is short of memory (shortOfMemory)
	// roomLately is the most memory that was available in one of the host's last few minutes (roomMinutes), 0 without one.
	roomLately int64
	// The setup booking we locked and can reclaim for this admission, in bytes.
	setupBooking int64
	setupBusy    bool // another transaction holds the build, already counted in capacity
	// For the dynamic check (dynamic.go): dynamic has project count by its charges; signals are the
	// host's readings against their levels; pressure says the host reports CPU pressure, and
	// pressureUnread that its newest minute lacks it; swapGrowth is swapGrowth at that minute.
	dynamic, pressure, pressureUnread bool
	signals                           []reading
	recent                            []recentMinute
	swapGrowth                        float64
	cpuPressure                       *float64 // at that minute
}

// loadActiveRuns loads active workflow runs on host when telemetry is open so MaxConcurrentRuns
// can still be enforced.
func loadActiveRuns(ctx context.Context, tx pgx.Tx, host string, now time.Time) ([]hostRun, error) {
	rows, err := tx.Query(ctx, `SELECT r.id::text, r.created_at
		FROM workflow_runs r LEFT JOIN commands c ON c.id = r.launch_command
		CROSS JOIN (SELECT $10::timestamptz AS at) clock
		WHERE r.host = $1 AND r.fixed_action = ''
		  AND (r.status NOT IN ($2, $3, $4, $5, $6, $7, $8, $9) OR `+queuedWorkSQL+`)
		  AND NOT (`+releasedSQL+`)
		  AND (r.start_retry_at IS NOT NULL OR coalesce(c.status NOT IN ('failed','expired'), true))
		ORDER BY r.created_at, r.id`,
		host, Failed, Canceled, Succeeded, Waiting, Queued, WaitingDependency, DependencyBlocked, ParkedSignoff, now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (hostRun, error) {
		var r hostRun
		r.Active = true
		return r, row.Scan(&r.ID, &r.Created)
	})
}

// openUnlessFloor decides for a host that sends no measurements: open, or, with a floor of its own, a
// hold.
func (c *capacity) openUnlessFloor() {
	if c.open = !c.overrides.floor(c.limits); c.open {
		return
	}
	c.hold = fmt.Sprintf("%s takes no work: it keeps memory or CPUs free for other work, and has sent no measurement in the last %.0f minutes to show it has them",
		c.host, c.limits.Unmonitored.Minutes())
}

// unmeasured finishes a capacity with no fresh minute to judge by (open or hold): it reads only
// the host's active runs, and only when MaxConcurrentRuns still has to count them.
func (c *capacity) unmeasured(ctx context.Context, tx pgx.Tx, now time.Time) (*capacity, error) {
	if c.limits.MaxConcurrentRuns <= 0 {
		return c, nil
	}
	runs, err := loadActiveRuns(ctx, tx, c.host, now)
	if err != nil {
		return nil, err
	}
	c.runs = runs
	return c, nil
}

// A run's CPU in a host's projected load (charge), and when its workflow is measured light.
const (
	// minCPURuns is how many measured runs a workflow's CPU history needs to be used at all.
	minCPURuns = 5
	// lightCores is the most a measured-light workflow's runs use (p95).
	lightCores = 0.5
	// A run of a workflow without that history is charged, deliberately generously, this much.
	defaultRunCPUPct, defaultRunLoad = 10, 0.15
	// maxRunShare caps what a run is charged, as a share of the host's CPUs, so that an idle host
	// has room for any run.
	maxRunShare = 0.3
)

// loadWorkflowCores reads the requested workflows' measured CPU directly on a cache miss.
func loadWorkflowCores(ctx context.Context, tx pgx.Tx, ids []string) (map[string]workflowCPU, error) {
	rows, err := tx.Query(ctx, `SELECT workflow_id::text, p95_cores, mean_cores, observed_runs FROM workflow_cpu_estimate
		WHERE workflow_id = ANY($1::uuid[]) AND observed_runs >= $2`, ids, minCPURuns)
	if err != nil {
		return nil, err
	}
	all := map[string]workflowCPU{}
	var id string
	var cpu workflowCPU
	_, err = pgx.ForEachRow(rows, []any{&id, &cpu.cores, &cpu.mean, &cpu.runs}, func() error { all[id] = cpu; return nil })
	return all, err
}

// charge is what a run of workflow adds to the host's CPU % and load per CPU.
func (c *capacity) charge(workflow string) (cpuPct, load float64) {
	if c.dynamic {
		share := c.expectedCores(workflow) / float64(c.m.CPUs)
		return 100 * share, share
	}
	cpu, ok := c.cores[workflow]
	if !ok || c.m.CPUs <= 0 {
		return defaultRunCPUPct, defaultRunLoad
	}
	share := min(cpu.cores/float64(c.m.CPUs), maxRunShare)
	return 100 * share, share
}

// loadCapacity reads host's capacity (see roomDecision), to judge the runs on it and a candidate of
// workflowID ("" when the candidate is one of them). Reading it never ends a saved setup.
func (e *Engine) loadCapacity(ctx context.Context, tx pgx.Tx, host, workflowID string) (*capacity, error) {
	ov, err := loadHostOverride(ctx, tx, host)
	if err != nil {
		return nil, err
	}
	l, flags := applyHostOverride(e.Limits, ov)
	c := &capacity{host: host, limits: l, overrides: flags}
	now := e.Now()
	away, err := e.hostAway(ctx, tx, host)
	if err != nil {
		return nil, err
	}
	if away != "" {
		c.away = away
		return c, nil
	}
	diskFree, err := loadHostDiskFree(ctx, tx, host)
	if err != nil {
		return nil, err
	}
	c.diskFree = diskFree
	c.m, err = loadMinute(ctx, tx, host, l, now, time.Time{}, false)
	if errors.Is(err, pgx.ErrNoRows) {
		c.openUnlessFloor()
		return c.unmeasured(ctx, tx, now)
	}
	if err != nil {
		return nil, err
	}
	if c.m.At.Before(now.Add(-l.Unmonitored)) {
		// connected: the host holds a stream that was seen in the last minute (as host_status.online)
		var connected bool
		if err := tx.QueryRow(ctx, "SELECT coalesce((SELECT stream_id IS NOT NULL AND last_seen > $2 FROM hosts WHERE name = $1), false)",
			host, now.Add(-time.Minute)).Scan(&connected); err != nil {
			return nil, err
		}
		if connected {
			c.openUnlessFloor()
			return c.unmeasured(ctx, tx, now)
		}
		c.hold = fmt.Sprintf("%s has no room yet: waiting for %s to report again (last measured %s)",
			host, host, c.m.At.UTC().Format(time.RFC3339))
		return c.unmeasured(ctx, tx, now)
	}
	if !c.m.Complete {
		unread := c.m.unread()
		c.m, err = loadMinute(ctx, tx, host, l, now, now.Add(-l.Unmonitored), true)
		if errors.Is(err, pgx.ErrNoRows) {
			c.hold = fmt.Sprintf("%s takes no work: it has sent no complete measurement in the last %.0f minutes (its newest has no reading of its %s)",
				host, l.Unmonitored.Minutes(), unread)
			return c.unmeasured(ctx, tx, now)
		}
		if err != nil {
			return nil, err
		}
		if c.m.At.Before(now.Add(-l.Fresh)) {
			c.hold = fmt.Sprintf("%s has no room yet: waiting for a complete measurement from %s (its newest has no reading of its %s; its newest complete one is from %s)",
				host, host, unread, c.m.At.UTC().Format(time.RFC3339))
			return c.unmeasured(ctx, tx, now)
		}
	}
	if c.m.At.Before(now.Add(-l.Fresh)) {
		c.hold = fmt.Sprintf("%s has no room yet: waiting for a fresh measurement from %s (its newest is from %s)",
			host, host, c.m.At.UTC().Format(time.RFC3339))
		return c.unmeasured(ctx, tx, now)
	}
	// A host out of memory is measured without a reading of its CPUs (fleet.CompleteMinute), but its
	// floor of free CPUs is not. No older minute counts instead: the host had memory then.
	if c.overrides.cpuFloor(l) && (c.m.CPUs <= 0 || c.m.CPU == nil) {
		c.hold = fmt.Sprintf("%s takes no work: it keeps CPUs free for other work, and its newest measurement has no reading of its %s", host, c.m.unread())
		return c.unmeasured(ctx, tx, now)
	}
	if c.cores, err = e.workflowCores(ctx, tx, host, workflowID); err != nil {
		return nil, err
	}
	recent, err := loadRecentMinutes(ctx, tx, host, c.m.At.Add(-pressureHistory), c.m.At)
	if err != nil {
		return nil, err
	}
	// Use the same measured build usage for projections and dynamic admission.
	if n := len(recent); n > 0 && recent[n-1].At.Equal(c.m.At) {
		c.m.MemMin = max(c.m.MemMin, min(c.m.MemMin+recent[n-1].BuildMem, c.m.MemTotal))
	}
	c.recent = recent
	c.judge(recent)
	// Starting: from a run's launch for as long as it finds its project (its orchestrator is still
	// to come), and then until the host reports its start command (launch_command: the workspace and
	// orchestrator) done and that minute began after it. A failed or expired attempt keeps its room
	// while its retry is pending (start_retry_at), so the next queued run cannot take the room the
	// retry needs; the retry is sent or the run fails within RetryWaitLimit of its time, so this
	// holds minutes, not hours. A run with no retry left fails, which releases it.
	// Resident: its agents' memory in this exact minute. Runs that ended since the minute began
	// are read too: the minute still shows their memory.
	rows, err := tx.Query(ctx, `SELECT r.id::text, r.workflow_id::text, r.created_at,
			(r.status NOT IN ($3, $4, $5, $6, $7, $9, $10, $11) OR `+queuedWorkSQL+`) AND (r.start_retry_at IS NOT NULL OR coalesce(c.status NOT IN ('failed','expired'), true)),
			r.status IN ($6, $11) OR `+releasedSQL+`,
			r.start_retry_at IS NULL AND (
				(r.dequeued_at IS NOT NULL AND r.dequeued_at >= $2)
				OR (r.launched_at IS NOT NULL AND (r.launched_at >= $2 OR r.status = $8 OR (c.id IS NOT NULL AND (c.finished_at IS NULL OR c.finished_at > $2))))
			),
			r.start_retry_at IS NOT NULL,
			r.estimated_memory_bytes, resident.bytes, parked.bytes, resident.in_test_line, resident.cores
		FROM workflow_runs r LEFT JOIN commands c ON c.id = r.launch_command
		CROSS JOIN (SELECT $12::timestamptz AS at) clock
		LEFT JOIN commands pc ON pc.id = r.park_command
		LEFT JOIN LATERAL (
			SELECT coalesce(sum(m.mem_max), 0)::bigint AS bytes, coalesce(bool_or(m.waits_for_tests), false) AS in_test_line,
				coalesce(sum(m.cpu_seconds), 0)::float8 / 60 AS cores
			FROM (SELECT agent_id FROM workflow_run_agents WHERE run_id = r.id AND container_id = ''
				UNION SELECT r.orchestrator_id WHERE r.orchestrator_id <> ''
				UNION SELECT r.project_agent_id WHERE r.project_agent_id <> '') members
			JOIN agent_minutes m ON m.host = r.host AND m.agent_id = members.agent_id AND m.minute = $2
		) resident ON true
		LEFT JOIN LATERAL (
			SELECT coalesce(sum(m.mem_max), 0)::bigint AS bytes
			FROM (SELECT DISTINCT pa.agent_id
				FROM jsonb_array_elements_text(coalesce(pc.result->'parkedAgents', '[]'::jsonb)) AS pa(agent_id)) parked_ids
			JOIN agent_minutes m ON m.host = r.host AND m.agent_id = parked_ids.agent_id AND m.minute = $2
			WHERE r.status = $6 AND pc.status = 'succeeded'
		) parked ON true
		WHERE r.host = $1 AND r.fixed_action = '' AND (r.status NOT IN ($3, $4, $5, $9, $10) OR r.finished_at >= $2)
		ORDER BY r.created_at, r.id`,
		host, c.m.At, Failed, Canceled, Succeeded, Waiting, Queued, FindingProject, WaitingDependency, DependencyBlocked, ParkedSignoff, now)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r hostRun
		var retry bool
		if err := rows.Scan(&r.ID, &r.Workflow, &r.Created, &r.Active, &r.Waiting, &r.Starting, &retry, &r.Estimate, &r.Resident, &r.ParkedResident, &r.InTestLine, &r.Cores); err != nil {
			rows.Close()
			return nil, err
		}
		r.Active = r.Active && !r.Waiting
		r.Starting = r.Starting && r.Active
		r.Reserving = r.Active && (r.Starting || retry)
		c.runs = append(c.runs, r)
	}
	return c, rows.Err()
}

// admissionCapacity holds a claimable build until the admission commits.
// If another transaction has it, count its booking instead. Runs that need
// the room then wait for a later pass, without blocking the host queue.
func (e *Engine) admissionCapacity(ctx context.Context, tx pgx.Tx, host, workflowID string) (*capacity, error) {
	c, err := e.loadCapacity(ctx, tx, host, workflowID)
	// A look (passedOver) starts nothing, so it claims nothing.
	if err != nil || c.open || c.hold != "" || c.away != "" || ctx.Value(lookingKey{}) != nil {
		return c, err
	}
	var booked int64
	var claimable bool
	err = tx.QueryRow(ctx, `SELECT b.mem,
		EXISTS (SELECT FROM saved_setup_builds s WHERE s.id = b.id FOR NO KEY UPDATE SKIP LOCKED)
		FROM saved_setup_builds b WHERE b.host = $1 AND b.finished_at IS NULL AND b.expires_at > $2`,
		host, e.Now()).Scan(&booked, &claimable)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if claimable {
		c.setupBooking = booked
	} else {
		c.setupBusy = true
		c.keepSetup(booked)
	}
	return c, nil
}

// needsSetupMemory checks an admitted candidate against the same host report
// with the build kept. Even a fully resident run must leave the reserve free.
// Compare on a copy so the queue keeps its original projection and history.
func (c capacity) needsSetupMemory(k candidate, skipsQueue bool) bool {
	if c.setupBooking == 0 || c.m.MemTotal <= 0 {
		return false
	}
	c.keepSetup(c.setupBooking)
	if skipsQueue {
		block, _ := c.fitsMemory(k, c.project(k, false))
		return block != ""
	}
	return c.fits(k, false) != ""
}

// A run that skips the queue still has to obtain the memory it needs.
// When the build is locked, admissionCapacity already charged its booking.
func (c *capacity) waitsForSetup(k candidate) bool {
	if !c.setupBusy {
		return false
	}
	block, _ := c.fitsMemory(k, c.project(k, false))
	return block != ""
}

// Claim only after securing the start, while admission still holds the build.
// A newer host report must not change which memory the start relied on.
func (e *Engine) claimSetupMemory(ctx context.Context, tx pgx.Tx, r run) error {
	if !r.yieldSetup || r.Runtime == RuntimeContainer {
		return nil
	}
	return scheduler.YieldBuild(ctx, tx, r.Host, e.Now())
}

func (c *capacity) keepSetup(booked int64) {
	c.m.MemMin -= booked
	if c.decidedBy() == decidedDynamic {
		// Keeping the build also keeps its contribution to past stop levels.
		c.recent = slices.Clone(c.recent)
		for i := range c.recent {
			c.recent[i].BuildMem -= c.recent[i].RunningBuildMem
		}
		c.judge(c.recent)
	}
}

// candidate is a run asking for room: its id ("" for one not made yet), when it was made (its
// place in the queue), its memory estimate, where that came from (memoryEstimate.Source; "" if not
// recorded), its workflow and its repository.
type candidate struct {
	ID       string
	Created  time.Time
	Memory   int64
	Source   string
	Workflow string
	Repo     string
	// Scheduled: a schedule started it. It never waits at the checks of heavy starts.
	Scheduled bool
	// BegunRetry: its start retry is pending, and an agent of it has run (nothingRan is false). Its room
	// is kept (hostRun.Reserving), and it fails if the retry waits too long. So it never waits for an
	// overdue run (passesHold).
	BegunRetry bool
}

// candidate is r asking for room, in the queue since created.
func (r run) candidate(created time.Time) candidate {
	return candidate{ID: r.ID, Created: created, Memory: r.EstimatedMemory, Source: r.EstimatedMemorySource, Workflow: r.WorkflowID, Repo: r.Repo, Scheduled: r.Scheduled,
		BegunRetry: r.StartRetryAt != nil && !r.nothingRan()}
}

// fits says why c's host has no room for k, or "" if it has. With alone, it counts only the runs
// that came before k (made before it): whether the runs after it are all that keep it waiting.
//
// It projects the host from its newest minute. CPU and load: the minute's, plus the measured CPU of
// its workflow (charge) for each run still starting, whose load the minute cannot show, and for k.
// Memory: the minute's use, plus what each run still starting takes as it starts (its estimate less
// what it uses now, up to finderMemory, what a finder or orchestrator takes), and the same for k;
// this aims under MemPct. Each run may yet reach its peak (its estimate, less what it uses now and
// what its start counts): k must have room for its own peak while the MemPeaks largest peaks of the
// runs going come too, under MemPeakPct.
// So two runs whose peaks cannot both fit do not start together, but lighter runs fit beside a
// heavy one. A run's peak is a build or a test suite of a few minutes, and the host's history
// (2026-11) has two runs at their peaks at once for 6 minutes in 3 days and never three; reserving
// every run's peak at once held a 19 GiB host full at 30% used.
//
// Alone may pass the steady ceiling only with an estimate at most half the host
// and its entire unconsumed peak below the peak ceiling. An oversized head still
// permits backfill; it cannot claim the unbounded solo exception.
func (c *capacity) fits(k candidate, alone bool) string {
	block, _ := c.fitsDecision(k, alone)
	return block
}

// fitsDecision returns (blockReason, admitReason) for candidate k. Exactly one is non-empty.
//
// Balloon-aware memory admission: when m.MemCeiling > m.MemTotal (a KVM guest whose balloon idles
// below its maximum RAM), peak headroom (MemPeakPct) and the solo half-host cap gate against
// m.MemCeiling, while steady-state MemPct still gates against current m.MemTotal so real free
// memory remains the OOM safety margin.
//
// Light-run admission: runs with an estimate <= LightRunMaxBytes (1.5 GiB by default, e.g. project
// finders) are admitted despite an active run's unconsumed peak when real free memory (after other
// starting runs) is at least LightRunMinFreeBytes (6 GiB) and current used memory (including other
// starting runs) is under LightRunMaxUsedPct (65%).
//
// Measured-light admission: a run whose workflow's own measured CPU is at most lightCores starts past
// the default CPU and load limits, which are there to hold builds. A small memory estimate does not
// make a run measured light (a finder's is 1 GiB, and a build may follow). It obeys every other
// limit, the host's own CPU and load overrides and reserved CPUs included.
//
// With HeavyStartChecks a heavy start then passes the checks of its own (heavyWait).
func (c *capacity) fitsDecision(k candidate, alone bool) (blockReason, admitReason string) {
	blockReason, admitReason = c.fitsLimits(k, alone)
	return c.withHeavyChecks(k, alone, blockReason, admitReason)
}

// withHeavyChecks is the decision of a check of the limits, and then of those of heavy starts.
func (c *capacity) withHeavyChecks(k candidate, alone bool, block, admit string) (blockReason, admitReason string) {
	if blockReason, admitReason = block, admit; blockReason != "" {
		return blockReason, ""
	}
	if !c.limits.HeavyStartChecks {
		return "", admitReason
	}
	if why := c.heavyWait(k, alone); why != "" {
		return c.host + " is near capacity: " + why, ""
	}
	return "", admitReason
}

// fitsLimits is fitsDecision by the limits every run is held to: the dynamic check's where that
// decides (decidedBy), else the static one's.
func (c *capacity) fitsLimits(k candidate, alone bool) (blockReason, admitReason string) {
	if c.decidedBy() == decidedDynamic {
		return c.fitsDynamic(k, alone)
	}
	return c.fitsStatic(k, alone)
}

// fitsStatic is the static check: the newest minute, with fixed charges for what it cannot show yet,
// against fixed limits.
func (c *capacity) fitsStatic(k candidate, alone bool) (blockReason, admitReason string) {
	if c.away != "" {
		return c.away, ""
	}
	if c.hold != "" {
		return c.hold, ""
	}
	if reason := diskFreeReason(c.host, c.limits.MinDiskFreeBytes, c.overrides.minDiskFree, c.diskFree); reason != "" {
		return reason, ""
	}
	l, m := c.limits, c.m
	p := c.project(k, alone)
	var why []string
	if l.MaxConcurrentRuns > 0 && p.active >= l.MaxConcurrentRuns {
		why = append(why, c.concurrencyReason(p.active))
	}
	if c.open {
		if len(why) == 0 {
			return "", "unmonitored"
		}
		return c.host + " is near capacity: " + strings.Join(why, "; "), ""
	}
	light := c.light(k.Workflow)
	var passed []string // the default limits k starts past because it is measured light
	cpuBlocked := false
	if m.CPU != nil {
		cpu := *m.CPU + p.cpu
		if reserved := c.reservedCPUsReason(p); reserved != "" {
			why = append(why, reserved)
			cpuBlocked = true
		} else if over := l.CPUPct > 0 && cpu >= l.CPUPct; over && light && !c.overrides.cpuPct {
			passed = append(passed, "CPU")
		} else if over {
			suffix := fmt.Sprintf("queues at %.0f%%", l.CPUPct)
			if c.overrides.cpuPct {
				suffix += ", host override"
			}
			why = append(why, fmt.Sprintf("%s, %s with %s (%s)", cpuNow(*m.CPU, m.CPUSteal), about(cpu), p.with, suffix))
			cpuBlocked = true
		}
	}
	memBlock, memAdmit := c.fitsMemory(k, p)
	if memBlock != "" {
		why = append(why, memBlock)
	}
	if l.LoadPerCPU > 0 && m.CPUs > 0 {
		per := m.Load1 / float64(m.CPUs)
		load := per + p.load
		if over := load >= l.LoadPerCPU; over && light && !c.overrides.loadPerCPU {
			passed = append(passed, "load")
		} else if over {
			suffix := fmt.Sprintf("queues at %.2f", l.LoadPerCPU)
			if c.overrides.loadPerCPU {
				suffix += ", host override"
			}
			if !cpuBlocked && m.CPU != nil && m.CPUSteal != nil && *m.CPUSteal >= 0.5 {
				exec := max(0, *m.CPU-*m.CPUSteal)
				suffix += fmt.Sprintf("; CPU %.0f%%: %.0f%% executing, %.0f%% steal", *m.CPU, exec, *m.CPUSteal)
			}
			why = append(why, fmt.Sprintf("load %.2f per CPU now, about %.2f with %s (%s)", per, load, p.with, suffix))
		}
	}
	if c.dynamic && len(passed) > 0 && c.lightStarting(k, alone) {
		why = append(why, "at the limits on "+strings.Join(passed, " and ")+", so "+lightInTurn)
	}
	if len(why) == 0 {
		if len(passed) > 0 {
			return "", fmt.Sprintf("measured light (%.2f cores p95) past default limits on %s; %s",
				c.cores[k.Workflow].cores, strings.Join(passed, " and "), memAdmit)
		}
		return "", memAdmit
	}
	return c.host + " is near capacity: " + strings.Join(why, "; "), ""
}

// fitsMemory checks projected starts, peaks and the reserve independently of
// CPU, load and concurrency. Queue bypasses use it only to decide whether
// the setup build can stay, never to deny the run for normal queue load.
func (c *capacity) fitsMemory(k candidate, p projection) (block, admit string) {
	l, m := c.limits, c.m
	memAdmit := "normal"
	if m.MemTotal > 0 {
		ceiling := max(m.MemCeiling, m.MemTotal)
		ballooned := ceiling > m.MemTotal
		curUsedBytes := max(p.used, 0)
		otherStarts := p.starts - p.kStart
		pctCur := func(b float64) float64 { return 100 * b / float64(m.MemTotal) }
		pctCeil := func(b float64) float64 { return 100 * b / float64(ceiling) }
		curUsed := pctCur(curUsedBytes)
		curSteady := curUsed + pctCur(p.starts)
		ceilUsed := pctCeil(curUsedBytes)
		ceilSteady := ceilUsed + pctCeil(p.starts)
		freeNow := float64(m.MemTotal) - curUsedBytes
		realFreeBytes := max(freeNow-otherStarts, 0)
		realUsedWithOtherStarts := pctCur(curUsedBytes + otherStarts)

		solo := p.active == 0 && k.Memory <= ceiling/2 &&
			(l.MemPct <= 0 || curUsed < l.MemPct) &&
			(l.MemPeakPct <= 0 || ceilUsed+pctCeil(p.kHeadroom) < l.MemPeakPct) &&
			(l.ReservedMemoryBytes <= 0 || freeNow-p.kHeadroom >= float64(l.ReservedMemoryBytes))
		lightRun := l.LightRunMaxBytes > 0 && k.Memory <= l.LightRunMaxBytes &&
			realFreeBytes >= float64(l.LightRunMinFreeBytes) &&
			realUsedWithOtherStarts < l.LightRunMaxUsedPct &&
			(l.MemPct <= 0 || curSteady < l.MemPct)

		peak := p.peak()
		ceilPeak := ceilSteady + pctCeil(peak)
		curPeak := curSteady + pctCur(peak)
		normal := func() string {
			if ballooned && l.MemPeakPct > 0 && curPeak >= l.MemPeakPct {
				return fmt.Sprintf("balloon ceiling (%.0f%% of %.1f GiB ceiling, %.0f%% peak, %.1f GiB free)",
					ceilUsed, float64(ceiling)/(1<<30), ceilPeak, float64(m.MemMin)/(1<<30))
			}
			return fmt.Sprintf("normal (%.0f%% used, %.0f%% peak, %.1f GiB free)", curUsed, ceilPeak, float64(m.MemMin)/(1<<30))
		}
		reason := c.reservedMemoryReason(p)
		switch {
		case reason != "":
		case solo:
			if ballooned && (k.Memory > m.MemTotal/2 || (l.MemPeakPct > 0 && curUsed+pctCur(p.kHeadroom) >= l.MemPeakPct)) {
				memAdmit = fmt.Sprintf("solo balloon ceiling (%.0f%% of %.1f GiB ceiling, %.1f GiB free)", ceilUsed, float64(ceiling)/(1<<30), float64(m.MemMin)/(1<<30))
			} else {
				memAdmit = fmt.Sprintf("solo (%.0f%% used, %.1f GiB free)", curUsed, float64(m.MemMin)/(1<<30))
			}
		case l.MemPct > 0 && curSteady >= l.MemPct:
			suffix := fmt.Sprintf("queues at %.0f%%", l.MemPct)
			if c.overrides.memPct {
				suffix += ", host override"
			}
			reason = fmt.Sprintf("memory %.0f%% used now, %s with %s (%s)", curUsed, about(curSteady), p.with, suffix)
		case lightRun:
			if l.MemPeakPct > 0 && ceilPeak >= l.MemPeakPct {
				memAdmit = fmt.Sprintf("light run (%.1f GiB <= %.1f GiB, %.0f%% used, %.1f GiB free)",
					float64(k.Memory)/(1<<30), float64(l.LightRunMaxBytes)/(1<<30), realUsedWithOtherStarts, realFreeBytes/(1<<30))
			} else {
				memAdmit = normal()
			}
		case l.MemPeakPct > 0 && ceilPeak >= l.MemPeakPct:
			suffix := fmt.Sprintf("queues at %.0f%%", l.MemPeakPct)
			if c.overrides.memPeakPct {
				suffix += ", host override"
			}
			reason = fmt.Sprintf("memory %.0f%% used now, %s %s (%s)", ceilUsed, about(ceilPeak), peaksWords(p.counted), suffix)
		default:
			memAdmit = normal()
		}
		if reason != "" {
			return reason + c.memoryNeeds(k, p), ""
		}
	}
	return "", memAdmit
}

// projection is the host as k would find it, from the runs other than k (see fits): shared by fits
// and fitsHard so both judge the same numbers.
type projection struct {
	active, started int
	used            float64   // bytes in use in the minute, less what runs after k (alone) and parked agents hold
	starts          float64   // what the runs still starting, and k, take as they start
	kHeadroom       float64   // k's estimate less what it already uses
	kStart          float64   // the part of kHeadroom its start takes
	othersPeak      float64   // the MemPeaks largest peaks to come of the runs going
	counted         int       // how many peaks othersPeak sums
	cpu, load       float64   // what the runs still starting (charge; dynamic: those going, dueCores), and k, add to CPU % and load per CPU
	with            string    // those runs, in words
	peaks           []float64 // every going run's peak to come, largest first (one for the test line)
}

// peak is the memory k's own peak and the counted peaks of the runs going may yet take.
func (p projection) peak() float64 { return p.kHeadroom - p.kStart + p.othersPeak }

func (c *capacity) project(k candidate, alone bool) projection {
	p := projection{used: float64(c.m.MemTotal - c.m.MemMin)}
	p.cpu, p.load = c.charge(k.Workflow)
	var ownResident float64
	var due []hostRun // the runs that count in the dynamic check's charge
	linePeak := -1.0  // the largest peak to come of the runs in the test line; below 0 without one
	for _, r := range c.runs {
		if r.ID == k.ID {
			ownResident = float64(r.Resident)
			continue
		}
		if alone && k.ID != "" && !r.before(k) {
			p.used -= float64(r.Resident) // the minute's memory of a run after k
			continue
		}
		if r.Waiting {
			// Only release resident memory for agents actually parked by a succeeded park_agents
			// command; unparked agents (busy, in-flight, or failed/expired park) still hold RAM.
			p.used -= float64(r.ParkedResident)
			continue
		}
		if !r.Active {
			continue
		}
		p.active++
		switch {
		case c.dynamic:
			due = append(due, r)
		case r.Starting:
			p.started++
			cpu, load := c.charge(r.Workflow)
			p.cpu += cpu
			p.load += load
		}
		headroom := float64(max(r.Estimate-r.Resident, 0))
		if r.Reserving {
			start := min(headroom, float64(finderMemory))
			p.starts += start
			headroom -= start
		}
		if r.InTestLine {
			// One suite runs at a time, so of those in its line one peak comes next, not all of them.
			linePeak = max(linePeak, headroom)
			continue
		}
		p.peaks = append(p.peaks, headroom)
	}
	if c.dynamic {
		cores, n := c.dueCores(due)
		p.started = n
		p.cpu += 100 * cores / float64(c.m.CPUs)
		p.load += cores / float64(c.m.CPUs)
	}
	if linePeak >= 0 {
		p.peaks = append(p.peaks, linePeak)
	}
	p.kHeadroom = max(float64(k.Memory)-ownResident, 0)
	p.kStart = min(p.kHeadroom, float64(finderMemory))
	p.starts += p.kStart
	p.with = "this one"
	if p.started > 0 {
		p.with = runsWord(p.started) + " starting and this one"
		if c.dynamic {
			p.with = runsWord(p.started) + " not yet at what they use and this one"
		}
	}
	slices.SortFunc(p.peaks, func(a, b float64) int { return cmp.Compare(b, a) })
	p.counted = min(max(c.limits.MemPeaks, 0), len(p.peaks))
	for _, peak := range p.peaks[:p.counted] {
		p.othersPeak += peak
	}
	return p
}

func (c *capacity) concurrencyReason(active int) string {
	msg := fmt.Sprintf("concurrency %d of %d active runs", active, c.limits.MaxConcurrentRuns)
	if c.overrides.maxConcurrentRuns {
		msg += " (host override)"
	}
	return msg
}

// reservedCPUsReason says why starting k would leave fewer than ReservedCPUs free, or "".
func (c *capacity) reservedCPUsReason(p projection) string {
	l, m := c.limits, c.m
	if l.ReservedCPUs <= 0 || m.CPUs <= 0 || m.CPU == nil {
		return ""
	}
	cpu := *m.CPU + p.cpu
	free := float64(m.CPUs) * max(0, 100-cpu) / 100
	if free >= l.ReservedCPUs {
		return ""
	}
	reserves := "reserves"
	if c.overrides.reservedCPUs {
		reserves = "host override reserves"
	}
	return fmt.Sprintf("%s, %s with %s (leaves %.1f of %d CPUs free; %s %.1f CPUs)",
		cpuNow(*m.CPU, m.CPUSteal), about(cpu), p.with, free, m.CPUs, reserves, l.ReservedCPUs)
}

// cpuNow describes the host's current non-idle CPU %, breaking out executing vs hypervisor steal
// when steal is at least 0.5%.
func cpuNow(cpu float64, steal *float64) string {
	if steal == nil || *steal < 0.5 {
		return fmt.Sprintf("CPU %.0f%% now", cpu)
	}
	return fmt.Sprintf("CPU %.0f%% now (%.0f%% executing, %.0f%% steal)", cpu, max(0, cpu-*steal), *steal)
}

// reservedMemoryReason says why starting k would take free memory below ReservedMemoryBytes, as it
// starts or at the peaks to come, or "".
func (c *capacity) reservedMemoryReason(p projection) string {
	l, m := c.limits, c.m
	if l.ReservedMemoryBytes <= 0 || m.MemTotal <= 0 {
		return ""
	}
	free := float64(m.MemTotal) - max(p.used, 0)
	floor := float64(l.ReservedMemoryBytes)
	reserves := fmt.Sprintf("reserves %.1f GiB", floor/(1<<30))
	if c.overrides.reservedMemory {
		reserves = "host override " + reserves
	}
	if steady := free - p.starts; steady < floor {
		return fmt.Sprintf("memory %.1f GiB free now, about %.1f GiB free with %s (%s)",
			max(free, 0)/(1<<30), max(steady, 0)/(1<<30), p.with, reserves)
	}
	if peak := free - p.starts - p.peak(); peak < floor {
		return fmt.Sprintf("memory %.1f GiB free now, about %.1f GiB free %s (%s)",
			max(free, 0)/(1<<30), max(peak, 0)/(1<<30), peaksWords(p.counted), reserves)
	}
	return ""
}

// memoryNeeds is the tail of a memory reason: what k needs and what the host holds for others.
func (c *capacity) memoryNeeds(k candidate, p projection) string {
	project := k.Repo
	if project == "" {
		project = "this run"
	}
	if k.Source != "" {
		project += " (" + k.Source + ")"
	}
	return fmt.Sprintf("; needs ~%.1f GiB for %s; %.1f GiB free (%.1f GiB held for active runs' starts and peaks)",
		float64(k.Memory)/(1<<30), project, float64(c.m.MemMin)/(1<<30), (p.starts-p.kStart+p.othersPeak)/(1<<30))
}

// fitsHard checks the non-bypassable guardrails (host away, free-disk floor, plus per-host
// max_concurrent_runs, reserved_memory_bytes, and reserved_cpus overrides) for immediate-priority
// and started-by-hand runs. Hosts without hard overrides keep their existing CPU/memory/load bypass.
func (c *capacity) fitsHard(k candidate) string {
	if c.away != "" {
		return c.away
	}
	if reason := diskFreeReason(c.host, c.limits.MinDiskFreeBytes, c.overrides.minDiskFree, c.diskFree); reason != "" {
		return reason
	}
	if c.waitsForSetup(k) {
		return c.host + " is waiting to reclaim memory from a saved setup build"
	}
	l, f := c.limits, c.overrides
	if !f.hasHardGuardrails(l) {
		return ""
	}
	p := c.project(k, false)
	var why []string
	if f.maxConcurrentRuns && l.MaxConcurrentRuns > 0 && p.active >= l.MaxConcurrentRuns {
		why = append(why, c.concurrencyReason(p.active))
	}
	cpuFloor := f.cpuFloor(l)
	memFloor := f.reservedMemory && l.ReservedMemoryBytes > 0
	if (cpuFloor || memFloor) && c.hold != "" {
		return c.hold
	}
	if !c.open {
		if cpuFloor {
			if reason := c.reservedCPUsReason(p); reason != "" {
				why = append(why, reason)
			}
		}
		if memFloor {
			if reason := c.reservedMemoryReason(p); reason != "" {
				why = append(why, reason+c.memoryNeeds(k, p))
			}
		}
	}
	if len(why) == 0 {
		return ""
	}
	return c.host + " is near capacity: " + strings.Join(why, "; ")
}

// peaksWords says which peaks the projection counts: the new run's, and n of the runs going.
func peaksWords(n int) string {
	switch n {
	case 0:
		return "at its peak"
	case 1:
		return "should its peak meet the largest to come of the runs going"
	}
	return fmt.Sprintf("should its peak meet the %d largest to come of the runs going", n)
}

// about reads a projected share: "about 90%", or "over 100%" past all of it.
func about(pct float64) string {
	if pct > 100 {
		return "over 100%"
	}
	return fmt.Sprintf("about %.0f%%", pct)
}

func runsWord(n int) string {
	if n == 1 {
		return "1 run"
	}
	return fmt.Sprintf("%d runs", n)
}

// FreshestDiskFree picks the fresher free-byte reading between a host's root filesystem and its
// capacity report. Nil inputs are ignored; on a timestamp tie the smaller value wins.
func FreshestDiskFree(rootAvail *int64, rootAt time.Time, capFree *int64, capAt time.Time) *int64 {
	switch {
	case rootAvail == nil && capFree == nil:
		return nil
	case rootAvail == nil:
		v := *capFree
		return &v
	case capFree == nil:
		v := *rootAvail
		return &v
	case rootAt.After(capAt):
		v := *rootAvail
		return &v
	case capAt.After(rootAt):
		v := *capFree
		return &v
	default:
		v := min(*rootAvail, *capFree)
		return &v
	}
}

func loadHostDiskFree(ctx context.Context, tx pgx.Tx, host string) (*int64, error) {
	var rootAvail, capFree *int64
	var rootAt, capAt *time.Time
	err := tx.QueryRow(ctx, `SELECT
			(SELECT available FROM host_filesystems WHERE host = $1 AND mount = '/' AND total > 0),
			(SELECT minute FROM host_filesystems WHERE host = $1 AND mount = '/' AND total > 0),
			(SELECT CASE WHEN coalesce(disk_total, 0) > 0 AND capacity_at IS NOT NULL THEN disk_free END FROM hosts WHERE name = $1),
			(SELECT CASE WHEN coalesce(disk_total, 0) > 0 THEN capacity_at END FROM hosts WHERE name = $1)`,
		host).Scan(&rootAvail, &rootAt, &capFree, &capAt)
	if err != nil {
		return nil, err
	}
	var rt, ct time.Time
	if rootAt != nil {
		rt = *rootAt
	}
	if capAt != nil {
		ct = *capAt
	}
	return FreshestDiskFree(rootAvail, rt, capFree, ct), nil
}

func formatGiB(bytes int64) string {
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(bytes)/(1<<30)), ".0") + " GiB"
}

func diskFreeReason(host string, minDiskFree int64, overridden bool, free *int64) string {
	if minDiskFree <= 0 || free == nil || *free >= minDiskFree {
		return ""
	}
	needs := "needs " + formatGiB(minDiskFree)
	if overridden {
		needs += ", host override"
	}
	return fmt.Sprintf("%s is low on disk: %s free (%s)", host, formatGiB(max(*free, 0)), needs)
}

// DiskFreeReason returns the plain low-disk queue reason when free is below the effective
// MinDiskFreeBytes floor for host (after applying any per-host override), or "" when disk is fine,
// unmeasured (free == nil), or the floor is off (<= 0).
func DiskFreeReason(host string, base Limits, ov *HostAdmissionOverride, free *int64) string {
	l, f := applyHostOverride(base, ov)
	return diskFreeReason(host, l.MinDiskFreeBytes, f.minDiskFree, free)
}

// queuedRuns are host's queued paseo runs and ready retries (V2 container runs start elsewhere), in
// the 6-tier priority order the queue starts them:
//  1. started_by_hand
//  2. immediate
//  3. sign-off approved, landing, or in watch
//  4. scheduled (unless the schedule opted back into normal age)
//  5. already began and put back in the queue
//  6. new runs (and schedules opted back into normal age)
//
// Within each tier, runs are ordered oldest first.
func queuedRuns(ctx context.Context, tx pgx.Tx, host string) ([]run, []time.Time, []queueRank, error) {
	rows, err := tx.Query(ctx, `SELECT r.id::text, coalesce(r.resume_queued_at, r.created_at), `+queueTierSQL+`, `+queueReasonSQL+`,
			(SELECT w.waiting_since FROM workflow_run_queue_waits w WHERE w.run_id = r.id)
		FROM workflow_runs r
		JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
		LEFT JOIN workflow_schedules ws ON ws.id = r.schedule_id
		WHERE r.host = $1 AND r.runtime = 'paseo' AND (r.status = $2 OR r.start_retry_queued)
		ORDER BY `+queueTierSQL+`, coalesce(r.resume_queued_at, r.created_at), r.id`, host, Queued)
	if err != nil {
		return nil, nil, nil, err
	}
	type entry struct {
		id   string
		at   time.Time
		rank queueRank
	}
	entries, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (entry, error) {
		var e entry
		return e, row.Scan(&e.id, &e.at, &e.rank.Tier, &e.rank.Reason, &e.rank.Since)
	})
	if err != nil {
		return nil, nil, nil, err
	}
	runs := make([]run, 0, len(entries))
	created := make([]time.Time, 0, len(entries))
	ranks := make([]queueRank, 0, len(entries))
	for _, en := range entries {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1", en.id))
		if err != nil {
			return nil, nil, nil, err
		}
		runs = append(runs, r)
		created = append(created, en.at)
		ranks = append(ranks, en.rank)
	}
	return runs, created, ranks, nil
}

// heldFor is why a run behind queued run q waits for it: q would have room were it not for the
// runs that came after it, so the queue holds for it rather than let later runs keep it waiting.
func heldFor(ahead int, host string, q run) string {
	return fmt.Sprintf("%s queued on %s ahead of it; the queue holds for %q, which needs the room runs started after it are using",
		runsWord(ahead), host, q.Title)
}

// roomImmediate checks only the host's non-bypassable guardrails (away/draining, the free-disk
// floor, plus any per-host max_concurrent_runs, reserved_memory_bytes, or reserved_cpus overrides)
// for immediate-priority and started-by-hand runs, and logs the admission decision.
func (e *Engine) roomImmediate(ctx context.Context, tx pgx.Tx, host, candidateID, workflowID, repo string, memory memoryEstimate) (string, bool, error) {
	c, err := e.admissionCapacity(ctx, tx, host, workflowID)
	if err != nil {
		return "", false, err
	}
	k := candidate{ID: candidateID, Created: e.Now(), Memory: memory.Bytes, Source: memory.Source, Workflow: workflowID, Repo: repo}
	reason := c.fitsHard(k)
	if reason == "" {
		e.logAdmission(host, candidateID, "admit", "immediate priority", c.overrides.logSummary())
	} else {
		e.logAdmission(host, candidateID, "queue", reason, c.overrides.logSummary())
	}
	return reason, reason == "" && c.needsSetupMemory(k, true), nil
}

// roomDecision says why a run (candidate's id, "" for a new one; its workflow, repository and
// memory estimate; its queue tier 1..6) has to wait on host (blockReason), or why it can start now
// (admitReason: normal, balloon ceiling, light run, solo or unmonitored, after measured light when
// it is past a limit). A run waits only for runs queued strictly ahead of it in (tier, age) order
// that can start now, for one ahead that only runs started after it keep waiting (heldFor), or for the
// one that has waited longest, once that is long (overdueHold). A
// lower-tier run (for example a large developer run) ahead only by creation time is never ahead of
// a higher-tier run (for example a scheduled or approved run) and cannot block it, and one given a
// fairness turn is ahead of a scheduled run only while it can start now. Exactly one of blockReason
// and admitReason is non-empty. It is judged at its own place, by when it was queued (a new run:
// now). Call it holding the host's queue lock (lockQueue).
func (e *Engine) roomDecision(ctx context.Context, tx pgx.Tx, host, candidateID, workflowID, repo string, memory memoryEstimate, candidateTier int) (blockReason, admitReason string, yieldSetup bool, err error) {
	queuedAt := e.Now()
	if candidateID != "" {
		if err := tx.QueryRow(ctx, "SELECT coalesce(resume_queued_at, created_at) FROM workflow_runs WHERE id::text = $1", candidateID).Scan(&queuedAt); err != nil {
			return "", "", false, err
		}
	}
	return e.roomQueuedAt(ctx, tx, host, candidateID, workflowID, repo, memory, candidateTier, queuedAt)
}

// An unparked wake must reach a live stream. Its own report can be
// missing or stale: admission still works if the host is answering pings.
// Do not dispatch a wake into an outage and spend its delivery timeout.
func (e *Engine) wakeHold(ctx context.Context, tx pgx.Tx, r run) (string, error) {
	if !r.Waits && (r.ResumeQueuedAt == nil || r.ParkCommand != nil) {
		return "", nil
	}
	var online bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hosts WHERE name=$1 AND connected
		AND status_error='' AND stream_id IS NOT NULL AND last_seen>$2)`, r.Host, e.Now().Add(-time.Minute)).Scan(&online)
	if err != nil || online {
		return "", err
	}
	return "Waiting for " + r.Host + " to reconnect before sending the wake", nil
}

// roomToResume is roomDecision for waiting run r as its ask is answered: its place in the queue is
// from now (resume_queued_at, should it have to wait), not from when it was made.
func (e *Engine) roomToResume(ctx context.Context, tx pgx.Tx, r run, tier int) (blockReason, admitReason string, yieldSetup bool, err error) {
	if why, err := e.wakeHold(ctx, tx, r); err != nil || why != "" {
		return why, "", false, err
	}
	return e.roomQueuedAt(ctx, tx, r.Host, r.ID, r.WorkflowID, r.Repo, r.estimate(), tier, e.Now())
}

func (e *Engine) roomQueuedAt(ctx context.Context, tx pgx.Tx, host, candidateID, workflowID, repo string, memory memoryEstimate, candidateTier int, queuedAt time.Time) (blockReason, admitReason string, yieldSetup bool, err error) {
	if candidateTier <= 0 {
		candidateTier = tierNormal
	}
	c, err := e.admissionCapacity(ctx, tx, host, workflowID)
	if err != nil {
		return "", "", false, err
	}
	if why, err := e.repositoryHold(ctx, tx, candidateID, workflowID, host, repo); err != nil || why != "" {
		if why != "" {
			e.logAdmission(host, candidateID, "queue", why, c.overrides.logSummary())
		}
		return why, "", false, err
	}
	k := candidate{ID: candidateID, Created: queuedAt, Memory: memory.Bytes, Source: memory.Source, Workflow: workflowID, Repo: repo, Scheduled: scheduledStart(ctx)}
	if candidateID != "" {
		if err := tx.QueryRow(ctx, `SELECT schedule_id IS NOT NULL, start_retry_at IS NOT NULL AND (project_agent_id <> '' OR orchestrator_id <> '')
			FROM workflow_runs WHERE id::text = $1`, candidateID).Scan(&k.Scheduled, &k.BegunRetry); err != nil {
			return "", "", false, err
		}
	}
	queue, created, ranks, err := queuedRuns(ctx, tx, host)
	if err != nil {
		return "", "", false, err
	}
	if queue, created, ranks, _, err = e.withoutHeld(ctx, tx, queue, created, ranks); err != nil {
		return "", "", false, err
	}
	queue, created, ranks, err = applyScheduledBurstFairness(ctx, tx, host, c.limits.ScheduledBurstCap, queue, created, ranks)
	if err != nil {
		return "", "", false, err
	}
	var ahead []int
	mayHold := map[int]bool{} // those ahead without a fairness turn
	own := queueRank{Tier: candidateTier}
	for i, q := range queue {
		if q.ID == candidateID {
			own.Since = ranks[i].Since
			continue
		}
		qTier := ranks[i].ownTier()
		mayHold[i] = qTier < candidateTier ||
			qTier == candidateTier && (created[i].Before(k.Created) || created[i].Equal(k.Created) && q.ID < k.ID)
		// A waiting resumed/normal run promoted for fairness sits ahead of scheduled runs too.
		if mayHold[i] || ranks[i].Reason == PriorityReasonFairness && candidateTier >= tierScheduled {
			ahead = append(ahead, i)
		}
	}
	logDecision := func(reason, admit string) (string, string, bool, error) {
		if reason == "" {
			e.logAdmission(host, candidateID, "admit", "host has room ("+admit+")", c.overrides.logSummary())
		} else {
			e.logAdmission(host, candidateID, "queue", reason, c.overrides.logSummary())
		}
		return reason, admit, reason == "" && c.needsSetupMemory(k, false), nil
	}
	hold, err := e.overdueHold(ctx, tx, c, queue, created, ranks, nil)
	if err != nil {
		return "", "", false, err
	}
	if hold.holds(c, own, k, mayHold[hold.at]) {
		return logDecision(hold.reason(c), "")
	}
	for _, i := range ahead {
		q := queue[i]
		if hold.holds(c, ranks[i], q.candidate(created[i]), i > hold.at) {
			continue // it does not go next, so it keeps nobody waiting
		}
		if q.skipsQueue() {
			qk := q.candidate(created[i])
			if c.fitsHard(qk) == "" {
				return logDecision(fmt.Sprintf("%s queued on %s ahead of it", runsWord(len(ahead)), host), "")
			}
			continue
		}
		if q.StartRetryAt != nil {
			if held, err := e.retryHeld(ctx, tx, q); err != nil || held != "" {
				if err != nil {
					return "", "", false, err
				}
				continue // a retry held for its backoff or its host does not hold the queue
			}
		}
		qk := q.candidate(created[i])
		if c.fits(qk, false) == "" {
			return logDecision(fmt.Sprintf("%s queued on %s ahead of it", runsWord(len(ahead)), host), "")
		}
		if mayHold[i] && c.holdsFor(qk, k) {
			return logDecision(heldFor(len(ahead), host, q), "")
		}
	}
	reason, admit := c.fitsDecision(k, false)
	if reason == "" {
		e.logUnheld(c, k)
	}
	return logDecision(reason, admit)
}

// approvedCPUWait is how long a run that is approved, landing or watching its landing waits for a host that is
// short of processors alone. What is left of it is short, and ends its hold on the host. A host kept busy by one
// test suite after another never got calm, and approved work stood there for hours.
const approvedCPUWait = 10 * time.Minute

func (c *capacity) approvedGoesOn(rk queueRank, k candidate, now time.Time) bool {
	return rk.Tier == tierApprovedWatch && now.Sub(k.Created) >= approvedCPUWait && !c.short && c.fitsButForCPU(k)
}

// logAdmissionStage logs why a run was admitted at stage (start, resume, retry...).
func (e *Engine) logAdmissionStage(runID, host, stage, reason string) {
	if reason == "" {
		reason = "normal"
	}
	logf := e.Logf
	if logf == nil {
		logf = log.Printf
	}
	logf("workflow admission: run=%s host=%s stage=%s reason=%s", runID, host, stage, reason)
}

// recordAdmission persists the admission reason and priority reason on the run and emits a structured log line.
func (e *Engine) recordAdmission(ctx context.Context, tx pgx.Tx, runID, host, stage, reason, priorityReason string) error {
	if reason == "" {
		reason = "normal"
	}
	if priorityReason == "" {
		priorityReason = PriorityReasonNormal
	}
	if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET admission_reason = $2, queue_priority_reason = $3 WHERE id = $1", runID, reason, priorityReason); err != nil {
		return err
	}
	e.logAdmissionStage(runID, host, stage, reason)
	e.recordAdmitted(ctx, tx, runID)
	return nil
}

// StartQueued starts, on each host with a queue, its queued runs in order while the host has room
// (room). Runs started by hand go first, then immediate runs, which start whatever the load.
func (e *Engine) StartQueued(ctx context.Context) error {
	e.refreshWorkflowCPU(ctx)
	ctx = withUsualPass(ctx)
	var errs []error
	if err := e.ReconcileDependencies(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := repolimit.Settle(ctx, e.p, e.Limits.RepositoryLimit, e.Now()); err != nil {
		errs = append(errs, fmt.Errorf("repository limit holds: %w", err))
	}
	// Re-place first, so the runs it moves start on their new hosts in this pass.
	if err := e.replaceQueued(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := e.ReconcileDevboxReturns(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := e.resumeQueuedContainers(ctx); err != nil {
		errs = append(errs, err)
	}
	rows, err := e.p.Query(ctx, "SELECT DISTINCT host FROM workflow_run_queue")
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	hosts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, host := range hosts {
		for {
			txCtx, flushPushes := e.CollectPushes(ctx)
			var started bool
			err := pgx.BeginFunc(txCtx, e.p, func(tx pgx.Tx) (err error) { started, err = e.startNext(txCtx, tx, host); return err })
			if err != nil {
				errs = append(errs, err)
			} else {
				flushPushes()
			}
			if err != nil || !started {
				break
			}
		}
	}
	return errors.Join(errs...)
}

// stillInQueue says whether the queue may start a run it picked: one a cancel ended between the
// queue's unlocked read and its row lock may not start (450cced).
func stillInQueue(status string, startRetryQueued bool) bool {
	return status == Queued || startRetryQueued
}

// startNext starts the first of host's queued runs that can start (room), in the queue's order,
// and says whether it started one. A run started by hand or with immediate priority starts
// whatever the load. Every run it passes over is told why it waits (queue_reason).
func (e *Engine) startNext(ctx context.Context, tx pgx.Tx, host string) (bool, error) {
	if err := lockQueue(ctx, tx, host); err != nil {
		return false, err
	}
	queue, created, ranks, err := queuedRuns(ctx, tx, host)
	if err != nil || len(queue) == 0 {
		return false, err
	}
	ctx = withCPUReads(withCandidateMemo(ctx))
	// The last check before anything starts on a burst devbox: a run that may not use it goes home.
	held := map[string]string{}
	box, err := IsDevbox(ctx, tx, host)
	if err != nil {
		return false, err
	}
	for i := 0; box && i < len(queue); i++ {
		left, hold, err := e.offDevbox(ctx, tx, queue[i])
		if err != nil {
			return false, err
		}
		if left {
			return true, nil // progress: the next pass reads the queue again
		}
		if hold != "" {
			held[queue[i].ID] = hold
		}
	}
	// Refresh estimates on queued selected runs so a drop in recent memory usage unblocks them
	// without waiting for them to be recreated.
	for i := range queue {
		r := &queue[i]
		if r.Status != Queued || !r.ProjectSelected {
			continue
		}
		est, err := repositoryMemory(ctx, tx, r.Account, r.Host, r.WorkflowID, r.Repo, true)
		if err != nil {
			return false, err
		}
		if est != r.estimate() {
			if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET estimated_memory_bytes = $2, estimated_memory_source = $4 WHERE id = $1 AND status = $3",
				r.ID, est.Bytes, Queued, est.Source); err != nil {
				return false, err
			}
			r.EstimatedMemory, r.EstimatedMemorySource = est.Bytes, est.Source
		}
	}
	c, err := e.admissionCapacity(ctx, tx, host, "")
	if err != nil {
		return false, err
	}
	whole := queue
	queue, created, ranks, waiting, err := e.withoutHeld(ctx, tx, queue, created, ranks)
	if err != nil {
		return false, err
	}
	for _, r := range whole {
		h, ok := waiting[r.ID]
		if !ok {
			continue
		}
		e.logAdmission(host, r.ID, "hold", h.Reason(), c.overrides.logSummary())
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET queue_reason = $2 WHERE id = $1 AND queue_reason <> $2", r.ID, h.Reason()); err != nil {
			return false, err
		}
	}
	queue, created, ranks, err = applyScheduledBurstFairness(ctx, tx, host, c.limits.ScheduledBurstCap, queue, created, ranks)
	if err != nil {
		return false, err
	}
	// reasonFor adds to why a run waits what it has to do with this host (whyHere).
	accounts := map[int64]repoPlaces{}
	reasonFor := func(r run, reason string) (string, error) {
		places, ok := accounts[r.Account]
		if !ok {
			var err error
			if places, err = loadRepoPlaces(ctx, tx, r.Account); err != nil {
				return "", err
			}
			accounts[r.Account] = places
		}
		here, err := e.whyHere(ctx, tx, r, places)
		return reason + here, err
	}
	if c.away != "" {
		// Nothing starts on a host that is away, not even a run started by hand or at immediate
		// priority, nor a start retry: it all waits, in its order, for the host to come back.
		for _, r := range queue {
			if r.Status != Queued {
				continue
			}
			reason, err := reasonFor(r, c.away)
			if err != nil {
				return false, err
			}
			e.logAdmission(host, r.ID, "hold", reason, c.overrides.logSummary())
			if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET queue_reason = $2 WHERE id = $1 AND queue_reason <> $2", r.ID, reason); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	reasons := map[string]string{}
	var waits []admissionCheck // those the host's own check keeps waiting (admission_checks)
	var pick *run
	var why, admitReason, priorityReason string
	var holding *run // a run ahead that only the runs after it keep waiting
	holdsFrom := 0   // the first tier it holds
	var holdingK candidate
	passed := 0
	overdue, err := e.overdueHold(ctx, tx, c, queue, created, ranks, held)
	if err != nil {
		return false, err
	}
	for i := range queue {
		r := queue[i]
		rk := ranks[i]
		if hold := held[r.ID]; hold != "" {
			reasons[r.ID] = hold
			continue
		}
		if reason, err := e.wakeHold(ctx, tx, r); err != nil {
			return false, err
		} else if reason != "" {
			reasons[r.ID] = reason
			continue
		}
		k := r.candidate(created[i])
		// Nothing starts a run on a host that cannot run its plan's models, not even by hand: it
		// waits, saying which provider is missing (host auto: until the queue places it elsewhere).
		if r.StartRetryAt == nil {
			reason, err := catalogReason(ctx, tx, host, runModelNeeds(r))
			if err != nil {
				return false, err
			}
			if reason != "" {
				reasons[r.ID] = reason
			}
		}
		// Nor one whose orchestrator's or finder's model group has nothing eligible here, a due retry
		// included: it asks its group again.
		if r.StartRetryAt == nil || !e.Now().Before(*r.StartRetryAt) {
			reason, err := e.checkStartModels(ctx, tx, r)
			if err != nil {
				return false, err
			}
			if reason != "" {
				reasons[r.ID] = reason
				if r.StartRetryAt != nil {
					if err := e.holdRetryForModel(ctx, tx, r, reason, e.Now()); err != nil {
						return false, err
					}
				}
			}
		}
		if reasons[r.ID] != "" {
			continue
		}
		if reason, err := handoverHold(ctx, tx, r); err != nil {
			return false, err
		} else if reason != "" {
			reasons[r.ID] = reason
			continue
		}
		// Never start an unlaunched run on an ephemeral devbox whose remaining lifetime before
		// teardown is shorter than the workflow's typical run duration.
		if r.Status == Queued && r.ResumeQueuedAt == nil && r.WorkspaceID == "" && r.StartRetryAt == nil {
			reason, err := e.devboxLifetimeReason(ctx, tx, host, r.Account, r.WorkflowID, e.Now())
			if err != nil {
				return false, err
			}
			if reason != "" {
				reasons[r.ID] = reason
				continue
			}
		}
		// A queued run started by hand comes first: Start now put it ahead of the queue (it may have
		// gone back in when it chose its project, before started_by_hand kept it out). Immediate runs
		// come next, ahead of normal ones. Both still respect per-host hard headroom/concurrency overrides.
		if r.Status == Queued && r.StartedByHand {
			if reason := c.fitsHard(k); reason != "" {
				reasons[r.ID] = reason
				waits = append(waits, c.check(k, r.skipReason(), checkWaited))
				continue
			}
			r.yieldSetup = c.needsSetupMemory(k, true)
			pick, why, admitReason, priorityReason = &r, startedByHand, "started by hand", PriorityReasonStartedByHand
			break
		}
		if r.StartRetryAt != nil {
			// Reconciliation records a timeout, and removes a retry whose host is no longer ready.
			held, err := e.retryHeld(ctx, tx, r)
			if err != nil {
				return false, err
			}
			if held != "" {
				continue
			}
		}
		if r.Priority == PriorityImmediate {
			if reason := c.fitsHard(k); reason != "" {
				reasons[r.ID] = reason
				waits = append(waits, c.check(k, r.skipReason(), checkWaited))
				continue
			}
			r.yieldSetup = c.needsSetupMemory(k, true)
			pick, why, admitReason, priorityReason = &r, "immediate priority, ahead of the queue", "immediate priority", PriorityReasonImmediate
			break
		}
		if overdue.holds(c, rk, k, i > overdue.at) {
			reasons[r.ID] = overdue.reason(c)
			continue
		}
		if holding != nil && rk.Tier >= holdsFrom && c.holdsFor(holdingK, k) {
			reasons[r.ID] = heldFor(i, host, *holding)
			continue
		}
		// Every tier after immediate (approved/landing/watch, scheduled, resumed, fairness, normal)
		// obeys the full host capacity check, the first of them not for long (approvedGoesOn).
		reason, admit := c.fitsDecision(k, false)
		if reason != "" && c.approvedGoesOn(rk, k, e.Now()) {
			reason, admit = "", "short only of CPU, for which approved work waits "+shortDuration(approvedCPUWait)
		}
		if reason != "" {
			reasons[r.ID] = reason
			waits = append(waits, c.check(k, "", checkWaited))
			passed++
			if c.fits(k, true) == "" {
				// One that holds only other heavy starts gives way to one that holds every run.
				if holding == nil || !c.holdsEvery(holdingK) {
					holding, holdingK, holdsFrom = &queue[i], k, rk.ownTier()
				}
			} else if c.hold == "" && c.overdue(rk, e.Now()) && !c.holdHelps(k) {
				reasons[r.ID] += c.holdIsNoHelp()
			}
			continue
		}
		e.logUnheld(c, k)
		r.yieldSetup = c.needsSetupMemory(k, false)
		admitReason = admit
		priorityReason = rk.Reason
		pick, why = &r, host+" has room ("+admitReason+")"
		if label := queuePriorityEventLabel(priorityReason); label != "" {
			why += "; prioritized: " + label
		}
		if passed > 0 {
			why += fmt.Sprintf(", ahead of %s queued before it that need more room", runsWord(passed))
		}
		break
	}
	for _, r := range queue {
		reason := reasons[r.ID]
		if reason == "" {
			continue
		}
		if reason, err = reasonFor(r, reason); err != nil {
			return false, err
		}
		e.logAdmission(host, r.ID, "hold", reason, c.overrides.logSummary())
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET queue_reason = $2 WHERE id = $1 AND queue_reason <> $2", r.ID, reason); err != nil {
			return false, err
		}
	}
	e.recordWaits(ctx, tx, waits)
	if pick == nil {
		return false, nil
	}
	e.logAdmission(host, pick.ID, "dequeue", why, c.overrides.logSummary())
	// The queue was read without locking its runs, so a cancel may have ended the one picked since.
	// After the row lock, Postgres returns the row as that cancel left it: start it only if
	// stillInQueue. One that left the queue is progress: the next pass reads the queue again.
	var status string
	var retryQueued bool
	err = tx.QueryRow(ctx, "SELECT status, start_retry_queued FROM workflow_runs WHERE id = $1 FOR UPDATE", pick.ID).Scan(&status, &retryQueued)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !stillInQueue(status, retryQueued) {
		return true, nil
	}
	r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 FOR UPDATE OF r", pick.ID))
	if err != nil {
		return false, err
	}
	r.yieldSetup = pick.yieldSetup
	if r.Status == Queued && r.StartedByHand {
		return true, e.dequeue(ctx, tx, r, "dequeue", why, admitReason, PriorityReasonStartedByHand)
	}
	// A permanent refusal must not leave this run blocking the host.
	// Roll back any partial launch (including model allocations and commands)
	// before recording its terminal failure in the outer transaction.
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, err
	}
	spCtx, commitPushes := e.CollectPushes(ctx)
	var started bool
	if r.StartRetryAt != nil {
		retryWhy := host + " has room for the retry (" + admitReason + ")"
		if r.Priority == PriorityImmediate {
			retryWhy = "immediate priority retry, ahead of the queue"
		} else if label := queuePriorityEventLabel(priorityReason); label != "" {
			retryWhy += "; prioritized: " + label
		}
		started, err = e.dequeueRetry(spCtx, sp, r, "dequeue_retry", retryWhy, admitReason, priorityReason)
	} else {
		err = e.dequeue(spCtx, sp, r, "dequeue", why, admitReason, priorityReason)
		started = err == nil
	}
	if err == nil {
		if err := sp.Commit(ctx); err != nil {
			return false, err
		}
		commitPushes()
		return started, nil
	}
	if rollbackErr := sp.Rollback(ctx); rollbackErr != nil {
		return false, rollbackErr
	}
	var refusal *Refusal
	var badCmd *fleet.BadCommandError
	if !errors.As(err, &refusal) && !errors.As(err, &badCmd) {
		return false, err
	}
	reason := err.Error()
	if err := e.event(ctx, tx, r, "error", nil, nil, reason); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status=$2,error=$3,pending_command=NULL,
		start_retry_at=NULL,start_retry_queued=false,park_command=NULL,resume_queued_at=NULL,resume_prompt='',resume_event_id=NULL,queue_reason='',updated_at=$4,finished_at=$4 WHERE id=$1`,
		r.ID, Failed, reason, e.Now()); err != nil {
		return false, err
	}
	if err := e.recordFailureAlert(ctx, tx, r, reason); err != nil {
		return false, err
	}
	return true, nil // progressed: continue with the next queued run
}

func (e *Engine) dequeue(ctx context.Context, tx pgx.Tx, r run, stage, why, admitReason, priorityReason string) error {
	if r.ResumeQueuedAt != nil {
		ready, err := e.releaseHeldChats(ctx, tx, r)
		if err != nil || !ready {
			return err
		}
	}
	if err := e.recordDequeue(ctx, tx, r, stage, why, admitReason, priorityReason); err != nil {
		return err
	}
	if r.ResumeQueuedAt != nil {
		return e.resumeAnswered(ctx, tx, r)
	}
	return e.launch(ctx, tx, r)
}

// startAttempt rolls back partial startup writes (including model allocations) in a
// savepoint. A disabled subscription, or saved work that is no longer kept (handover.go), ends this
// run in the outer transaction, freeing its place in the queue; one whose model group has nothing
// eligible goes back in the queue to wait for it (holdForModel). Other errors still roll back the
// caller's transaction.
func (e *Engine) startAttempt(ctx context.Context, tx pgx.Tx, r run, attempt func(pgx.Tx) error) (bool, error) {
	err := pgx.BeginFunc(ctx, tx, attempt)
	var noModel *noModelError
	if errors.As(err, &noModel) {
		return true, e.holdForModel(ctx, tx, r, noModel)
	}
	var disabled *fleet.DisabledProviderError
	var gone *savedWorkGone
	if !errors.As(err, &disabled) && !errors.As(err, &gone) {
		return false, err
	}
	msg := err.Error()
	if disabled != nil {
		msg = disabled.Error()
	}
	if err := e.event(ctx, tx, r, "error", nil, nil, msg); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status=$2, error=$3, pending_command=NULL,
		start_retry_at=NULL, start_retry_queued=false, queue_reason='', updated_at=$4, finished_at=$4
		WHERE id=$1`, r.ID, Failed, msg, e.Now()); err != nil {
		return false, err
	}
	if err := e.recordFailureAlert(ctx, tx, r, msg); err != nil {
		return false, err
	}
	return true, e.archiveRun(ctx, tx, r)
}

func (e *Engine) recordDequeue(ctx context.Context, tx pgx.Tx, r run, stage, why, admitReason, priorityReason string) error {
	if admitReason == "" {
		admitReason = "normal"
	}
	if priorityReason == "" {
		priorityReason = PriorityReasonNormal
	}
	if err := e.event(ctx, tx, r, "dequeued", nil, nil, why); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET queue_reason = '', dequeued_at = $2, admission_reason = $3, queue_priority_reason = $4, updated_at = $2 WHERE id = $1", r.ID, e.Now(), admitReason, priorityReason); err != nil {
		return err
	}
	e.logAdmissionStage(r.ID, r.Host, stage, admitReason)
	e.recordAdmitted(ctx, tx, r.ID)
	if r.ResumeQueuedAt != nil || r.StartRetryAt != nil {
		return e.claimSetupMemory(ctx, tx, r)
	}
	return nil
}

// StartNow starts account's queued run at once, ahead of its queue and whatever its host's load.
// A run whose start retry waits in the queue sends that retry now: it counts as a retry, and a
// failure is handled like any other failed retry.
func (e *Engine) StartNow(ctx context.Context, account int64, runID string) error {
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	ctx, flushPushes := e.CollectPushes(ctx)
	wentHome := false
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var host string
		err := tx.QueryRow(ctx, "SELECT host FROM workflow_runs WHERE id = $1 AND account_id = $2", runID, account).Scan(&host)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		// Take the host's queue lock before the run row, in the same order as startNext.
		if err := lockQueue(ctx, tx, host); err != nil {
			return err
		}
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.account_id = $2 FOR UPDATE OF r", runID, account))
		if err != nil {
			return err
		}
		if r.Status != Queued && r.StartRetryAt == nil {
			return conflict("this run is not queued (%s)", strings.ReplaceAll(r.Status, "_", " "))
		}
		left, hold, err := e.offDevbox(ctx, tx, r)
		if err != nil {
			return err
		}
		if hold != "" {
			return conflict("%s", hold)
		}
		if left {
			wentHome = true // started there below, under that host's queue lock
			return nil
		}
		if reason, err := e.wakeHold(ctx, tx, r); err != nil {
			return err
		} else if reason != "" {
			return conflict("%s", reason)
		}
		// Start now overrides normal queue load, not a host's absence or hard per-host
		// headroom/concurrency guardrails.
		c, err := e.admissionCapacity(ctx, tx, host, "")
		if err != nil {
			return err
		}
		k := r.candidate(e.Now())
		if reason := c.fitsHard(k); reason != "" {
			e.logAdmission(host, r.ID, "hold", reason, c.overrides.logSummary())
			return conflict("%s", reason)
		}
		r.yieldSetup = c.needsSetupMemory(k, true)
		if r.StartRetryAt == nil {
			reason, err := catalogReason(ctx, tx, host, runModelNeeds(r))
			if err != nil {
				return err
			}
			if reason != "" {
				e.logAdmission(host, r.ID, "hold", reason, c.overrides.logSummary())
				return conflict("%s", reason)
			}
		}
		if reason, err := handoverHold(ctx, tx, r); err != nil {
			return err
		} else if reason != "" {
			return conflict("%s", reason)
		}
		if r.StartRetryAt != nil {
			for _, n := range runModelNeeds(r) {
				if n.Group == "" {
					continue
				}
				if g, err := groupOnHost(ctx, tx, host, n); err != nil {
					return err
				} else if g.why != "" {
					return conflict("%s", g.why)
				}
			}
			return e.startRetryNow(ctx, tx, r)
		}
		// Remembered, so that its project selection and any start retry skip the queue too.
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET started_by_hand = true WHERE id = $1", r.ID); err != nil {
			return err
		}
		r.StartedByHand = true
		why := startedByHand
		admitReason := "started by hand"
		if actor := apiActorFrom(ctx); actor.KeyID != "" {
			why = fmt.Sprintf("started by API key %q, ahead of the queue", actor.KeyName)
			admitReason = fmt.Sprintf("started by API key %q", actor.KeyName)
		}
		e.logAdmission(host, r.ID, "dequeue", why, c.overrides.logSummary())
		return e.dequeue(ctx, tx, r, "start_now", why, admitReason, PriorityReasonStartedByHand)
	})
	if err == nil {
		e.sendFailureAlertsBestEffort(ctx)
		flushPushes()
	}
	if err == nil && wentHome {
		return e.StartNow(ctx, account, runID)
	}
	return err
}

// retryHeld says why r's start retry cannot be sent yet, whatever its host's load ("" when it can):
// it is still in its backoff, it is RetryWaitLimit overdue (reconciliation sends it with room, puts
// it back in the queue if nothing has run, or fails the run), or its host is not ready
// (online, with a connected Paseo daemon that supports retry keys).
func (e *Engine) retryHeld(ctx context.Context, tx pgx.Tx, r run) (string, error) {
	now := e.Now()
	if !now.Before(r.StartRetryAt.Add(RetryWaitLimit)) {
		return "this retry is " + waitLimitWords() + " overdue: it is sent if its host has room, waits on in the queue if nothing has run, or the run fails", nil
	}
	if now.Before(*r.StartRetryAt) {
		return "this retry is not due until " + r.StartRetryAt.UTC().Format(time.RFC3339), nil
	}
	ready, err := retryHostReady(ctx, tx, r.Host, now)
	if err != nil || ready {
		return "", err
	}
	return "this retry is waiting for " + r.Host + " to be ready (online, with a connected Paseo daemon that supports retry keys), not for room", nil
}

// startRetryNow sends r's queued start retry at once, whatever its host's load. Only a retry in the
// queue can go: one retryHeld holds waits, as automatic retries do. The caller holds the host's
// queue lock and the run's row.
func (e *Engine) startRetryNow(ctx context.Context, tx pgx.Tx, r run) error {
	held, err := e.retryHeld(ctx, tx, r)
	if err != nil {
		return err
	}
	if held != "" {
		return conflict("%s", held)
	}
	// Remembered, as Start now does: should this attempt fail, its next retry skips the queue too.
	if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET started_by_hand = true WHERE id = $1", r.ID); err != nil {
		return err
	}
	r.StartedByHand = true
	admitReason := "started by hand"
	if actor := apiActorFrom(ctx); actor.KeyID != "" {
		admitReason = fmt.Sprintf("started by API key %q", actor.KeyName)
	}
	sent, err := e.dequeueRetry(ctx, tx, r, "start_retry_now", "retry started by hand, ahead of the queue", admitReason, PriorityReasonStartedByHand)
	if err != nil {
		return err
	}
	if !sent {
		return conflict("the previous start attempt has just finished; reload the run")
	}
	return nil
}

// hostAway says why host takes no new work now ("" when it can): it is archived (hosts.archived_at,
// an old host put away), it is draining ahead of teardown (hosts.draining), it is a burst devbox
// whose readiness checks have not passed (devbox_instances.state), or it comes and goes (hosts.intermittent) and is not available at the engine's
// clock (host_availability, the function host_status.available reads): away while it holds no
// stream, returning while it has been back under a minute or has not measured itself in the last
// three. An ordinary non-draining host is never away here: its capacity says when it waits.
func (e *Engine) hostAway(ctx context.Context, tx pgx.Tx, host string) (string, error) {
	var intermittent, draining bool
	var availability string
	var lastSeen time.Time
	err := tx.QueryRow(ctx, "SELECT h.intermittent, h.draining, host_availability(h, $2), h.last_seen FROM hosts h WHERE h.name = $1",
		host, e.Now()).Scan(&intermittent, &draining, &availability, &lastSeen)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if availability == "archived" {
		return fmt.Sprintf("%s is archived and takes no new work: unarchive it on Host monitoring or the account page", host), nil
	}
	if draining {
		return fmt.Sprintf("%s is draining ahead of teardown and takes no new work", host), nil
	}
	if availability == "provisioning" {
		return fmt.Sprintf("%s is still being set up: it takes work once its readiness checks pass", host), nil
	}
	if !intermittent || availability == "available" {
		return "", nil
	}
	if availability == "away" {
		return fmt.Sprintf("%s comes and goes and is away (last seen %s): waiting for it to come back",
			host, lastSeen.UTC().Format(time.RFC3339)), nil
	}
	return fmt.Sprintf("%s comes and goes and has just come back: waiting until it has been up a minute and measured itself", host), nil
}

// startedByHand is the dequeued event's text for Start now. Migration 0043 matches it to mark
// earlier runs started_by_hand.
const startedByHand = "started by hand, ahead of the queue"

// RunQueue starts queued runs as their hosts have room, waking immediately on fleet.Changes
// when wired and keeping a slower safety fallback ticker until ctx ends.
func (e *Engine) RunQueue(ctx context.Context, every time.Duration) {
	e.refreshWorkflowCPU(ctx)
	if every <= 0 {
		every = QueueEvery
	}
	var wake <-chan struct{}
	if e.Changes != nil {
		if every == QueueEvery {
			every = queueFallbackEvery
		}
		var stop func()
		wake, stop = e.Changes.SubscribeMulti(
			[]string{fleet.QueueTopic(), fleet.WorkflowMapTopic()},
			[]string{"wfrun:", "hostres:", "stream:", "command:"},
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
		if err := e.StartQueued(ctx); err != nil && ctx.Err() == nil {
			log.Printf("workflow queue: %v", err)
		}
	}
}
