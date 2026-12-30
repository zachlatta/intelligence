package workflow

// Heavy starts, when many runs come together. A run takes half an hour or more to reach its peak
// (a build, a test suite), so runs admitted while a host looks free all grow later, at once. The
// limits every run is held to (fitsLimits) then find out too late. With Limits.HeavyStartChecks a
// heavy start is therefore also held to three checks here; without, which is the default, the queue
// only logs which starts they would have held (logUnheld). A scheduled run, a light run and a run
// measured light are not heavy: they never wait at these checks, nor behind a run that waits at
// them.

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/scheduler"
)

// runWaitsSQL names runs that can give back their place. A declaration alone
// never suffices. Check idleWaiterSQL in the same snapshot. Runs allowed to
// wake without queueing retain their place. Claims are normalized names
// (DeliverableKey) held for the life of the run. Keep a deploy holder
// reachable unless it yielded to another live run that may need the place.
const runWaitsSQL = `(r.runtime = 'paseo' AND r.schedule_id IS NULL AND NOT r.started_by_hand
 AND r.priority <> 'immediate' AND (
   (r.status = 'running' AND NOT ` + notWaitingOnLiveRun + `)
   OR ((r.status = 'stalled' OR (r.status = 'running' AND r.paused_at IS NOT NULL))
     AND NOT EXISTS (SELECT 1 FROM workflow_run_claims c WHERE c.run_id = r.id
       AND c.deliverable NOT LIKE '%://%' AND c.deliverable ~ '(^|[- ])deploy$'))))`

const freshOrchestratorSQL = `SELECT 1 FROM hosts h JOIN agents o ON o.host=h.name AND o.id=r.orchestrator_id
 WHERE h.name=r.host AND h.connected AND h.status_error='' AND h.stream_id IS NOT NULL
 AND h.last_seen>clock.at-interval '1 minute' AND h.report_received_at>clock.at-interval '1 minute'`

// Closed and error are stopped turns, just as for a worker. The watchdog
// still recovers a lost orchestrator, taking room before it starts a turn.
const idleWaiterSQL = `(r.pending_command IS NULL AND r.start_retry_at IS NULL AND NOT r.start_retry_queued
 AND r.orchestrator_id <> '' AND EXISTS (` + freshOrchestratorSQL + `
 AND (r.dequeued_at IS NULL OR h.report_received_at>r.dequeued_at)
 AND o.status IN ('idle','closed','error'))
 AND NOT ` + runWorkSQL + `)`

// A queued wake leaves the agents in place. If one begins work by itself,
// count it even before the queue delivers the saved prompt.
const queuedWorkSQL = `(r.status='queued' AND r.resume_queued_at IS NOT NULL AND r.park_command IS NULL
 AND r.runtime='paseo' AND ` + runWorkSQL + `)`

// Use the same membership for capacity, delivery and transcript chats.
// Include recorded agents across a missing parent, as well as descendants
// reported before capture. UNION terminates even on a parent cycle.
const runMembersSQL = `WITH RECURSIVE members(id) AS (
   (SELECT r.orchestrator_id UNION SELECT r.project_agent_id WHERE r.project_agent_id<>''
    UNION SELECT agent_id FROM workflow_run_agents WHERE run_id=r.id AND host=r.host AND container_id=''
    UNION SELECT id FROM agents WHERE host=r.host AND workspace_id=nullif(r.workspace_id,''))
   UNION SELECT a.id FROM agents a JOIN members p ON a.parent_id=p.id WHERE a.host=r.host
 )`

const workOrRecentSendSQL = `EXISTS (
 ` + runMembersSQL + `
 SELECT 1 FROM agents a JOIN members m ON m.id=a.id WHERE a.host=r.host
   AND (a.waiting_on>0 OR a.status NOT IN ('idle','closed','error') OR a.attention_reason='permission')
 UNION ALL SELECT 1 FROM permission_resolutions p JOIN members m ON m.id=p.agent_id
   WHERE p.host=r.host AND p.status IN ('pending','error','stuck') AND p.cleared_at IS NULL
 UNION ALL SELECT 1 FROM agent_interruptions i WHERE i.host=r.host
   AND (i.status='waiting' OR (i.command_id IS NOT NULL AND i.acted_at >=
     (SELECT report_received_at FROM hosts WHERE name=r.host)))
   AND (i.run_id=r.id OR i.agent_id IN (SELECT id FROM members))
 UNION ALL SELECT 1 FROM commands c WHERE c.host=r.host AND c.status IN ('queued','sent','running')
   AND NOT EXISTS (SELECT 1 FROM workflow_run_held_commands h WHERE h.command_id=c.id)
   AND c.expires_at>clock.at AND (c.args->>'agentId' IN (SELECT id FROM members)
     OR c.args->>'workspaceId'=nullif(r.workspace_id,'') OR c.args->>'runId'=r.id::text)
 UNION ALL SELECT 1 FROM agent_minutes m WHERE m.host=r.host AND m.waits_for_tests
   AND m.minute=(SELECT max(minute) FROM host_minutes WHERE host=r.host)
   AND m.agent_id IN (SELECT id FROM members)
 UNION ALL (SELECT 1 FROM commands sent WHERE sent.host=r.host AND sent.kind IN ('send_message','continue_email')
   AND (sent.sent_at IS NOT NULL OR sent.status='succeeded')
   AND sent.finished_at >= (SELECT report_received_at FROM hosts WHERE name=r.host)
   AND sent.args->>'agentId' IN (SELECT id FROM members)`

