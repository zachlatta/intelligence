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
	Subscriptions                      []subscription
	Amount, Used, Left, Verdict, Rates string
	Missing, Read, Unknown, Usable     int
	Split, Warnings                    []string
	Short                              bool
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
	windows := map[key][]fleet.PlanWindow{}
	for _, c := range cards {
		if len(c.Windows) > 0 {
			windows[key{c.Provider, c.Account}] = c.Windows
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
		for _, w := range windows[k] {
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
				meters = append(meters, forecast.Meter{Provider: sub.Provider, Supply: forecast.Supply{Used: w.UsedPct, Reset: w.ResetsAt}, History: history[k]})
			case strings.HasSuffix(w.ID, "/7d") && w.UsedPct >= 90:
				s.Warnings = append(s.Warnings, fmt.Sprintf("%s · %s on %s has %s left this week.", providerName(sub.Provider), strings.TrimSuffix(w.ID, "/7d"), sub.Login, pct(*w.RemainingPct)))
			}
		}
		if !main && group {
			groupOnly++
			s.Warnings = append(s.Warnings, providerName(sub.Provider)+" reports separate weekly groups only.")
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
	s.Verdict = planVerdict(f)
	s.Short = f.Ready && f.Fast.Short > 0
	for _, provider := range f.Early {
		warning := providerName(provider) + " refilled early this week."
		if slices.Contains(f.Needed, provider) {
			warning = providerName(provider) + " needed an early refill to cover this week’s usage."
		}
		s.Warnings = append(s.Warnings, warning)
	}
	return s
}

func planVerdict(f forecast.Outlook) string {
	if !f.Ready {
		return "Not enough recent data to forecast the next 7 days."
	}
	if f.Fast.Short == 0 {
		return "Enough for the next 7 days at both rates."
	}
	span := func(d time.Duration) string {
		if d < time.Minute {
			return "now"
		}
		if d < time.Hour {
			return fmt.Sprintf("%dm", int(d.Minutes()))
		}
		return fmt.Sprintf("%.0fh", d.Hours())
	}
	between := func(a, b string) string {
		if a == b {
			return a
		}
		return a + "–" + b
	}
	describe := func(g, end forecast.Gap) string {
		when := "in " + between(span(g.After), span(end.After))
		if span(g.After) == "now" {
			when = "now"
		}
		points := func(n float64) string { return fmt.Sprintf("%.0f", max(1, n)) }
		short := between(points(end.Short), points(g.Short))
		unit := "points"
		if short == "1" {
			unit = "point"
		}
		refill := span(g.Refill)
		if refill == "now" {
			refill = "under a minute"
		}
		return fmt.Sprintf("%s runs out %s, about %s %s short until its refill in %s", providerName(g.Provider), when, short, unit, refill)
	}
	fast := describe(f.Fast, f.Fast)
	if f.Slow.Short == 0 {
		return fast + " at the faster pace, but the slower pace fits."
	}
	if f.Fast.Provider == f.Slow.Provider && f.Fast.Refill == f.Slow.Refill {
		return describe(f.Fast, f.Slow) + "."
	}
	return "At the faster pace " + fast + ", and at the slower pace " + describe(f.Slow, f.Slow) + "."
}
