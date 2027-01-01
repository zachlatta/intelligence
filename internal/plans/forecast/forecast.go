// Package forecast projects the main weekly quota in percentage points.
package forecast

import (
	"cmp"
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
	Used     float64
	Reset    time.Time
	LimitPct *int
}

func (s Supply) capacity() float64 {
	if s.LimitPct != nil {
		return float64(*s.LimitPct)
	}
	return Usable
}

type Meter struct {
	Provider string
	Supply
	History []Reading
}

type Gap struct {
	After, Refill time.Duration
	Short         float64
}

// Load is what one pace asks of a provider: its first gap in the coming
// week, if any, and how many more plans a whole week at that pace takes.
type Load struct {
	Gap
	Extra int
}

// Need is a provider that runs out or falls short at one of the two paces.
// Refill is its soonest one.
type Need struct {
	Provider   string
	Slow, Fast Load
	Refill     time.Duration
}

type Outlook struct {
	DayRate, WeekRate float64
	Ready             bool
	Tight             []Need // the first to run out comes first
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

const (
	largeChange      = 5
	confirmationSpan = 15 * time.Minute
)

// A lower level must persist for three runs. Allow one intervening
// high in the same cycle and up to two replies from an older cycle.
// At the end of the history use elapsed observation time instead.
func checkDrop(rows []Reading, high float64, reset time.Time) (confirmed, pending bool) {
	first := rows[0]
	low, rebounds, older := 0, 0, 0
	for _, r := range rows {
		if !reset.IsZero() && !r.First.Before(reset) {
			return false, false
		}
		if r.Reset.Before(first.Reset) {
			// If the previous deadline persists, the change itself
			// was transient. Don't look ahead to a later refill.
			older++
			if older > 2 {
				return false, false
			}
			continue
		}
		if r.Used <= high-3 {
			// Alternating replies can keep repeating the same low.
			// Start over at its last occurrence before the climb.
			if low == 1 && rebounds+older > 0 && r.Used == first.Used {
				return false, false
			}
			low++
			if low == 3 {
				return true, false
			}
		} else {
			rebounds++
			if rebounds == 2 {
				return false, false
			}
		}
	}
	if low != len(rows) {
		return false, false
	}
	last := rows[len(rows)-1]
	if (low >= 2 || first.Count >= 2) && last.Last.Sub(first.First) >= confirmationSpan {
		return true, false
	}
	return false, true
}

// PendingDrop reports a possible refill without enough observations to
// use the new balance, including a pair of low readings in quick succession.
func PendingDrop(rows []Reading) bool {
	for i := len(rows) - 1; i >= max(1, len(rows)-2); i-- {
		prev := rows[i-1]
		if prev.Used-rows[i].Used >= largeChange && prev.Reset.After(rows[i].First) {
			// Returning to the previous level after one spike doesn't
			// make the current balance suspect.
			if i > 1 && rows[i].Used >= rows[i-2].Used-1 && !sustained(prev) {
				continue
			}
			_, pending := checkDrop(rows[i:], prev.Used, prev.Reset)
			return pending
		}
	}
	return false
}

func sustained(r Reading) bool {
	return r.Count >= 2 && r.Last.Sub(r.First) >= confirmationSpan
}

// An isolated jump is not demand. A sustained run or a subsequent
// reading at the new level confirms it. Allow ordinary one-point jitter.
func checkRise(rows []Reading, high float64, reset time.Time) (confirmed, pending bool) {
	r := rows[0]
	if sustained(r) {
		return true, false
	}
	for _, next := range rows[1:] {
		if next.Reset.Before(reset) {
			continue
		}
		if !r.Reset.IsZero() && !next.First.Before(r.Reset) {
			break
		}
		if r.Used-high < largeChange && high-next.Used >= largeChange {
			// An ordinary step just before a refill.
			return true, false
		}
		return next.Used >= r.Used-1, false
	}
	large := r.Used-high >= largeChange
	return !large, large && len(rows) == 1
}

// Use the running high within each confirmed climb. Filter expired
// responses before looking ahead so they cannot corroborate a peak.
func measure(rows []Reading, now time.Time) pace {
	var p pace
	valid := make([]Reading, 0, len(rows))
	for _, r := range rows {
		if r.Last.Before(now.Add(-Week)) || r.First.After(now) {
			continue
		}
		if math.IsNaN(r.Used) || r.Used < 0 || r.Used > 100 || r.Last.Before(r.First) {
			p.Incomplete = true
			continue
		}
		if !r.Reset.IsZero() && !r.Reset.After(r.First) {
			continue
		}
		valid = append(valid, r)
	}
	var high float64
	var reset, last time.Time
	for i, r := range valid {
		if r.Reset.Before(reset) {
			// Forecast would otherwise use the obsolete balance as
			// the current supply, even though it isn't part of demand.
			if i == len(valid)-1 {
				p.Incomplete = true
			}
			continue
		}
		if p.start.IsZero() {
			p.start = r.First
			p.initial = Supply{Used: r.Used, Reset: r.Reset}
			high, reset, last = r.Used, r.Reset, r.Last
			continue
		}
		if r.First.Sub(last) > 8*time.Hour {
			p.Incomplete = true
		}
		last = r.Last
		scheduled := !reset.IsZero() && !r.First.Before(reset)
		if scheduled {
			high = 0
		} else if r.Used >= high && r.Reset.After(reset) && i+1 < len(valid) && valid[i+1].Reset.Before(r.Reset) {
			// A one-off deadline correction during a climb should
			// not invalidate the rest of the current cycle.
			r.Reset = reset
		}
		if r.Used-high > 1 {
			ok, pending := checkRise(valid[i:], high, reset)
			if !ok {
				p.Incomplete = p.Incomplete || pending
				continue
			}
		}
		if r.Used < high {
			if high-r.Used < largeChange {
				continue
			}
			ok, pending := checkDrop(valid[i:], high, reset)
			if !ok {
				p.Incomplete = p.Incomplete || pending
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
				pool[i].Used = 0
				pool[i].Reset = s.Reset.Add(Week)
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
		used := min(demand, max(0, s.capacity()-s.Used))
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
			pool[0].Used = 0
			pool[0].Reset = end.Add(Week)
			sortByReset(pool)
		}
		start = end
	}
	return Gap{}
}

// Each plan supplies its usable points once a week. The tolerance keeps
// binary rounding from adding a plan when the demand is a whole number.
func extraPlans(weekly, capacity float64) int {
	return max(0, int(math.Ceil((weekly-capacity)/Usable-1e-9)))
}

// Order by the faster pace, to the minute, as the page shows it. A provider
// that is short but doesn't run out this week comes last.
func compareNeeds(a, b Need) int {
	out := func(g Gap) time.Duration {
		if g.Short == 0 {
			return Week
		}
		return g.After.Round(time.Minute)
	}
	return cmp.Or(cmp.Compare(out(a.Fast.Gap), out(b.Fast.Gap)), cmp.Compare(out(a.Slow.Gap), out(b.Slow.Gap)), cmp.Compare(a.Provider, b.Provider))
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
		p.initial.LimitPct = m.LimitPct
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
	for provider, pool := range pools {
		var capacity float64
		for _, s := range pool {
			capacity += s.capacity()
		}
		load := func(total float64) Load {
			rate := total * rates[provider] / daily
			return Load{Gap: project(now, slices.Clone(pool), rate), Extra: extraPlans(rate*7, capacity)}
		}
		n := Need{Provider: provider, Slow: load(min(weekly, daily)), Fast: load(max(weekly, daily))}
		if n.Fast.Extra == 0 && n.Fast.Short == 0 {
			continue
		}
		n.Refill = slices.MinFunc(pool, func(a, b Supply) int { return a.Reset.Compare(b.Reset) }).Reset.Sub(now)
		out.Tight = append(out.Tight, n)
	}
	slices.SortFunc(out.Tight, compareNeeds)
	return out
}
