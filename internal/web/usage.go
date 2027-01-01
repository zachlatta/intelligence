package web

import (
	"bytes"
	_ "embed"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/plans/forecast"
	"github.com/zachlatta/intelligence/internal/subbroker"
	"github.com/zachlatta/intelligence/internal/usage"
)

//go:embed usage.html
var usageHTML string

//go:embed plan.html
var planHTML string

// datedPlan is a plan with the time its resets and ages are measured from (the "plan" template).
type datedPlan struct {
	Login fleet.Plan
	Now   time.Time
}

var usageFuncs = template.FuncMap{
	"deref":         derefTime,
	"hasProvider":   slices.Contains[[]string, string],
	"ago":           ago,
	"until":         until,
	"pct":           pct,
	"planMeter":     planMeter,
	"defaultLimit":  func() int { return forecast.Usable },
	"reserve":       func(limit *int) int { return 100 - *limit },
	"providerName":  providerName,
	"join":          strings.Join,
	"short":         short,
	"planAt":        func(now time.Time, p fleet.Plan) datedPlan { return datedPlan{Login: p, Now: now} },
	"list":          func(xs ...int) []int { return xs },
	"hostAuthClass": hostAuthClass,
	"hostAuthLabel": hostAuthLabel,
	"hostAuthTitle": hostAuthTitle,
}

var usageTmpl = template.Must(template.Must(template.New("usage").Funcs(localFuncs).Funcs(usageFuncs).Parse(usageHTML)).Parse(planHTML + layoutHTML + modelGroupsHTML + credentialsHTML))

// usagePage combines plan readings and weekly peaks with the account's saved
// logins, host settings and leases. Charts cover the last ?days= (default 7).
func usagePage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		days := 7
		if v := r.URL.Query().Get("days"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 365 {
				http.Error(w, "bad days: want 1 to 365", http.StatusBadRequest)
				return
			}
			days = n
		}
		now := cfg.Now()
		from := now.Add(-time.Duration(days) * 24 * time.Hour)
		ctx := r.Context()
		plans, planErr := v.reg.Plans(ctx)
		if planErr != nil {
			plans = fleet.PlansView{}
		}
		hist, histErr := v.reg.UsageHistory(ctx, from, now.Add(-forecast.Week))
		if histErr != nil {
			hist = nil
		}
		peaks, peakErr := v.reg.WeeklyPeaks(ctx, now.Add(-time.Duration(max(days, 56))*24*time.Hour))
		logins, loginErr := v.savedLogins(ctx)
		leases, leaseErr := v.liveLeases(ctx)
		hosts, hostErr := v.leaseHosts(ctx)
		cards := planCards(plans, logins, hist, peaks, from, now)
		subs, subErr := v.subscriptions(ctx)
		var page bytes.Buffer
		if err := usageTmpl.Execute(&page, map[string]any{
			"Version": cfg.Version, "Short": short(cfg.Version), "Now": now, "Days": days,
			"Cards": cards, "Problems": plans.Problems,
			"Summary": summarize(now, subs, cards, hist), "SummaryError": subErr != nil,
			"BrokerOff": cfg.SecretBox == nil,
			"Providers": credentialProviders(cfg, logins), "Leases": leases, "Hosts": hosts,
			"AllProviders": subbroker.Providers, "Names": providerNames,
			"PlanError": planErr != nil, "HistoryError": histErr != nil, "PeakError": peakErr != nil,
			"LoginError": loginErr != nil, "LeaseError": leaseErr != nil, "HostError": hostErr != nil,
		}); err != nil {
			http.Error(w, "Could not show plans.", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = page.WriteTo(w)
	}
}

type planCard struct {
	fleet.Plan
	Saved       *credLogin
	Chart       template.HTML
	Legend      []legend
	RecentPeaks []fleet.Cycle // the four newest weeks; the page folds the rest
	OlderPeaks  []fleet.Cycle
}

