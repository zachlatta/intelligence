package forecast

import (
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
	if p := measure(rows, forecastNow); p.Early || p.Day != 10 {
		t.Fatalf("scheduled reset: %+v", p)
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
	p := measure(series(90, 99, 0, 0), forecastNow)
	if !p.Early || neededRefill([]pace{p}) {
		t.Fatalf("causality: %+v", p)
	}
}

func TestForecastRange(t *testing.T) {
	now := forecastNow
	login := func(provider string, used, day float64) Meter {
		rows := series(make([]float64, 169)...)
		for i := range rows {
			rows[i].Used = used - day
		}
		rows[168].Used = used
		return Meter{Provider: provider, Supply: Supply{Used: used, Reset: now.Add(24 * time.Hour)}, History: rows}
	}
	first := login("claude", 90, 20)
	second := login("codex", 91, 24)
	f := Forecast(now, []Meter{first, second})
	if !f.Ready || f.Fast.Provider != "codex" || f.Fast.After != 4*time.Hour || f.Slow.Short != 0 {
		t.Fatalf("range: %+v", f)
	}
	fresh := login("codex", 80, 0)
	fresh.History = fresh.History[166:]
	if f := Forecast(now, []Meter{first, second, fresh}); !f.Ready || f.Fast.Provider != "claude" || f.Fast.After != 6*time.Hour {
		t.Fatalf("new login: %+v", f)
	}
	if f := Forecast(now, []Meter{fresh}); f.Ready {
		t.Fatalf("invented history: %+v", f)
	}
	if f := Forecast(now, []Meter{login("codex", 10, 1)}); !f.Ready || f.Fast.Short != 0 {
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
	g := project(now, []Supply{{95, now.Add(time.Hour)}, {74, now.Add(21 * time.Hour)}}, 30)
	if g.Short != 0 {
		t.Fatalf("discarded usable points: %+v", g)
	}
}
