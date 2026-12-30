package web

import (
	"html"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/plans/forecast"
)

func TestSubscriptionSummary(t *testing.T) {
	t.Parallel()
	now := time.Date(2031, 5, 1, 0, 0, 0, 0, time.UTC)
	win := func(id string, n float64) fleet.PlanWindow {
		left := 100 - n
		return fleet.PlanWindow{ID: id, RemainingPct: &left, UsedPct: n, ResetsAt: now.Add(2 * 24 * time.Hour), LastObserved: now}
	}
	list := []subscription{
		{Provider: "claude", Login: "a", Monthly: "11.25", Currency: "USD"},
		{Provider: "claude", Login: "b", Monthly: "3.00", Currency: "EUR"},
		{Provider: "codex", Login: "c"},
	}
	cards := []planCard{
		{Plan: fleet.Plan{Provider: "claude", Account: "a", Windows: []fleet.PlanWindow{win("7d", 20), win("5h", 99), win("special/7d", 94)}}},
		{Plan: fleet.Plan{Provider: "claude", Account: "b", Windows: []fleet.PlanWindow{win("7d", 70)}}},
		{Plan: fleet.Plan{Provider: "codex", Account: "c", Windows: []fleet.PlanWindow{win("7d", 60)}}},
		{Plan: fleet.Plan{Provider: "codex", Account: "default", Windows: []fleet.PlanWindow{win("7d", 100)}}},
	}
	cards[2].Windows[0].Stale = true
	s := summarize(now, list, cards, nil)
	if s.Amount != "At least EUR 3 + $11.25" || s.Missing != 1 || len(s.Split) != 2 || s.Used != "45%" || s.Left != "55%" || s.Unknown != 1 || s.Read != 2 || len(s.Warnings) != 1 || !strings.Contains(s.Warnings[0], "special") || !strings.Contains(s.Verdict, "Not enough") {
		t.Fatalf("%+v", s)
	}
	cards[0].Windows[0].Elapsed = true
	cards[1].Windows[0].Stale = true
	s = summarize(now, list[2:], cards, nil)
	if s.Amount != "Unknown" || s.Used != "Unknown" || s.Left != "" || s.Unknown != 1 {
		t.Fatalf("unknown: %+v", s)
	}
	if s := summarize(now, nil, nil, nil); s.Amount != "Unknown" || s.Used != "Unknown" {
		t.Fatalf("empty: %+v", s)
	}
}

func TestPlanVerdict(t *testing.T) {
	t.Parallel()
	tiny := forecast.Gap{Provider: "claude", Short: 0.4, Refill: 30 * time.Second}
	if got := planVerdict(forecast.Outlook{Ready: true, Fast: tiny, Slow: tiny}); !strings.Contains(got, "under a minute") || strings.Contains(got, "1 points") {
		t.Errorf("near reset: %s", got)
	}
	gap := forecast.Gap{Provider: "codex", Short: 20, After: 3 * time.Hour, Refill: 8 * time.Hour}
	for _, tc := range []struct {
		f    forecast.Outlook
		text []string
	}{
		{forecast.Outlook{}, []string{"Not enough"}},
		{forecast.Outlook{Ready: true}, []string{"Enough", "7 days"}},
		{forecast.Outlook{Ready: true, Fast: gap}, []string{"Codex", "3h", "20 points", "8h", "slower"}},
		{forecast.Outlook{Ready: true, Fast: gap, Slow: forecast.Gap{Provider: "codex", Short: 10, After: 5 * time.Hour, Refill: 8 * time.Hour}}, []string{"3h–5h", "10–20 points", "8h"}},
		{forecast.Outlook{Ready: true, Fast: gap, Slow: forecast.Gap{Provider: "claude", Short: 4, After: 12 * time.Hour, Refill: 18 * time.Hour}}, []string{"Claude", "4 points", "Codex", "20 points"}},
	} {
		got := planVerdict(tc.f)
		for _, part := range tc.text {
			if !strings.Contains(got, part) {
				t.Errorf("missing %s in %s", part, got)
			}
		}
	}
}

func TestWeeklySummaryCoverage(t *testing.T) {
	t.Parallel()
	now := time.Date(2032, 3, 2, 12, 0, 0, 0, time.UTC)
	reset := now.Add(time.Hour)
	var runs []fleet.WeeklyReading
	for i := 168; i >= 0; i-- {
		at := now.Add(-time.Duration(i) * time.Hour)
		runs = append(runs, fleet.WeeklyReading{First: at, Last: at, Reset: reset, Used: float64(168-i) / 10, Count: 1})
	}
	hist := []fleet.Series{{Provider: "claude", Account: "a", Window: "7d", Weekly: runs}}
	list := []subscription{{Provider: "claude", Login: "a"}, {Provider: "codex", Login: "b"}}
	left := 83.2
	w := fleet.PlanWindow{ID: "7d", LastObserved: now, UsedPct: 16.8, RemainingPct: &left, ResetsAt: reset}
	cards := []planCard{{Plan: fleet.Plan{Provider: "claude", Account: "a", Windows: []fleet.PlanWindow{w}}}}
	check := func(subs []subscription, verdict string) {
		t.Helper()
		s := summarize(now, subs, cards, hist)
		if !strings.Contains(s.Verdict, verdict) {
			t.Errorf("want %q in %+v", verdict, s)
		}
	}
	check(list[:1], "Enough")
	check(list, "Not enough")
	w.Stale = true
	cards = append(cards, planCard{Plan: fleet.Plan{Provider: "codex", Account: "b", Windows: []fleet.PlanWindow{w}}})
	check(list, "Not enough")
	w.ID = "group/7d"
	cards[1].Windows[0] = w
	check(list, "Enough")
	runs[len(runs)-1].Used = 0
	cards[0].Windows[0].UsedPct = 0
	if s := summarize(now, list[:1], cards, hist); s.Used != "Unknown" {
		t.Errorf("suspect current zero: %+v", s)
	}
}

func TestPlansSummaryPage(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	empty := get(t, h, "/usage", nil).Body.String()
	if strings.Contains(empty, "id=\"plan-summary\"") || !strings.Contains(empty, "No host has read") {
		t.Error("empty summary")
	}
	seedUsage(t, d)
	if r := call(t, h, "PUT", feeRoute, sampleFees, sameOriginFetch); r.Code != 204 {
		t.Fatal(r.Code)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE provider_plan_settings SET enabled=true WHERE provider='muse';
 INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('muse','muse@example.com',now(),now());
 INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES ('host-1','muse','muse@example.com',true,now())`); err != nil {
		t.Fatal(err)
	}
	page := html.UnescapeString(get(t, h, "/usage?days=1", nil).Body.String())
	for _, want := range []string{"id=\"plan-summary\"", "EUR 8 + $12.34", "30%", "70% left", "2 unknown", "<b>muse</b> · muse@example.com", "Not enough", "2032-03-04", "Average", "24h", "7d", "share"} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %q", want)
		}
	}
	if _, err := d.Owner.Exec(t.Context(), "DROP TABLE plan_fees"); err != nil {
		t.Fatal(err)
	}
	page = get(t, h, "/usage", nil).Body.String()
	if !strings.Contains(page, "Subscription summary unavailable") || !strings.Contains(page, "70% left") || strings.Contains(page, "id=\"fee-form\"") {
		t.Error("failed fee read must preserve cards and disable editing")
	}
}
