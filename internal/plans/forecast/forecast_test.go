package forecast

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/subbroker"
)

var forecastNow = time.Date(2031, 4, 5, 12, 0, 0, 0, time.UTC)

func series(values ...float64) []Reading {
	var out []Reading
	for i, n := range values {
		at := forecastNow.Add(time.Duration(i-len(values)+1) * time.Hour)
		out = append(out, Reading{First: at, Last: at, Used: n, Reset: forecastNow.Add(24 * time.Hour), Count: 1})
	}
	return out
}

func TestWeeklyConsumption(t *testing.T) {
	burst := series(70, 74, 0, 74, 76)
	burst[2].Count = 12
	burst[2].Last = burst[2].First.Add(time.Minute)
	if p := measure(burst, forecastNow); p.Early || p.Day != 6 {
		t.Errorf("short repeated glitch: %+v", p)
	}
	tail := series(70, 74, 0)
	if p := measure(tail, forecastNow); p.Early || !p.Incomplete {
		t.Errorf("unconfirmed drop: %+v", p)
	}
	tail[2].Count = 3
	tail[2].First = forecastNow.Add(-30 * time.Minute)
	if p := measure(tail, forecastNow); !p.Early || p.Incomplete {
		t.Errorf("confirmed tail: %+v", p)
	}
	for _, tc := range []struct {
		name                 string
		values               []float64
		moved, early, needed bool
		want                 float64
	}{
		{"flicker", []float64{10, 11, 10, 11, 12, 11, 12, 13, 12, 13}, false, false, false, 3},
		{"bad zero", []float64{75, 77, 0, 77, 79}, true, false, false, 4},
		{"same deadline", []float64{70, 85, 0, 7, 15}, false, true, true, 30},
		{"new deadline", []float64{70, 85, 0, 7, 15}, true, true, true, 30},
		{"unneeded", []float64{20, 30, 0, 2, 5}, false, true, false, 15},
		{"partial refill", []float64{20, 30, 12, 14, 17}, false, true, false, 15},
		{"new login", []float64{76, 77, 80}, false, false, false, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := series(tc.values...)
			// The two large increases bracketing a refill are real
			// sustained readings, not one response at each level.
			if tc.early {
				rows[1].Count = 6
				rows[1].Last = rows[1].First.Add(30 * time.Minute)
				end := &rows[len(rows)-1]
				end.Count = 6
				end.First = end.Last.Add(-30 * time.Minute)
			}
			if tc.moved {
				for i := 2; i < len(rows); i++ {
					rows[i].Reset = forecastNow.Add(6 * 24 * time.Hour)
				}
			}
			p := measure(rows, forecastNow)
			if p.Day != tc.want || p.Week != tc.want || p.Early != tc.early || neededRefill([]pace{p}) != tc.needed {
				t.Fatalf("pace: %+v", p)
			}
			if tc.needed && neededRefill([]pace{p, measure(series(0, 1, 2, 3, 4), forecastNow)}) {
				t.Fatal("ignored spare login")
			}
		})
	}
	rows := series(80, 85, 0, 3, 5)
	rows[0].Reset = rows[2].First
	rows[1].Reset = rows[2].First
	rows[1].Count = 3
	rows[1].Last = rows[1].First.Add(30 * time.Minute)
	if p := measure(rows, forecastNow); p.Early || p.Day != 10 {
		t.Fatalf("scheduled reset: %+v", p)
	}
}