// Only one send since the report is needed. Look back from the newest
// using commands_recent_sends instead of scanning the host's history.
const newestSendSQL = ` ORDER BY sent.finished_at DESC LIMIT 1))`

// Every completed send keeps the place until another report. A failed
// delivery is not enough evidence to send a new wake without admission.
const runWorkSQL = workOrRecentSendSQL + newestSendSQL
const knownWorkSQL = workOrRecentSendSQL + ` AND sent.status='succeeded'` + newestSendSQL

const releasedSQL = `CASE WHEN ` + runWaitsSQL + ` THEN ` + idleWaiterSQL + ` ELSE false END`

// heavy says whether starting k is held to the checks here.
func (c *capacity) heavy(k candidate) bool {
	return !k.Scheduled && k.Memory > max(c.limits.LightRunMaxBytes, finderMemory) && !c.light(k.Workflow)
}

// heavyWait says why heavy start k waits though it fits the limits every run is held to, or "".
// With alone, it counts only the runs that came before k (see fits).
//
//   - The host is short of memory now (shortOfMemory).
//   - Another heavy run has started and no minute shows it yet, unless every run could be at its
//     peak at once with memory to spare: then there is nothing a minute could still show.
//   - The HeavyMemPeaks largest peaks to come do not fit beside its own. A run's peak counts until
//     the run ends, for as long as it is one of them. Measured, the memory of all the runs going
//     grows about as much in a quarter of an hour with many runs going as with a few: the two
//     largest peaks nearly always cover it, the largest alone only two times in three. Every run's
//     peak at once would keep far more than ever comes, and leave a calm host half empty.
//
// With no run going none of them holds it: whatever the host is short of, no run here will free it.
func (c *capacity) heavyWait(k candidate, alone bool) string {
	l, m := c.limits, c.m
	if c.open || m.MemTotal <= 0 || !c.heavy(k) {
		return ""
	}
	p := c.project(k, alone)
	if p.active == 0 {
		return ""
	}
	if c.short {
		return fmt.Sprintf("short of memory (programs have been waiting for it, or swap has grown fast), so no heavy run starts until %d minutes pass without that",
			pressureClear)
	}
	every := p.kHeadroom - p.kStart
	for _, peak := range p.peaks {
		every += peak
	}
	used := max(p.used, 0) + p.starts
	if l.SpaceHeavyStarts && l.MemPct > 0 && 100*(used+every)/float64(m.MemTotal) >= l.MemPct {
		for _, r := range c.runs {
			if r.ID != k.ID && r.Starting && r.Estimate > max(l.LightRunMaxBytes, finderMemory) && !(alone && !r.before(k)) {
				return "another heavy run has just started, and heavy runs start one at a time, each once a minute's measurement shows the one before it"
			}
		}
	}
	if l.MemPeaks <= 0 || l.MemPeakPct <= 0 || l.HeavyMemPeaks <= l.MemPeaks {
		return ""
	}
	n := min(l.HeavyMemPeaks, len(p.peaks))
	p.othersPeak, p.counted = 0, n
	for _, peak := range p.peaks[:n] {
		p.othersPeak += peak
	}
	ceiling := float64(max(m.MemCeiling, m.MemTotal))
	if pct := 100 * (used + p.peak()) / ceiling; pct >= l.MemPeakPct {
		return fmt.Sprintf("memory %.0f%% used now, %s %s (queues at %.0f%%)", 100*max(p.used, 0)/ceiling, about(pct), peaksWords(n), l.MemPeakPct) +
			c.memoryNeeds(k, p)
	}
	return ""
}

