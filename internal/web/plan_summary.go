package web

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/plans/forecast"
)

type planSummary struct {
	Subscriptions                  []subscription
	Amount, Used, Left, Rates      string
	Missing, Read, Unknown, Usable int
	Verdicts                       []planLine
	// Warnings ask for something to be done. Notes don't.
	Split, Warnings, Notes []string
}

type planLine struct {
	Text string
	Warn bool
}

func providerName(id string) string {
	if name := providerNames[id]; name != "" {
		return name
	}
	return id
}

// The database emits a fixed two-place decimal. Add integer hundredths
// within a currency, without exchange rates or binary rounding.
func monthlyTotal(list []subscription) (string, int) {
	totals := map[string]int64{}
	missing := 0
	for _, s := range list {
		whole, fraction, _ := strings.Cut(s.Monthly, ".")
		cents, err := strconv.ParseInt(whole+(fraction + "00")[:2], 10, 64)
		if whole == "" || err != nil {
			missing++
			continue
		}
		totals[s.Currency] += cents
	}
	if len(totals) == 0 {
		return "Unknown", missing
	}
	var parts []string
	for _, code := range slices.Sorted(maps.Keys(totals)) {
		n := totals[code]
		prefix := code + " "
		if code == "USD" {
			prefix = "$"
		}
		part := prefix + strconv.FormatInt(n/100, 10)
		if n%100 != 0 {
			part += fmt.Sprintf(".%02d", n%100)
		}
		parts = append(parts, part)
	}
	amount := strings.Join(parts, " + ")
	if missing > 0 {
		amount = "At least " + amount
	}
	return amount, missing
}

func summarize(now time.Time, list []subscription, cards []planCard, hist []fleet.Series) planSummary {
	s := planSummary{Subscriptions: list, Used: "Unknown", Usable: forecast.Usable}
	s.Amount, s.Missing = monthlyTotal(list)
	type key struct{ provider, login string }
	plans := map[key]fleet.Plan{}
	for _, c := range cards {
		if len(c.Windows) > 0 {
			plans[key{c.Provider, c.Account}] = c.Plan
		}
	}
	history := map[key][]forecast.Reading{}
	for _, h := range hist {
		if h.Window == "7d" {
			history[key{h.Provider, h.Account}] = h.Weekly
		}
	}
	byProvider := map[string][]subscription{}
	var sum float64
	var meters []forecast.Meter
	groupOnly := 0
	for _, sub := range list {
		byProvider[sub.Provider] = append(byProvider[sub.Provider], sub)
		k := key{sub.Provider, sub.Login}
		var main, group bool
		plan := plans[k]
		warnAt := 90.0
		if plan.LimitPct != nil {
			warnAt = float64(*plan.LimitPct) * 0.9
		}
		for _, w := range plan.Windows {
			if w.ID == "7d" {
				main = true
			}
			if strings.HasSuffix(w.ID, "/7d") {
				group = true
			}
			if w.Stale || w.Elapsed || w.RemainingPct == nil || math.IsNaN(w.UsedPct) || w.UsedPct < 0 || w.UsedPct > 100 ||
				(!w.ResetsAt.IsZero() && !w.ResetsAt.After(now)) {
				continue
			}
			switch {
			case w.ID == "7d":
				if forecast.PendingDrop(history[k]) {
					continue
				}
				sum += w.UsedPct
				s.Read++
				meters = append(meters, forecast.Meter{Provider: sub.Provider, Supply: forecast.Supply{Used: w.UsedPct, Reset: w.ResetsAt, LimitPct: plan.LimitPct}, History: history[k]})
			case strings.HasSuffix(w.ID, "/7d") && w.UsedPct >= warnAt:
				msg := fmt.Sprintf("%s left this week", pct(*w.RemainingPct))
				if plan.LimitPct != nil {
					msg = fmt.Sprintf("%s used against a %d%% limit", pct(w.UsedPct), *plan.LimitPct)
				}
				s.Warnings = append(s.Warnings, fmt.Sprintf("%s · %s on %s has %s.", providerName(sub.Provider), strings.TrimSuffix(w.ID, "/7d"), sub.Login, msg))
			}
		}
		if !main && group {
			groupOnly++
			if note := providerName(sub.Provider) + " reports separate weekly groups only."; !slices.Contains(s.Notes, note) {
				s.Notes = append(s.Notes, note)
			}
		}
	}
	for _, provider := range slices.Sorted(maps.Keys(byProvider)) {
		amount, missing := monthlyTotal(byProvider[provider])
		text := providerName(provider) + " · " + amount
		if missing > 0 {
			text += fmt.Sprintf(" (%d missing)", missing)
		}
		s.Split = append(s.Split, text)
	}
	s.Unknown = len(list) - s.Read
	if s.Read > 0 {
		s.Used, s.Left, _ = meterPercents(100-sum/float64(s.Read), 10)
	}
	f := forecast.Forecast(now, meters)
	if s.Unknown > groupOnly {
		f.Ready = false
		f.Needed = nil
	}
	if f.Ready {
		s.Rates = fmt.Sprintf("24h pace %.1f · 7d pace %.1f points/day", f.DayRate, f.WeekRate)
	}
	s.Verdicts = planVerdict(f)
	for _, provider := range f.Early {
		if slices.Contains(f.Needed, provider) {
			s.Warnings = append(s.Warnings, providerName(provider)+" needed an early refill to cover this week’s usage.")
		} else {
			s.Notes = append(s.Notes, providerName(provider)+" refilled early this week.")
		}
	}
	return s
}