func TestConsumptionAcrossCycles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []float64
		// Each letter identifies the deadline returned with that sample.
		cycles string
		want   float64
		early  bool
	}{
		{"first reply expired", []float64{62, 64, 66, 65, 2, 3, 5, 7}, "aaaabbbb", 11, false},
		{"expired after switch", []float64{62, 64, 66, 1, 66, 2, 4, 6}, "aaababbb", 10, false},
		{"positive first balance", []float64{62, 64, 66, 18, 19, 20}, "aaabbb", 24, false},
		{"late peak unchanged deadline", []float64{62, 64, 66, 0, 1, 66, 2, 3, 5}, "bbbbbbbbb", 9, true},
		{"late peak previous deadline", []float64{62, 64, 66, 0, 1, 66, 2, 3, 5}, "bbbccbccc", 9, true},
		{"older deadline stays in the past", []float64{62, 64, 66, 0, 1, 2, 66, 68, 3, 5}, "bbbcccbbcc", 9, true},
		{"early same deadline", []float64{62, 64, 66, 0, 1, 3, 5}, "bbbbbbb", 9, true},
		{"early moved deadline", []float64{62, 64, 66, 0, 1, 3, 5}, "bbbcccc", 9, true},
		{"partial", []float64{62, 64, 66, 31, 32, 34, 36}, "bbbbbbb", 9, true},
		{"two low values", []float64{62, 64, 66, 0, 1, 66, 67, 68, 70}, "bbbbbbbbb", 8, false},
		{"two low values with temporary deadline", []float64{62, 64, 66, 0, 1, 66, 67, 68, 70}, "bbbccbbbb", 8, false},
		{"repeated zero", []float64{62, 64, 66, 0, 0, 66, 67, 68, 70}, "bbbbbbbbb", 8, false},
		{"isolated peak", []float64{12, 13, 98, 13, 15, 17, 19}, "bbbbbbb", 7, false},
		{"small transient peak", []float64{12, 13, 17, 13, 14, 15}, "bbbbbb", 3, false},
		{"peak before scheduled change", []float64{12, 13, 98, 2, 3, 4}, "aaabbb", 5, false},
		{"temporary deadline during climb", []float64{12, 13, 14, 15, 16, 17}, "bbcbbb", 5, false},
		{"temporary deadline during peak", []float64{12, 13, 98, 14, 15, 16}, "bbcbbb", 4, false},
		{"bad low before later refill", []float64{62, 64, 0, 65, 66, 67, 10, 11, 12}, "bbcbbbccc", 7, true},
		{"alternating replies", []float64{62, 64, 0, 65, 0, 66, 0, 67, 68}, "bbcbcbcbb", 6, false},
		{"alternating before sustained refill", []float64{62, 64, 0, 65, 0, 66, 0, 1, 2}, "bbcbcbccc", 6, true},
		{"alternating same deadline", []float64{62, 64, 0, 65, 0, 66, 0, 1, 2}, "bbbbbbbbb", 6, true},
		{"late value after sustained new low", []float64{62, 64, 66, 0, 1, 2, 66, 3}, "bbbcccbc", 7, true},
		{"two late responses during refill", []float64{62, 64, 66, 0, 66, 66, 1, 3, 5}, "bbbcbbccc", 9, true},
		{"peak before slow climb", []float64{12, 13, 98, 14, 15, 17, 19}, "bbbbbbb", 7, false},
		{"confirmed burst", []float64{12, 13, 85, 86, 87, 88}, "bbbbbb", 76, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := series(tc.values...)
			for i := range rows {
				switch tc.cycles[i] {
				case 'a':
					rows[i].Reset = rows[3].First
				case 'c':
					rows[i].Reset = forecastNow.Add(5 * day)
				}
			}
			p := measure(rows, forecastNow)
			if p.Incomplete || p.Early != tc.early || p.Day != tc.want || p.Week != tc.want {
				t.Fatalf("day %g week %g early %v incomplete %v, want %g early %v", p.Day, p.Week, p.Early, p.Incomplete, tc.want, tc.early)
			}
		})
	}
}

func TestUnsettledTail(t *testing.T) {
	rows := series(43, 45, 0, 1)
	rows[2].First = forecastNow.Add(-time.Minute)
	rows[2].Last = rows[2].First
	if p := measure(rows, forecastNow); p.Early || !p.Incomplete || p.Day != 2 || !PendingDrop(rows) {
		t.Errorf("short dip: %+v", p)
	}
	rows[2].First = forecastNow.Add(-30 * time.Minute)
	rows[2].Last = rows[2].First
	if p := measure(rows, forecastNow); !p.Early || p.Incomplete || p.Day != 3 || PendingDrop(rows) {
		t.Errorf("sustained dip: %+v", p)
	}
	peak := series(12, 13, 90)
	if p := measure(peak, forecastNow); !p.Incomplete || p.Day != 1 {
		t.Errorf("unconfirmed peak: %+v", p)
	}
	recovered := series(12, 13, 90, 13)
	if p := measure(recovered, forecastNow); p.Incomplete || p.Early || p.Day != 1 || PendingDrop(recovered) {
		t.Errorf("return after a spike: %+v", p)
	}
	peak[2].First = forecastNow.Add(-20 * time.Minute)
	peak[2].Count = 3
	if p := measure(peak, forecastNow); p.Incomplete || p.Day != 78 {
		t.Errorf("sustained peak: %+v", p)
	}
	late := series(64, 66, 0, 1, 2, 66)
	for i := 2; i < 5; i++ {
		late[i].Reset = forecastNow.Add(5 * day)
	}
	if p := measure(late, forecastNow); !p.Incomplete || !p.Early || p.Day != 4 {
		t.Errorf("obsolete current balance: %+v", p)
	}
}

