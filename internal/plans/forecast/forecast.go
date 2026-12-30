// Package forecast projects the main weekly quota in percentage points.
package forecast

import (
	"math"
	"slices"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/subbroker"
)

const (
	Usable = 100 - subbroker.ReservePct
	day    = 24 * time.Hour
	Week   = 7 * day
)

type Reading = fleet.WeeklyReading

type Supply struct {
	Used  float64
	Reset time.Time
}

type Meter struct {
	Provider string
	Supply
	History []Reading
}

type Gap struct {
	Provider      string
	After, Refill time.Duration
	Short         float64
}

type Outlook struct {
	DayRate, WeekRate float64
	Ready             bool
	Slow, Fast        Gap
	Early, Needed     []string
}

type event struct {
	at     time.Time
	amount float64
}

type pace struct {
	Day, Week         float64
	Early, Incomplete bool
	start, firstEarly time.Time
	initial           Supply
	demand            []event
}

// PendingDrop reports a possible refill without enough observations to
// use the new balance. A short burst can repeat the same bad response.
func PendingDrop(rows []Reading) bool {
	if len(rows) < 2 {
		return false
	}
	r := rows[len(rows)-1]
	prev := rows[len(rows)-2]
	return prev.Used-r.Used >= 5 && prev.Reset.After(r.First) && (r.Count < 2 || r.Last.Sub(r.First) < 15*time.Minute)
}

// Use the running high within each uninterrupted climb. A late response
// cannot spend a point a second time. Only start a new climb after a
// substantial fall confirmed by another observation below the old level.
func measure(rows []Reading, now time.Time) pace {
	var p pace
	var high float64
	var reset, last time.Time
	for i, r := range rows {
		if r.Last.Before(now.Add(-Week)) || r.First.After(now) {
			continue
		}
		if math.IsNaN(r.Used) || r.Used < 0 || r.Used > 100 || r.Last.Before(r.First) {
			p.Incomplete = true
			continue
		}
		if p.start.IsZero() {
			p.start = r.First
			p.initial = Supply{r.Used, r.Reset}
			high, reset, last = r.Used, r.Reset, r.Last
			continue
		}
		if r.First.Sub(last) > 8*time.Hour {
			p.Incomplete = true
		}
		last = r.Last
		scheduled := !reset.IsZero() && !r.First.Before(reset)
		if !scheduled && r.Used < high {
			if high-r.Used < 5 {
				continue
			}
			if i+1 < len(rows) && rows[i+1].Used > high-3 {
				continue
			}
			if i+1 == len(rows) && PendingDrop(rows) {
				p.Incomplete = true
				continue
			}
			if reset.IsZero() {
				p.Incomplete = true
			} else {
				p.Early = true
				if p.firstEarly.IsZero() {
					p.firstEarly = r.First
				}
			}
			// A partial refill need not have gone to zero. The first
			// lower level is a baseline, just as for a new login.
			high = r.Used
		}
		if scheduled {
			high = 0
		}
		delta := r.Used - high
		high, reset = r.Used, r.Reset
		if delta > 0 {
			p.Week += delta
			if r.First.After(now.Add(-day)) {
				p.Day += delta
			}
			p.demand = append(p.demand, event{r.First, delta})
		}
	}
	if p.start.IsZero() || now.Sub(last) > time.Hour {
		p.Incomplete = true
	}
	return p
}

// Replay observed demand with only the original scheduled refills. A
// login joins with its observed balance, never a fictitious full week.
func neededRefill(ps []pace) bool {
	var events []event
	var first time.Time
	for _, p := range ps {
		if p.Early && (first.IsZero() || p.firstEarly.Before(first)) {
			first = p.firstEarly
		}
		events = append(events, p.demand...)
	}
	if first.IsZero() {
		return false
	}
	slices.SortFunc(events, func(a, b event) int { return a.at.Compare(b.at) })
	var pool []Supply
	pending := slices.Clone(ps)
	for _, e := range events {
		waiting := pending[:0]
		for _, p := range pending {
			if p.start.After(e.at) {
				waiting = append(waiting, p)
				continue
			}
			pool = append(pool, p.initial)
		}
		pending = waiting
		for i, s := range pool {
			if !s.Reset.IsZero() && !s.Reset.After(e.at) {
				pool[i] = Supply{Reset: s.Reset.Add(Week)}
			}
		}
		sortByReset(pool)
		if consume(pool, e.amount) > 1e-6 && e.at.After(first) {
			return true
		}
	}
	return false
}