// logUnheld logs that k starts only because the checks of heavy starts are off, and why they would
// have held it.
func (e *Engine) logUnheld(c *capacity, k candidate) {
	if c.limits.HeavyStartChecks {
		return
	}
	if why := c.heavyWait(k, false); why != "" {
		e.logAdmission(c.host, k.ID, "would_hold", why, c.overrides.logSummary())
	}
}

// holdsFor says whether the queue holds k for q ahead of it: q would have room but for the runs
// that came after it. A run that only the checks of heavy starts keep waiting holds only those.
func (c *capacity) holdsFor(q, k candidate) bool {
	return c.fits(q, true) == "" && (c.heavy(k) || c.holdsEvery(q))
}

// holdsEvery says whether q waits for room by the limits every run is held to.
func (c *capacity) holdsEvery(q candidate) bool {
	why, _ := c.fitsLimits(q, false)
	return why != ""
}

const (
	pressureWindow  = 5 * time.Minute  // what the last minutes are judged over
	pressureMinutes = 2                // of them short of memory: the host is
	pressureClear   = 5                // minutes in a row without it: no longer
	pressureHistory = 30 * time.Minute // how far back the judgement starts
)

// recentMinute is what one of a host's last minutes says of its memory and its processors.
type recentMinute struct {
	At                               time.Time
	Pressure                         *float64 // host_minutes.psi_mem_some; nil where the host has none (macOS)
	SwapUsed, MemTotal, MemAvailable int64
	BuildMem, RunningBuildMem        int64
	CPUPressure                      *float64 // host_minutes.psi_cpu_some; nil where the host has none
	CPU, CPUMax                      *float64 // busy %, on average and at the busiest reading
	CPUs                             int
	Load1                            float64
	Complete                         bool // fleet.CompleteMinute
}

// shortOfMemory says whether a host whose newest minutes are ms, oldest first, is short of memory.
//
// Swap in use is no sign of it: pages swapped out hours ago stay out while the host is calm. What
// tells is swap growing fast, or programs waiting for memory. A single minute of either also comes
// in a calm hour, so it takes two within five minutes, and then five minutes without one to end, so
// that the queue does not open and close with every reading.
//
// Programs also wait for memory at the limit of their own container, which the host's reading counts
// too: with over a quarter of its memory free, the host is not the one that lacks it.
func (l Limits) shortOfMemory(ms []recentMinute) bool {
	var tight []time.Time
	short := false
	for i, m := range ms {
		if l.PressurePct > 0 && m.Pressure != nil && *m.Pressure >= l.PressurePct && m.MemAvailable <= m.MemTotal/4 ||
			l.SwapGrowthPct > 0 && swapGrowth(ms[:i+1]) >= l.SwapGrowthPct {
			tight = append(tight, m.At)
		}
		for len(tight) > 0 && m.At.Sub(tight[0]) >= pressureClear*time.Minute {
			tight = tight[1:]
		}
		short = len(tight) >= pressureMinutes || short && len(tight) > 0
	}
	return short
}

// swapGrowth is how much swap in use has grown within pressureWindow at the last of ms, in % of the
// host's memory.
func swapGrowth(ms []recentMinute) float64 {
	if len(ms) == 0 || ms[len(ms)-1].MemTotal <= 0 {
		return 0
	}
	m := ms[len(ms)-1]
	low := m.SwapUsed
	for j := len(ms) - 2; j >= 0 && m.At.Sub(ms[j].At) <= pressureWindow; j-- {
		low = min(low, ms[j].SwapUsed)
	}
	return 100 * float64(m.SwapUsed-low) / float64(m.MemTotal)
}

// loadRecentMinutes reads host's minutes after since, up to newest, oldest first.
func loadRecentMinutes(ctx context.Context, tx pgx.Tx, host string, since, newest time.Time) ([]recentMinute, error) {
	rows, err := tx.Query(ctx, `SELECT minute, psi_mem_some, coalesce(swap_used_max, 0), mem_total, mem_available_min, psi_cpu_some, cpu_avg_pct, cpu_max_pct, cpus, load1, `+fleet.CompleteMinute+`, b.total, b.running
		FROM host_minutes m CROSS JOIN LATERAL (`+scheduler.BuildMemorySQL+`) b
		WHERE host = $1 AND minute > $2 AND minute <= $3 ORDER BY minute`, host, since, newest)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (recentMinute, error) {
		var m recentMinute
		return m, row.Scan(&m.At, &m.Pressure, &m.SwapUsed, &m.MemTotal, &m.MemAvailable, &m.CPUPressure, &m.CPU, &m.CPUMax, &m.CPUs, &m.Load1, &m.Complete, &m.BuildMem, &m.RunningBuildMem)
	})
}