func TestLateReadingDoesNotChangeForecast(t *testing.T) {
	now := forecastNow
	reset := now.Add(-20 * time.Hour)
	var history []Reading
	for h := 168; h >= 0; h-- {
		at := now.Add(-time.Duration(h) * time.Hour)
		r := Reading{First: at, Last: at, Reset: reset, Used: float64(168-h) / 2, Count: 1}
		if !at.Before(reset) {
			r.Reset = reset.Add(Week)
			r.Used = float64((20 - h) / 2)
		}
		history = append(history, r)
		if h == 18 {
			late := at.Add(time.Minute)
			history = append(history, Reading{First: late, Last: late, Reset: reset, Used: 71, Count: 1})
		}
	}
	f := Forecast(now, []Meter{{Provider: "codex", Supply: Supply{Used: 10, Reset: reset.Add(Week)}, History: history}})
	if !f.Ready || f.DayRate != 11.5 || f.WeekRate != 83.5/7 || len(f.Early) > 0 || len(f.Tight) > 0 {
		t.Fatalf("forecast: %+v", f)
	}
}

func TestProviderOutlook(t *testing.T) {
	now := forecastNow
	supply := func(used float64, h int) Supply {
		return Supply{Used: used, Reset: now.Add(time.Duration(h) * time.Hour)}
	}
	cap := float64(100 - subbroker.ReservePct)
	// One over the reserve, the other has 10 usable points. The first
	// refill covers the gap before the second login resets.
	gap := project(now, []Supply{supply(99, 12), supply(cap-10, 36)}, 24)
	if gap.Short != 2 || gap.After != 10*time.Hour || gap.Refill != 12*time.Hour {
		t.Fatalf("gap: %+v", gap)
	}
	if g := project(now, []Supply{supply(99, 12), supply(cap-12, 36)}, 20); g.Short != 0 {
		t.Fatalf("enough: %+v", g)
	}
	// Don't carry unused points through a reset.
	if g := project(now, []Supply{supply(10, 1), supply(cap, 120)}, 24); g.Short != 24 || g.After != 96*time.Hour || g.Refill != 120*time.Hour {
		t.Fatalf("expired: %+v", g)
	}
}

func TestRefillCannotExplainAnEarlierShortage(t *testing.T) {
	// Spending the reserve before an early refill is not evidence that
	// the later refill was needed. Nothing ran afterwards.
	p := measure(series(90, 99, 99, 0, 0), forecastNow)
	if !p.Early || p.Day != 9 || neededRefill([]pace{p}) {
		t.Fatalf("causality: %+v", p)
	}
}

// demand is a login with no refill in its last week: its use rose by week
// points in seven days, day of them in the last one.
func demand(provider string, used, day, week float64, refill time.Duration) Meter {
	rows := series(make([]float64, 169)...)
	reset := forecastNow.Add(refill)
	for i := range rows {
		rows[i].Reset = reset
		switch {
		case i < 60:
			rows[i].Used = used - week
		case i < 167:
			rows[i].Used = used - day
		default:
			rows[i].Used = used
		}
	}
	return Meter{Provider: provider, Supply: Supply{Used: used, Reset: reset}, History: rows}
}

