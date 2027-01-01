package web

import (
	"html"
	"slices"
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
	if s.Amount != "At least EUR 3 + $11.25" || s.Missing != 1 || len(s.Split) != 2 || s.Used != "45%" || s.Left != "55%" || s.Unknown != 1 || s.Read != 2 || len(s.Warnings) != 1 || !strings.Contains(s.Warnings[0], "special") || !strings.Contains(verdictText(s.Verdicts), "Not enough") {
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

func verdictText(lines []planLine) string {
	var texts []string
	for _, l := range lines {
		texts = append(texts, l.Text)
	}
	return strings.Join(texts, " ")
}

func TestPlanVerdict(t *testing.T) {
	t.Parallel()
	const h = time.Hour
	load := func(extra int, after, refill time.Duration) forecast.Load {
		return forecast.Load{Extra: extra, Gap: forecast.Gap{After: after, Refill: refill, Short: 7}}
	}
	lasts := func(extra int) forecast.Load { return forecast.Load{Extra: extra} }
	need := func(provider string, slow, fast forecast.Load) forecast.Need {
		return forecast.Need{Provider: provider, Slow: slow, Fast: fast, Refill: 52 * h}
	}
	for _, tc := range []struct {
		name  string
		needs []forecast.Need
		want  []planLine
	}{
		{"enough", nil, []planLine{{Text: "Enough for the next 7 days at both rates."}}},
		{"short before the refill", []forecast.Need{need("claude", load(2, 37*h, 52*h), load(4, 26*h, 52*h))},
			[]planLine{{"Claude needs 2–4 more plans to keep going all week. It runs out in 1d 2h to 1d 13h, then refills in 2d 4h.", true}}},
		{"one plan, same time", []forecast.Need{need("claude", load(1, 26*h, 52*h), load(1, 26*h, 52*h))},
			[]planLine{{"Claude needs 1 more plan to keep going all week. It runs out in 1d 2h, then refills in 2d 4h.", true}}},
		{"same count, out now", []forecast.Need{need("codex", load(2, 0, 90*time.Minute), load(2, 0, 90*time.Minute))},
			[]planLine{{"Codex needs 2 more plans to keep going all week. It is out now and refills in 1h 30m.", true}}},
		{"refill within a minute", []forecast.Need{need("codex", load(1, 0, 20*time.Second), load(1, 0, 20*time.Second))},
			[]planLine{{"Codex needs 1 more plan to keep going all week. It is out now and refills in under a minute.", true}}},
		{"short without running out", []forecast.Need{need("claude", lasts(1), lasts(2))},
			[]planLine{{"Claude uses more than its plans refill each week and needs 1–2 more plans to keep up. What is left covers the next 7 days, but this pace cannot be kept up after that. The next refill is in 2d 4h.", true}}},
		{"short at both paces, only the faster runs out", []forecast.Need{need("claude", lasts(1), load(2, 26*h, 52*h))},
			[]planLine{{"Claude uses more than its plans refill each week and needs 1–2 more plans to keep up. At the faster pace it runs out in 1d 2h, then refills in 2d 4h. At the slower pace what is left covers the next 7 days, but that pace cannot be kept up after that.", true}}},
		{"faster pace short without running out", []forecast.Need{need("codex", lasts(0), lasts(1))},
			[]planLine{{"Codex fits the slower pace over the week, but needs 1 more plan at the faster one, which uses more than its plans refill each week. What is left covers the next 7 days, but the faster pace cannot be kept up after that. The next refill is in 2d 4h.", true}}},
		{"different refills", []forecast.Need{need("claude", load(1, 60*h, 70*h), load(1, 45*time.Minute, 5*h))},
			[]planLine{{"Claude needs 1 more plan to keep going all week. At the faster pace it runs out in 45m, then refills in 5h 0m. At the slower pace it runs out in 2d 12h, then refills in 2d 22h.", true}}},
		{"gap only", []forecast.Need{need("claude", load(0, 37*h, 52*h), load(0, 26*h, 52*h))},
			[]planLine{{"Claude has enough for the week, so no extra plan is needed. It runs out in 1d 2h to 1d 13h, then refills in 2d 4h.", false}}},
		{"gap at the faster pace only", []forecast.Need{need("claude", lasts(0), load(0, 26*h, 52*h))},
			[]planLine{{"Claude has enough for the week, so no extra plan is needed. At the faster pace it runs out in 1d 2h, then refills in 2d 4h. At the slower pace it lasts the next 7 days.", false}}},
		{"faster pace short", []forecast.Need{need("codex", lasts(0), load(1, 5*h, 52*h))},
			[]planLine{{"Codex fits the slower pace over the week, but needs 1 more plan at the faster one. At the faster pace it runs out in 5h 0m, then refills in 2d 4h. At the slower pace it lasts the next 7 days.", true}}},
		{"two providers", []forecast.Need{need("codex", load(1, 3*h, 52*h), load(1, 3*h, 52*h)), need("claude", load(2, 9*h, 52*h), load(3, 9*h, 52*h))},
			[]planLine{
				{"Codex needs 1 more plan to keep going all week. It runs out in 3h 0m, then refills in 2d 4h.", true},
				{"Claude needs 2–3 more plans to keep going all week. It runs out in 9h 0m, then refills in 2d 4h.", true},
			}},
	} {
		got := planVerdict(forecast.Outlook{Ready: true, Tight: tc.needs})
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s:\ngot  %+v\nwant %+v", tc.name, got, tc.want)
		}
		if strings.Contains(verdictText(got), "point") {
			t.Errorf("%s: points in %+v", tc.name, got)
		}
	}
	if got := planVerdict(forecast.Outlook{}); len(got) != 1 || got[0].Warn || !strings.Contains(got[0].Text, "Not enough") {
		t.Errorf("not ready: %+v", got)
	}
}

func TestSummaryWarnsOnlyForAction(t *testing.T) {
	t.Parallel()
	now := time.Date(2032, 3, 2, 12, 0, 0, 0, time.UTC)
	window := func(id string, used float64) fleet.PlanWindow {
		left := 100 - used
		return fleet.PlanWindow{ID: id, LastObserved: now, UsedPct: used, RemainingPct: &left, ResetsAt: now.Add(48 * time.Hour)}
	}
	groups := func(used float64) planSummary {
		var list []subscription
		var cards []planCard
		for _, login := range []string{"alice@example.com", "bob@example.com"} {
			list = append(list, subscription{Provider: "antigravity", Login: login})
			cards = append(cards, planCard{Plan: fleet.Plan{Provider: "antigravity", Account: login, Windows: []fleet.PlanWindow{window("group/7d", used)}}})
			used = 5
		}
		return summarize(now, list, cards, nil)
	}
	separate := []string{"Antigravity reports separate weekly groups only."}
	if s := groups(89); len(s.Warnings) != 0 || !slices.Equal(s.Notes, separate) {
		t.Errorf("groups with room: %+v", s)
	}
	if s := groups(90); len(s.Warnings) != 1 || !strings.Contains(s.Warnings[0], "10% left") || !slices.Equal(s.Notes, separate) {
		t.Errorf("group nearly used up: %+v", s)
	}
	// An early refill in the last hours, then more use.
	refilled := func(before float64) planSummary {
		var runs []fleet.WeeklyReading
		for i, used := range []float64{before - 10, before, 0, 6, 12} {
			at := now.Add(time.Duration(i-4) * time.Hour)
			runs = append(runs, fleet.WeeklyReading{First: at, Last: at.Add(30 * time.Minute), Reset: now.Add(48 * time.Hour), Used: used, Count: 6})
		}
		runs[4].First, runs[4].Last = now.Add(-30*time.Minute), now
		return summarize(now, []subscription{{Provider: "codex", Login: "a"}},
			[]planCard{{Plan: fleet.Plan{Provider: "codex", Account: "a", Windows: []fleet.PlanWindow{window("7d", 12)}}}},
			[]fleet.Series{{Provider: "codex", Account: "a", Window: "7d", Weekly: runs}})
	}
	if s := refilled(30); len(s.Warnings) != 0 || len(s.Notes) != 1 || !strings.Contains(s.Notes[0], "refilled early") {
		t.Errorf("refill not needed: %+v", s)
	}
	if s := refilled(90); len(s.Notes) != 0 || len(s.Warnings) != 1 || !strings.Contains(s.Warnings[0], "needed an early refill") {
		t.Errorf("refill needed: %+v", s)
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
		if !strings.Contains(verdictText(s.Verdicts), verdict) {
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
	if _, err := d.Owner.Exec(t.Context(), `UPDATE settings SET value='{"enabled":true}' WHERE scope='provider' AND key='muse';
 INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES ('muse','muse@example.com',now(),now());
 INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES ('host-1','muse','muse@example.com',true,now())`); err != nil {
		t.Fatal(err)
	}
	page := html.UnescapeString(get(t, h, "/usage?days=1", nil).Body.String())
	for _, want := range []string{"id=\"plan-summary\"", "EUR 8 + $12.34", "30%", "70% left", "2 unknown", "<b>muse</b> · muse@example.com", "Not enough", "2032-03-04", "Average", "24h", "7d", "share", "same size", "real need can be higher"} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %q", want)
		}
	}
	if _, err := d.Owner.Exec(t.Context(), "ALTER TABLE plan_fees DROP COLUMN monthly"); err != nil {
		t.Fatal(err)
	}
	page = get(t, h, "/usage", nil).Body.String()
	if !strings.Contains(page, "Subscription summary unavailable") || !strings.Contains(page, "70% left") || strings.Contains(page, "id=\"fee-form\"") {
		t.Error("failed fee read must preserve cards and disable editing")
	}
}