// planVerdict gives each provider that needs plans or runs out a line of its
// own. Only one that needs plans is a warning.
func planVerdict(f forecast.Outlook) []planLine {
	if !f.Ready {
		return []planLine{{Text: "Not enough recent data to forecast the next 7 days."}}
	}
	if len(f.Tight) == 0 {
		return []planLine{{Text: "Enough for the next 7 days at both rates."}}
	}
	var lines []planLine
	for _, n := range f.Tight {
		lines = append(lines, planLine{Text: providerName(n.Provider) + " " + weekNeed(n) + " " + runOut(n), Warn: n.Fast.Extra > 0})
	}
	return lines
}

func weekNeed(n forecast.Need) string {
	slow, fast := n.Slow.Extra, n.Fast.Extra
	if fast == 0 {
		return "has enough for the week, so no extra plan is needed."
	}
	count := strconv.Itoa(fast)
	if slow > 0 && slow < fast {
		count = fmt.Sprintf("%d–%d", slow, fast)
	}
	plans := count + " more plans"
	if fast == 1 {
		plans = "1 more plan"
	}
	if slow == 0 {
		text := "fits the slower pace over the week, but needs " + plans + " at the faster one"
		if n.Fast.Short == 0 {
			text += ", which uses more than its plans refill each week"
		}
		return text + "."
	}
	// Balances can cover the next 7 days at a pace the refills can't sustain.
	if n.Slow.Short == 0 {
		return "uses more than its plans refill each week and needs " + plans + " to keep up."
	}
	return "needs " + plans + " to keep going all week."
}

func runOut(n forecast.Need) string {
	slow, fast := n.Slow.Gap, n.Fast.Gap
	refill := func(d time.Duration) string {
		if text := inDuration(d); text != "now" {
			return text
		}
		return "in under a minute"
	}
	at := func(g forecast.Gap) string {
		return "it runs out " + inDuration(g.After) + ", then refills " + refill(g.Refill) + "."
	}
	first, last := inDuration(fast.After), inDuration(slow.After)
	switch {
	case fast.Short == 0:
		pace := "this pace"
		if n.Slow.Extra == 0 {
			pace = "the faster pace"
		}
		return "What is left covers the next 7 days, but " + pace + " cannot be kept up after that. The next refill is " + refill(n.Refill) + "."
	case first == "now":
		return "It is out now and refills " + refill(fast.Refill) + "."
	case slow.Short == 0 && n.Slow.Extra > 0:
		return "At the faster pace " + at(fast) + " At the slower pace what is left covers the next 7 days, but that pace cannot be kept up after that."
	case slow.Short == 0:
		return "At the faster pace " + at(fast) + " At the slower pace it lasts the next 7 days."
	case slow.Refill != fast.Refill:
		return "At the faster pace " + at(fast) + " At the slower pace " + at(slow)
	case first != last:
		first += " to " + strings.TrimPrefix(last, "in ")
	}
	return "It runs out " + first + ", then refills " + refill(fast.Refill) + "."
}