func TestPlanLimitForecast(t *testing.T) {
	m := demand("claude", 25, 5, 20, day)
	m.LimitPct = new(25)
	f := Forecast(forecastNow, []Meter{m})
	if !f.Ready || len(f.Tight) != 1 || f.Tight[0].Fast.Extra != 1 || f.Tight[0].Fast.After != 0 || f.Tight[0].Fast.Short == 0 {
		t.Fatalf("custom capacity: %+v", f)
	}
	m.LimitPct = new(0)
	other := demand("claude", 20, 1, 7, 2*day)
	if f := Forecast(forecastNow, []Meter{m, other}); !f.Ready || len(f.Tight) != 0 {
		t.Fatalf("second login: %+v", f)
	}
	// Even after a refill, the first plan supplies only its configured capacity.
	if gap := project(forecastNow, []Supply{{Reset: forecastNow.Add(time.Hour), LimitPct: new(1)}}, 24); gap.After != 2*time.Hour {
		t.Fatalf("refill: %+v", gap)
	}
}

func TestExtraPlans(t *testing.T) {
	whole := float64(Usable)
	for _, tc := range []struct {
		weekly      float64
		plans, want int
	}{
		{0, 1, 0},
		{whole - 0.01, 1, 0},
		{whole, 1, 0},
		{whole + 0.01, 1, 1},
		{whole / 7 * 7, 1, 0},
		{(whole*0.1 + whole*0.2) * 10, 3, 0},
		{3*whole - 0.01, 1, 2},
		{3 * whole, 1, 2},
		{3*whole + 0.01, 1, 3},
		{whole, 4, 0},
	} {
		if got := extraPlans(tc.weekly, float64(tc.plans)*Usable); got != tc.want {
			t.Errorf("%g over %d plans: %d more, want %d", tc.weekly, tc.plans, got, tc.want)
		}
	}
}