// usage_accounts and broker_provider_logins each enforce uniqueness on
// (provider, login) within the viewer. Only exact email IDs are shared.
// A label, slot, hashed account ID or "default" is not a broker identity.
func planCards(plans fleet.PlansView, logins []credLogin, hist []fleet.Series, peaks []fleet.Cycle, from, now time.Time) []planCard {
	type key struct{ provider, login string }
	matched := make(map[string]bool)
	saved := make(map[key]*credLogin)
	for i, l := range logins {
		if l.HasEmailID() {
			saved[key{l.Provider, l.Login}] = &logins[i]
		}
	}
	var cards []planCard
	for _, p := range plans.Plans {
		k := key{p.Provider, p.Account}
		c := planCard{Plan: p, Saved: saved[k]}
		if c.Saved != nil {
			matched[c.Saved.ID] = true
		}
		if c.Label == "" {
			c.Label = p.Account
		}
		var mine []fleet.Series
		for _, s := range hist {
			if s.Provider == p.Provider && s.Account == p.Account && len(s.Points) > 0 {
				mine = append(mine, s)
			}
		}
		if len(mine) > 0 {
			c.Chart = usageChart(mine, from, now)
			for i, s := range mine {
				c.Legend = append(c.Legend, legend{Window: s.Window, Color: chartColors[i%len(chartColors)]})
			}
		}
		var own []fleet.Cycle
		for _, pk := range peaks {
			if pk.Provider == p.Provider && pk.Account == p.Account {
				own = append(own, pk)
			}
		}
		c.RecentPeaks, c.OlderPeaks = own[:min(4, len(own))], own[min(4, len(own)):]
		cards = append(cards, c)
	}

	for i, l := range logins {
		if !matched[l.ID] {
			cards = append(cards, planCard{Plan: fleet.Plan{Provider: l.Provider, Account: l.Login, Label: l.Login, Plan: l.Plan, LimitPct: l.LimitPct}, Saved: &logins[i]})
		}
	}
	slices.SortStableFunc(cards, func(a, b planCard) int { return a.priority() - b.priority() })
	return cards
}

func (c planCard) priority() int {
	for _, h := range c.Hosts {
		if h.Status == "broken" || h.Status == "error" || h.Status == "expiring" {
			return 0
		}
	}
	if c.Saved != nil && c.Saved.Health != "ok" && c.Saved.Health != "disabled" {
		return 0
	}
	return 1
}

func usageAPI(reg *fleet.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := reg.Plans(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, v)
	}
}

type legend struct{ Window, Color string }

var chartColors = []string{"#78716c", "#d97706", "#3f8f5f", "#b4536a", "#5b7db8", "#a8a29e"}

// The chart's geometry: the plot is plotW by plotH at (chartLeft, chartTop), in a 640x150 host.
const (
	chartLeft, chartTop = 40.0, 10.0
	plotW, plotH        = 600.0, 120.0
)

// usageChart draws each series' used % from from to to: 0% at the bottom, 100% at the top.
func usageChart(series []fleet.Series, from, to time.Time) template.HTML {
	return valueChart(series, from, to, 100, func(v float64) string { return fmt.Sprintf("%.0f%%", v) }, labelAt(from, "day"), labelText("now"))
}