func sortByReset(pool []Supply) {
	slices.SortFunc(pool, func(a, b Supply) int { return a.Reset.Compare(b.Reset) })
}

// Use the soonest-expiring points first, discarding any left at reset.
func consume(pool []Supply, demand float64) float64 {
	for i, s := range pool {
		used := min(demand, max(0, Usable-s.Used))
		pool[i].Used += used
		demand -= used
	}
	return demand
}

// Find the first uncovered interval in the coming week. After the last
// reset, a gap lasts until the earliest login resets a second time.
func project(now time.Time, pool []Supply, rate float64) Gap {
	if rate <= 0 || len(pool) == 0 {
		return Gap{}
	}
	sortByReset(pool)
	start := now
	next := pool[0].Reset.Add(Week)
	for i := 0; i <= len(pool); i++ {
		end := next
		if i < len(pool) {
			end = pool[0].Reset
		}
		hours := end.Sub(start).Hours()
		short := consume(pool, hours*rate/24)
		if short > 1e-6 {
			after := end.Sub(now) - time.Duration(math.Round(short/rate*float64(day)))
			if after < Week {
				return Gap{After: after, Refill: end.Sub(now), Short: short}
			}
			break
		}
		if i < len(pool) {
			pool[0] = Supply{Reset: end.Add(Week)}
			sortByReset(pool)
		}
		start = end
	}
	return Gap{}
}

// Forecast keeps the provider mix of the last day at both observed
// overall rates. A new login contributes only changes since its first read.
func Forecast(now time.Time, meters []Meter) Outlook {
	var out Outlook
	groups := map[string][]pace{}
	pools := map[string][]Supply{}
	var daily, weekly float64
	incomplete := false
	for _, m := range meters {
		if n := len(m.History); n > 0 {
			last := m.History[n-1]
			if last.Used != m.Used || !last.Reset.Equal(m.Reset) {
				return Outlook{}
			}
		}
		p := measure(m.History, now)
		groups[m.Provider] = append(groups[m.Provider], p)
		pools[m.Provider] = append(pools[m.Provider], m.Supply)
		daily += p.Day
		weekly += p.Week / 7
		incomplete = incomplete || p.Incomplete || !m.Reset.After(now) || m.Reset.After(now.Add(Week))
	}
	rates := map[string]float64{}
	for provider, ps := range groups {
		var early, covered bool
		for _, p := range ps {
			early = early || p.Early
			covered = covered || (!p.start.IsZero() && now.Sub(p.start) >= Week-8*time.Hour)
			rates[provider] += p.Day
		}
		incomplete = incomplete || !covered
		if early {
			out.Early = append(out.Early, provider)
			if neededRefill(ps) {
				out.Needed = append(out.Needed, provider)
			}
		}
	}
	slices.Sort(out.Early)
	slices.Sort(out.Needed)
	if incomplete || daily < 1 {
		return out
	}
	out.Ready = true
	out.DayRate, out.WeekRate = daily, weekly
	first := func(total float64) Gap {
		var earliest Gap
		for provider, pool := range pools {
			gap := project(now, slices.Clone(pool), total*rates[provider]/daily)
			if gap.Short > 0 && (earliest.Short == 0 || gap.After < earliest.After || (gap.After == earliest.After && provider < earliest.Provider)) {
				earliest = gap
				earliest.Provider = provider
			}
		}
		return earliest
	}
	out.Slow = first(min(weekly, daily))
	out.Fast = first(max(weekly, daily))
	return out
}