func TestWeeklyNeed(t *testing.T) {
	wholeDay := float64(Usable) / 7
	for _, tc := range []struct {
		name   string
		meters []Meter
		want   []Need
	}{
		{
			// All of today's work is on Claude, at 20 a day. The week's
			// total across both providers was 28 a day.
			"short over the week and before the refill",
			[]Meter{demand("claude", 90, 20, 56, day), demand("codex", 80, 0, 70, day), demand("codex", 80, 0, 70, day)},
			[]Need{{
				Provider: "claude", Refill: day,
				Slow: Load{Extra: 1, Gap: Gap{After: 6 * time.Hour, Refill: day, Short: 15}},
				Fast: Load{Extra: 2, Gap: Gap{After: 5 * day / 28, Refill: day, Short: 23}},
			}},
		},
		{
			"enough over the week with a gap",
			[]Meter{demand("claude", 94, 10, 35, 30*time.Hour), demand("claude", 94, 10, 35, 100*time.Hour)},
			[]Need{{
				Provider: "claude", Refill: 30 * time.Hour,
				Slow: Load{Gap: Gap{After: 288 * time.Minute, Refill: 30 * time.Hour, Short: 10.5}},
				Fast: Load{Gap: Gap{After: 144 * time.Minute, Refill: 30 * time.Hour, Short: 23}},
			}},
		},
		{
			"short only at the fast pace",
			[]Meter{demand("claude", 90, 20, 70, day)},
			[]Need{{
				Provider: "claude", Refill: day,
				Slow: Load{Gap: Gap{After: 12 * time.Hour, Refill: day, Short: 5}},
				Fast: Load{Extra: 1, Gap: Gap{After: 6 * time.Hour, Refill: day, Short: 15}},
			}},
		},
		{
			"short over the week without running out in it",
			[]Meter{demand("claude", 14, 14, 14, 100*time.Hour)},
			[]Need{{Provider: "claude", Refill: 100 * time.Hour, Fast: Load{Extra: 1}}},
		},
		{
			"exactly whole plans",
			[]Meter{demand("claude", 14, wholeDay, wholeDay, 90*time.Hour), demand("codex", 14, wholeDay, wholeDay, 90*time.Hour), demand("codex", 14, wholeDay, wholeDay, 90*time.Hour)},
			nil,
		},
		{
			"just over a whole plan",
			[]Meter{demand("claude", 14, wholeDay+0.01, wholeDay+0.01, 90*time.Hour)},
			[]Need{{Provider: "claude", Refill: 90 * time.Hour, Fast: Load{Extra: 1}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := Forecast(forecastNow, tc.meters)
			if !f.Ready || len(f.Tight) != len(tc.want) {
				t.Fatalf("outlook: %+v", f)
			}
			for i, want := range tc.want {
				got := f.Tight[i]
				for _, l := range []*Load{&got.Slow, &got.Fast, &want.Slow, &want.Fast} {
					l.After = l.After.Round(time.Second)
					l.Short = math.Round(l.Short*1000) / 1000
				}
				if got != want {
					t.Errorf("got  %+v\nwant %+v", got, want)
				}
			}
		})
	}
}

// The week's use is exactly one whole plan, but dividing it into a daily
// rate and multiplying back lands just above 95 in binary.
func TestWholePlanWithoutDrift(t *testing.T) {
	f := Forecast(forecastNow, []Meter{demand("claude", 95, 20, 95, 100*time.Hour)})
	if !f.Ready || len(f.Tight) == 0 || f.Tight[0].Provider != "claude" || f.Tight[0].Slow.Extra != 0 || f.Tight[0].Fast.Extra != 1 {
		t.Fatalf("outlook: %+v", f)
	}
}

func TestShortProvidersInOrder(t *testing.T) {
	order := func(meters ...Meter) string {
		f := Forecast(forecastNow, meters)
		var names []string
		for _, n := range f.Tight {
			if n.Fast.Extra == 0 {
				t.Errorf("%s isn't short: %+v", n.Provider, n)
			}
			names = append(names, n.Provider)
		}
		return strings.Join(names, " ")
	}
	later := demand("antigravity", 80, 20, 40, day)
	sooner := demand("codex", 90, 20, 40, day)
	never := demand("agy", 14, 14, 14, 100*time.Hour)
	if got := order(never, later, sooner); got != "codex antigravity agy" {
		t.Errorf("order: %s", got)
	}
	tied := sooner
	tied.Provider = "claude"
	for range 20 {
		if got := order(sooner, tied); got != "claude codex" {
			t.Fatalf("tie: %s", got)
		}
	}
}

func TestForecastRange(t *testing.T) {
	now := forecastNow
	login := func(provider string, used, used24h float64) Meter {
		return demand(provider, used, used24h, used24h, day)
	}
	first := login("claude", 90, 20)
	second := login("codex", 91, 24)
	f := Forecast(now, []Meter{first, second})
	if !f.Ready || len(f.Tight) != 2 || f.Tight[0].Provider != "codex" || f.Tight[0].Fast.After != 4*time.Hour || f.Tight[0].Slow.Short != 0 {
		t.Fatalf("range: %+v", f)
	}
	fresh := login("codex", 80, 0)
	fresh.History = fresh.History[166:]
	if f := Forecast(now, []Meter{first, second, fresh}); !f.Ready || len(f.Tight) == 0 || f.Tight[0].Provider != "claude" || f.Tight[0].Fast.After != 6*time.Hour {
		t.Fatalf("new login: %+v", f)
	}
	if f := Forecast(now, []Meter{fresh}); f.Ready {
		t.Fatalf("invented history: %+v", f)
	}
	if f := Forecast(now, []Meter{login("codex", 10, 1)}); !f.Ready || len(f.Tight) > 0 {
		t.Fatalf("enough: %+v", f)
	}
	gap := login("codex", 90, 10)
	gap.History = append(gap.History[:8], gap.History[55:]...)
	if f := Forecast(now, []Meter{gap}); f.Ready {
		t.Fatalf("missing observations: %+v", f)
	}
	// A meter read while history is loading can belong to a different
	// cycle. Never combine more recent demand with the old balance.
	mismatch := login("codex", 90, 10)
	mismatch.History[168].Used = 92
	mismatch.History[168].Reset = now.Add(5 * 24 * time.Hour)
	mismatch.History[168].Count = 10
	mismatch.History[168].First = now.Add(-20 * time.Minute)
	if f := Forecast(now, []Meter{mismatch}); f.Ready {
		t.Fatalf("inconsistent reads: %+v", f)
	}
}

func TestUseExpiringBalanceFirst(t *testing.T) {
	now := forecastNow
	// After the first reset, the second login must be used before its
	// own reset or those 20 remaining points are lost.
	g := project(now, []Supply{{Used: 95, Reset: now.Add(time.Hour)}, {Used: 74, Reset: now.Add(21 * time.Hour)}}, 30)
	if g.Short != 0 {
		t.Fatalf("discarded usable points: %+v", g)
	}
}