// valueChart draws each series from from to to, 0 at the bottom and top at the top, the axis
// labelled by label, its start by fromLabel and its end by toLabel.
func valueChart(series []fleet.Series, from, to time.Time, top float64, label func(float64) string, fromLabel, toLabel chartLabel) template.HTML {
	span := to.Sub(from).Seconds()
	if span <= 0 {
		span = 1
	}
	if top <= 0 {
		top = 1
	}
	x := func(t time.Time) float64 {
		f := math.Max(0, math.Min(1, t.Sub(from).Seconds()/span))
		return chartLeft + f*plotW
	}
	y := func(v float64) float64 {
		return chartTop + plotH - math.Max(0, math.Min(top, v))/top*plotH
	}
	var b strings.Builder
	b.WriteString(`<svg class="chart" viewBox="0 0 640 150" role="img" aria-label="over time">`)
	for _, g := range []float64{0, top / 2, top} {
		fmt.Fprintf(&b, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" class="grid"/><text x="%.1f" y="%.1f" class="axis" text-anchor="end">%s</text>`,
			chartLeft, chartLeft+plotW, y(g), y(g), chartLeft-4, y(g)+4, template.HTMLEscapeString(label(g)))
	}
	fromAttrs, fromText := fromLabel.svg()
	toAttrs, toText := toLabel.svg()
	fmt.Fprintf(&b, `<text x="%.1f" y="146" class="axis"%s>%s</text><text x="%.1f" y="146" class="axis" text-anchor="end"%s>%s</text>`,
		chartLeft, fromAttrs, fromText, chartLeft+plotW, toAttrs, toText)
	for i, s := range series {
		pts := make([]string, 0, len(s.Points))
		for _, p := range s.Points {
			pts = append(pts, fmt.Sprintf("%.1f,%.1f", x(p.At), y(p.Used)))
		}
		fmt.Fprintf(&b, `<polyline points="%s" fill="none" stroke="%s" stroke-width="1.5"><title>%s</title></polyline>`,
			strings.Join(pts, " "), chartColors[i%len(chartColors)], template.HTMLEscapeString(s.Window))
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// until says how long from now t is, to the minute: "in 3d 12h", "in 40m".
func until(now, t time.Time) string {
	return inDuration(t.Sub(now))
}

func inDuration(d time.Duration) string {
	d = d.Round(time.Minute)
	if d <= 0 {
		return "now"
	}
	days, hours, mins := int(d.Hours())/24, int(d.Hours())%24, int(d.Minutes())%60
	switch {
	case days > 0:
		return fmt.Sprintf("in %dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("in %dh %dm", hours, mins)
	}
	return fmt.Sprintf("in %dm", mins)
}

func pct(f float64) string {
	if f == math.Trunc(f) {
		return fmt.Sprintf("%.0f%%", f)
	}
	return fmt.Sprintf("%.1f%%", f)
}

type windowMeter struct {
	Class, Used, Left, Width, TimeLeft, Comparison, Forecast string
}

// Format both quota and time from the remaining percentage, just as the
// forecast compares them. Equal inputs must round alike, even at half steps.
func meterPercents(left, scale float64) (usedText, leftText, position string) {
	format := func(n float64) string { return strconv.FormatFloat(n/scale, 'f', -1, 64) + "%" }
	total := 100 * scale
	n := math.Round(total - left*scale)
	switch {
	case n == 0 && left < 100:
		return "<" + format(1), ">" + format(total-1), "100"
	case n == total && left > 0:
		return ">" + format(total-1), "<" + format(1), "0"
	}
	leftText = format(total - n)
	return format(n), leftText, strings.TrimSuffix(leftText, "%")
}

func planMeter(w fleet.PlanWindow, limit *int) windowMeter {
	if w.Elapsed || w.RemainingPct == nil {
		return windowMeter{Class: "unknown", Left: "reset, not read since", Width: "0"}
	}
	left := max(0, min(100, *w.RemainingPct))
	used := 100 - left
	usedText, leftText, width := meterPercents(left, 100)
	m := windowMeter{Class: "ok", Used: usedText, Left: leftText + " left", Width: width}
	available, capacity := left, 100.0
	if limit != nil {
		capacity = float64(*limit)
		available = left - (100 - capacity)
	}
	switch {
	case w.Stale:
		m.Class = "unknown"
		return m
	case limit != nil && available <= 0:
		m.Class, m.Forecast = "out", "Plan limit reached"
		return m
	case left == 0:
		m.Class, m.Forecast = "out", "Limit reached"
		return m
	case available <= capacity/5:
		m.Class = "low"
	}

	// usage_pace uses zero time left for rolling resets. Only a fixed window
	// gives us a start time to measure the average rate from.
	if w.Seconds <= 0 || w.ResetsAt.IsZero() || w.WindowLeftPct == nil || *w.WindowLeftPct <= 0 || *w.WindowLeftPct >= 100 {
		return m
	}
	// Compare the unrounded remaining percentages directly. Subtracting
	// time left from 100 can turn a fractional tie into a tiny overrun.
	timeLeft := *w.WindowLeftPct
	elapsed := 100 - timeLeft
	elapsedText, _, marker := meterPercents(timeLeft, 100)
	// Early in a long window, even a hundredth of a point can hide a gap.
	if left < timeLeft && usedText == elapsedText {
		m.Used, leftText, m.Width = meterPercents(left, 10000)
		m.Left = leftText + " left"
		elapsedText, _, marker = meterPercents(timeLeft, 10000)
	}
	m.TimeLeft = marker
	if left < timeLeft && m.Used == elapsedText {
		m.Comparison = m.Used + " used · slightly less time elapsed"
	} else {
		m.Comparison = fmt.Sprintf("%s used in %s of the window", m.Used, elapsedText)
	}

	// A first burst or a tiny reading is too little to extrapolate.
	if elapsed < 2 || used < 1 {
		return m
	}
	if available >= timeLeft*(capacity/100) {
		m.Class, m.Forecast = "ok", "Should last until reset"
		return m
	}
	// At the average rate so far, time to empty = time spent × quota left / quota used.
	window := float64(w.Seconds) * float64(time.Second)
	toEmpty := time.Duration(window * elapsed / 100 * available / used)
	toReset := time.Duration(window * timeLeft / 100)
	m.Class = "low"
	verb := "May run out"
	if limit != nil {
		verb = "May reach limit"
	}
	switch {
	case toReset-toEmpty < time.Minute || inDuration(toEmpty) == inDuration(toReset):
		m.Forecast = verb + " near reset"
	case toEmpty < time.Minute:
		m.Forecast = verb + " in under a minute"
	default:
		m.Forecast = verb + " " + inDuration(toEmpty)
	}
	return m
}

func hostAuthClass(h fleet.PlanHost) string {
	switch h.Status {
	case "broken":
		return "red"
	case "expiring", "error":
		return "orange"
	case "active":
		return "green"
	}
	return ""
}

func hostAuthLabel(now time.Time, h fleet.PlanHost) string {
	name := h.Host
	if h.Slot > 0 {
		name += fmt.Sprintf(" #%d", h.Slot)
	}
	switch h.Status {
	case "broken":
		return name + " · login broken"
	case "expiring":
		if !h.LoginExpiresAt.IsZero() {
			return name + " · ends " + until(now, h.LoginExpiresAt)
		}
		return name + " · expiring"
	case "error":
		return name + " · read error"
	case "stale":
		return name + " · stale"
	case "active":
		return name + " · active"
	case "standby":
		return name + " · standby"
	case "inactive":
		return name + " · inactive"
	default:
		return name + " · status unknown"
	}
}

func hostAuthTitle(now time.Time, h fleet.PlanHost) string {
	var parts []string
	if h.AuthSource != "" {
		switch h.AuthSource {
		case usage.AuthCswap:
			parts = append(parts, "via cswap")
		case usage.AuthClaudeCLI:
			parts = append(parts, "via claude CLI (no local meter)")
		case usage.AuthCodex:
			parts = append(parts, "via Codex auth")
		case usage.AuthAntigravity:
			parts = append(parts, "via Antigravity CLI")
		case usage.AuthMuse:
			parts = append(parts, "via Muse CLI")
		default:
			parts = append(parts, "via "+h.AuthSource)
		}
	}
	if !h.LoginExpiresAt.IsZero() {
		parts = append(parts, "sign-in ends "+until(now, h.LoginExpiresAt))
	}
	if !h.ReceivedAt.IsZero() {
		parts = append(parts, "reported "+ago(now, h.ReceivedAt))
	}
	if h.IncidentMessage != "" {
		parts = append(parts, h.IncidentMessage)
	} else if h.Error != "" {
		parts = append(parts, h.Error)
	}
	return strings.Join(parts, " · ")
}
