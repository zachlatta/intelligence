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
)

// runWaitsSQL is true of a running run (alias r) that waits on another live run of its account
// (status --waiting-on <run id>). It has nothing to do until Intelligence wakes it, which takes it
// through the queue again (wakeRun), so it keeps no room for its peak meanwhile. Its agents stay as
// they are: something of theirs may still run in the background, and parking would stop it. What
// memory they do use is in the host's minute, and counts.
const runWaitsSQL = `(r.status = '` + Running + `' AND r.runtime = '` + RuntimePaseo + `' AND NOT ` + notWaitingOnLiveRun + `)`

// heavy says whether starting k is held to the checks here.
func (c *capacity) heavy(k candidate) bool {
	cores, measured := c.cores[k.Workflow]
	return !k.Scheduled && k.Memory > max(c.limits.LightRunMaxBytes, finderMemory) && !(measured && cores <= lightCores)
}

// heavyWait says why heavy start k waits though it fits the limits every run is held to, or "".
// With alone, it counts only the runs that came before k (see fits).
//
//   - The host is short of memory now (memoryShort).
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

// memoryMinute is what one of a host's minutes says of its memory.
type memoryMinute struct {
	At                 time.Time
	Pressure           *float64 // host_minutes.psi_mem_some; nil where the host has none (macOS)
	SwapUsed, MemTotal int64
}

// shortOfMemory says whether a host whose newest minutes are ms, oldest first, is short of memory.
//
// Swap in use is no sign of it: pages swapped out hours ago stay out while the host is calm. What
// tells is swap growing fast, or programs waiting for memory. A single minute of either also comes
// in a calm hour, so it takes two within five minutes, and then five minutes without one to end, so
// that the queue does not open and close with every reading.
func (l Limits) shortOfMemory(ms []memoryMinute) bool {
	var tight []time.Time
	short := false
	for i, m := range ms {
		low := m.SwapUsed
		for j := i - 1; j >= 0 && m.At.Sub(ms[j].At) <= pressureWindow; j-- {
			low = min(low, ms[j].SwapUsed)
		}
		if l.PressurePct > 0 && m.Pressure != nil && *m.Pressure >= l.PressurePct ||
			l.SwapGrowthPct > 0 && m.MemTotal > 0 && 100*float64(m.SwapUsed-low)/float64(m.MemTotal) >= l.SwapGrowthPct {
			tight = append(tight, m.At)
		}
		for len(tight) > 0 && m.At.Sub(tight[0]) >= pressureClear*time.Minute {
			tight = tight[1:]
		}
		short = len(tight) >= pressureMinutes || short && len(tight) > 0
	}
	return short
}

// memoryShort is shortOfMemory of host at its newest minute.
func memoryShort(ctx context.Context, tx pgx.Tx, host string, newest time.Time, l Limits) (bool, error) {
	if l.PressurePct <= 0 && l.SwapGrowthPct <= 0 {
		return false, nil
	}
	rows, err := tx.Query(ctx, `SELECT minute, psi_mem_some, coalesce(swap_used_max, 0), mem_total FROM host_minutes
		WHERE host = $1 AND minute > $2 AND minute <= $3 ORDER BY minute`, host, newest.Add(-pressureHistory), newest)
	if err != nil {
		return false, err
	}
	ms, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (memoryMinute, error) {
		var m memoryMinute
		return m, row.Scan(&m.At, &m.Pressure, &m.SwapUsed, &m.MemTotal)
	})
	return l.shortOfMemory(ms), err
}
